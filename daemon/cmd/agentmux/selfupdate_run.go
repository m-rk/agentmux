package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/daemoninstall"
	"github.com/m-rk/agentmux/daemon/internal/gateway"
	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/gatewayclient"
	"github.com/m-rk/agentmux/daemon/internal/hostsconfig"
	"github.com/m-rk/agentmux/daemon/internal/ops"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/selfupdate"
)

// selfUpdateInstallRepo installs a freshly built binary and records the
// result: atomic install (temp + rename), rollback binary kept, daemon
// restarted, smoke check, versions record updated, one log line.
//
// agentmux: install to the pinned daemon bin, rewrite the daemon and
// gateway plists without loading anything (InstallForDeploy), kickstart
// the daemon and gateway, then run the local smoke check. mergentic:
// install into ~/.local/bin and the agents local bin, no restart.
func selfUpdateInstallRepo(home string, cfg selfUpdateHostConfig, repo, built string) error {
	wantSHA, installed, err := selfUpdateGateState(home, repo)
	if err != nil {
		return err
	}
	switch repo {
	case "agentmux":
		if err := selfUpdateInstallAgentmux(home, cfg, built); err != nil {
			return err
		}
	case "mergentic":
		if err := selfUpdateInstallMergentic(home, cfg, built); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown repo %q", repo)
	}
	gate, err := selfupdate.LoadCommits(selfupdate.VersionsPath(home))
	if err != nil {
		return fmt.Errorf("reading versions: %w", err)
	}
	gate[repo] = wantSHA
	if err := selfupdate.SaveCommits(selfupdate.VersionsPath(home), gate); err != nil {
		return fmt.Errorf("recording version: %w", err)
	}
	_ = installed
	if err := selfupdate.LogEvent(home, selfupdate.DeployedLine(repo, installed, wantSHA)); err != nil {
		return fmt.Errorf("logging deploy: %w", err)
	}
	clearSelfUpdateFailure(home, repo)
	fmt.Printf("self-update: deployed %s@%s\n", repo, wantSHA)
	if repo == "agentmux" {
		if err := reregisterSelfUpdateJob(home); err != nil {
			log.Printf("self-update: could not schedule re-registering the self-update job: %v", err)
		}
	}
	return nil
}

// selfUpdateGateState returns the shipped commit to install and the
// installed one it replaces.
func selfUpdateGateState(home, repo string) (wantSHA, installed string, err error) {
	shipped, err := selfupdate.LoadCommits(selfupdate.ShippedPath(home))
	if err != nil {
		return "", "", fmt.Errorf("reading ship gate: %w", err)
	}
	vers, err := selfupdate.LoadCommits(selfupdate.VersionsPath(home))
	if err != nil {
		return "", "", fmt.Errorf("reading versions: %w", err)
	}
	return shipped[repo], vers[repo], nil
}

