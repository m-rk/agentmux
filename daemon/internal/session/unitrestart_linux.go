package session

import (
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// unitRestart says how long restartUnit waits after a failed start.
type unitRestart struct {
	systemctl func(args ...string) ([]byte, error)
	// wait bounds the whole wait. It covers one full retry: the units'
	// RestartSec=30 and TimeoutStartSec=90, with some to spare. The update
	// unit has its own, longer limit.
	wait time.Duration
	// settled is how long a unit must stay down before no retry is coming:
	// systemd passes through failed on its way to one.
	settled time.Duration
	poll    time.Duration
}

var systemdRestart = unitRestart{
	systemctl: func(args ...string) ([]byte, error) { return exec.Command("systemctl", args...).CombinedOutput() },
	wait:      3 * time.Minute,
	settled:   10 * time.Second,
	poll:      time.Second,
}

// restartUnit restarts an instance's unit for its update. When the start
// fails, for example by running out of time on a busy host, the unit's own
// Restart=on-failure tries again; the update then waits for that and goes by
// how it ended, so a session that is back isn't reported as failed. A unit
// that stays down, or isn't up when the wait ends, is an error.
var restartUnit = systemdRestart.do

func (r unitRestart) do(unit string) error {
	out, err := r.systemctl("restart", unit)
	if err == nil {
		return nil
	}
	first := fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	fmt.Printf("%s: the start failed; waiting for systemd's own retry\n", unit)
	began := time.Now()
	var down time.Time
	for {
		state, _ := r.systemctl("show", "--property=ActiveState", "--value", unit)
		switch s := strings.TrimSpace(string(state)); s {
		case "active":
			fmt.Printf("%s: up again after %s, on systemd's own retry\n", unit, time.Since(began).Round(time.Second))
			return nil
		case "failed", "inactive":
			if down.IsZero() {
				down = time.Now()
			}
			if time.Since(down) >= r.settled {
				return fmt.Errorf("the start failed and systemd isn't retrying (%s): %w", s, first)
			}
		default:
			down = time.Time{}
		}
		if time.Since(began) >= r.wait {
			return fmt.Errorf("the start failed and the session wasn't back %s later: %w", r.wait, first)
		}
		time.Sleep(r.poll)
	}
}
