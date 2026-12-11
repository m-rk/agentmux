package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/selfupdate"
)

// fakeCandidate makes the fetch-and-build step hand back a script as the
// built binary, so a check runs without git or go.
func fakeCandidate(t *testing.T, script string, buildErr error) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "candidate")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	prev := selfUpdateFetchBuildFn
	selfUpdateFetchBuildFn = func(_ context.Context, _ selfUpdateHostConfig, _ selfUpdateRepo, _ string) (string, string, func(), error) {
		if buildErr != nil {
			return "", "", func() {}, buildErr
		}
		return bin, "go", func() {}, nil
	}
	t.Cleanup(func() { selfUpdateFetchBuildFn = prev })
}

func checkCfg() selfUpdateHostConfig {
	return selfUpdateHostConfig{AgentmuxURL: "https://example.com/agentmux.git", AgentmuxDir: "/nonexistent", MergenticURL: "https://example.com/mergentic.git", MergenticDir: "/nonexistent"}
}

func runCheck(t *testing.T, home, repo string) selfupdate.Check {
	t.Helper()
	sha := strings.Repeat("a", 40)
	c := selfupdate.Check{Repo: repo, SHA: sha, State: selfupdate.CheckRequested, Requested: time.Now().UTC()}
	if err := selfupdate.SaveCheck(home, c); err != nil {
		t.Fatal(err)
	}
	got := selfUpdateCheckOne(home, checkCfg(), c)
	saved, ok, err := selfupdate.LoadCheck(home, repo, sha)
	if err != nil || !ok || saved.State != got.State {
		t.Fatalf("saved = %+v, %v, %v; returned %+v", saved, ok, err, got)
	}
	return got
}

func updateLog(t *testing.T, home string) string {
	b, _ := os.ReadFile(selfupdate.LogPath(home))
	return string(b)
}

// The candidate runs its own check stage; its warnings pass the check and
// are kept, and nothing is installed.
func TestSelfUpdateCheckPassesWithTheCandidatesWarnings(t *testing.T) {
	home := t.TempDir()
	fakeCandidate(t, `[ "$1 $2" = "self-update `+selfUpdateCheckStageCommand+`" ] || exit 9
echo "some chatter first"
echo '{"warnings":["template t: not in a Git checkout"]}'
`, nil)
	c := runCheck(t, home, "agentmux")
	if c.State != selfupdate.CheckPass || len(c.Warnings) != 1 || c.Finished.IsZero() {
		t.Fatalf("check = %+v", c)
	}
	if log := updateLog(t, home); !strings.Contains(log, "checked agentmux@"+c.SHA+": pass with 1 warning(s)") {
		t.Errorf("log = %q", log)
	}
	if _, err := os.Stat(selfupdate.VersionsPath(home)); !os.IsNotExist(err) {
		t.Errorf("a check recorded an install: %v", err)
	}
}

func TestSelfUpdateCheckFailsWhenTheCandidateSmokeFails(t *testing.T) {
	home := t.TempDir()
	fakeCandidate(t, "echo 'smoke: daemon list: connection refused' >&2\nexit 1\n", nil)
	c := runCheck(t, home, "agentmux")
	if c.State != selfupdate.CheckFail || !strings.Contains(c.Detail, "connection refused") {
		t.Fatalf("check = %+v", c)
	}
	if log := updateLog(t, home); !strings.Contains(log, "check failed agentmux@"+c.SHA+": candidate check:") {
		t.Errorf("log = %q", log)
	}
}

func TestSelfUpdateCheckFailsOnABuildFailure(t *testing.T) {
	home := t.TempDir()
	fakeCandidate(t, "exit 0\n", errors.New("go vet: exit status 1: ./x.go:1: bad"))
	c := runCheck(t, home, "agentmux")
	if c.State != selfupdate.CheckFail || !strings.Contains(c.Detail, "go vet") {
		t.Fatalf("check = %+v", c)
	}
}

func TestSelfUpdateCheckMergenticAnswersVersion(t *testing.T) {
	home := t.TempDir()
	fakeCandidate(t, `[ "$1" = "--version" ] && echo "mergentic 1.0" && exit 0
exit 3
`, nil)
	if c := runCheck(t, home, "mergentic"); c.State != selfupdate.CheckPass {
		t.Fatalf("check = %+v", c)
	}
}

func TestPendingChecksRunOnce(t *testing.T) {
	home := t.TempDir()
	fakeCandidate(t, `echo '{"warnings":[]}'`+"\n", nil)
	sha := strings.Repeat("a", 40)
	if err := selfupdate.SaveCheck(home, selfupdate.Check{Repo: "agentmux", SHA: sha, State: selfupdate.CheckRequested, Requested: time.Now()}); err != nil {
		t.Fatal(err)
	}
	runPendingSelfUpdateChecks(home, checkCfg())
	runPendingSelfUpdateChecks(home, checkCfg())
	if n := strings.Count(updateLog(t, home), "checked agentmux@"+sha); n != 1 {
		t.Errorf("check ran %d times", n)
	}
}
