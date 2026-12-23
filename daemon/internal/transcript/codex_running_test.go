package transcript

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/session"
)

func runningContext(model, effort string) string {
	return fmt.Sprintf(`{"timestamp":"2026-01-02T03:04:05Z","type":"turn_context","payload":{"cwd":"/work/repo","model":%q,"effort":%q}}`, model, effort)
}

func runningMeta(thread string) string {
	return fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":"/work/repo"}}`, thread)
}

// runningFiller is a line larger than CodexRunning's first window.
var runningFiller = `{"type":"response_item","payload":{"text":"` + strings.Repeat("y", codexRunningWindow+100) + `"}}`

func writeLines(t *testing.T, path string, lines []string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
}

// addRun gives instance a run thread, and a rollout for it unless rollout
// is nil.
func addRun(t *testing.T, home, instance, thread string, rollout []string, at time.Time) {
	t.Helper()
	writeLines(t, session.CodexRunLogPath(home, instance, thread), []string{`{"type":"thread.started"}`}, at)
	if rollout != nil {
		writeLines(t, filepath.Join(home, ".codex", "sessions", "2026", "01", "02", "rollout-2026-01-02T03-04-05-"+thread+".jsonl"), rollout, at)
	}
}

const (
	runningThreadA = "00000000-0000-7000-8000-00000000000a"
	runningThreadB = "00000000-0000-7000-8000-00000000000b"
)

func TestCodexRunningModelChangedPartway(t *testing.T) {
	home := t.TempDir()
	addRun(t, home, "i", runningThreadA, []string{
		runningMeta(runningThreadA),
		runningContext("mdl-alpha", "low"), codexCount(100, 10),
		runningContext("mdl-beta", "high"), codexCount(200, 20),
		// The newest turn_context is outside the first window, so the
		// read has to widen to find it.
		runningFiller, codexCount(300, 30),
	}, time.Time{})
	model, effort := CodexRunning(context.Background(), Source{Instance: "i", Agent: "codex", Home: home})
	if model != "mdl-beta" || effort != "high" {
		t.Errorf("got %q %q, want mdl-beta high", model, effort)
	}
}

func TestCodexRunningTwoSessionsInOneFolder(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	// Two instances in the same folder. j's rollout is newer, but i only
	// looks at its own thread.
	addRun(t, home, "i", runningThreadA, []string{runningMeta(runningThreadA), runningContext("mdl-alpha", "low")}, now.Add(-time.Hour))
	addRun(t, home, "j", runningThreadB, []string{runningMeta(runningThreadB), runningContext("mdl-beta", "high")}, now)
	for inst, want := range map[string]string{"i": "mdl-alpha low", "j": "mdl-beta high"} {
		model, effort := CodexRunning(context.Background(), Source{Instance: inst, Agent: "codex", Home: home})
		if got := model + " " + effort; got != want {
			t.Errorf("%s: got %q, want %q", inst, got, want)
		}
	}
}

func TestCodexRunningNewestThreadWins(t *testing.T) {
	home := t.TempDir()
	now := time.Now()
	addRun(t, home, "i", runningThreadA, []string{runningContext("mdl-alpha", "low")}, now.Add(-time.Hour))
	addRun(t, home, "i", runningThreadB, []string{runningContext("mdl-beta", "")}, now)
	model, effort := CodexRunning(context.Background(), Source{Instance: "i", Agent: "codex", Home: home})
	if model != "mdl-beta" || effort != "" {
		t.Errorf("got %q %q, want mdl-beta and no effort", model, effort)
	}
}

func TestCodexRunningEmptyWhenUnknown(t *testing.T) {
	for name, setup := range map[string]func(home string){
		"no run":          func(string) {},
		"no session file": func(home string) { addRun(t, home, "i", runningThreadA, nil, time.Time{}) },
		"no turn_context": func(home string) {
			addRun(t, home, "i", runningThreadA, []string{runningMeta(runningThreadA)}, time.Time{})
		},
		"other thread's file": func(home string) {
			addRun(t, home, "j", runningThreadB, []string{runningContext("mdl-beta", "high")}, time.Time{})
		},
	} {
		home := t.TempDir()
		setup(home)
		if model, effort := CodexRunning(context.Background(), Source{Instance: "i", Agent: "codex", Home: home}); model != "" || effort != "" {
			t.Errorf("%s: got %q %q, want both empty", name, model, effort)
		}
	}
}

func TestCodexLastTurnContextSkipsCutLine(t *testing.T) {
	// A window that starts partway through a line must not trust it, even
	// when what's left happens to parse.
	cut := `{"type":"turn_context","payload":{"model":"mdl-cut"}}` + "\n" + codexCount(1, 1) + "\n"
	if _, _, found := codexLastTurnContext(strings.NewReader(cut), true); found {
		t.Error("a cut first line was read")
	}
	if model, _, _ := codexLastTurnContext(strings.NewReader(cut), false); model != "mdl-cut" {
		t.Errorf("whole file: got %q", model)
	}
}
