package catalogue

import (
	"strings"
	"testing"
)

// A model of each kind on three runners: a Claude and a ChatGPT one, and
// one a subscription reaches through opencode and Amp.
const offeredConfig = `
providers:
  - {id: claude, billing: subscription}
  - {id: chatgpt, billing: subscription}
  - {id: subco, billing: subscription}
  - {id: payg, billing: per-use}
models:
  - {provider: claude, model: claude-mdl-1, runners: [{runner: claude-code, model: claude-mdl-1}], hosts: [local, Box-B]}
  - {provider: claude, model: claude-off-1, enabled: false, runners: [{runner: claude-code, model: claude-off-1}]}
  - {provider: claude, model: claude-new-1, runners: [{runner: claude-code, model: claude-new-1}]}
  - {provider: claude, model: claude-bad-1, runners: [{runner: claude-code, model: claude-bad-1}]}
  - {provider: claude, model: claude-gone-1, unavailable: claude no longer lists it, runners: [{runner: claude-code, model: claude-gone-1}]}
  - {provider: claude, model: claude-sun-1, runners: [{runner: claude-code, model: claude-sun-1}], hosts: [local, box-b]}
  - {provider: claude, model: claude-sun-2, runners: [{runner: claude-code, model: claude-sun-2}]}
  - {provider: claude, model: claude-moon-2, enabled: false, runners: [{runner: claude-code, model: claude-moon-2}]}
  - {provider: claude, model: claude-moon-1, runners: [{runner: claude-code, model: claude-moon-1}]}
  - {provider: chatgpt, model: mdl-ok, runners: [{runner: codex, model: mdl-ok}]}
  - {provider: chatgpt, model: mdl-off, enabled: false, runners: [{runner: codex, model: mdl-off}]}
  - {provider: chatgpt, model: mdl-new, runners: [{runner: codex, model: mdl-new}]}
  - {provider: chatgpt, model: mdl-bad, runners: [{runner: codex, model: mdl-bad}]}
  - {provider: subco, model: mdl-ok, runners: [{runner: opencode, model: subco/mdl-ok}, {runner: amp, model: lab/mdl-ok}]}
  - {provider: subco, model: mdl-off, enabled: false, runners: [{runner: opencode, model: subco/mdl-off}, {runner: amp, model: lab/mdl-off}]}
  - {provider: subco, model: mdl-new, runners: [{runner: opencode, model: subco/mdl-new}, {runner: amp, model: lab/mdl-new}]}
  - {provider: subco, model: mdl-bad, runners: [{runner: opencode, model: subco/mdl-bad}, {runner: amp, model: lab/mdl-bad}]}
  - {provider: payg, model: mdl-ok, runners: [{runner: amp, model: lab/mdl-ok}]}
  - {provider: payg, model: mdl-paid, runners: [{runner: amp, model: lab/mdl-paid}]}
offerings:
  - {id: hand, runner: claude-code, model: claude-hand-1, label: Hand, usage: claude, tier: hard, hosts: [box-b]}
`

