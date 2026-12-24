package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pilotName has an emoji made of several code points (man, joiner,
// airplane, variation selector) next to plain text and spaces.
const pilotName = "example-host \U0001F468\u200d\u2708\ufe0f widgets"

// TestDisplayNameEmojiReachesClaude runs a stand-in claude in a real tmux
// server and checks the exact name it is started with: at first launch,
// after the name changes and the session restarts, and after another
// registry write and restart, which is what the nightly update does. tmux
// runs in the C locale, as it does under a service manager that sets none.
func TestDisplayNameEmojiReachesClaude(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	dir := withEnvDir(t)
	workdir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)

	// A short path: a Unix socket's is limited to about 100 bytes.
	sockets, err := os.MkdirTemp("", "amx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockets) })

	bin := t.TempDir()
	seen := filepath.Join(bin, "seen")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + seen + ".tmp'\nmv '" + seen + ".tmp' '" + seen + "'\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	tmux := func(args ...string) *exec.Cmd {
		cmd := exec.Command(tmuxPath, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", "TMUX_TMPDIR=" + sockets, "LC_ALL=C"}
		return cmd
	}
	prev := withPath
	withPath = func(name string, args ...string) *exec.Cmd {
		if name != "tmux" {
			t.Errorf("unexpected command %q", name)
			return exec.Command("false")
		}
		return tmux(args...)
	}
	t.Cleanup(func() { withPath = prev })
	t.Cleanup(func() { _ = tmux("-L", tmuxSocket("probe"), "kill-server").Run() })

	registryFile := "AGENTMUX_INSTANCE_NAME=probe\n" +
		"AGENTMUX_TMUX_SESSION_NAME=probe\n" +
		"AGENTMUX_DISPLAY_NAME=" + pilotName + "\n" +
		"AGENTMUX_WORKDIR=" + workdir + "\n"
	if err := os.WriteFile(filepath.Join(dir, "probe.env"), []byte(registryFile), 0o644); err != nil {
		t.Fatal(err)
	}

	launch := func(step, want string) {
		t.Helper()
		_ = os.Remove(seen)
		if err := RunClaudeCode("probe"); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		var got []byte
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if got, err = os.ReadFile(seen); err == nil {
				break
			}
		}
		if err != nil {
			t.Fatalf("%s: claude never started: %v", step, err)
		}
		args := strings.Split(string(got), "\n")
		if len(args) < 2 || args[0] != "--remote-control" || args[1] != want {
			t.Fatalf("%s: claude started with %q, want the name %q", step, args, want)
		}
	}
	set := func(key, value string) {
		t.Helper()
		if err := SetRegistryField("probe", key, value); err != nil {
			t.Fatal(err)
		}
	}
	stop := func() {
		t.Helper()
		if err := StopClaudeCode("probe"); err != nil {
			t.Fatal(err)
		}
	}

	launch("first launch", pilotName)

	renamed := pilotName + " two"
	set("AGENTMUX_DISPLAY_NAME", renamed)
	stop()
	launch("rename", renamed)

	set("AGENTMUX_RESUME", "11111111-2222-3333-4444-555555555555")
	stop()
	launch("nightly restart", renamed)
}
