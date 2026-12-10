package ops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain keeps every test's send audit entries out of the real log: a
// test that leaves HOME alone would otherwise append to the developer's own
// ~/.local/state/agentmux/send-audit.jsonl.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "ops-audit-")
	if err != nil {
		panic(err)
	}
	auditLog = func(home string) string {
		return filepath.Join(root, strings.ReplaceAll(filepath.Clean(home), string(filepath.Separator), "_"), "send-audit.jsonl")
	}
	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}