// installFile copies src to dst atomically (temp + rename) and keeps the
// previous binary as dst.prev for rollback.
func installFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if _, err := os.Stat(dst); err == nil {
		prev := dst + ".prev"
		if err := copyFile(dst, prev, 0o755); err != nil {
			return fmt.Errorf("keeping rollback binary: %w", err)
		}
	}
	tmp := dst + ".tmp"
	if err := copyFile(src, tmp, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

// rollbackFile puts dst.prev back at dst.
func rollbackFile(dst string) error {
	prev := dst + ".prev"
	if _, err := os.Stat(prev); err != nil {
		return fmt.Errorf("no rollback binary at %s", prev)
	}
	tmp := dst + ".tmp"
	if err := copyFile(prev, tmp, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// selfUpdateInstallAgentmux installs the agentmux binary, restarts the
// daemon and gateway, and smoke-checks both. On smoke failure it rolls
// back to the kept previous binary, restarts, and logs the failure: the
// Mac is never left on a failed build.
func selfUpdateInstallAgentmux(home string, cfg selfUpdateHostConfig, built string) error {
	wantSHA, haveSHA, err := selfUpdateGateState(home, "agentmux")
	if err != nil {
		return err
	}
	bin := cfg.AgentmuxBin
	if err := installFile(built, bin); err != nil {
		return fmt.Errorf("installing agentmux: %w", err)
	}
	restarter := func() error { return selfUpdateRestartAgentmux(bin) }
	if err := restarter(); err != nil {
		_ = rollbackFile(bin)
		_ = restarter()
		return rollbackLogged(home, "agentmux", wantSHA, fmt.Sprintf("restart: %v", err))
	}
	warnings, err := selfUpdateSmoke(cfg)
	if err != nil {
		_ = rollbackFile(bin)
		_ = restarter()
		return rollbackLogged(home, "agentmux", wantSHA, fmt.Sprintf("smoke: %v", err))
	}
	for _, warning := range warnings {
		if err := recordSmokeWarning(home, wantSHA, warning); err != nil {
			log.Printf("self-update: recording smoke warning: %v", err)
		}
	}
	_ = haveSHA
	return nil
}

// selfUpdateRestartAgentmux restarts the daemon and gateway on the new
// binary, exactly once each, through `daemon install`: it re-registers only
// a plist whose content changed and otherwise kickstarts the daemon and
// gateway, so an ordinary update adds no launchd registrations (AMUX-143).
// Failures are returned, never fatal here: the caller decides rollback.
func selfUpdateRestartAgentmux(bin string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	doctor := selfUpdateInstalledDoctorTime(homeOf(bin))
	if doctor == "" {
		doctor = daemoninstall.DefaultDoctorTime
	}
	if self != bin {
		// daemon install restarts the daemon and gateway and rewrites
		// the doctor/gc/probe jobs; pass the preserved doctor time so a
		// customized schedule survives the update.
		cmd := exec.Command(bin, "daemon", "install", "-doctor-time", doctor)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("daemon install: %w: %s", err, strings.TrimSpace(string(out)))
		}
	} else if err := daemoninstall.Install(doctor); err != nil {
		return fmt.Errorf("reloading daemon: %w", err)
	}
	// Give launchd a moment to respawn before the smoke check probes.
	time.Sleep(5 * time.Second)
	return nil
}

// rollbackLogged logs a failure plus the rollback and returns the error.
func rollbackLogged(home, repo, sha, reason string) error {
	_ = selfupdate.LogEvent(home, selfupdate.FailedLine(repo, sha, reason+" (rolled back)"))
	return fmt.Errorf("%s", reason)
}

// recordSmokeWarning records each distinct warning once per shipped SHA on
// this host. The updater log is exposed by sessions versions and
// selfupdate-log. (Before AMUX-145 only the first warning per SHA was kept,
// so a template warning hid any after it.)
func recordSmokeWarning(home, sha, warning string) error {
	line := fmt.Sprintf("warning agentmux@%s: smoke: %s", sha, warning)
	contents, err := os.ReadFile(selfupdate.LogPath(home))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, existing := range strings.Split(string(contents), "\n") {
		if strings.HasSuffix(existing, strings.TrimSpace(line)) {
			return nil
		}
	}
	if err := selfupdate.LogEvent(home, line); err != nil {
		return err
	}
	log.Printf("self-update: %s", line)
	return nil
}

// selfUpdateSmoke checks the daemon and gateway answer: the same dry-run
// create+run the hub deploy uses (see deploySmokeTest), pointed at the
// local host. It creates nothing. It then checks the scheduled jobs, as
// warnings only (selfUpdateSmokeJobs).
func selfUpdateSmoke(cfg selfUpdateHostConfig) ([]string, error) {
	return selfUpdateSmokeWith(cfg, cfg.AgentmuxBin, daemoninstall.GCJobArgs)
}

// selfUpdateSmokeWith is selfUpdateSmoke with the binary whose scheduled
// jobs are checked named: the installed one after an install, the
// candidate in a check (AMUX-91).
func selfUpdateSmokeWith(cfg selfUpdateHostConfig, bin string, gcJob func() (string, []string, error)) ([]string, error) {
	sock := cfg.GatewaySocket
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := selfUpdateSmokeDaemon(ctx, sock); err != nil {
		return nil, err
	}
	warnings, err := selfUpdateSmokeGateway(ctx, sock)
	if err != nil {
		return nil, err
	}
	return append(warnings, selfUpdateSmokeJobs(ctx, bin, gcJob, runSmokeCommand)...), nil
}

// smokeRunner runs one command and returns its combined output.
type smokeRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

func runSmokeCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// selfUpdateSmokeJobs checks what the new build's scheduled jobs will do
// (AMUX-145). A failure is a warning, never a rollback: the daemon and
// gateway work, and the warning lands in the updater log for sessions
// versions. Each check would have caught a fault that went unnoticed:
//
//   - gc: the installed job's own arguments, run with -dry-run. The old job
//     ran `gc` for every host in hosts.yaml, which reached the hub's gateway
//     and was refused, so the job failed every day.
//   - probe: `models probe -dry-run` must find something to probe. A host
//     without a catalogue that the hub has not handed targets probes
//     nothing, and `models list` shows its tanks as "not probed yet".
func selfUpdateSmokeJobs(ctx context.Context, bin string, gcJob func() (string, []string, error), run smokeRunner) []string {
	var warnings []string
	if gcBin, args, err := gcJob(); err != nil {
		warnings = append(warnings, fmt.Sprintf("gc job: %v", err))
	} else if out, err := run(ctx, gcBin, append(args, "-dry-run")...); err != nil {
		warnings = append(warnings, fmt.Sprintf("gc job (%s) fails its dry run: %v: %s", strings.Join(args, " "), err, selfupdate.LastLine(out)))
	}
	out, err := run(ctx, bin, "models", "probe", "-dry-run", "-json")
	var dry ProbeTargetsDryRun
	switch {
	case err != nil:
		warnings = append(warnings, fmt.Sprintf("models probe -dry-run: %v: %s", err, selfupdate.LastLine(out)))
	case json.Unmarshal(out, &dry) != nil:
		warnings = append(warnings, "models probe -dry-run: unreadable output: "+selfupdate.LastLine(out))
	case len(dry.Targets) == 0:
		warnings = append(warnings, "models probe has nothing to probe: this host has no catalogue and the hub has not sent its targets yet, so models list shows its tanks as not probed yet")
	}
	return warnings
}

// selfUpdateSmokeDaemon is the daemon half: list answers through the
// local socket.
func selfUpdateSmokeDaemon(ctx context.Context, sock string) error {
	if _, err := (ops.Env{SocketPath: sock}).List(ctx); err != nil {
		return fmt.Errorf("daemon list: %w", err)
	}
	return nil
}

// selfUpdateSmokeGateway is the gateway half: a dry-run create plus a
// dry-run run through the local daemon, the same check deploy runs per
// host (AMUX-27). A forbidden create or run is skipped, not failed, for
// the same reason as in deploy: the grant is deliberately narrow.
func selfUpdateSmokeGateway(ctx context.Context, sock string) ([]string, error) {
	sessions, err := (ops.Env{SocketPath: sock}).List(ctx)
	if err != nil {
		return nil, fmt.Errorf("gateway list: %w", err)
	}
	if len(sessions) == 0 {
		return nil, nil // no instances: nothing to validate against
	}
	templates := make([]string, 0, len(sessions))
	seen := map[string]bool{}
	for _, session := range sessions {
		if !seen[session.Name] {
			seen[session.Name] = true
			templates = append(templates, session.Name)
		}
	}
	var warnings []string
	for _, tmpl := range templates {
		if err := selfUpdateSmokeTemplate(ctx, sock, tmpl); err != nil {
			warnings = append(warnings, fmt.Sprintf("template %s: %v", tmpl, err))
		}
	}
	if len(warnings) == len(templates) {
		return nil, fmt.Errorf("all %d templates failed smoke checks: %s", len(templates), strings.Join(warnings, "; "))
	}
	return warnings, nil
}

func selfUpdateSmokeTemplate(ctx context.Context, sock, tmpl string) error {
	branch := "smoke/self-update-" + time.Now().Format("20060102-150405")
	creq, rreq, err := selfUpdateSmokeRequests(tmpl, address.LocalHostName(), branch)
	if err != nil {
		return err
	}
	_, cerr := (ops.Env{SocketPath: sock}).Create(ctx, creq)
	if cerr != nil && !selfUpdateSmokeCreateSkippable(cerr) {
		e := ops.AsError(cerr)
		return fmt.Errorf("dry-run create: %s: %s", e.Reason, e.Detail)
	}
	if _, rerr := (ops.Env{SocketPath: sock}).Run(ctx, rreq); rerr != nil && !smokeRunSkippable(rerr) {
		e := ops.AsError(rerr)
		return fmt.Errorf("dry-run run: %s: %s", e.Reason, e.Detail)
	}
	return nil
}

// A template outside a Git checkout cannot support a create probe. The
// following dry-run run still checks the installed daemon and runner path.
func selfUpdateSmokeCreateSkippable(err error) bool {
	if smokeCreateSkippable(err) {
		return true
	}
	e := ops.AsError(err)
	return e.Reason == safesend.ReasonUnsupported && strings.Contains(e.Detail, "is not in a Git checkout")
}

func selfUpdateSmokeRequests(template, host, branch string) (ops.CreateRequest, ops.RunRequest, error) {
	templateAddress := template + "@" + host
	smokeAddress := defaultSmokeName + "@" + host
	if _, err := address.Parse(templateAddress); err != nil {
		return ops.CreateRequest{}, ops.RunRequest{}, fmt.Errorf("smoke template address: %w", err)
	}
	if _, err := address.Parse(smokeAddress); err != nil {
		return ops.CreateRequest{}, ops.RunRequest{}, fmt.Errorf("smoke target address: %w", err)
	}
	create := ops.CreateRequest{Template: templateAddress, Instance: defaultSmokeName, Branch: branch, Base: "main", DryRun: true}
	run := ops.RunRequest{Address: smokeAddress, Template: template, Text: "self-update smoke test: reply with exactly: ok", DryRun: true}
	return create, run, nil
}

// selfUpdateInstallMergentic installs the mergentic binary into
// ~/.local/bin and the agents local bin (both atomically, both keeping
// a .prev for rollback). No restart: mergentic is a CLI, not a service.
func selfUpdateInstallMergentic(home string, cfg selfUpdateHostConfig, built string) error {
	dsts := []string{cfg.MergenticBin}
	if cfg.AgentsBinDir != "" {
		dsts = append(dsts, filepath.Join(cfg.AgentsBinDir, "mergentic"))
	}
	for _, dst := range dsts {
		if dst == "" {
			continue
		}
		if err := installFile(built, dst); err != nil {
			_ = selfupdate.LogEvent(home, selfupdate.FailedLine("mergentic", "", err.Error()))
			return fmt.Errorf("installing mergentic to %s: %w", dst, err)
		}
	}
	// Smoke: the installed binary answers --version.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, dsts[0], "--version")
	if out, err := cmd.CombinedOutput(); err != nil {
		for _, dst := range dsts {
			_ = rollbackFile(dst)
		}
		return rollbackLogged(home, "mergentic", "", fmt.Sprintf("version check: %v: %s", err, strings.TrimSpace(string(out))))
	}
	return nil
}

// runSelfUpdateStatus is `agentmux self-update status`: installed vs
// shipped per repo, for the operator (and the orchestrator's lag warn:
// shipped ahead of installed for over 30 minutes).
func runSelfUpdateStatus(args []string) {
	fs := flag.NewFlagSet("self-update status", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print machine-readable JSON")
	fs.Parse(args)
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, selfUpdateUsage)
		os.Exit(2)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("self-update status: %v", err)
	}
	installed, err := selfupdate.LoadCommits(selfupdate.VersionsPath(home))
	if err != nil {
		log.Fatalf("self-update status: %v", err)
	}
	shipped, err := selfupdate.LoadCommits(selfupdate.ShippedPath(home))
	if err != nil {
		log.Fatalf("self-update status: %v", err)
	}
	if *jsonOut {
		writeJSON(map[string]any{"installed": installed, "shipped": shipped})
		return
	}
	for _, repo := range selfupdate.Repos {
		have, want := installed[repo], shipped[repo]
		mark := "up to date"
		if want != "" && want != have {
			mark = "behind shipped " + shortSHA(want)
		} else if want == "" {
			mark = "no shipped commit"
		}
		fmt.Printf("%-10s installed %s shipped %s (%s)\n", repo, shortSHA(have), shortSHA(want), mark)
	}
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	if sha == "" {
		return "-"
	}
	return sha
}

// runSessionsShip is `agentmux sessions ship`: publish the shipped commit
// per repo to a host's gate through its gateway (locally: straight to
// the gate file). The Mac updater installs up to that commit and no
// further. First the host dry-runs the update to those commits (AMUX-91):
// only a pass publishes. Exit 0 published, 1 refused or failed, 2 usage.
func runSessionsShip(args []string) {
	fs := flag.NewFlagSet("sessions ship", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print machine-readable JSON")
	hostsPath := fs.String("hosts", hostsconfig.DefaultPath(), "hosts.yaml with the gateway URL of other hosts")
	skip := fs.String("skip-check", "", "publish without the host's update check; give the reason (emergencies, or a host too old to check)")
	timeout := fs.Duration("check-timeout", defaultShipCheckTimeout, "how long to wait for the host's update check")
	fs.Parse(args)
	if fs.NArg() < 1 {
		fmt.Fprintln(os.Stderr, shipUsage)
		os.Exit(2)
	}
	commits, err := parseShipCommits(fs.Args()[1:])
	if err != nil {
		failShip(*jsonOut, fs.Arg(0), "invalid", err.Error(), nil)
	}
	host := fs.Arg(0)
	opt := shipOptions{
		SkipReason: strings.TrimSpace(*skip),
		Timeout:    *timeout,
		Progress:   func(line string) { fmt.Fprintln(os.Stderr, line) },
	}
	var check shipCheckFunc
	var publish func(context.Context) (map[string]string, error)
	if host == "local" || host == address.LocalHostName() {
		home, err := os.UserHomeDir()
		if err != nil {
			failShip(*jsonOut, host, "failed", err.Error(), nil)
		}
		check = func(_ context.Context, commits map[string]string) (gatewayapi.SelfUpdateCheckResponse, error) {
			got, err := gateway.SelfUpdateCheck(home, commits, time.Now(), gateway.StartSelfUpdateJob)
			return gatewayapi.SelfUpdateCheckResponse{Host: host, Checks: got}, err
		}
		publish = func(context.Context) (map[string]string, error) { return publishShipLocal(home, commits) }
	} else {
		cfg, err := hostsconfig.Load(*hostsPath)
		if err != nil {
			failShip(*jsonOut, host, "failed", err.Error(), nil)
		}
		var baseURL string
		for _, h := range cfg.Hosts {
			if h.Name == host {
				baseURL = h.Gateway
			}
		}
		if baseURL == "" {
			failShip(*jsonOut, host, "not_found", fmt.Sprintf("host %q has no gateway in %s", host, *hostsPath), nil)
		}
		client := &gatewayclient.Client{BaseURL: baseURL, HTTP: &http.Client{}, Host: host}
		check = client.SelfUpdateCheck
		publish = func(context.Context) (map[string]string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), gatewayclient.QueryTimeout)
			defer cancel()
			res, err := client.ShipPublish(ctx, commits)
			return res.Shipped, err
		}
	}
	report, err := shipWithCheck(context.Background(), host, commits, opt, check, publish)
	if !*jsonOut && report.Check != nil {
		for _, line := range shipCheckLines(host, commits, *report.Check) {
			fmt.Println(line)
		}
	}
	if err != nil {
		reason, detail := asShipError(err)
		failShip(*jsonOut, host, reason, detail, &report)
	}
	printShip(*jsonOut, host, report)
}

