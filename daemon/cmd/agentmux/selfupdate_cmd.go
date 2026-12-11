package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"context"

	"github.com/m-rk/agentmux/daemon/internal/daemoninstall"
	"github.com/m-rk/agentmux/daemon/internal/liveguard"
	"github.com/m-rk/agentmux/daemon/internal/selfupdate"
)

// selfUpdateHostConfig is everything personal about the Mac host, kept
// out of the repo: repo URLs to fetch, checkout dirs to keep, install
// destinations. `self-update install` takes them as flags (or env, for
// the URLs the operator pastes once) and bakes them into the LaunchAgent;
// `self-update run` reads them back from its own environment.
type selfUpdateHostConfig struct {
	AgentmuxURL   string // git URL to fetch agentmux from
	MergenticURL  string // git URL to fetch mergentic from
	AgentmuxDir   string // checkout dir for agentmux (a mirror the updater fetches)
	MergenticDir  string // checkout dir for mergentic
	AgentmuxBin   string // where the built agentmux binary installs (pinned daemon bin)
	MergenticBin  string // where the built mergentic binary installs (~/.local/bin)
	AgentsBinDir  string // extra dir receiving the mergentic binary (the agents local bin)
	GatewaySocket string // daemon socket for the post-install smoke check
	GoBin         string // absolute Go executable used for vet and build
}

// selfUpdateUsage is the command's help.
const selfUpdateUsage = `usage:
  agentmux self-update install [-bin PATH] [-print]
        [-agentmux-url URL] [-mergentic-url URL]
        [-agentmux-dir PATH] [-mergentic-dir PATH]
        [-agentmux-bin PATH] [-mergentic-bin PATH] [-agents-bin-dir PATH]
                               install the every-10-minutes pull updater (macOS user LaunchAgent)
  agentmux self-update run      fetch origin/main and install up to the shipped commit (run by launchd)
  agentmux self-update status   show the installed vs shipped commits per repo
  agentmux self-update check [-json] repo@sha ...
                               build a candidate and run the install's smoke checks, installing nothing
  agentmux deploy begin|end     hold/release the lock the updater skips on (a mid-deploy session)`

// runSelfUpdateCmd is `agentmux self-update`: the pull-based updater for
// the Mac (AMUX-29). `install` (once, by hand) writes the launchd job;
// `run` (every 10 minutes, by launchd) pulls and installs. `status`
// answers "which commit does this host run" for the operator.
func runSelfUpdateCmd(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, selfUpdateUsage)
		os.Exit(2)
	}
	switch args[0] {
	case "install":
		runSelfUpdateInstall(args[1:])
	case "run":
		runSelfUpdateRun(args[1:])
	case selfUpdateStage2Command:
		runSelfUpdateStage2(args[1:])
	case "status":
		runSelfUpdateStatus(args[1:])
	case "check":
		runSelfUpdateCheck(args[1:])
	case selfUpdateCheckStageCommand:
		runSelfUpdateCheckStage(args[1:])
	default:
		fmt.Fprintln(os.Stderr, selfUpdateUsage)
		os.Exit(2)
	}
}

const selfUpdateStage2Command = "stage2-v1"

var selfUpdateStage2Timeout = 5 * time.Minute

// runSelfUpdateStage2 is deliberately implemented by the candidate binary:
// its smoke and install logic are therefore the code being evaluated.
func runSelfUpdateStage2(args []string) {
	fs := flag.NewFlagSet("self-update stage2", flag.ExitOnError)
	from := fs.String("from", "", "previous agentmux binary for rollback")
	var cfg selfUpdateHostConfig
	defineSelfUpdateConfigFlags(fs, &cfg)
	_ = fs.Parse(args)
	if *from == "" || fs.NArg() != 0 {
		log.Fatal("self-update stage2: -from is required")
	}
	cfg = resolveSelfUpdateConfig(cfg)
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	built, err := os.Executable()
	if err == nil {
		err = selfUpdateInstallRepo(home, cfg, "agentmux", built)
	}
	if err != nil {
		log.Fatalf("self-update stage2: %v", err)
	}
}

