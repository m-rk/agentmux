package ops

import (
	"context"
	"os"
	"os/user"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

const (
	// sendTurnGrace is how long a send whose own wait is shorter still waits
	// for something else to finish typing into an idle session. It covers a
	// Remote Control reconnect; a session seen mid-turn refuses at once.
	sendTurnGrace = 15 * time.Second
	sendTurnPoll  = 250 * time.Millisecond
	// sendDraftRecheck is how long unsent text must stay before it is
	// refused as a draft.
	sendDraftRecheck = time.Second
	// sendSettle is how long the input is held after a submit, once the
	// message has left the box, for the turn to show.
	sendSettle = time.Second
)

// sendHome is where an instance's send locks live, given its user's home.
// Tests point it elsewhere.
var sendHome = func(home string) string { return home }

// sendTurn is one send's claim on a session's input. Sends queue in the order
// they arrive, and the one in front takes the session's input lock, which the
// other things that type into it also take, to check the pane and paste. Both
// are file locks that the kernel drops when their holder dies, so they work
// across processes and a crashed sender never holds up the next.
type sendTurn struct {
	home     string
	owner    *user.User // set when running as root for another user
	instance string
	audit    string              // the instance's send audit log
	ticket   *session.SendTicket // nil: not queued
	unlock   func()              // nil: the input is not held
}

func newSendTurn(instance string) (*sendTurn, error) {
	src, _, err := Source(address.Address{Instance: instance})
	if err != nil {
		return nil, err
	}
	t := &sendTurn{home: sendHome(src.Home), instance: instance, audit: auditLog(src.Home)}
	if os.Geteuid() == 0 && src.RunUser != "" {
		if u, err := user.Lookup(src.RunUser); err == nil {
			t.owner = u
		}
	}
	return t, nil
}

// queue joins the session's send queue. The queue only keeps order, so if it
// can't be joined the send goes ahead on the input lock alone.
func (t *sendTurn) queue() {
	t.ticket, _ = session.QueueSend(t.home, t.owner, t.instance)
}

// take reports whether this send now holds the session's input.
func (t *sendTurn) take() (bool, error) {
	if t.unlock != nil {
		return true, nil
	}
	if t.ticket != nil && !t.ticket.First() {
		return false, nil
	}
	unlock, err := session.TryTmuxInputLock(t.home, t.owner, t.instance)
	t.unlock = unlock
	return unlock != nil, err
}

// release gives up the input but keeps the place in the queue.
func (t *sendTurn) release() {
	if t.unlock != nil {
		t.unlock()
		t.unlock = nil
	}
}

// done gives up the input and the place in the queue.
func (t *sendTurn) done() {
	t.release()
	if t.ticket != nil {
		t.ticket.Leave()
		t.ticket = nil
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
