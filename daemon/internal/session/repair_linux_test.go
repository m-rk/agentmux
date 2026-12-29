package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// repairHost is a made-up host with one session, "probe".
type repairHost struct {
	mu       sync.Mutex
	state    string // the main unit's
	update   string // the update unit's
	user     string
	alive    bool
	tmuxErr  error
	showErr  error
	startErr error
	hang     bool   // the restart outlasts the check
	onLook   func() // runs after the first look at tmux
	looks    int
	restarts int
	running  int
	most     int // the most restarts at one time
	log      []string
}

func (h *repairHost) repair(t *testing.T) sessionRepair {
	dir := t.TempDir()
	// What the entry says must not matter: the session's user can write it.
	if err := os.WriteFile(filepath.Join(dir, "probe.env"), []byte("AGENTMUX_RUN_USER=root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return sessionRepair{
		registryDir: dir, lockPath: filepath.Join(dir, "lock"),
		limit: 5 * time.Second, lockWait: 3 * time.Second, lockPoll: time.Millisecond,
		systemctl: func(ctx context.Context, args ...string) ([]byte, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if args[0] == "show" {
				if h.showErr != nil {
					return nil, h.showErr
				}
				state := h.state
				if args[len(args)-1] == "agentmux-probe-update.service" {
					state = h.update
				}
				return []byte("User=" + h.user + "\nActiveState=" + state + "\n"), nil
			}
			if !slices.Equal(args, []string{"--job-mode=fail", "try-restart", "agentmux-probe.service"}) {
				t.Errorf("systemctl %v", args)
			}
			h.restarts++
			h.running++
			h.most = max(h.most, h.running)
			h.mu.Unlock()
			if h.hang {
				<-ctx.Done()
			} else {
				time.Sleep(20 * time.Millisecond)
			}
			h.mu.Lock()
			h.running--
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			h.alive = h.startErr == nil
			return []byte("job failed"), h.startErr
		},
		tmuxAlive: func(_ context.Context, runUser, name string) (bool, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if runUser != "alice" || name != "probe" {
				t.Errorf("asked tmux as %q for %q", runUser, name)
			}
			alive, err := h.alive, h.tmuxErr
			if h.looks++; h.looks == 1 && h.onLook != nil {
				h.onLook()
			}
			return alive, err
		},
		logf: func(format string, args ...any) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.log = append(h.log, fmt.Sprintf(format, args...))
		},
	}
}

// AMUX-197: the health check brings a session back when its tmux has died,
// and leaves every other session as it is.
func TestRepair(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		what     string
		name     string // "" means probe
		set      func(h *repairHost)
		goOn     bool
		restarts int
		log      string // "" means nothing is logged
	}{
		{what: "dead", restarts: 1, log: "probe: tmux was gone; restarted the session"},
		{what: "alive", set: func(h *repairHost) { h.alive = true }, goOn: true},
		{what: "alive in its update", set: func(h *repairHost) { h.alive, h.update = true, "activating" }, goOn: true},
		{what: "stopped", set: func(h *repairHost) { h.state = "inactive" }},
		{what: "being stopped", set: func(h *repairHost) { h.state = "deactivating" }},
		{what: "being started", set: func(h *repairHost) { h.state = "activating" }},
		{what: "waiting for systemd's own retry", set: func(h *repairHost) { h.state = "failed" }},
		{what: "being updated", set: func(h *repairHost) { h.update = "activating" }},
		{what: "last update failed", set: func(h *repairHost) { h.update = "failed" }, restarts: 1, log: "restarted the session"},
		{what: "back while waiting", set: func(h *repairHost) { h.onLook = func() { h.alive = true } }, goOn: true},
		{what: "stopped while waiting", set: func(h *repairHost) { h.onLook = func() { h.state = "deactivating" } }},
		{what: "update began while waiting", set: func(h *repairHost) { h.onLook = func() { h.update = "activating" } }},
		{what: "tmux can't be asked", set: func(h *repairHost) { h.tmuxErr = boom }, log: "probe: not repairing: can't tell its state: boom"},
		{what: "systemd can't be asked", set: func(h *repairHost) { h.showErr = boom }, log: "can't tell its state"},
		{what: "no state", set: func(h *repairHost) { h.state = "" }, log: "can't tell its state"},
		{what: "no update state", set: func(h *repairHost) { h.update = "" }, log: "can't tell its state"},
		{what: "no user", set: func(h *repairHost) { h.user = "" }, log: "can't tell its state"},
		{what: "start fails", set: func(h *repairHost) { h.startErr = boom }, restarts: 1, log: "the restart failed: boom"},
		{what: "not registered", name: "other", log: "other: not repairing: no such session"},
		{what: "a path", name: "../probe", log: "not a session name"},
		{what: "an option", name: "-probe", log: "not a session name"},
	} {
		t.Run(tc.what, func(t *testing.T) {
			h := &repairHost{state: "active", update: "inactive", user: "alice"}
			if tc.set != nil {
				tc.set(h)
			}
			name := tc.name
			if name == "" {
				name = "probe"
			}
			if got := h.repair(t).do(name); got != tc.goOn {
				t.Errorf("the check goes on = %v, want %v", got, tc.goOn)
			}
			if h.restarts != tc.restarts {
				t.Errorf("%d restarts, want %d", h.restarts, tc.restarts)
			}
			if tc.log == "" && len(h.log) > 0 || tc.log != "" && (len(h.log) != 1 || !strings.Contains(h.log[0], tc.log)) {
				t.Errorf("log = %q, want one line with %q", h.log, tc.log)
			}
		})
	}
}

