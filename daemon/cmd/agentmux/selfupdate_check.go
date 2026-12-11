package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/daemoninstall"
	"github.com/m-rk/agentmux/daemon/internal/selfupdate"
)

// A candidate check (AMUX-91) dry-runs an update: build the commit exactly
// as an install would, then let the candidate run the install's smoke checks
// against this host's real daemon, templates and jobs, installing nothing.
// The hub asks for one before it publishes a commit to this host.

// selfUpdateCheckStageCommand is run by the candidate binary, like stage
// two of an install, so its smoke code is the code being checked.
const selfUpdateCheckStageCommand = "check-stage-v1"

// selfUpdateFetchBuildFn is swapped in tests to skip git and go.
var selfUpdateFetchBuildFn = selfUpdateFetchBuild

// runSelfUpdateCheck is `agentmux self-update check repo@sha ...`: run a
// candidate check now, in the foreground, and record it where the hub reads
// it. Exit 1 when any check fails.
func runSelfUpdateCheck(args []string) {
	fs := flag.NewFlagSet("self-update check", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print machine-readable JSON")
	var cfg selfUpdateHostConfig
	defineSelfUpdateConfigFlags(fs, &cfg)
	_ = fs.Parse(args)
	commits, err := parseShipCommits(fs.Args())
	if err != nil || len(commits) == 0 {
		fmt.Fprintln(os.Stderr, selfUpdateUsage)
		os.Exit(2)
	}
	cfg = resolveSelfUpdateConfig(cfg)
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("self-update check: %v", err)
	}
	var checks []selfupdate.Check
	failed := false
	for _, repo := range selfupdate.Repos {
		sha, ok := commits[repo]
		if !ok {
			continue
		}
		c := selfUpdateCheckOne(home, cfg, selfupdate.Check{Repo: repo, SHA: sha, Requested: time.Now().UTC()})
		checks = append(checks, c)
		failed = failed || c.State != selfupdate.CheckPass
	}
	if *jsonOut {
		writeJSON(map[string]any{"ok": !failed, "checks": checks})
	} else {
		for _, c := range checks {
			fmt.Println(selfupdate.CheckedLine(c))
		}
	}
	if failed {
		os.Exit(1)
	}
}

// runSelfUpdateCheckStage is the candidate's half: the install's smoke
// check, with this binary's scheduled jobs. Success prints the warnings as
// JSON; failure exits 1 with the reason on stderr.
func runSelfUpdateCheckStage(args []string) {
	fs := flag.NewFlagSet("self-update check stage", flag.ExitOnError)
	var cfg selfUpdateHostConfig
	defineSelfUpdateConfigFlags(fs, &cfg)
	_ = fs.Parse(args)
	cfg = resolveSelfUpdateConfig(cfg)
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "locating the candidate: %v\n", err)
		os.Exit(1)
	}
	gcJob := func() (string, []string, error) {
		_, jobArgs, err := daemoninstall.GCJobArgs()
		return self, jobArgs, err
	}
	warnings, err := selfUpdateSmokeWith(cfg, self, gcJob)
	if err != nil {
		fmt.Fprintf(os.Stderr, "smoke: %v\n", err)
		os.Exit(1)
	}
	// One compact line, last on stdout: the stage one reads it with
	// LastLine, so anything the smoke check printed before it is ignored.
	b, err := json.Marshal(map[string]any{"warnings": warnings})
	if err != nil {
		fmt.Fprintf(os.Stderr, "encoding the result: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(string(b))
}

// runPendingSelfUpdateChecks runs every check the hub requested and that
// has not run, oldest first.
func runPendingSelfUpdateChecks(home string, cfg selfUpdateHostConfig) {
	pending, err := selfupdate.PendingChecks(home, time.Now())
	if err != nil {
		log.Printf("self-update run: reading requested checks: %v", err)
		return
	}
	for _, c := range pending {
		c = selfUpdateCheckOne(home, cfg, c)
		log.Printf("self-update run: %s", selfupdate.CheckedLine(c))
	}
}

// selfUpdateCheckOne runs one check and records it: the state file the
// hub polls, and one line in the updater log.
func selfUpdateCheckOne(home string, cfg selfUpdateHostConfig, c selfupdate.Check) selfupdate.Check {
	c.State, c.Detail, c.Warnings = selfupdate.CheckRunning, "", nil
	c.Started, c.Finished = time.Now().UTC(), time.Time{}
	if err := selfupdate.SaveCheck(home, c); err != nil {
		log.Printf("self-update check: recording %s@%s as running: %v", c.Repo, c.SHA, err)
	}
	warnings, err := selfUpdateCheckCandidate(cfg, c.Repo, c.SHA)
	c.Finished = time.Now().UTC()
	if err != nil {
		c.State, c.Detail = selfupdate.CheckFail, err.Error()
	} else {
		c.State, c.Warnings = selfupdate.CheckPass, warnings
	}
	if err := selfupdate.SaveCheck(home, c); err != nil {
		log.Printf("self-update check: recording %s@%s: %v", c.Repo, c.SHA, err)
	}
	if err := selfupdate.LogEvent(home, selfupdate.CheckedLine(c)); err != nil {
		log.Printf("self-update check: logging %s@%s: %v", c.Repo, c.SHA, err)
	}
	return c
}

// selfUpdateCheckCandidate builds repo at sha and checks the build: for
// agentmux the candidate runs the install's smoke check; mergentic, which
// installs no service, must answer --version.
func selfUpdateCheckCandidate(cfg selfUpdateHostConfig, repo, sha string) ([]string, error) {
	r := selfUpdateRepo{name: repo, url: cfg.AgentmuxURL, dir: cfg.AgentmuxDir}
	if repo == "mergentic" {
		r = selfUpdateRepo{name: repo, url: cfg.MergenticURL, dir: cfg.MergenticDir}
	}
	if r.url == "" || r.dir == "" {
		return nil, fmt.Errorf("this host's updater has no URL or checkout for %s", repo)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	bin, goBin, cleanup, err := selfUpdateFetchBuildFn(ctx, cfg, r, sha)
	defer cleanup()
	if err != nil {
		return nil, err
	}
	cfg.GoBin = goBin
	ctx, cancel = context.WithTimeout(ctx, selfUpdateStage2Timeout)
	defer cancel()
	if repo == "mergentic" {
		if out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput(); err != nil {
			return nil, fmt.Errorf("version check: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil, nil
	}
	args := append([]string{"self-update", selfUpdateCheckStageCommand}, selfUpdateConfigArgs(cfg)...)
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("candidate check timed out after %s", selfUpdateStage2Timeout)
		}
		return nil, fmt.Errorf("candidate check: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	var out struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(selfupdate.LastLine(stdout.Bytes())), &out); err != nil {
		return nil, fmt.Errorf("candidate check: unreadable result: %s", selfupdate.LastLine(stdout.Bytes()))
	}
	return out.Warnings, nil
}