const shipUsage = "usage: agentmux sessions ship [-json] [-hosts PATH] [-check-timeout D] [-skip-check REASON] <host> [repo@sha ...]"

// parseShipCommits reads repo@sha args into the gate map.
func parseShipCommits(args []string) (map[string]string, error) {
	out := map[string]string{}
	for _, a := range args {
		repo, sha, ok := strings.Cut(a, "@")
		if !ok || !selfupdate.KnownRepo(repo) || !selfupdate.ValidSHA(sha) {
			return nil, fmt.Errorf("want repo@<40-hex sha>, got %q", a)
		}
		out[repo] = sha
	}
	return out, nil
}

func failShip(jsonOut bool, host string, reason, detail any, report *shipReport) {
	if jsonOut {
		out := map[string]any{"ok": false, "host": host, "reason": reason, "detail": detail}
		if report != nil && report.Check != nil {
			out["check"] = report.Check
		}
		writeJSON(out)
	} else {
		fmt.Fprintf(os.Stderr, "not shipped %s: %s: %s\n", host, reason, detail)
	}
	os.Exit(1)
}

func printShip(jsonOut bool, host string, report shipReport) {
	if jsonOut {
		out := map[string]any{"ok": true, "host": host, "shipped": report.Shipped}
		if report.Check != nil {
			out["check"] = report.Check
		}
		if report.CheckSkipped != "" {
			out["check_skipped"] = report.CheckSkipped
		}
		writeJSON(out)
		return
	}
	fmt.Printf("shipped on %s:\n", host)
	for _, repo := range selfupdate.Repos {
		fmt.Printf("  %-10s %s\n", repo, shortSHA(report.Shipped[repo]))
	}
}

