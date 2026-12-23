package safesend

import (
	"strings"
	"testing"
)

func TestUnsentIn(t *testing.T) {
	const msg = "[relayed by alice]\nplease run the whole test suite again and tell me"
	box := func(text string) string { return strings.Replace(claudeIdle, "❯\n", "❯ "+text+"\n", 1) }
	wrapped := "[relayed by alice]\n  please run the whole test suite\n  again and tell me"
	for _, tc := range []struct {
		name, agent, pane string
		want              Unsent
	}{
		{"empty", "claude-code", claudeIdle, UnsentNone},
		{"wrapped", "claude-code", box(wrapped), UnsentExact},
		{"wrapped inside a word", "claude-code", box("[relayed by alice]\n  please run the whole test su\n  ite again and tell me"), UnsentExact},
		{"while a turn runs", "claude-code", strings.Replace(claudeBusy, "❯\n", "❯ "+wrapped+"\n", 1), UnsentExact},
		{"collapsed", "claude-code", box("[Pasted text #3 +1 lines]"), UnsentExact},
		{"another paste", "claude-code", box("[Pasted text #3 +9 lines]"), UnsentUnclear},
		{"collapsed and more", "claude-code", box("[Pasted text #3 +1 lines] and this"), UnsentUnclear},
		{"added to", "claude-code", box(wrapped + " please"), UnsentUnclear},
		{"only part shown", "claude-code", box("please run the whole test suite"), UnsentUnclear},
		{"someone's own words", "claude-code", box("run the"), UnsentNone},
		{"in the conversation only", "claude-code", "❯ " + wrapped + "\n" + claudeIdle, UnsentNone},
		{"another agent", "opencode", box(wrapped), UnsentNone},
	} {
		if got := UnsentIn(tc.agent, tc.pane, msg); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
	if d, ok := UnsentDigest("claude-code", box(wrapped)); !ok || d != BoxDigest(msg) {
		t.Errorf("digest of the wrapped box = %s, %v", d, ok)
	}
	if _, ok := UnsentDigest("claude-code", claudeSuggestion); ok {
		t.Error("a suggestion counts as unsent text")
	}
}