// defineSelfUpdateConfigFlags registers the shared host-config flags on
// fs, bound to cfg. Flag defaults stay empty so that after parsing, only
// flags the operator actually passed are set; resolveSelfUpdateConfig
// then fills everything still empty from the environment, then defaults.
// Flag beats environment beats default.
func defineSelfUpdateConfigFlags(fs *flag.FlagSet, cfg *selfUpdateHostConfig) {
	fs.StringVar(&cfg.AgentmuxURL, "agentmux-url", "", "git URL to fetch agentmux from")
	fs.StringVar(&cfg.MergenticURL, "mergentic-url", "", "git URL to fetch mergentic from")
	fs.StringVar(&cfg.AgentmuxDir, "agentmux-dir", "", "checkout dir for agentmux")
	fs.StringVar(&cfg.MergenticDir, "mergentic-dir", "", "checkout dir for mergentic")
	fs.StringVar(&cfg.AgentmuxBin, "agentmux-bin", "", "where the built agentmux binary installs")
	fs.StringVar(&cfg.MergenticBin, "mergentic-bin", "", "where the built mergentic binary installs")
	fs.StringVar(&cfg.AgentsBinDir, "agents-bin-dir", "", "extra dir receiving the mergentic binary")
	fs.StringVar(&cfg.GatewaySocket, "socket", "", "daemon socket for the post-install smoke check")
	fs.StringVar(&cfg.GoBin, "go-bin", "", "Go executable used for vet and build")
}

// resolveSelfUpdateConfig fills every still-empty field of cfg, first
// from the environment, then from generic defaults (no personal paths,
// hostnames or usernames): the operator passes the real checkout dirs
// and URLs once at install time.
func resolveSelfUpdateConfig(cfg selfUpdateHostConfig) selfUpdateHostConfig {
	if cfg.AgentmuxURL == "" {
		cfg.AgentmuxURL = os.Getenv("AGENTMUX_SELF_UPDATE_AGENTMUX_URL")
	}
	if cfg.MergenticURL == "" {
		cfg.MergenticURL = os.Getenv("AGENTMUX_SELF_UPDATE_MERGENTIC_URL")
	}
	home, _ := os.UserHomeDir()
	if cfg.AgentmuxDir == "" {
		cfg.AgentmuxDir = os.Getenv("AGENTMUX_SELF_UPDATE_AGENTMUX_DIR")
		if cfg.AgentmuxDir == "" && home != "" {
			cfg.AgentmuxDir = filepath.Join(home, "src", "agentmux")
		}
	}
	if cfg.MergenticDir == "" {
		cfg.MergenticDir = os.Getenv("AGENTMUX_SELF_UPDATE_MERGENTIC_DIR")
		if cfg.MergenticDir == "" && home != "" {
			cfg.MergenticDir = filepath.Join(home, "src", "mergentic")
		}
	}
	if cfg.AgentmuxBin == "" {
		cfg.AgentmuxBin = os.Getenv("AGENTMUX_SELF_UPDATE_AGENTMUX_BIN")
		if cfg.AgentmuxBin == "" && home != "" {
			cfg.AgentmuxBin = filepath.Join(home, ".agentmux", "bin", "agentmux")
		}
	}
	if cfg.MergenticBin == "" {
		cfg.MergenticBin = os.Getenv("AGENTMUX_SELF_UPDATE_MERGENTIC_BIN")
		if cfg.MergenticBin == "" && home != "" {
			cfg.MergenticBin = filepath.Join(home, ".local", "bin", "mergentic")
		}
	}
	if cfg.AgentsBinDir == "" {
		cfg.AgentsBinDir = os.Getenv("AGENTMUX_SELF_UPDATE_AGENTS_BIN_DIR")
	}
	if cfg.GatewaySocket == "" {
		cfg.GatewaySocket = os.Getenv("AGENTMUX_SELF_UPDATE_SOCKET")
		if cfg.GatewaySocket == "" {
			cfg.GatewaySocket = daemoninstall.SocketPath()
		}
	}
	if cfg.GoBin == "" {
		cfg.GoBin = os.Getenv("AGENTMUX_SELF_UPDATE_GO_BIN")
	}
	return cfg
}

