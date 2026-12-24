package ops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testRoot holds what tests would otherwise write under a real home.
var testRoot string

// TestMain keeps every test's send audit entries out of the real log: a
// test that leaves HOME alone would otherwise append to the developer's own
// ~/.local/state/agentmux/send-audit.jsonl.
func TestMain(m *testing.M) {
	// A sender process (see startSender) uses its parent's root.
	testRoot = os.Getenv("OPS_TEST_ROOT")
	own := testRoot == ""
	if own {
		var err error
		if testRoot, err = os.MkdirTemp("", "ops-test-"); err != nil {
			panic(err)
		}
	}
	auditLog = func(home string) string {
		return filepath.Join(testRoot, strings.ReplaceAll(filepath.Clean(home), string(filepath.Separator), "_"), "send-audit.jsonl")
	}
	sendHome = func(string) string { return filepath.Join(testRoot, "home") }
	// Nor may a test be judged by the developer's own model catalogue.
	runCataloguePaths = func() (string, string) {
		return filepath.Join(testRoot, "catalogue.yaml"), filepath.Join(testRoot, "model-tests.json")
	}
	code := m.Run()
	if own {
		os.RemoveAll(testRoot)
	}
	os.Exit(code)
}
