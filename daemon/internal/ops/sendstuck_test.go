package ops

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

const never = 1 << 30 // Enters ignored: all of them

func fastPresses(t *testing.T) {
	t.Helper()
	old := sendPressWait
	sendPressWait = 300 * time.Millisecond
	t.Cleanup(func() { sendPressWait = old })
}

func boxSend(env Env, addr, text string) SendResult {
	return env.Send(context.Background(), SendRequest{Address: addr, Text: text, Via: "sent", By: "alice", Correlation: "c-" + text[:1]})
}

// newAudit returns the audit entries written since the last call.
func newAudit(t *testing.T) func() []safesend.AuditEntry {
	home := runas.CurrentUserHome()
	n := len(auditEntries(t, home))
	return func() []safesend.AuditEntry {
		all := auditEntries(t, home)
		out := all[n:]
		n = len(all)
		return out
	}
}

func outcomes(entries []safesend.AuditEntry) string {
	var out []string
	for _, e := range entries {
		out = append(out, e.Outcome)
	}
	return strings.Join(out, "|")
}

// TestSendPressesEnterAgain is AMUX-182: a session that has just started
// takes the paste but ignores the first Enters.
func TestSendPressesEnterAgain(t *testing.T) {
	fastPresses(t)
	for _, label := range []string{"", "[Pasted text #1 +2 lines]"} {
		d := &boxDaemon{turn: time.Second, deaf: 2, label: label}
		env, addr := startBox(t, d)
		audit := newAudit(t)
		res := boxSend(env, addr, "one\nmore")
		if got := strings.Join(d.got(), "|"); !res.OK || got != "one\nmore" || d.enters != 2 {
			t.Fatalf("label %q: res = %+v, submitted %q after %d more Enters", label, res, got, d.enters)
		}
		if got := outcomes(audit()); got != "delivered" {
			t.Fatalf("audit = %s", got)
		}
	}
}

// TestStuckSendFailsAndIsNotSentTwice: a session that ignores every Enter
// fails the send as stuck. The same message again submits what is in the box
// and pastes nothing.
func TestStuckSendFailsAndIsNotSentTwice(t *testing.T) {
	fastPresses(t)
	for _, label := range []string{"", "[Pasted text #1 +1 lines]"} {
		d := &boxDaemon{deaf: never, label: label}
		env, addr := startBox(t, d)
		audit := newAudit(t)
		for range 2 {
			res := boxSend(env, addr, "one")
			entries := audit()
			if res.OK || res.Reason != safesend.ReasonStuck || !res.Retryable || res.SubmittedAt != nil || res.Detail == "" {
				t.Fatalf("res = %+v, want a retryable stuck refusal", res)
			}
			if len(entries) != 1 || entries[0].Outcome != "stuck" || entries[0].SHA256 != res.StuckSHA256 {
				t.Fatalf("audit = %+v, stuck_sha256 = %s", entries, res.StuckSHA256)
			}
			if d.box != "[sent by alice]\none" {
				t.Fatalf("box = %q", d.box)
			}
		}
		d.mu.Lock()
		d.deaf = 0
		d.mu.Unlock()
		res := boxSend(env, addr, "one")
		if got := strings.Join(d.got(), "|"); !res.OK || res.StuckSHA256 != "" || got != "one" {
			t.Fatalf("res = %+v, submitted %q", res, got)
		}
		if got := outcomes(audit()); got != "delivered" {
			t.Fatalf("audit = %s", got)
		}
	}
}