// parseSelfUpdateInstallArgs parses `self-update install` flags: it
// defines the flags first, parses, then resolves flag over env over
// default. A non-nil error means the caller prints usage and exits 2.
func parseSelfUpdateInstallArgs(args []string) (bin string, print bool, cfg selfUpdateHostConfig, err error) {
	fs := flag.NewFlagSet("self-update install", flag.ContinueOnError)
	binFlag := fs.String("bin", "", "agentmux binary path the job execs (default: the daemon's pinned binary)")
	printFlag := fs.Bool("print", false, "print the plist without installing it")
	defineSelfUpdateConfigFlags(fs, &cfg)
	if err := fs.Parse(args); err != nil {
		return "", false, selfUpdateHostConfig{}, err
	}
	if fs.NArg() != 0 {
		return "", false, selfUpdateHostConfig{}, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	return *binFlag, *printFlag, resolveSelfUpdateConfig(cfg), nil
}

// parseSelfUpdateRunArgs parses `self-update run` flags the same way:
// flags first, parse, then flag over env over default.
func parseSelfUpdateRunArgs(args []string) (selfUpdateHostConfig, error) {
	fs := flag.NewFlagSet("self-update run", flag.ContinueOnError)
	cfg := selfUpdateHostConfig{}
	defineSelfUpdateConfigFlags(fs, &cfg)
	if err := fs.Parse(args); err != nil {
		return selfUpdateHostConfig{}, err
	}
	if fs.NArg() != 0 {
		return selfUpdateHostConfig{}, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	return resolveSelfUpdateConfig(cfg), nil
}

// runSelfUpdateInstall is `agentmux self-update install`: write and load
// the launchd job. Installing rewrites host services: never from a task
// session (see liveguard).
func runSelfUpdateInstall(args []string) {
	if err := liveguard.Check(); err != nil {
		log.Fatalf("self-update install: %v", err)
	}
	binFlag, printFlag, cfg, err := parseSelfUpdateInstallArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, selfUpdateUsage)
		os.Exit(2)
	}
	if cfg.AgentmuxURL == "" || cfg.MergenticURL == "" {
		log.Fatal("self-update install: -agentmux-url and -mergentic-url are required (or AGENTMUX_SELF_UPDATE_*_URL)")
	}
	goBin, err := resolveSelfUpdateGo(cfg.GoBin, os.Getenv("PATH"))
	if err != nil {
		log.Fatalf("self-update install: %v", err)
	}
	cfg.GoBin = goBin
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("self-update install: %v", err)
	}
	binPath := binFlag
	if binPath == "" {
		binPath = cfg.AgentmuxBin
	}
	if err := installSelfUpdateSchedule(home, binPath, cfg, printFlag); err != nil {
		log.Fatalf("self-update install: %v", err)
	}
}

// selfUpdateRepo describes one repo for a run: its gate name, where to
// fetch, and how to build and install it.
type selfUpdateRepo struct {
	name string // agentmux | mergentic
	url  string // git URL to fetch
	dir  string // checkout the updater fetches into
}

// runSelfUpdateRun is `agentmux self-update run`: fetch origin/main for
// each repo and install up to the shipped commit when it moved. One repo
// failing never stops the other: each logs its own line.
func runSelfUpdateRun(args []string) {
	cfg, err := parseSelfUpdateRunArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, selfUpdateUsage)
		os.Exit(2)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("self-update run: %v", err)
	}
	if selfupdate.Locked(home) {
		log.Printf("self-update run: a local session is mid-deploy; skipping")
		return
	}
	shipped, err := selfupdate.LoadCommits(selfupdate.ShippedPath(home))
	if err != nil {
		log.Fatalf("self-update run: %v", err)
	}
	installed, err := selfupdate.LoadCommits(selfupdate.VersionsPath(home))
	if err != nil {
		log.Fatalf("self-update run: %v", err)
	}
	// Checks the hub requested go first: a ship waits on them, and they
	// install nothing. Any requested while this run installs go after.
	runPendingSelfUpdateChecks(home, cfg)
	defer runPendingSelfUpdateChecks(home, cfg)
	repos := []selfUpdateRepo{
		{name: "agentmux", url: cfg.AgentmuxURL, dir: cfg.AgentmuxDir},
		{name: "mergentic", url: cfg.MergenticURL, dir: cfg.MergenticDir},
	}
	for _, r := range repos {
		if r.url == "" || r.dir == "" {
			continue
		}
		if err := selfUpdateOneRepo(home, cfg, r, shipped[r.name], installed[r.name]); err != nil {
			log.Printf("self-update run: %s: %v", r.name, err)
		}
	}
	installed, err = selfupdate.LoadCommits(selfupdate.VersionsPath(home))
	if err != nil {
		log.Fatalf("self-update run: %v", err)
	}
	_ = installed
}

