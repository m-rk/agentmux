package daemonserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/pb"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

// TestRenameDisplayNameKeepsEmoji: a display name holding an emoji made of
// several code points is saved byte for byte, only that instance restarts,
// and its instance and tmux names stay as they were.
func TestRenameDisplayNameKeepsEmoji(t *testing.T) {
	oldDir, oldSockets := discovery.EnvDir, discovery.SocketPattern
	discovery.EnvDir = t.TempDir()
	discovery.SocketPattern = filepath.Join(t.TempDir(), "none-*")
	discovery.Invalidate()
	var calls []string
	oldRun := systemctlRun
	systemctlRun = func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		return nil, nil
	}
	t.Cleanup(func() {
		discovery.EnvDir, discovery.SocketPattern = oldDir, oldSockets
		systemctlRun = oldRun
		discovery.Invalidate()
	})
	if err := os.WriteFile(filepath.Join(discovery.EnvDir, "probe.env"), []byte(
		"AGENTMUX_INSTANCE_NAME=probe\nAGENTMUX_TMUX_SESSION_NAME=probe\n"+
			"AGENTMUX_DISPLAY_NAME=example-host 🤹 widgets\nAGENTMUX_WORKDIR=/work/repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	const name = "example-host \U0001F468\u200d\u2708\ufe0f widgets"
	resp, err := New().RenameInstance(context.Background(), &pb.RenameInstanceRequest{Instance: "probe", DisplayName: name})
	if err != nil || !resp.Ok {
		t.Fatalf("RenameInstance = %+v, %v", resp, err)
	}
	fields, err := session.ReadRegistry("probe")
	if err != nil {
		t.Fatal(err)
	}
	if got := fields["AGENTMUX_DISPLAY_NAME"]; got != name {
		t.Errorf("saved display name = %q, want %q", got, name)
	}
	if fields["AGENTMUX_INSTANCE_NAME"] != "probe" || fields["AGENTMUX_TMUX_SESSION_NAME"] != "probe" {
		t.Errorf("rename changed other names: %v", fields)
	}
	if got := strings.Join(calls, "|"); got != "restart agentmux-probe.service" {
		t.Errorf("systemctl calls = %q, want one restart", got)
	}
}