func TestRepairsTakeTurns(t *testing.T) {
	h := &repairHost{state: "active", update: "inactive", user: "alice", startErr: errors.New("boom")}
	r := h.repair(t)
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() { r.do("probe") })
	}
	wg.Wait()
	if h.restarts != 6 || h.most != 1 {
		t.Errorf("%d restarts, at most %d at once; want 6, one at a time", h.restarts, h.most)
	}
}

func TestRepairGivesUpItsWaitInTime(t *testing.T) {
	h := &repairHost{state: "active", update: "inactive", user: "alice", hang: true}
	r := h.repair(t)
	r.limit = 600 * time.Millisecond
	first := make(chan struct{})
	go func() { r.do("probe"); close(first) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		h.mu.Lock()
		started := h.running == 1
		h.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first repair never started")
		}
	}
	second := r
	second.lockWait = 30 * time.Millisecond
	if second.do("probe") {
		t.Error("the check went on without a session")
	}
	<-first
	if h.restarts != 1 {
		t.Errorf("%d restarts, want 1", h.restarts)
	}
	log := strings.Join(h.log, "\n")
	for _, want := range []string{"others are being repaired", "its restart is still running"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	if systemRepair.lockWait+30*time.Second > systemRepair.limit || systemRepair.limit >= 90*time.Second {
		t.Error("the repair's limits don't fit in the check's 90 seconds")
	}
}

func TestTmuxServerGone(t *testing.T) {
	for out, want := range map[string]bool{
		"no server running on /tmp/tmux-1/x\n":                            true,
		"error connecting to /tmp/tmux-1/x (No such file or directory)\n": true,
		"error connecting to /tmp/tmux-1/x (Permission denied)\n":         false,
		"lost server\n": false,
		"":              false,
	} {
		if got := tmuxServerGone(out); got != want {
			t.Errorf("%q: gone = %v, want %v", out, got, want)
		}
	}
}

// A server whose socket file is gone must be noticed, so no second copy starts.
func TestTmuxServerProcess(t *testing.T) {
	proc := t.TempDir()
	for pid, p := range map[string][2]string{
		"11": {"tmux: server\n", "tmux\x00-L\x00agentmux-probe\x00new-session\x00"},
		"12": {"tmux: client\n", "tmux\x00-L\x00agentmux-client\x00attach\x00"},
		"13": {"sh\n", "sh\x00-L\x00agentmux-shell\x00"},
	} {
		if err := os.Mkdir(filepath.Join(proc, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		for i, file := range []string{"comm", "cmdline"} {
			if err := os.WriteFile(filepath.Join(proc, pid, file), []byte(p[i]), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	for socket, want := range map[string]bool{"agentmux-probe": true, "agentmux-prob": false, "agentmux-client": false, "agentmux-shell": false} {
		if got := tmuxServerProcess(proc, socket); got != want {
			t.Errorf("%s: %v, want %v", socket, got, want)
		}
	}
}
