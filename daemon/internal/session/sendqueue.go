package session

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// SendTicket is a place in a session's send queue: a file, named for when its
// sender arrived, that the sender keeps locked. A ticket nobody has locked
// was left by a sender that died, and is skipped and removed.
type SendTicket struct {
	f    *os.File
	path string
}

var ticketSeq atomic.Uint32

// newTicketPrefix marks a ticket that is not locked yet, so not in the queue.
const newTicketPrefix = "new-"

// QueueSend joins the queue of sends waiting to type into name. The queue
// only decides who goes next: TryTmuxInputLock is what keeps two from typing
// at once. owner is as for withTmuxInputLock.
func QueueSend(home string, owner *user.User, name string) (*SendTicket, error) {
	dir := filepath.Join(home, ".agentmux", name, "send-queue")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if owner != nil {
		for _, d := range []string{filepath.Dir(dir), dir} {
			if err := chownTo(d, owner); err != nil {
				return nil, err
			}
		}
	}
	base := fmt.Sprintf("%020d-%d-%d", time.Now().UnixNano(), os.Getpid(), ticketSeq.Add(1))
	tmp := filepath.Join(dir, newTicketPrefix+base)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	t := &SendTicket{f: f, path: filepath.Join(dir, base)}
	// Locked before it is named, so no one can see it in the queue unlocked.
	err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if err == nil {
		err = os.Rename(tmp, t.path)
	}
	if err != nil {
		os.Remove(tmp)
		f.Close()
		return nil, err
	}
	return t, nil
}

// First reports whether no live sender is ahead of this one.
func (t *SendTicket) First() bool {
	dir, own := filepath.Split(t.path)
	entries, err := os.ReadDir(dir) // sorted by name, so by arrival
	if err != nil {
		return true
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), newTicketPrefix) {
			continue
		}
		if e.Name() >= own {
			break
		}
		if ticketHeld(filepath.Join(dir, e.Name())) {
			return false
		}
	}
	return true
}

// ticketHeld reports whether a live sender holds the ticket at path, and
// removes the ticket if none does.
func ticketHeld(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false // gone, or not readable: never wait on it
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		return errors.Is(err, unix.EWOULDBLOCK)
	}
	os.Remove(path)
	return false
}

// Leave gives up the place.
func (t *SendTicket) Leave() {
	os.Remove(t.path)
	t.f.Close()
}