// homeOf returns the home dir containing bin, or "" when it cannot.
// Used to find the installed doctor plist next to the installed binary.
func homeOf(bin string) string {
	abs, err := filepath.Abs(bin)
	if err != nil {
		return ""
	}
	// <home>/.agentmux/bin/agentmux -> <home>.
	parent := filepath.Dir(filepath.Dir(abs))
	if filepath.Base(filepath.Dir(abs)) == "bin" && filepath.Base(parent) == ".agentmux" {
		return filepath.Dir(parent)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

// selfUpdateInstalledDoctorTime reads the installed doctor plist's
// HH:MM, so a plist refresh keeps the operator's schedule instead of
// resetting it to the default. Empty when no doctor plist is
// installed. The plist is XML, but the hour/minute integers sit on
// their own lines, so a line scan is enough — no XML parsing needed.
func selfUpdateInstalledDoctorTime(home string) string {
	data, err := os.ReadFile(filepath.Join(home, "Library", "LaunchAgents", "com.m-rk.agentmux.doctor.plist"))
	if err != nil {
		return ""
	}
	var hour, minute string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "<key>Hour</key>") {
			hour = ""
		}
		if hour == "" {
			if v, ok := plistInt(line); ok {
				hour = v
			}
			continue
		}
		if minute == "" {
			if v, ok := plistInt(line); ok {
				minute = v
			}
			continue
		}
	}
	if hour == "" || minute == "" {
		return ""
	}
	if len(hour) == 1 {
		hour = "0" + hour
	}
	if len(minute) == 1 {
		minute = "0" + minute
	}
	if _, _, err := daemoninstall.ParseDoctorTime(hour + ":" + minute); err != nil {
		return ""
	}
	return hour + ":" + minute
}