// TestSendSubmitsEarlierStuckMessage: another message submits the stuck one
// first, logs it as delivered under its own hash and correlation, then goes
// in itself. While the stuck one still won't go, nothing is pasted.
func TestSendSubmitsEarlierStuckMessage(t *testing.T) {
	fastPresses(t)
	d := &boxDaemon{deaf: never}
	env, addr := startBox(t, d)
	first := boxSend(env, addr, "one")
	res := boxSend(env, addr, "two")
	if res.Reason != safesend.ReasonStuck || res.StuckSHA256 != first.SHA256 || res.StuckSHA256 == res.SHA256 {
		t.Fatalf("res = %+v, want stuck behind %s", res, first.SHA256)
	}
	d.mu.Lock()
	d.deaf = 0
	d.mu.Unlock()
	audit := newAudit(t)
	res = boxSend(env, addr, "two")
	if got := strings.Join(d.got(), "|"); !res.OK || got != "one|two" {
		t.Fatalf("res = %+v, submitted %q", res, got)
	}
	entries := audit()
	if outcomes(entries) != "delivered|delivered" || entries[0].SHA256 != first.SHA256 || entries[0].Correlation != "c-o" || entries[0].Address != addr || entries[1].SHA256 != res.SHA256 {
		t.Fatalf("audit = %+v", entries)
	}
}

