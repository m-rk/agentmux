package transcript

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestClaudeReadMidTurnMessages covers messages Claude Code took mid-turn,
// logged as queue-operation removals rather than user records: one message,
// several, an older removal with no reason, and ordinary turns around them.
func TestClaudeReadMidTurnMessages(t *testing.T) {
	src := writeClaudeLines(t, "sess-midturn", []string{
		`{"type":"user","uuid":"u1","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"first prompt"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-01-01T00:00:01Z","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"working"}]}}`,
		`{"type":"queue-operation","operation":"enqueue","timestamp":"2026-01-01T00:00:02Z","content":"one mid-turn"}`,
		`{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn","timestamp":"2026-01-01T00:00:03Z","content":"one mid-turn"}`,
		`{"type":"assistant","uuid":"a2","timestamp":"2026-01-01T00:00:04Z","message":{"id":"m2","role":"assistant","content":[{"type":"text","text":"after one"}]}}`,
		`{"type":"queue-operation","operation":"enqueue","timestamp":"2026-01-01T00:00:05Z","content":"two mid-turn"}`,
		`{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn","timestamp":"2026-01-01T00:00:06Z","content":"two mid-turn"}`,
		`{"type":"queue-operation","operation":"remove","timestamp":"2026-01-01T00:00:07Z","content":"[relayed by orchestrator]\nold mid-turn"}`,
		`{"type":"assistant","uuid":"a3","timestamp":"2026-01-01T00:00:08Z","message":{"id":"m3","role":"assistant","content":[{"type":"text","text":"done"}]}}`,
	})
	p, err := claudeReader{}.Read(context.Background(), src, "sess-midturn", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range p.Messages {
		got = append(got, m.Role+": "+m.Text)
		if !m.Untrusted || m.Thread != "sess-midturn" {
			t.Errorf("message not marked untrusted/threaded: %+v", m)
		}
	}
	want := []string{
		"user: first prompt",
		"assistant: working",
		"user: one mid-turn",
		"assistant: after one",
		"user: two mid-turn",
		"user: " + "[relayed by orchestrator]\nold mid-turn",
		"assistant: done",
	}
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Fatalf("messages = %q, want %q", got, want)
	}
	for _, m := range p.Messages {
		if m.Text == "one mid-turn" && !m.Time.Equal(time.Date(2026, 1, 1, 0, 0, 3, 0, time.UTC)) {
			t.Errorf("mid-turn message time = %v, want the removal's time", m.Time)
		}
	}
}

// TestClaudeReadMidTurnQueuedNoDuplicate: a message Claude Code also
// recorded as a queued user prompt is returned once, at the user record;
// an ordinary queued prompt (enqueue, dequeue, user record) is still one
// message, not two.
func TestClaudeReadMidTurnQueuedNoDuplicate(t *testing.T) {
	src := writeClaudeLines(t, "sess-queued", []string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"start"}}`,
		`{"type":"queue-operation","operation":"enqueue","content":"also queued"}`,
		`{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn","content":"also queued"}`,
		`{"type":"user","uuid":"q1","promptSource":"queued","origin":{"kind":"human"},"message":{"role":"user","content":"also queued"}}`,
		`{"type":"queue-operation","operation":"enqueue","content":"only queued"}`,
		`{"type":"queue-operation","operation":"dequeue"}`,
		`{"type":"user","uuid":"q2","promptSource":"queued","origin":{"kind":"human"},"message":{"role":"user","content":"only queued"}}`,
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"done"}]}}`,
	})
	p, err := claudeReader{}.Read(context.Background(), src, "sess-queued", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, m := range p.Messages {
		counts[m.Text]++
	}
	for _, text := range []string{"start", "also queued", "only queued", "done"} {
		if counts[text] != 1 {
			t.Errorf("%q returned %d times, want once; messages = %+v", text, counts[text], p.Messages)
		}
	}
	if len(p.Messages) != 4 {
		t.Fatalf("got %d messages, want 4: %+v", len(p.Messages), p.Messages)
	}
}

// TestClaudeReadMidTurnKeepsOtherSessionsOut: absorbed mid-turn messages
// from another Claude session or a subagent are not this session's person,
// so read leaves them out as it does for their user-record forms.
func TestClaudeReadMidTurnKeepsOtherSessionsOut(t *testing.T) {
	src := writeClaudeLines(t, "sess-other", []string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"start"}}`,
		`{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn","content":"<cross-session-message from=\"uds:/tmp/other.sock\" from-name=\"other-session\" from-mode=\"prompting\">\nhello from elsewhere\n</cross-session-message>"}`,
		`{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn","content":"<agent-message from=\"sub-agent\">\nhandback\n</agent-message>"}`,
		`{"type":"queue-operation","operation":"remove","reason":"absorbed_mid_turn","content":"my own mid-turn"}`,
		`{"type":"user","uuid":"q1","promptSource":"system","isMeta":true,"message":{"role":"user","content":"<cross-session-message from=\"uds:/tmp/other.sock\">\nmeta copy\n</cross-session-message>"}}`,
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","role":"assistant","content":[{"type":"text","text":"done"}]}}`,
	})
	p, err := claudeReader{}.Read(context.Background(), src, "sess-other", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range p.Messages {
		got = append(got, m.Text)
	}
	want := []string{"start", "my own mid-turn", "done"}
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Fatalf("messages = %q, want %q", got, want)
	}
}
