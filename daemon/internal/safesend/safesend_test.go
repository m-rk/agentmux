package safesend

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const claudeIdle = `⏺ Done. The tests pass.

✻ Crunched for 2m · done 7:25 AM
────────────────────────────────────────
❯
────────────────────────────────────────
  ⏵⏵ auto mode on (shift+tab to cycle)


`

const claudeBusy = `⏺ Running the tests
✳ Swooping… (2m 10s · ↓ 1.0k tokens · thinking)
────────────────────────────────────────
❯
────────────────────────────────────────
  ⏵⏵ auto mode on · 2 shells · esc to interrupt
`

const claudeMenuPrompt = ` Allow this read outside the working directories?
 ❯ 1. Yes, and keep allowing
   2. No
 Esc to cancel · Tab to amend
`

const claudeDraft = `────────────────────────────────────────
❯ make a throwaway vault and try it
────────────────────────────────────────
  ⏵⏵ auto mode on
`

const claudePlaceholder = `────────────────────────────────────────
❯ Try "edit main.go to..."
────────────────────────────────────────
`

// A reply that asks a question in prose, with a draft in the input box.
const claudeQuestionReply = `  TASK-4 is ready to launch. Do you want to:
  - launch it now;
  - or wait?
✻ Cogitated for 7m 50s · done 5:47 PM
────────────────────────────────────────
❯ make a throwaway vault and try it
────────────────────────────────────────
  ⏵⏵ auto mode on (shift+tab to cycle) · PR #1
`

// capture-pane -e of a finished turn showing a greyed prompt suggestion,
// cursor reversed over its first character.
const claudeSuggestion = "⏺ Done. The tests pass.\n" +
	"\x1b[2m────────────────────────────────────────\x1b[0m\n" +
	"❯ \x1b[7mc\x1b[0m\x1b[2mheck the ask and run the smoke test\x1b[0m\n" +
	"\x1b[2m────────────────────────────────────────\x1b[0m\n" +
	"  ⏵⏵ auto mode on (shift+tab to cycle)\n"

// The same pane with the suggestion in grey rather than dim.
var claudeSuggestionGrey = strings.Replace(claudeSuggestion, "\x1b[2mheck", "\x1b[90mheck", 1)

// A real draft with escapes: normal-weight text, cursor after it.
const claudeDraftStyled = "────────────────────────────────────────\n" +
	"❯ make a throwaway vault\x1b[7m \x1b[0m\n" +
	"────────────────────────────────────────\n"

const opencodeBusy = `  ┃  Build · glm custom
  ╹▀▀▀▀▀▀▀▀▀▀
   ⬝■■■■■■⬝  esc interrupt   tab agents  ctrl+p commands
`

