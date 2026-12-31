package transcript

import (
	"os"
	"path/filepath"
	"testing"
)

// globRollout is the lookup codexRollout stands in for: the last match of
// the wildcard path.
func globRollout(home, thread string) string {
	paths, _ := filepath.Glob(filepath.Join(home, ".codex", "sessions", "*", "*", "*", "rollout-*-"+thread+".jsonl"))
	if len(paths) == 0 {
		return ""
	}
	return paths[len(paths)-1]
}

func TestCodexRolloutFindsTheNewestFile(t *testing.T) {
	const (
		resumed = "11111111-1111-7111-8111-111111111111"
		sameDay = "22222222-2222-7222-8222-222222222222"
		old     = "33333333-3333-7333-8333-333333333333"
		badName = "44444444-4444-7444-8444-444444444444"
		none    = "55555555-5555-7555-8555-555555555555"
	)
	home := t.TempDir()
	for _, f := range []string{
		"2025/12/31/rollout-2025-12-31T23-00-00-" + resumed + ".jsonl",
		"2026/01/02/rollout-2026-01-02T08-00-00-" + resumed + ".jsonl",
		"2026/01/02/rollout-2026-01-02T09-00-00-" + sameDay + ".jsonl",
		"2026/01/02/rollout-2026-01-02T10-00-00-" + sameDay + ".jsonl",
		"2025/11/30/rollout-2025-11-30T01-00-00-" + old + ".jsonl",
		"2026/01/02/rollout-" + badName + ".jsonl",
		"2026/01/02/copy-2026-01-02T10-00-00-" + badName + ".jsonl",
		"2026/01/02/rollout-2026-01-02T10-00-00-" + badName + ".jsonl.tmp",
		"2026/01/rollout-2026-01-02T10-00-00-" + badName + ".jsonl",
		"2026/notes.txt",
	} {
		p := filepath.Join(home, ".codex", "sessions", f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for thread, want := range map[string]string{
		resumed: "rollout-2026-01-02T08-00-00-" + resumed + ".jsonl",
		sameDay: "rollout-2026-01-02T10-00-00-" + sameDay + ".jsonl",
		old:     "rollout-2025-11-30T01-00-00-" + old + ".jsonl",
	} {
		got := codexRollout(home, thread)
		if filepath.Base(got) != want || got != globRollout(home, thread) {
			t.Errorf("codexRollout(%s) = %q, want %s as the glob finds", thread, got, want)
		}
	}
	for _, thread := range []string{badName, none} {
		if got := codexRollout(home, thread); got != "" || globRollout(home, thread) != "" {
			t.Errorf("codexRollout(%s) = %q, want none", thread, got)
		}
	}
	if got := codexRollout(t.TempDir(), old); got != "" {
		t.Errorf("without a sessions folder: %q", got)
	}
}