func TestOffered(t *testing.T) {
	// The real aliases are the names Claude Code takes; the cases below use
	// made-up ones, judged by the same rule.
	for _, a := range []string{"fable", "opus", "sonnet", "haiku"} {
		if !claudeAliases[a] {
			t.Errorf("%s is not taken as a claude alias", a)
		}
	}
	if len(claudeAliases) != 4 {
		t.Errorf("claude aliases = %v", claudeAliases)
	}
	old := claudeAliases
	claudeAliases = map[string]bool{"sun": true, "moon": true, "star": true}
	t.Cleanup(func() { claudeAliases = old })

	cfg, err := Parse([]byte(offeredConfig))
	if err != nil {
		t.Fatal(err)
	}
	ok, bad := ModelTest{OK: true}, ModelTest{Reason: "not in the plan"}
	tests := map[string]ModelTest{
		"claude/claude-mdl-1": ok, "claude/claude-off-1": ok, "claude/claude-bad-1": bad, "claude/claude-gone-1": ok,
		"claude/claude-sun-1": ok, "claude/claude-sun-2": ok, "claude/claude-moon-1": ok, "claude/claude-moon-2": ok, "claude/claude-hand-1": ok,
		"chatgpt/mdl-ok": ok, "chatgpt/mdl-off": ok, "chatgpt/mdl-bad": bad,
		"subco/mdl-ok": ok, "subco/mdl-off": ok, "subco/mdl-bad": bad, "payg/mdl-paid": ok,
	}
	const unlisted, off, unchecked, failed = "is not in the catalogue", "is off in the catalogue: turned off", "has not been checked yet", "failed its last check: not in the plan"
	cases := []struct {
		runner, model, host string
		want                string // empty: offered
	}{
		{RunnerClaudeCode, "claude-mdl-1", "local", ""},
		{RunnerClaudeCode, "claude-mdl-9", "local", unlisted},
		{RunnerClaudeCode, "claude-off-1", "local", off},
		{RunnerClaudeCode, "claude-new-1", "local", unchecked},
		{RunnerClaudeCode, "claude-bad-1", "local", failed},
		{RunnerCodex, "mdl-ok", "local", ""},
		{RunnerCodex, "mdl-none", "local", unlisted},
		{RunnerCodex, "mdl-off", "local", off},
		{RunnerCodex, "mdl-new", "local", unchecked},
		{RunnerCodex, "mdl-bad", "local", failed},
		{RunnerOpencode, "subco/mdl-ok", "local", ""},
		{RunnerOpencode, "subco/mdl-none", "local", unlisted},
		{RunnerOpencode, "subco/mdl-off", "local", off},
		{RunnerOpencode, "subco/mdl-new", "local", unchecked},
		{RunnerOpencode, "subco/mdl-bad", "local", failed},
		{RunnerAmp, "lab/mdl-none", "local", unlisted},
		{RunnerAmp, "lab/mdl-off", "local", off},
		{RunnerAmp, "lab/mdl-new", "local", unchecked},
		{RunnerAmp, "lab/mdl-bad", "local", failed},
		// The same Amp name through two providers: one offered is enough.
		{RunnerAmp, "lab/mdl-ok", "local", ""},
		{RunnerAmp, "lab/mdl-paid", "local", "bills per use"},
		// Each runner has its own name for a model.
		{RunnerCodex, "claude-mdl-1", "local", unlisted},
		{RunnerAmp, "subco/mdl-ok", "local", unlisted},
		{RunnerClaudeCode, "claude-gone-1", "local", "unavailable in the catalogue: claude no longer lists it"},
		// Hosts: only where it is configured, however the name is spelt.
		{RunnerClaudeCode, "claude-mdl-1", "box-b", ""},
		{RunnerClaudeCode, "claude-sun-2", "box-b", "on this host"},
		{RunnerClaudeCode, "claude-hand-1", "box-b", ""},
		{RunnerClaudeCode, "claude-hand-1", "local", "on this host"},
		// Claude's long-context suffix and aliases.
		{RunnerClaudeCode, "claude-mdl-1[1m]", "local", ""},
		{RunnerClaudeCode, "sun", "local", ""},
		{RunnerClaudeCode, "sun[1m]", "local", ""},
		{RunnerClaudeCode, "sun", "box-b", "model sun (claude-sun-2) is not in the catalogue for claude-code on this host"},
		{RunnerClaudeCode, "moon", "local", "model moon (claude-moon-2) " + off},
		{RunnerClaudeCode, "star", "local", unlisted},
		{RunnerClaudeCode, "best", "local", unlisted},
	}
	for _, c := range cases {
		err := Offered(cfg, tests, c.runner, c.model, func(h string) bool { return strings.EqualFold(h, c.host) })
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s %s on %s: %v", c.runner, c.model, c.host, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s %s on %s: got %v, want %q", c.runner, c.model, c.host, err, c.want)
		}
	}
}