// selfUpdateOneRepo fetches origin/main for one repo and installs the
// shipped commit when the installed one lags it.
func selfUpdateOneRepo(home string, cfg selfUpdateHostConfig, r selfUpdateRepo, wantSHA, haveSHA string) error {
	if !selfupdate.WantInstall(r.name, haveSHA, wantSHA) {
		return nil
	}
	if states, err := selfupdate.LoadFailures(selfupdate.FailuresPath(home)); err == nil {
		if selfUpdateBackedOff(states[r.name+"@"+wantSHA], wantSHA, selfUpdateFailureThreshold()) {
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	bin, goBin, cleanup, err := selfUpdateFetchBuild(ctx, cfg, r, wantSHA)
	defer cleanup()
	if err != nil {
		return recordFail(home, r.name, wantSHA, err.Error())
	}
	cfg.GoBin = goBin
	if r.name == "agentmux" {
		oldBin, err := os.Executable()
		if err != nil {
			return recordFail(home, r.name, wantSHA, fmt.Sprintf("locating installed binary: %v", err))
		}
		if err := selfUpdateHandoff(bin, oldBin, cfg, func() error {
			return selfUpdateRestoreAndRestart(oldBin)
		}); err != nil {
			return recordFail(home, r.name, wantSHA, err.Error())
		}
		return nil
	}
	if err := selfUpdateInstallRepo(home, cfg, r.name, bin); err != nil {
		return recordFail(home, r.name, wantSHA, err.Error())
	}
	return nil
}

// selfUpdateFetchBuild fetches r, proves sha is on origin/main, checks it
// out in a temporary worktree, vets and builds it. It returns the built
// binary and the Go it used; cleanup removes the worktree and is safe to
// call on every path. An install and a candidate check (AMUX-91) share it,
// so a check fails exactly where the install would.
func selfUpdateFetchBuild(ctx context.Context, cfg selfUpdateHostConfig, r selfUpdateRepo, sha string) (bin, goBin string, cleanup func(), err error) {
	var cleanups []func()
	cleanup = func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}
	run := func(dir string, name string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			return string(out), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return string(out), nil
	}
	goBin, err = resolveSelfUpdateGo(cfg.GoBin, os.Getenv("PATH"))
	if err != nil {
		return "", "", cleanup, err
	}
	if _, err := os.Stat(filepath.Join(r.dir, ".git")); err != nil {
		if _, err := run("", "git", "clone", r.url, r.dir); err != nil {
			return "", "", cleanup, fmt.Errorf("clone: %v", err)
		}
	}
	if _, err := run(r.dir, "git", "fetch", "origin", "main"); err != nil {
		return "", "", cleanup, fmt.Errorf("fetch: %v", err)
	}
	// Safety: install only commits on origin/main. merge-base --is-ancestor
	// proves sha is reachable from origin/main (i.e. it really is on
	// main, not some other ref the gate was tricked into naming).
	if _, err := run(r.dir, "git", "merge-base", "--is-ancestor", sha, "origin/main"); err != nil {
		return "", "", cleanup, fmt.Errorf("not on origin/main: %v", err)
	}
	workdir, err := os.MkdirTemp("", "self-update-"+r.name+"-")
	if err != nil {
		return "", "", cleanup, err
	}
	cleanups = append(cleanups, func() { os.RemoveAll(workdir) })
	if _, err := run(r.dir, "git", "worktree", "add", "--detach", workdir, sha); err != nil {
		return "", "", cleanup, fmt.Errorf("worktree: %v", err)
	}
	cleanups = append(cleanups, func() { run(r.dir, "git", "worktree", "remove", "--force", workdir) })
	moduleDir, err := selfUpdateModuleDir(workdir)
	if err != nil {
		return "", "", cleanup, err
	}
	if out, err := run(moduleDir, goBin, "vet", "./..."); err != nil {
		return "", "", cleanup, fmt.Errorf("go vet: %v: %s", err, strings.TrimSpace(out))
	}
	cfg.GoBin = goBin
	bin, err = selfUpdateBuild(r.name, cfg, workdir, moduleDir, run)
	if err != nil {
		return "", "", cleanup, err
	}
	return bin, goBin, cleanup, nil
}

// selfUpdateHandoff lets the candidate run stage two, which owns the smoke
// check and install. Stage one remains responsible for the hard timeout and
// restoring the previous executable if stage two exits unsuccessfully.
func selfUpdateHandoff(candidate, oldBin string, cfg selfUpdateHostConfig, recover func() error) error {
	backup := cfg.AgentmuxBin + ".stage1-prev"
	if err := copyFile(oldBin, backup, 0o755); err != nil {
		return fmt.Errorf("saving stage-one rollback binary: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), selfUpdateStage2Timeout)
	defer cancel()
	args := append([]string{"self-update", selfUpdateStage2Command, "-from", oldBin}, selfUpdateConfigArgs(cfg)...)
	cmd := exec.CommandContext(ctx, candidate, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		cause := fmt.Errorf("stage two: %w: %s", err, strings.TrimSpace(string(out)))
		if ctx.Err() != nil {
			cause = fmt.Errorf("stage two timed out after %s", selfUpdateStage2Timeout)
		}
		restoreErr := restoreStageOneBackup(backup, cfg.AgentmuxBin)
		if restoreErr != nil {
			return fmt.Errorf("%v; restoring old build failed: %w", cause, restoreErr)
		}
		if recoverErr := recover(); recoverErr != nil {
			return fmt.Errorf("%v; restoring old build failed: %w", cause, recoverErr)
		}
		_ = os.Remove(backup)
		return cause
	}
	_ = os.Remove(backup)
	return nil
}

// selfUpdateConfigArgs passes the host config on to a candidate binary as
// flags, so its stage runs with exactly this run's config.
func selfUpdateConfigArgs(cfg selfUpdateHostConfig) []string {
	var args []string
	for _, f := range []struct{ name, value string }{
		{"-agentmux-url", cfg.AgentmuxURL}, {"-mergentic-url", cfg.MergenticURL},
		{"-agentmux-dir", cfg.AgentmuxDir}, {"-mergentic-dir", cfg.MergenticDir},
		{"-agentmux-bin", cfg.AgentmuxBin}, {"-mergentic-bin", cfg.MergenticBin},
		{"-agents-bin-dir", cfg.AgentsBinDir}, {"-socket", cfg.GatewaySocket}, {"-go-bin", cfg.GoBin},
	} {
		if f.value != "" {
			args = append(args, f.name, f.value)
		}
	}
	return args
}

func restoreStageOneBackup(backup, dst string) error {
	tmp := dst + ".stage1-tmp"
	if err := copyFile(backup, tmp, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// selfUpdateRestoreAndRestart is stage one's crash/timeout recovery path.
func selfUpdateRestoreAndRestart(oldBin string) error {
	cmd := exec.Command(oldBin, "daemon", "install")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("restarting old daemon: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("launchctl", "kickstart", "-k", "gui/"+selfUpdateUID()+"/"+gatewayLabel).CombinedOutput(); err != nil {
		return fmt.Errorf("restarting gateway: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// selfUpdateModuleDir locates the Go module in either supported repository
// layout. The checkout is a detached worktree at the shipped main commit.
func selfUpdateModuleDir(workdir string) (string, error) {
	for _, dir := range []string{workdir, filepath.Join(workdir, "daemon")} {
		info, err := os.Stat(filepath.Join(dir, "go.mod"))
		if err == nil && info.Mode().IsRegular() {
			return dir, nil
		}
		if err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("locating Go module: %w", err)
		}
	}
	return "", fmt.Errorf("Go module not found at repository root or daemon/")
}

// selfUpdateBuild compiles repo in a temporary worktree and returns the
// built binary path. agentmux builds ./cmd/agentmux; mergentic builds
// ./cmd/mergentic.
func selfUpdateBuild(repo string, cfg selfUpdateHostConfig, workdir, moduleDir string, run func(dir, name string, args ...string) (string, error)) (string, error) {
	pkg := "./cmd/agentmux"
	if repo == "mergentic" {
		pkg = "./cmd/mergentic"
	}
	out := filepath.Join(workdir, "self-update-build", repo)
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return "", fmt.Errorf("creating self-update build directory: %w", err)
	}
	goBin, err := resolveSelfUpdateGo(cfg.GoBin, os.Getenv("PATH"))
	if err != nil {
		return "", err
	}
	if out, err := run(moduleDir, goBin, "build", "-o", out, pkg); err != nil {
		return "", fmt.Errorf("go build %s: %w: %s", pkg, err, strings.TrimSpace(out))
	}
	_ = cfg
	return filepath.Join(workdir, "self-update-build", repo), nil
}

// recordFail logs a failure line and returns it as the error.
func recordFail(home, repo, sha, reason string) error {
	_ = selfupdate.LogEvent(home, selfupdate.FailedLine(repo, sha, reason))
	trackSelfUpdateFailure(home, repo, sha, reason)
	return fmt.Errorf("%s", reason)
}
