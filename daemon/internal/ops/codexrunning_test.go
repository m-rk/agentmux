package ops

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/session"
)

func TestSessionCodexRunning(t *testing.T) {
	home, _ := newCodexEnv(t)
	ctx := context.Background()
	s := Session{Name: "cx", Agent: "codex"}
	s.CodexRunning(ctx)
	if s.RunningModel != "" || s.RunningEffort != "" {
		t.Fatalf("before any run: got %q %q", s.RunningModel, s.RunningEffort)
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(session.CodexRunLogPath(home, "cx", codexTestThread), `{"type":"thread.started"}`+"\n")
	write(filepath.Join(home, ".codex", "sessions", "2026", "01", "02", "rollout-2026-01-02T03-04-05-"+codexTestThread+".jsonl"),
		`{"type":"turn_context","payload":{"model":"mdl-alpha","effort":"medium"}}`+"\n")
	s.CodexRunning(ctx)
	if s.RunningModel != "mdl-alpha" || s.RunningEffort != "medium" {
		t.Errorf("got %q %q, want mdl-alpha medium", s.RunningModel, s.RunningEffort)
	}
	other := Session{Name: "cx", Agent: "claude-code"}
	other.CodexRunning(ctx)
	if other.RunningModel != "" {
		t.Errorf("a non-codex session got %q", other.RunningModel)
	}
}
