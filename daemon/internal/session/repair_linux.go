package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/runas"
)

// sessionRepair is the health check's root half. When a session's tmux has
// died, it restarts that session's own main unit, so the session comes back
// in the unit it belongs to and stops with it. The check can't start the
// session itself: systemd ends whatever a check started once the check is over.
//
// It runs as root, so it takes a name and nothing else from outside. It looks
// only at whether the registry has that name, never at what the entry says,
// which the session's user can write; the user comes from the unit. tmux is
// asked as that user, and only the system's own tmux.
type sessionRepair struct {
	registryDir string
	// lockPath is one lock for the whole host, so that sessions that died
	// together start one after another. It is in a folder only root can
	// write.
	lockPath string
	// limit bounds everything, within the check's own TimeoutStartSec=90.
	// A restart that isn't over by then carries on without the check.
	limit time.Duration
	// lockWait is how long to wait for a turn. The next check tries again.
	lockWait  time.Duration
	lockPoll  time.Duration
	systemctl func(ctx context.Context, args ...string) ([]byte, error)
	// tmuxAlive reports whether name's tmux server runs, or an error when
	// that can't be told.
	tmuxAlive func(ctx context.Context, runUser, name string) (bool, error)
	logf      func(format string, args ...any)
}

var systemRepair = sessionRepair{
	registryDir: discovery.EnvDir,
	lockPath:    "/run/agentmux-repair.lock",
	limit:       80 * time.Second,
	lockWait:    20 * time.Second,
	lockPoll:    200 * time.Millisecond,
	systemctl: func(ctx context.Context, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "systemctl", args...)
		cmd.WaitDelay = time.Second
		return cmd.CombinedOutput()
	},
	tmuxAlive: tmuxServerAlive,
	logf:      func(format string, args ...any) { fmt.Printf(format+"\n", args...) },
}

// Repair is `agentmux session repair --instance NAME`, which the health check
// runs as root before the check itself. It reports whether the check should go
// on: only when the session's tmux is alive.
func Repair(name string) bool {
	if os.Geteuid() != 0 {
		fmt.Println("session repair is for the health check, which runs it as root")
		return false
	}
	return systemRepair.do(name)
}

func (r sessionRepair) do(name string) bool {
	if !cpuInstanceName.MatchString(name) {
		r.logf("repair: not a session name")
		return false
	}
	if _, err := os.Lstat(filepath.Join(r.registryDir, name+".env")); err != nil {
		r.logf("%s: not repairing: no such session in the registry", name)
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.limit)
	defer cancel()

	alive, repair := r.look(ctx, name)
	if !repair {
		return alive
	}
	unlock, err := r.lock(ctx)
	if err != nil {
		r.logf("%s: tmux is gone; not repairing on this check: %v", name, err)
		return false
	}
	defer unlock()
	// Again: another check, an update or a stop may have come first.
	if alive, repair = r.look(ctx, name); !repair {
		return alive
	}

	// try-restart does nothing to a unit that has stopped since, and
	// job-mode=fail gives way to a stop or start already on its way.
	out, err := r.systemctl(ctx, "--job-mode=fail", "try-restart", mainUnit(name))
	switch {
	case ctx.Err() != nil:
		r.logf("%s: tmux was gone; its restart is still running", name)
	case err != nil:
		r.logf("%s: tmux was gone; the restart failed: %v: %s", name, err, strings.TrimSpace(string(out)))
	default:
		r.logf("%s: tmux was gone; restarted the session", name)
	}
	return false
}

func mainUnit(name string) string { return "agentmux-" + name + ".service" }

// look reports whether the session's tmux is alive and, if not, whether to
// repair it: only while its main unit is active, which is how a session that
// should be up looks, and not during its nightly update. When something can't
// be read it logs that and reports neither.
func (r sessionRepair) look(ctx context.Context, name string) (alive, repair bool) {
	state, runUser, err := r.unit(ctx, mainUnit(name))
	if err == nil && runUser == "" {
		err = errors.New("its unit names no user")
	}
	if err == nil {
		alive, err = r.tmuxAlive(ctx, runUser, name)
	}
	if err == nil && (alive || state != "active") {
		return alive, false
	}
	var update string
	if err == nil {
		update, _, err = r.unit(ctx, "agentmux-"+name+"-update.service")
	}
	if err != nil {
		r.logf("%s: not repairing: can't tell its state: %v", name, err)
		return false, false
	}
	return false, update == "inactive" || update == "failed"
}

// unit reads a unit's state and user. systemd calls a unit that doesn't exist
// inactive.
func (r sessionRepair) unit(ctx context.Context, unit string) (state, runUser string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := r.systemctl(ctx, "show", "--property=ActiveState", "--property=User", unit)
	if err != nil {
		return "", "", fmt.Errorf("reading %s: %w", unit, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		switch k, v, _ := strings.Cut(strings.TrimSpace(line), "="); k {
		case "ActiveState":
			state = v
		case "User":
			runUser = v
		}
	}
	if state == "" {
		return "", "", fmt.Errorf("reading %s: systemd gave no state", unit)
	}
	return state, runUser, nil
}

// lock waits for this check's turn and returns what ends it.
func (r sessionRepair) lock(ctx context.Context) (func(), error) {
	f, err := os.OpenFile(r.lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(r.lockWait); ; {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			f.Close()
			return nil, err
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			f.Close()
			return nil, errors.New("others are being repaired")
		}
		time.Sleep(r.lockPoll)
	}
}

// systemTmux is where a tmux that only root can change may be.
var systemTmux = []string{"/usr/bin/tmux", "/usr/local/bin/tmux", "/bin/tmux"}

func tmuxServerAlive(ctx context.Context, runUser, name string) (bool, error) {
	bin := ""
	for _, p := range systemTmux {
		var st unix.Stat_t
		if unix.Stat(p, &st) == nil && st.Uid == 0 && st.Mode&0o022 == 0 {
			bin = p
			break
		}
	}
	if bin == "" {
		return false, errors.New("no tmux in the system's folders")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// list-sessions never starts a server.
	cmd := runas.CommandContext(ctx, runUser, bin, "-L", tmuxSocket(name), "list-sessions", "-F", "")
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true, nil
	}
	if !tmuxServerGone(string(out)) {
		return false, fmt.Errorf("asking tmux: %w", err)
	}
	// A server whose socket file was removed looks gone from here. Starting
	// the session would then make a second copy.
	if tmuxServerProcess("/proc", tmuxSocket(name)) {
		return false, errors.New("its tmux runs but can't be reached")
	}
	return false, nil
}

// tmuxServerGone goes by tmux's two ways of saying that nothing listens on a
// socket: the file isn't there, or its server has died.
func tmuxServerGone(out string) bool {
	return strings.HasPrefix(out, "no server running on ") ||
		strings.HasPrefix(out, "error connecting to ") && strings.Contains(out, "(No such file or directory)")
}

// tmuxServerProcess reports whether a tmux server started for socket is
// running. A server keeps the arguments of the command that started it.
func tmuxServerProcess(proc, socket string) bool {
	comms, _ := filepath.Glob(filepath.Join(proc, "[0-9]*", "comm"))
	for _, comm := range comms {
		if b, err := os.ReadFile(comm); err != nil || strings.TrimSpace(string(b)) != "tmux: server" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(filepath.Dir(comm), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(string(b), "\x00")
		for i := 1; i < len(args); i++ {
			if args[i-1] == "-L" && args[i] == socket {
				return true
			}
		}
	}
	return false
}
