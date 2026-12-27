package session

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/alerts"
	"github.com/m-rk/agentmux/daemon/internal/runas"
)

// withAmpVersion fakes what running the installed amp says.
func withAmpVersion(t *testing.T, version string, err error) {
	t.Helper()
	prev := installedAmpVersion
	installedAmpVersion = func() (string, error) { return version, err }
	t.Cleanup(func() { installedAmpVersion = prev })
}

// A runner that updates itself by choice keeps doing so: it has no nightly
// update to do it instead.
func TestAmpUpdaterArgs(t *testing.T) {
	withAmpVersion(t, "0.0.2-gnew", nil)
	for _, mode := range []string{"", "on"} {
		got := ampUpdaterArgs(map[string]string{"AGENTMUX_AMP_UPDATE": mode})
		if !slices.Equal(got, []string{"-e", "AMP_SKIP_UPDATE_CHECK=1", "-e", "AGENTMUX_AMP_VERSION=0.0.2-gnew"}) {
			t.Errorf("update %q: args = %v", mode, got)
		}
	}
	if got := ampUpdaterArgs(map[string]string{"AGENTMUX_AMP_UPDATE": "off"}); got != nil {
		t.Errorf("self-updating runner: args = %v, want none", got)
	}
	withAmpVersion(t, "", errors.New("gone"))
	if got := ampUpdaterArgs(nil); !slices.Equal(got, []string{"-e", "AMP_SKIP_UPDATE_CHECK=1"}) {
		t.Errorf("unreadable version: args = %v", got)
	}
}

// amp under `op run` isn't started by name, so runas can't add it there.
func TestAmpRunThroughOpHasUpdaterOff(t *testing.T) {
	home := opHome(t, true)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "op"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd, err := ampRunCommandFor(context.Background(), "probe", writeOpEnvFile(t, home, "probe"), []string{"-x", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(cmd.Env, "AMP_SKIP_UPDATE_CHECK=1") {
		t.Error("an amp run through op leaves amp's own updater on")
	}
}

func TestAmpNeedsRestart(t *testing.T) {
	for _, tc := range []struct {
		name               string
		changed            bool
		installed, running string
		want               bool
	}{
		{"this update changed it", true, "2", "1", true},
		{"another instance's update changed it", false, "2", "1", true},
		{"up to date", false, "2", "2", false},
		{"started before versions were recorded", false, "2", "", true},
		{"installed version unreadable", false, "", "1", false},
	} {
		if got := ampNeedsRestart(tc.changed, tc.installed, tc.running); got != tc.want {
			t.Errorf("%s: restart = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The version really does survive in tmux's session environment.
func TestSessionAmpVersionFromTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("no tmux")
	}
	sock := filepath.Join(t.TempDir(), "s")
	tmux := func(args ...string) *exec.Cmd {
		return exec.Command("tmux", append([]string{"-S", sock}, args[2:]...)...)
	}
	t.Cleanup(func() { _ = tmux("", "", "kill-server").Run() })
	start := func(name string, env ...string) {
		t.Helper()
		args := append([]string{"", "", "-f", "/dev/null", "new-session", "-d", "-s", name}, env...)
		if out, err := tmux(append(args, "sleep", "60")...).CombinedOutput(); err != nil {
			t.Fatalf("tmux: %v: %s", err, out)
		}
	}
	start("new", "-e", ampVersionEnv+"=0.0.2-gnew")
	start("old")
	if got := sessionAmpVersion(tmux, "x", "new"); got != "0.0.2-gnew" {
		t.Errorf("version = %q", got)
	}
	if got := sessionAmpVersion(tmux, "x", "old"); got != "" {
		t.Errorf("session without a record: version = %q", got)
	}
}

// Running the real check against a made-up amp: one that works, one that
// fails, and none.
func TestInstalledAmpVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/usr/bin:/bin")
	bin := filepath.Join(home, ".npm-global", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	amp := filepath.Join(bin, "amp")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(amp, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("echo '0.0.2-gnew (released 1h ago)'\n")
	if v, err := installedAmpVersion(); err != nil || v != "0.0.2-gnew" {
		t.Errorf("working amp = %q, %v", v, err)
	}
	write("echo first; echo 'cannot load'; exit 3\n")
	if _, err := installedAmpVersion(); err == nil || !strings.Contains(err.Error(), "cannot load") {
		t.Errorf("failing amp: %v", err)
	}
	// What the incident left: the link, with nothing behind it.
	if err := os.Remove(amp); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "gone"), amp); err != nil {
		t.Fatal(err)
	}
	if _, err := runas.CurrentUserLookPath("amp"); err == nil {
		t.Skip("a system-wide amp is installed")
	}
	if _, err := installedAmpVersion(); err == nil || !strings.Contains(err.Error(), "isn't installed") {
		t.Errorf("missing amp: %v", err)
	}
}

func TestCheckAmpInstall(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	state := alerts.LogAt(home, func() time.Time { return now })
	var sent []string
	outcome, sendErr := alerts.Sent, error(nil)
	send := func(kind, instance, message string) (alerts.Outcome, error) {
		if kind != alerts.AmpBroken || instance != "" {
			t.Errorf("sent kind %q instance %q", kind, instance)
		}
		sent = append(sent, message)
		return outcome, sendErr
	}
	// Two instances' ticks, five minutes apart each.
	ticks := func(n int) {
		for range n {
			checkAmpInstallWith("a", state, send)
			now = now.Add(time.Minute)
			checkAmpInstallWith("b", state, send)
			now = now.Add(4 * time.Minute)
		}
	}
	want := func(n int, when string) {
		t.Helper()
		if len(sent) != n {
			t.Fatalf("%s: %d alerts, want %d: %q", when, len(sent), n, sent)
		}
	}

	withAmpVersion(t, "0.0.2-gnew", nil)
	ticks(2)
	want(0, "working")

	withAmpVersion(t, "", errors.New("it isn't installed, or its files are gone"))
	ticks(1)
	want(0, "first failed check, as during an update")
	outcome, sendErr = "", errors.New("discord is down")
	ticks(1)
	want(1, "second failed check")
	outcome, sendErr = alerts.Sent, nil
	ticks(1)
	want(2, "retry after a failed send")
	ticks(300)
	want(2, "a day of the same outage")
	if !strings.Contains(sent[1], "isn't installed") {
		t.Errorf("alert = %q", sent[1])
	}

	withAmpVersion(t, "0.0.2-gnew", nil)
	ticks(1)
	withAmpVersion(t, "", errors.New("exec format error"))
	ticks(3)
	want(3, "a second outage")

	withAmpVersion(t, "0.0.2-gnew", nil)
	ticks(1)
	withAmpVersion(t, "", errAmpVersionTimeout)
	ticks(5)
	want(3, "a busy host")
}

// The five-minute tick is what runs the check, also for a session that is
// already up.
func TestAmpTickChecksTheInstall(t *testing.T) {
	dir := withEnvDir(t)
	home := opHome(t, false)
	writeHostModeFile(t, home, "high")
	writeAmpRegistry(t, dir, t.TempDir())
	fakeTmux(t)
	withAmpVersion(t, "", errors.New("it isn't installed, or its files are gone"))
	if err := Run("probe"); err != nil {
		t.Fatalf("Run: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".local", "state", "agentmux", "alerts.json"))
	if err != nil || !strings.Contains(string(data), "broken_since") {
		t.Errorf("the tick recorded no broken amp: %s, %v", data, err)
	}
}