// plistInt reads "<integer>N</integer>" into N.
func plistInt(line string) (string, bool) {
	s, ok := strings.CutPrefix(line, "<integer>")
	if !ok {
		return "", false
	}
	s, ok = strings.CutSuffix(s, "</integer>")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(s), true
}

// selfUpdateUID is the gui domain id for kickstart: this user's uid.
func selfUpdateUID() string {
	if u, err := user.Current(); err == nil {
		return u.Uid
	}
	return "501"
}

// publishShipLocal merges commits into this host's own gate file: the
// local half of `sessions ship`, for the operator publishing by hand on
// the Mac itself.
func publishShipLocal(home string, commits map[string]string) (map[string]string, error) {
	shipped := selfupdate.ShippedPath(home)
	gate, err := selfupdate.LoadCommits(shipped)
	if err != nil {
		return nil, err
	}
	for repo, sha := range commits {
		if !selfupdate.KnownRepo(repo) || !selfupdate.ValidSHA(sha) {
			continue
		}
		gate[repo] = sha
	}
	if err := selfupdate.SaveCommits(shipped, gate); err != nil {
		return nil, err
	}
	return gate, nil
}

// gatewayTailLog is the CLI's local read of the updater event log: the
// last n lines, oldest first. A missing log reads as empty.
func gatewayTailLog(home string, n int) ([]string, error) {
	if n <= 0 {
		n = 50
	}
	if n > 500 {
		n = 500
	}
	data, err := os.ReadFile(selfupdate.LogPath(home))
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return []string{}, nil
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}

