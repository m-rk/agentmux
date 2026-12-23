package daemonserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/pb"
)

// fakeTmuxHost puts a fake tmux first on the run PATH ($HOME/.local/bin)
// with one instance, "probe", on one socket. The fake logs each call's
// subcommand and prints state/pane for capture-pane.
func fakeTmuxHost(t *testing.T) (state string) {
	t.Helper()
	root := t.TempDir()
	home, state, env, socks := filepath.Join(root, "home"), filepath.Join(root, "state"), filepath.Join(root, "env"), filepath.Join(root, "socks")
	bin := filepath.Join(home, ".local", "bin")
	for _, d := range []string{bin, state, env, socks} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := `#!/bin/sh
echo "$3" >> ` + state + `/log
case "$3" in
list-panes) echo "123|1700000000|probe" ;;
capture-pane) cat ` + state + `/pane ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(socks, "agentmux-probe"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(env, "probe.env"), []byte("AGENTMUX_AGENT=claude-code\nAGENTMUX_TMUX_SESSION_NAME=probe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	oldEnv, oldSock, oldTTL := discovery.EnvDir, discovery.SocketPattern, discovery.PaneListTTL
	discovery.EnvDir, discovery.SocketPattern, discovery.PaneListTTL = env, filepath.Join(socks, "agentmux-*"), time.Hour
	discovery.Invalidate()
	t.Cleanup(func() {
		discovery.EnvDir, discovery.SocketPattern, discovery.PaneListTTL = oldEnv, oldSock, oldTTL
		discovery.Invalidate()
	})
	setPane(t, state, "ready")
	return state
}

func setPane(t *testing.T, state, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(state, "pane"), []byte(text+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func tmuxCalls(t *testing.T, state, sub string) int {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(state, "log"))
	return strings.Count(string(b), sub+"\n")
}

// A pane view, which a safe send's prompt check reads, always captures the
// pane afresh, even while the instance list is cached.
func TestViewPaneNeverUsesTheCachedList(t *testing.T) {
	state := fakeTmuxHost(t)
	s := New()
	ctx := context.Background()
	if _, err := s.ListInstances(ctx, &pb.ListInstancesRequest{}); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"busy", "prompt", "ready again"} {
		setPane(t, state, text)
		got, err := s.ViewPane(ctx, &pb.ViewPaneRequest{Instance: "probe"})
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(got.Content) != text {
			t.Errorf("view shows %q, want the pane as it is now, %q", got.Content, text)
		}
	}
	// One list for all of that; the views each captured.
	if n := tmuxCalls(t, state, "list-panes"); n != 1 {
		t.Errorf("list-panes ran %d times, want 1", n)
	}
	if n := tmuxCalls(t, state, "capture-pane"); n != 4 {
		t.Errorf("capture-pane ran %d times, want 4 (one for activity, three views)", n)
	}
}

// Callers at the same moment share one list; a change through the daemon
// shows at once.
func TestListInstancesSharesTheList(t *testing.T) {
	state := fakeTmuxHost(t)
	s := New()
	ctx := context.Background()
	for range 5 {
		if _, err := s.ListInstances(ctx, &pb.ListInstancesRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	if n := tmuxCalls(t, state, "list-panes"); n != 1 {
		t.Errorf("five lists ran list-panes %d times, want 1", n)
	}
	s.Control(ctx, &pb.ControlRequest{Instance: "nope"})
	if _, err := s.ListInstances(ctx, &pb.ListInstancesRequest{}); err != nil {
		t.Fatal(err)
	}
	if n := tmuxCalls(t, state, "list-panes"); n != 2 {
		t.Errorf("after a control call list-panes ran %d times in all, want 2", n)
	}
}
