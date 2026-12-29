package session

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/usagehook"
)

// Amp's completed-turn usage (docs/completed-turn-usage.md). The run launcher
// starts UsageHookAmp in the background once amp has exited. It queues the
// run's thread and exports it; a failed export is retried once, by a later
// tick, and then left out. In a live session the plugin in package ampplugin
// queues each turn as it ends, and the next tick exports it.

// ampTurnsEnv names the instance to that plugin. It is its own variable, not
// AGENTMUX_INSTANCE_NAME, which would change what other agentmux commands do
// when run inside the session.
const ampTurnsEnv = "AGENTMUX_AMP_TURNS"

const (
	ampExportTimeout = 2 * time.Minute  // one export after a run
	ampExportWait    = 10 * time.Minute // for another export on this host
	ampRetryAfter    = 4 * time.Minute  // the tick runs every five
	ampRetryTimeout  = 45 * time.Second // all of one tick's exports
	ampMaxTries      = 2
)

// ampExportLockPath is shared by every user on the host, so that only one
// export runs at a time. It is fixed rather than os.TempDir(), which is per
// user on macOS. Replaced in tests.
var ampExportLockPath = "/tmp/agentmux-amp-export.lock"

// ampExportThread runs `amp threads export`, which reads the thread from Amp
// and runs no model. It starts in the home directory because a finished
// task's worktree may already be gone. Replaced in tests.
var ampExportThread = func(ctx context.Context, instance, thread string) ([]byte, error) {
	envFile := ""
	if opEnvFileExists(instance) {
		envFile = opEnvFilePath(instance)
	}
	cmd, err := ampRunCommandFor(ctx, instance, envFile, []string{"threads", "export", thread})
	if err != nil {
		return nil, err
	}
	if home, err := usageHookHome(); err == nil {
		cmd.Dir = home
	}
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, errors.New("timed out")
	}
	return out, err // an exit error prints its status only, never amp's words
}

// UsageHookAmp is `agentmux usage-hook amp --instance NAME --offset N
// --since TIME`, with the run's stream log on stdin (the launcher's own read
// handle, which survives the log's rename to its thread name).
func UsageHookAmp(instance string, offset int64, since time.Time, log *os.File) {
	if err := queueAmpRun(instance, offset, since, log); err != nil {
		usageHookFail("amp", instance, err)
		return
	}
	drainAmpUsage(ampExportWait, 0)
}

func queueAmpRun(instance string, offset int64, since time.Time, log *os.File) error {
	until := time.Now().UTC()
	thread, err := ampRunThread(log, offset)
	if err != nil {
		return err
	}
	if thread == "" {
		return nil // amp never started a turn
	}
	home, err := usageHookHome()
	if err != nil {
		return err
	}
	fields, _ := registry(instance)
	return usagehook.QueueAmp(filepath.Join(home, usagehook.AmpPendingDir), usagehook.AmpPending{
		Thread: thread, Instance: instance, Identity: usagehook.IdentityFrom(instance, fields, "", ""), Since: since, Until: until,
	})
}

// ampRunThread is the thread named by the first init record after offset.
func ampRunThread(log *os.File, offset int64) (string, error) {
	info, err := log.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("amp run log is not a regular file")
	}
	r := bufio.NewReader(io.NewSectionReader(log, offset, info.Size()-offset))
	for {
		line, err := r.ReadBytes('\n')
		var rec struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			Session string `json:"session_id"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.Type == "system" && rec.Subtype == "init" {
			return rec.Session, nil
		}
		if err != nil {
			return "", nil
		}
	}
}

// tickAmpUsage is the tick's part. It never waits for another export.
func tickAmpUsage() { drainAmpUsage(0, ampRetryTimeout) }

// drainAmpUsage exports each thread that is due and records its turns. wait
// is how long to wait for another export on this host; what isn't reached
// stays queued for a later tick. budget bounds the whole call, 0 for none.
func drainAmpUsage(wait, budget time.Duration) {
	home, err := usageHookHome()
	if err != nil {
		return
	}
	dir := filepath.Join(home, usagehook.AmpPendingDir)
	if len(usagehook.DueAmp(dir, time.Now())) == 0 {
		return
	}
	unlock, ok := lockAmpExport(wait)
	if !ok {
		return
	}
	defer unlock()
	ctx, cancel := context.Background(), context.CancelFunc(func() {})
	if budget > 0 {
		ctx, cancel = context.WithTimeout(ctx, budget)
	}
	defer cancel()
	// Read again now that the lock is held: another process may have done
	// some of these while this one waited.
	for _, runs := range usagehook.DueAmp(dir, time.Now()) {
		if ctx.Err() != nil {
			return
		}
		recordAmpThread(ctx, home, runs)
	}
}

// recordAmpThread makes one export and records the runs it answers for.
func recordAmpThread(ctx context.Context, home string, runs []usagehook.AmpPending) {
	thread, instance := runs[0].Thread, runs[len(runs)-1].Instance
	for i := range runs {
		if runs[i].Identity.Instance == "" {
			fields, _ := registry(runs[i].Instance)
			runs[i].Identity = usagehook.IdentityFrom(runs[i].Instance, fields, "", "")
		}
		if err := runs[i].Tried(time.Now().Add(ampRetryAfter)); err != nil {
			usageHookFail("amp", instance, err)
			return
		}
	}
	err := func() error {
		ctx, cancel := context.WithTimeout(ctx, ampExportTimeout)
		defer cancel()
		out, err := ampExportThread(ctx, instance, thread)
		if err != nil {
			return fmt.Errorf("exporting the thread: %w", err)
		}
		th, err := usagehook.ParseAmpExport(out)
		if err != nil {
			return err
		}
		cursors := filepath.Join(home, usagehook.CursorDir)
		last := usagehook.AmpLast(cursors, thread)
		events, newest := usagehook.AmpEvents(th, runs, last)
		for _, e := range events {
			if err := usageHookAppend(e); err != nil {
				return err
			}
		}
		if newest.After(last) {
			return usagehook.SetAmpLast(cursors, thread, newest)
		}
		return nil
	}()
	for _, r := range runs {
		switch {
		case err == nil:
			_ = r.Remove()
		case r.Tries >= ampMaxTries:
			_ = r.Remove()
			usageHookFail("amp", r.Instance, fmt.Errorf("%w; tried twice, turn left out", err))
		default:
			usageHookFail("amp", r.Instance, fmt.Errorf("%w; will try once more", err))
		}
	}
}

// lockAmpExport takes the host-wide export lock, waiting up to wait. The file
// is opened read-only, which is enough to lock it, so users can share it.
func lockAmpExport(wait time.Duration) (unlock func(), ok bool) {
	fd, err := syscall.Open(ampExportLockPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if errors.Is(err, syscall.ENOENT) {
		fd, err = syscall.Open(ampExportLockPath, syscall.O_RDONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o644)
		if errors.Is(err, syscall.EEXIST) {
			fd, err = syscall.Open(ampExportLockPath, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		}
	}
	if err != nil {
		return nil, false
	}
	deadline := time.Now().Add(wait)
	for {
		if syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) == nil {
			return func() { _ = syscall.Close(fd) }, true
		}
		if !time.Now().Before(deadline) {
			_ = syscall.Close(fd)
			return nil, false
		}
		time.Sleep(time.Second)
	}
}