// runDeployLock is `agentmux deploy begin|end`: hold or release the lock
// file the pull updater skips on. A local session that is mid-deploy
// holds it, so the updater never installs under a deploy in flight.
func runDeployLock(args []string) {
	if len(args) != 1 || (args[0] != "begin" && args[0] != "end") {
		fmt.Fprintln(os.Stderr, "usage: agentmux deploy begin|end")
		os.Exit(2)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("deploy %s: %v", args[0], err)
	}
	lock := selfupdate.LockPath(home)
	switch args[0] {
	case "begin":
		if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
			log.Fatalf("deploy begin: %v", err)
		}
		if err := os.WriteFile(lock, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); err != nil {
			log.Fatalf("deploy begin: %v", err)
		}
		fmt.Println("deploy lock held; the pull updater will skip until `agentmux deploy end`")
	case "end":
		if err := os.Remove(lock); err != nil && !os.IsNotExist(err) {
			log.Fatalf("deploy end: %v", err)
		}
		fmt.Println("deploy lock released")
	}
}

// runSessionsVersions is `agentmux sessions versions`: show a host's
// installed commits plus the tail of its updater log, so the
// orchestrator can confirm "laptop is on <sha>" or warn when it lags
// by more than 30 minutes. Locally: read the state files straight.
func runSessionsVersions(args []string) {
	fs := flag.NewFlagSet("sessions versions", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print machine-readable JSON")
	hostsPath := fs.String("hosts", hostsconfig.DefaultPath(), "hosts.yaml with the gateway URL of other hosts")
	lines := fs.Int("lines", 10, "updater log lines to show")
	fs.Parse(args)
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: agentmux sessions versions [-json] [-hosts PATH] [-lines N] <host>")
		os.Exit(2)
	}
	host := fs.Arg(0)
	if host == "local" || host == address.LocalHostName() {
		home, err := os.UserHomeDir()
		if err != nil {
			log.Fatalf("sessions versions: %v", err)
		}
		vers, err := selfupdate.LoadCommits(selfupdate.VersionsPath(home))
		if err != nil {
			log.Fatalf("sessions versions: %v", err)
		}
		logLines, err := gatewayTailLog(home, *lines)
		if err != nil {
			log.Fatalf("sessions versions: %v", err)
		}
		printVersions(*jsonOut, host, vers, logLines, gateway.VersionWarnings(home, time.Now(), gateway.ListLaunchdJobs()))
		return
	}
	baseURL := versionsGateway(*hostsPath, host)
	ctx, cancel := context.WithTimeout(context.Background(), gatewayclient.QueryTimeout)
	defer cancel()
	c := &gatewayclient.Client{BaseURL: baseURL, HTTP: &http.Client{}, Host: host}
	vers, err := c.Versions(ctx)
	if err != nil {
		e := ops.AsError(err)
		log.Fatalf("sessions versions: %s: %s", e.Reason, e.Detail)
	}
	logRes, err := c.SelfUpdateLog(ctx, *lines)
	if err != nil {
		e := ops.AsError(err)
		log.Fatalf("sessions versions: %s: %s", e.Reason, e.Detail)
	}
	printVersions(*jsonOut, vers.Host, vers.Versions, logRes.Lines, vers.Warnings)
}