const opencodeIdle = `  ┃  Ask anything… "Fix a TODO in the codebase"
  ┃  Build · glm custom
  ╹▀▀▀▀▀▀▀▀▀▀
                       tab agents  ctrl+p commands
`

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		name, agent, pane string
		want              State
	}{
		{"claude idle", "claude-code", claudeIdle, StateReady},
		{"claude busy", "claude-code", claudeBusy, StateBusy},
		{"claude menu", "claude-code", claudeMenuPrompt, StatePrompt},
		{"claude draft", "claude-code", claudeDraft, StateDraft},
		{"claude placeholder", "claude-code", claudePlaceholder, StateReady},
		{"claude prose question", "claude-code", claudeQuestionReply, StateDraft},
		{"claude prose question, no draft", "claude-code", strings.Replace(claudeQuestionReply, "❯ make a throwaway vault and try it", "❯ ", 1), StateReady},
		{"claude suggestion", "claude-code", claudeSuggestion, StateReady},
		{"claude grey suggestion", "claude-code", claudeSuggestionGrey, StateReady},
		{"claude suggestion without escapes", "claude-code", ansiSeq.ReplaceAllString(claudeSuggestion, ""), StateDraft},
		{"claude styled draft", "claude-code", claudeDraftStyled, StateDraft},
		{"claude draft after suggestion text", "claude-code", strings.Replace(claudeSuggestion, "\x1b[0m\x1b[2mheck", "\x1b[0mheck", 1), StateDraft},
		{"opencode busy", "opencode", opencodeBusy, StateBusy},
		{"opencode idle", "opencode", opencodeIdle, StateReady},
		{"kilo busy", "kilo", opencodeBusy, StateBusy},
		{"unknown agent", "zero", claudeIdle, StateUnknown},
		// "esc to interrupt" quoted in the conversation, far above the footer.
		{"marker in history", "claude-code", "talk about esc to interrupt\n" + strings.Repeat("x\n", 10) + claudeIdle, StateReady},
	} {
		if got := Classify(tc.agent, tc.pane); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestProvenance(t *testing.T) {
	p := Provenance{Via: "dispatched", By: "orchestrator", From: "TASK-4"}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if got := p.Compose("do it\nnow"); got != "[dispatched by orchestrator from TASK-4]\ndo it\nnow" {
		t.Fatalf("Compose: %q", got)
	}
	if got := (Provenance{Via: "relayed", By: "orchestrator"}).Prefix(); got != "[relayed by orchestrator]" {
		t.Fatalf("Prefix without from: %q", got)
	}
	for _, bad := range []Provenance{
		{Via: "approved", By: "x"},
		{Via: "relayed", By: ""},
		{Via: "relayed", By: "the user"},
		{Via: "relayed", By: "x", From: "a]b"},
		{Via: "relayed", By: strings.Repeat("a", 65)},
	} {
		if bad.Validate() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestReasonRetryable(t *testing.T) {
	if !ReasonBusy.Retryable() || !ReasonDraft.Retryable() || ReasonPrompt.Retryable() || ReasonDead.Retryable() || ReasonGone.Retryable() {
		t.Fatal("retryable set")
	}
}

func TestAuditNeverHoldsText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "send-audit.jsonl")
	const secretText = "please deploy with sk-ant-should-not-appear"
	n, sum := Digest(secretText)
	for i := 0; i < 2; i++ {
		if err := Append(path, AuditEntry{Time: time.Unix(0, 0).UTC(), Principal: "orchestrator", Via: "dispatched", Address: "a@h", Correlation: "TASK-4", Bytes: n, SHA256: sum, Outcome: "delivered"}); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "sk-ant") || strings.Contains(string(data), "deploy") {
		t.Fatal("audit log contains message text")
	}
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	lines := 0
	for sc.Scan() {
		var e AuditEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil || e.SHA256 != sum || e.Correlation != "TASK-4" {
			t.Fatalf("line %d: %+v %v", lines, e, err)
		}
		lines++
	}
	if lines != 2 {
		t.Fatalf("lines = %d", lines)
	}
	info, _ := os.Stat(path)
	dir, _ := os.Stat(filepath.Dir(path))
	if info.Mode().Perm() != 0o600 || dir.Mode().Perm() != 0o700 {
		t.Fatalf("modes %v %v", info.Mode().Perm(), dir.Mode().Perm())
	}
}

func TestPendingPaste(t *testing.T) {
	pasted := strings.Replace(claudeDraft, "❯ make a throwaway vault and try it", "❯ [Pasted text #1 +3 lines]", 1)
	for _, tc := range []struct {
		name, agent, pane string
		want              bool
	}{
		{"pasted doorbell", "claude-code", pasted, true},
		{"idle", "claude-code", claudeIdle, false},
		{"typed draft", "claude-code", claudeDraft, false},
		{"other agent", "opencode", pasted, false},
	} {
		if got := PendingPaste(tc.agent, tc.pane); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// AMUX-153: root's wall broadcast printed into a Claude Code pane. The
// lines are as captured on the hub at 23:00Z on 9 Dec (busy), the ─ rules
// all overwritten and the ❯ line redrawn between the broadcast's lines.
const wallBusy = "✽ Philosophizing… (2m 28s · ↓ 13.4k tokens)\n" +
	"  ⎿  Tip: Use /btw to ask a side question without interrupting Claude\n" +
	"❯ \n" +
	"Broadcast message from root@host (Wed 2026-12-09 23:00:00 UTC):\n" +
	"❯ \n" +
	"The system will reboot at Thu 2026-12-10 04:00:00 UTC!\n" +
	"\n" +
	"                                         esc to interrupt · ← 1 agent\n"

// The same pane once the turn has finished.
var wallIdle = strings.Replace(wallBusy, "esc to interrupt · ← 1 agent", "← 1 agent", 1)

// An empty input box whose rules survived, with the broadcast printed under
// it onto a redrawn ❯ line.
const wallUnderBox = "⏺ Done.\n" +
	"────────────────────────────────────────\n" +
	"❯ \n" +
	"────────────────────────────────────────\n" +
	"Broadcast message from root@host (Wed 2026-12-09 23:00:00 UTC):\n" +
	"❯ The system will reboot at Thu 2026-12-10 04:00:00 UTC!\n" +
	"  ⏵⏵ auto mode on (shift+tab to cycle)\n"

func TestClassifyWallBroadcast(t *testing.T) {
	for _, tc := range []struct {
		name, pane string
		want       State
	}{
		{"busy with broadcast", wallBusy, StateBusy},
		{"idle with broadcast under empty prompts", wallIdle, StateReady},
		{"broadcast on a ❯ line under an empty box", wallUnderBox, StateReady},
		{"real draft in the box, broadcast under it", strings.Replace(wallUnderBox, "❯ \n", "❯ send the report\n", 1), StateDraft},
		{"broadcast inside the box's rules", strings.Replace(claudeIdle, "❯\n", "❯\nBroadcast message from root@host\n", 1), StateDraft},
		{"box lost, ❯ line holds text", "Broadcast message from root@host\n❯ The system will reboot\n  ⏵⏵ auto mode on\n", StateDraft},
		{"draft on a second line of the box", strings.Replace(claudeIdle, "❯\n", "❯\n  and the second line\n", 1), StateDraft},
		{"two boxes, the last one empty", claudeDraft + strings.Repeat("x\n", 3) + claudeIdle, StateReady},
		{"named session's box, broadcast under it", strings.Replace(wallUnderBox, "────────────────────────────────────────\n❯", "──────────────────────────── example session  ─\n❯", 1), StateReady},
		{"named session's box with a draft", strings.Replace(strings.Replace(wallUnderBox, "────────────────────────────────────────\n❯", "──────────────────────────── example session  ─\n❯", 1), "❯\u00a0\n", "❯\u00a0close the epics\n", 1), StateDraft},
	} {
		if got := Classify("claude-code", tc.pane); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
	pasted := strings.Replace(wallUnderBox, "❯ \n", "❯ [Pasted text #1 +3 lines]\n", 1)
	if !PendingPaste("claude-code", pasted) {
		t.Error("a paste in the box under a broadcast is not seen as pending")
	}
	if PendingPaste("claude-code", strings.Replace(wallUnderBox, "The system will reboot", "[Pasted text #1 +3 lines]", 1)) {
		t.Error("paste-like text outside the box is taken for a pending paste")
	}
}

// A busy pane with a message already queued, as capture-pane -e shows it:
// the hint is dim, its colour reset after the dim.
const claudeQueued = "✳ Swooping… (15s · ↓ 202 tokens)\n" +
	"────────────────────────────────────────\n" +
	"\x1b[38;5;248m❯\u00a0\x1b[2m\x1b[39mPress up to edit queued messages\x1b[0m\n" +
	"────────────────────────────────────────\n" +
	"  ⏸ manual mode on · 1 shell · esc to interrupt\n"

func TestClassifyMidturn(t *testing.T) {
	for _, tc := range []struct {
		name, agent, pane string
		want              State
	}{
		{"empty box", "claude-code", claudeBusy, StateReady},
		{"one message queued already", "claude-code", claudeQueued, StateReady},
		{"broadcast over the box", "claude-code", wallBusy, StateReady},
		{"draft", "claude-code", strings.Replace(claudeBusy, "❯\n", "❯ half a message\n", 1), StateDraft},
		{"draft on a second line", "claude-code", strings.Replace(claudeBusy, "❯\n", "❯\n  second line\n", 1), StateDraft},
		{"pasted text waiting", "claude-code", strings.Replace(claudeBusy, "❯\n", "❯ [Pasted text #1 +3 lines]\n", 1), StateDraft},
		{"permission prompt", "claude-code", claudeMenuPrompt + "  esc to interrupt\n", StatePrompt},
		{"no input box in sight", "claude-code", "✳ Swooping…\n  esc to interrupt\n", StateBusy},
		{"another agent", "opencode", opencodeBusy, StateBusy},
	} {
		if got := ClassifyMidturn(tc.agent, tc.pane); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
	if got := Classify("claude-code", claudeQueued); got != StateBusy {
		t.Errorf("Classify of a queued pane = %s, want busy", got)
	}
}

// AMUX-195: Claude Code's hint in a session with a message queued is told
// from the same words typed by a person by how it is drawn, whatever the
// footer shows.
func TestQueuedHint(t *testing.T) {
	const (
		words = "Press up to edit queued messages"
		hint  = "\x1b[2m\x1b[39m" + words + "\x1b[0m"
		full  = "  ⏸ manual mode on · 1 shell · esc to interrupt\n"
	)
	pane := func(input, footer string) string {
		return strings.Replace(strings.Replace(claudeQueued, hint, input, 1), full, footer, 1)
	}
	footers := map[string]string{
		"full":      full,
		"cut":       "  ⏵⏵ auto mode on (shift+tab to cycle) · ⧉ an-example-attachment… · esc to …\n",
		"no marker": "  ⏵⏵ auto mode on (shift+tab to cycle) · 1 shell\n",
	}
	for _, tc := range []struct {
		name, input string
		hint        bool
	}{
		{"hint", hint, true},
		{"hint, cursor on its first letter", "\x1b[39m\x1b[7mP\x1b[0m\x1b[2mress up to edit queued messages\x1b[0m", true},
		{"hint in grey", "\x1b[38;5;246m" + words + "\x1b[39m", true},
		{"typed", "\x1b[39m" + words + "\x1b[7m \x1b[0m", false},
		{"typed, cursor on its first letter", "\x1b[39m\x1b[7mP\x1b[0mress up to edit queued messages", false},
		{"typed, more on the next line", "\x1b[39m" + words + "\n  and more", false},
		{"grey ended before the text", "\x1b[90m\x1b[39m" + words, false},
		{"words typed after the hint's", hint + " now", false},
		{"a paste, drawn dim", "\x1b[2m\x1b[39m[Pasted text #1 +3 lines]\x1b[0m", false},
		{"typed, capture without styling", words, false},
	} {
		for footer, line := range footers {
			p := pane(tc.input, line)
			if tc.name == "typed, capture without styling" {
				p = ansiSeq.ReplaceAllString(p, "")
			}
			state, mid := StateBusy, StateReady
			if !tc.hint {
				mid = StateDraft
				if footer == "no marker" {
					state = StateDraft
				}
			}
			if got := Classify("claude-code", p); got != state {
				t.Errorf("%s, footer %s: Classify = %s, want %s", tc.name, footer, got, state)
			}
			if got := ClassifyMidturn("claude-code", p); got != mid {
				t.Errorf("%s, footer %s: ClassifyMidturn = %s, want %s", tc.name, footer, got, mid)
			}
			if _, unsent := UnsentDigest("claude-code", p); unsent == tc.hint {
				t.Errorf("%s, footer %s: unsent text = %v", tc.name, footer, unsent)
			}
		}
	}
}

func TestBusyMarkerCutShort(t *testing.T) {
	idle := strings.TrimRight(claudeIdle, "\n")
	for _, tc := range []struct {
		footer string
		want   State
	}{
		{" · esc to …", StateBusy},
		{" · esc to int…", StateBusy},
		{" · esc to…", StateBusy},
		{" · esc…", StateBusy},
		{" · ← 1 agent", StateReady},
		{" · an-example-name…", StateReady},
		{" · describe…", StateReady},
	} {
		if got := Classify("claude-code", idle+tc.footer+"\n"); got != tc.want {
			t.Errorf("%q: got %s, want %s", tc.footer, got, tc.want)
		}
	}
	if got := Classify("claude-code", claudeMenuPrompt+"  auto mode on · esc to …\n"); got != StatePrompt {
		t.Errorf("a prompt over a cut footer = %s", got)
	}
}
