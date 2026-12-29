package ops

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/pb"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

// paneDaemon is draftDaemon showing a given pane.
type paneDaemon struct {
	draftDaemon
	pane string
}

func (d *paneDaemon) ViewPane(context.Context, *pb.ViewPaneRequest) (*pb.ViewPaneResponse, error) {
	return &pb.ViewPaneResponse{Content: d.pane}, nil
}

func midturnPane(input, footer string) string {
	rule := strings.Repeat("─", 40) + "\n"
	return "⏺ Working.\n" + rule + "❯ " + input + "\n" + rule + "  ⏵⏵ auto mode on" + footer + "\n"
}

func TestSendMidturn(t *testing.T) {
	const (
		running = " · esc to interrupt"
		// Claude Code's own hint, dim as it draws it.
		queuedHint = "\x1b[2m\x1b[39mPress up to edit queued messages\x1b[0m"
	)
	home := runas.CurrentUserHome()
	for _, tc := range []struct {
		name, agent, pane string
		midturn, doorbell bool
		reason            safesend.Reason // "" means sent
		wentMidturn       bool
		outcome           string
	}{
		{name: "busy without the flag", pane: midturnPane("", running), reason: safesend.ReasonBusy, outcome: "busy"},
		{name: "busy", pane: midturnPane("", running), midturn: true, wentMidturn: true, outcome: "midturn"},
		{name: "busy with a message queued", pane: midturnPane(queuedHint, running), midturn: true, wentMidturn: true, outcome: "midturn"},
		{name: "busy with a message queued, footer cut short", pane: midturnPane(queuedHint, " · 2 shells · esc to …"), midturn: true, wentMidturn: true, outcome: "midturn"},
		{name: "busy with a message queued, footer without the marker", pane: midturnPane(queuedHint, " · 2 shells"), midturn: true, wentMidturn: true, outcome: "midturn"},
		{name: "the hint's words typed by a person", pane: midturnPane("Press up to edit queued messages", running), midturn: true, reason: safesend.ReasonDraft, outcome: "draft"},
		{name: "the hint's words typed, footer cut short", pane: midturnPane("Press up to edit queued messages", " · 2 shells · esc to …"), midturn: true, reason: safesend.ReasonDraft, outcome: "draft"},
		{name: "between turns", pane: midturnPane("", ""), midturn: true, outcome: "delivered"},
		{name: "busy with a draft", pane: midturnPane("half a message", running), midturn: true, reason: safesend.ReasonDraft, outcome: "draft"},
		{name: "draft hides the busy footer", pane: midturnPane("half a message", ""), midturn: true, reason: safesend.ReasonDraft, outcome: "draft"},
		{name: "permission prompt", pane: " Do you want to proceed?\n ❯ 1. Yes\n   2. No\n esc to cancel\n", midturn: true, reason: safesend.ReasonPrompt, outcome: "prompt"},
		{name: "with a doorbell", pane: midturnPane("", running), midturn: true, doorbell: true, reason: safesend.ReasonInvalid, outcome: "invalid"},
		{name: "another agent", agent: "opencode", pane: "  esc interrupt\n", midturn: true, reason: safesend.ReasonUnsupported, outcome: "unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := tc.agent
			if agent == "" {
				agent = "claude-code"
			}
			addr := newModelRunEnv(t, agent)
			d := &paneDaemon{pane: tc.pane}
			env := startDraftDaemon(t, d)
			before := len(auditEntries(t, home))
			res := env.Send(context.Background(), SendRequest{
				Address: addr, Text: "hello", By: "alice", Via: "sent",
				Midturn: tc.midturn, Doorbell: tc.doorbell, Confirm: time.Millisecond,
			})
			if res.OK != (tc.reason == "") || res.Reason != tc.reason || res.Midturn != tc.wentMidturn {
				t.Fatalf("result = %+v", res)
			}
			if tc.wentMidturn && (res.Confirmed || res.SubmittedAt == nil) {
				t.Errorf("mid-turn result = %+v, want submitted and not confirmed", res)
			}
			if sent := d.sent.Load() == 1; sent != (tc.reason == "") {
				t.Errorf("pasted = %v", sent)
			}
			got := auditEntries(t, home)[before:]
			if len(got) != 1 || got[0].Outcome != tc.outcome {
				t.Errorf("audit = %+v, want one %s", got, tc.outcome)
			}
		})
	}
}