// runSessionsSelfUpdateLog is `agentmux sessions selfupdate-log`: tail a
// host's pull-updater event log, including the `deployed <repo>@<sha>`
// lines the deploy watch greps for.
func runSessionsSelfUpdateLog(args []string) {
	fs := flag.NewFlagSet("sessions selfupdate-log", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print machine-readable JSON")
	hostsPath := fs.String("hosts", hostsconfig.DefaultPath(), "hosts.yaml with the gateway URL of other hosts")
	lines := fs.Int("lines", 50, "log lines to show (max 500)")
	fs.Parse(args)
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: agentmux sessions selfupdate-log [-json] [-hosts PATH] [-lines N] <host>")
		os.Exit(2)
	}
	host := fs.Arg(0)
	if host == "local" || host == address.LocalHostName() {
		home, err := os.UserHomeDir()
		if err != nil {
			log.Fatalf("sessions selfupdate-log: %v", err)
		}
		got, err := gatewayTailLog(home, *lines)
		if err != nil {
			log.Fatalf("sessions selfupdate-log: %v", err)
		}
		printLogLines(*jsonOut, host, got)
		return
	}
	baseURL := versionsGateway(*hostsPath, host)
	ctx, cancel := context.WithTimeout(context.Background(), gatewayclient.QueryTimeout)
	defer cancel()
	res, err := (&gatewayclient.Client{BaseURL: baseURL, HTTP: &http.Client{}, Host: host}).SelfUpdateLog(ctx, *lines)
	if err != nil {
		e := ops.AsError(err)
		log.Fatalf("sessions selfupdate-log: %s: %s", e.Reason, e.Detail)
	}
	printLogLines(*jsonOut, host, res.Lines)
}

