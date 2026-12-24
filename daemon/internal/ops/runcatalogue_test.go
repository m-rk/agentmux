package ops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

const runCatalogue = `
providers:
  - {id: claude, billing: subscription}
  - {id: chatgpt, billing: subscription}
  - {id: subco, billing: subscription}
models:
  - {provider: claude, model: claude-mdl-1, runners: [{runner: claude-code, model: claude-mdl-1}]}
  - {provider: claude, model: claude-mdl-2, runners: [{runner: claude-code, model: claude-mdl-2}]}
  - {provider: chatgpt, model: mdl-ok, runners: [{runner: codex, model: mdl-ok}]}
  - {provider: subco, model: mdl-ok, runners: [{runner: opencode, model: subco/mdl-ok}]}
`

// setRunCatalogue points a run's -model check at a catalogue of its own.
func setRunCatalogue(t *testing.T, config string) {
	t.Helper()
	dir := t.TempDir()
	cfg, tests := filepath.Join(dir, "catalogue.yaml"), filepath.Join(dir, "model-tests.json")
	results := `{"models":{"claude/claude-mdl-1":{"ok":true},"chatgpt/mdl-ok":{"ok":true},"subco/mdl-ok":{"ok":true}}}`
	for p, body := range map[string]string{cfg: config, tests: results} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := runCataloguePaths
	runCataloguePaths = func() (string, string) { return cfg, tests }
	t.Cleanup(func() { runCataloguePaths = old })
}

func TestRunChecksModelAgainstCatalogue(t *testing.T) {
	cases := []struct {
		name, agent string
		extra       []string
		model       string
		refused     string // empty: accepted
	}{
		{name: "claude offered", agent: "claude-code", model: "claude-mdl-1"},
		{name: "claude unlisted", agent: "claude-code", model: "claude-mdl-9", refused: "not in the catalogue"},
		{name: "claude unchecked", agent: "claude-code", model: "claude-mdl-2", refused: "has not been checked yet"},
		{name: "codex offered", agent: "codex", model: "mdl-ok"},
		{name: "codex unlisted", agent: "codex", model: "mdl-none", refused: "not in the catalogue"},
		{name: "opencode offered", agent: "opencode", model: "subco/mdl-ok"},
		{name: "opencode unlisted", agent: "opencode", model: "subco/mdl-none", refused: "not in the catalogue"},
		// Without -model the instance's own model is left alone.
		{name: "claude pin untouched", agent: "claude-code", extra: []string{"AGENTMUX_CLAUDE_MODEL=claude-mdl-9"}},
		{name: "codex own model untouched", agent: "codex", extra: []string{"AGENTMUX_MODEL=mdl-none"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr := newModelRunEnv(t, tc.agent, tc.extra...)
			setRunCatalogue(t, runCatalogue)
			res, err := Env{}.Run(context.Background(), RunRequest{Address: addr, Text: "hi", DryRun: true, Model: tc.model})
			if tc.refused == "" {
				if err != nil || !res.OK {
					t.Fatalf("run = %+v, %v", res, err)
				}
				return
			}
			wantReason(t, err, safesend.ReasonUnsupported)
			if !strings.Contains(err.Error(), tc.refused) {
				t.Fatalf("err = %v, want %q", err, tc.refused)
			}
		})
	}
}

// A refused real run changes no pin and delivers nothing.
func TestRunRefusedModelChangesNothing(t *testing.T) {
	addr := newModelRunEnv(t, "claude-code", "AGENTMUX_CLAUDE_MODEL=claude-mdl-1")
	setRunCatalogue(t, runCatalogue)
	old := claudeDeliver
	claudeDeliver = func(context.Context, Env, string, string, bool) error {
		t.Error("a refused run was delivered")
		return nil
	}
	t.Cleanup(func() { claudeDeliver = old })
	_, err := Env{}.Run(context.Background(), RunRequest{Address: addr, Text: "hi", Model: "claude-mdl-9"})
	wantReason(t, err, safesend.ReasonUnsupported)
	fields, _ := session.ReadRegistry("inst")
	if got := fields["AGENTMUX_CLAUDE_MODEL"]; got != "claude-mdl-1" {
		t.Fatalf("pin = %q after a refusal", got)
	}
}

func TestCheckRunModelCatalogueFile(t *testing.T) {
	// No catalogue at all: nothing to check against.
	if err := CheckRunModel("codex", "box", "mdl-any"); err != nil {
		t.Fatalf("no catalogue: %v", err)
	}
	setRunCatalogue(t, "")
	wantReason(t, CheckRunModel("codex", "box", "mdl-any"), safesend.ReasonUnsupported)
	setRunCatalogue(t, "models: [{provider: subco}]")
	wantReason(t, CheckRunModel("codex", "box", "mdl-any"), safesend.ReasonFailed)
}