// TestStuckRun: `sessions run` refuses the same way, and running it again
// pastes nothing.
func TestStuckRun(t *testing.T) {
	fastPresses(t)
	d := &boxDaemon{deaf: never}
	env, addr := startBox(t, d)
	_, sum := safesend.Digest("one")
	_, err := env.Run(context.Background(), RunRequest{Address: addr, Text: "one"})
	if e := AsError(err); e.Reason != safesend.ReasonStuck || e.StuckSHA256 != sum {
		t.Fatalf("err = %+v", e)
	}
	d.mu.Lock()
	d.deaf = 0
	d.mu.Unlock()
	if _, err := env.Run(context.Background(), RunRequest{Address: addr, Text: "one"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(d.got(), "|"); got != "one" {
		t.Fatalf("submitted %q", got)
	}
}

// TestPersonsTextIsLeftAlone: agentmux's own message is only pressed on
// while it is still exactly that, stuck there since agentmux pasted it.
func TestPersonsTextIsLeftAlone(t *testing.T) {
	fastPresses(t)
	const msg = "[sent by alice]\none"
	for _, tc := range []struct {
		name  string
		stuck bool // leave "one" stuck first
		box   string
		after func(*boxDaemon)
	}{
		{name: "their own draft", stuck: true, box: "half a message"},
		{name: "added to the stuck message", stuck: true, box: msg + " and more"},
		{name: "a sent message recalled", box: msg},
		{name: "same text in a new session", stuck: true, box: msg, after: func(d *boxDaemon) {
			d.started = time.Now().Add(2 * time.Second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &boxDaemon{}
			if tc.stuck {
				d.deaf = never
			}
			env, addr := startBox(t, d)
			boxSend(env, addr, "one")
			d.set(tc.box, 0)
			d.mu.Lock()
			d.deaf, d.enters, d.submitted = 0, 0, nil
			if tc.after != nil {
				tc.after(d)
			}
			d.mu.Unlock()
			res := boxSend(env, addr, "two")
			if res.Reason != safesend.ReasonDraft || res.StuckSHA256 != "" || res.Detail != "inst has unsent text in its input box" {
				t.Fatalf("res = %+v, want a draft refusal", res)
			}
			if d.enters != 0 || len(d.submitted) != 0 || d.box != tc.box {
				t.Fatalf("%d Enters, submitted %q, box %q", d.enters, d.submitted, d.box)
			}
		})
	}
}

// TestSendWaitsForNewSession: nothing is typed into a session until it has
// been up for sendStartup.
func TestSendWaitsForNewSession(t *testing.T) {
	old := sendStartup
	sendStartup = 3 * time.Second
	t.Cleanup(func() { sendStartup = old })
	d := &boxDaemon{started: time.Now()}
	env, addr := startBox(t, d)
	res := boxSend(env, addr, "one")
	if !res.OK || res.SubmittedAt.Sub(d.started.Truncate(time.Second)) < sendStartup {
		t.Fatalf("res = %+v, session started %s", res, d.started)
	}
}

// TestStuckRecordHoldsNoText: the record of a stuck message is private and
// holds only its hashes.
func TestStuckRecordHoldsNoText(t *testing.T) {
	fastPresses(t)
	d := &boxDaemon{deaf: never}
	env, addr := startBox(t, d)
	boxSend(env, addr, "hushhush")
	turn, err := newSendTurn("inst")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(turn.pastedPath())
	if err != nil || strings.Contains(string(b), "hushhush") {
		t.Fatalf("record %q, %v", b, err)
	}
	if st, _ := os.Stat(turn.pastedPath()); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
}

// TestSendWaitsForInputBox is AMUX-184: a session loading a long chat shows
// the chat, and no input box, for a while. The message goes in once, after
// the box shows; if it never does, the send is refused as busy.
func TestSendWaitsForInputBox(t *testing.T) {
	oldBox, oldStart := sendBoxWait, sendStartup
	sendBoxWait, sendStartup = 3*time.Second, 0
	t.Cleanup(func() { sendBoxWait, sendStartup = oldBox, oldStart })
	for _, tc := range []struct {
		name  string
		after time.Duration
		ok    bool
	}{{"late", 2 * time.Second, true}, {"never", time.Hour, false}} {
		t.Run(tc.name, func(t *testing.T) {
			d := &boxDaemon{started: time.Now(), boxAt: time.Now().Add(tc.after)}
			env, addr := startBox(t, d)
			audit := newAudit(t)
			res := boxSend(env, addr, "one")
			got := strings.Join(d.got(), "|")
			if d.early != 0 {
				t.Fatal("pasted with no input box on the screen")
			}
			if tc.ok {
				if !res.OK || got != "one" || outcomes(audit()) != "delivered" {
					t.Fatalf("res = %+v, submitted %q", res, got)
				}
				return
			}
			if res.Reason != safesend.ReasonBusy || !res.Retryable || got != "" || d.box != "" || outcomes(audit()) != "busy" {
				t.Fatalf("res = %+v, submitted %q, box %q", res, got, d.box)
			}
		})
	}
}

// TestNoBoxKeepsStuckRecord: a stuck message is still known for agentmux's
// own after a look at the pane that found no input box.
func TestNoBoxKeepsStuckRecord(t *testing.T) {
	fastPresses(t)
	old := sendBoxWait
	sendBoxWait = time.Second
	t.Cleanup(func() { sendBoxWait = old })
	d := &boxDaemon{deaf: never}
	env, addr := startBox(t, d)
	boxSend(env, addr, "one")
	d.mu.Lock()
	d.deaf, d.started, d.boxAt = 0, time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	d.mu.Unlock()
	if res := boxSend(env, addr, "two"); res.Reason != safesend.ReasonBusy {
		t.Fatalf("res = %+v", res)
	}
	d.mu.Lock()
	d.boxAt = time.Time{}
	d.mu.Unlock()
	res := boxSend(env, addr, "two")
	if got := strings.Join(d.got(), "|"); !res.OK || got != "one|two" {
		t.Fatalf("res = %+v, submitted %q", res, got)
	}
}

// TestNewSessionGetsMoreEnters: a session under sendYoung old may still be
// loading, so Enter is repeated for longer.
func TestNewSessionGetsMoreEnters(t *testing.T) {
	fastPresses(t)
	for _, tc := range []struct {
		age time.Duration
		ok  bool
	}{{time.Minute, true}, {3 * time.Minute, false}} {
		d := &boxDaemon{started: time.Now().Add(-tc.age), deaf: sendPresses + 4}
		env, addr := startBox(t, d)
		if res := boxSend(env, addr, "one"); res.OK != tc.ok || !tc.ok && res.Reason != safesend.ReasonStuck {
			t.Fatalf("age %s: res = %+v after %d more Enters", tc.age, res, d.enters)
		}
	}
	if last := time.Duration(sendYoungPresses) * 2 * time.Second; last != 30*time.Second {
		t.Fatalf("the last Enter comes after %s", last)
	}
}
