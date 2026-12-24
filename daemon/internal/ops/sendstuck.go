package ops

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/pb"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

var (
	// sendPressWait is how long an Enter gets to take before the next one;
	// sendPresses is how many more are tried after the paste's own.
	sendPressWait = 2 * time.Second
	sendPresses   = 4
	// sendYoung is how long a session counts as new: it may be loading a long
	// chat, and gets sendYoungPresses in place of sendPresses.
	sendYoung        = 2 * time.Minute
	sendYoungPresses = 15
	// sendBoxWait is how long a send waits, at least, for a Claude Code
	// session to show its input box.
	sendBoxWait = 30 * time.Second
	// sendStartup is how old a session must be before it is typed into. One
	// that has just started draws an empty input box a while before it
	// listens to it.
	sendStartup = 10 * time.Second
	// sendBlindMax is how long a send keeps trying to look at the pane after
	// its paste before it fails for not knowing whether the message went.
	sendBlindMax = 5 * time.Second
)

// pasted is the record of the message agentmux last pasted into a session's
// input box, kept from just before the paste until the message is seen to
// have left. A later send uses it to tell that message from a person's own
// text. Like the audit log it holds no message text.
type pasted struct {
	// Entry is the message's audit entry, without an outcome.
	Entry safesend.AuditEntry `json:"entry"`
	// Box is the safesend.BoxDigest of the message as the box shows it.
	Box string `json:"box"`
}

func (t *sendTurn) pastedPath() string {
	return filepath.Join(t.home, ".agentmux", t.instance, "unsent.json")
}

// remember records p. If it can't, a message that gets stuck is later taken
// for a person's draft, which is safe.
func (t *sendTurn) remember(p pasted) {
	b, err := json.Marshal(p)
	if err != nil {
		return
	}
	if err := os.WriteFile(t.pastedPath(), b, 0o600); err == nil && t.owner != nil {
		uid, uerr := strconv.Atoi(t.owner.Uid)
		gid, gerr := strconv.Atoi(t.owner.Gid)
		if uerr == nil && gerr == nil {
			_ = os.Chown(t.pastedPath(), uid, gid)
		}
	}
}

func (t *sendTurn) forget() { _ = os.Remove(t.pastedPath()) }

// stuckIn returns the record of agentmux's own last message if that is
// exactly what the pane's input box holds. started is when the session
// started: a message pasted before then went with the old one.
func (t *sendTurn) stuckIn(agent, pane string, started time.Time) (pasted, bool) {
	var p pasted
	box, ok := safesend.UnsentDigest(agent, pane)
	if !ok {
		return p, false
	}
	b, err := os.ReadFile(t.pastedPath())
	if err != nil || json.Unmarshal(b, &p) != nil {
		return p, false
	}
	return p, p.Box == box && !p.Entry.Time.Before(started)
}

// paneClient is the part of the daemon client that pressing Enter needs.
type paneClient interface {
	ViewPane(context.Context, *pb.ViewPaneRequest) (*pb.ViewPaneResponse, error)
	SendKeys(context.Context, *pb.SendKeysRequest) (*pb.SendKeysResponse, error)
}

// pressUntilSent presses Enter until the message look finds has left the
// input box. It only presses while the box holds that message and nothing
// else. It returns what the box held in the end, and the last pane seen;
// after an error that is what it last held. pressed says whether it pressed
// Enter at all. lastEnter is when Enter was last
// pressed, zero if long ago; started is when the session started. The caller
// holds the session's input.
func pressUntilSent(ctx context.Context, c paneClient, instance string, started, lastEnter time.Time, look func(pane string) safesend.Unsent) (held safesend.Unsent, pane string, pressed bool) {
	held = safesend.UnsentUnclear
	presses := sendPresses
	if time.Since(started) < sendYoung {
		presses = sendYoungPresses
	}
	for tries := 0; ; {
		v, err := c.ViewPane(ctx, &pb.ViewPaneRequest{Instance: instance, Escapes: true})
		if err != nil {
			return held, pane, pressed
		}
		pane = v.Content
		held = look(pane)
		if held == safesend.UnsentNone {
			return held, pane, pressed
		}
		if time.Since(lastEnter) >= sendPressWait {
			if tries == presses {
				return held, pane, pressed
			}
			tries++
			lastEnter = time.Now()
			if held == safesend.UnsentExact {
				// A press that fails is one that didn't take.
				pressed = true
				_, _ = c.SendKeys(ctx, &pb.SendKeysRequest{Instance: instance, Keys: []string{"Enter"}})
			}
		}
		if sleepCtx(ctx, sendTurnPoll) != nil {
			return held, pane, pressed
		}
	}
}

// refuseStuck is the refusal for a message, this send's own or an earlier
// one, that Enter won't move out of the input box.
func refuseStuck(sha256, format string, a ...any) error {
	e := AsError(Refuse(safesend.ReasonStuck, format, a...))
	e.StuckSHA256 = sha256
	return e
}

// refuseGone is the refusal for a Resend whose message isn't in the input box
// any more. How it left isn't known: submitted, changed or cleared.
func refuseGone(instance string) error {
	return Refuse(safesend.ReasonGone, "the message is no longer in %s's input box; nothing was pasted", instance)
}