// versionsGateway resolves a host's gateway URL from hosts.yaml.
func versionsGateway(hostsPath, host string) string {
	cfg, err := hostsconfig.Load(hostsPath)
	if err != nil {
		log.Fatalf("sessions versions: %v", err)
	}
	for _, h := range cfg.Hosts {
		if h.Name == host {
			if h.Gateway == "" {
				log.Fatalf("sessions versions: host %q has no gateway in %s", host, hostsPath)
			}
			return h.Gateway
		}
	}
	log.Fatalf("sessions versions: host %q not found in %s", host, hostsPath)
	return ""
}

func printVersions(jsonOut bool, host string, vers map[string]string, logLines, warnings []string) {
	if jsonOut {
		writeJSON(map[string]any{"ok": true, "host": host, "versions": vers, "log": logLines, "warnings": warnings})
		return
	}
	for _, w := range warnings {
		fmt.Printf("WARNING %s: %s\n", host, w)
	}
	fmt.Printf("installed on %s:\n", host)
	for _, repo := range selfupdate.Repos {
		fmt.Printf("  %-10s %s\n", repo, shortSHA(vers[repo]))
	}
	for _, l := range logLines {
		fmt.Printf("  | %s\n", l)
	}
}

func printLogLines(jsonOut bool, host string, lines []string) {
	if jsonOut {
		writeJSON(map[string]any{"ok": true, "host": host, "lines": lines})
		return
	}
	for _, l := range lines {
		fmt.Println(l)
	}
}
