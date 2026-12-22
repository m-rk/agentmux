package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// ampContinueThread returns the thread id argv asks to continue, or "" for
// a run that starts a new thread.
func ampContinueThread(argv []string) string {
	if len(argv) >= 3 && argv[0] == "threads" && argv[1] == "continue" {
		return argv[2]
	}
	return ""
}

// lockAmpThread serializes continues to one amp thread across agentmux
// processes: the lock sits beside the thread's shared stream log and is
// held from before the log offset is captured until the launched process
// either prints its init record or exits. A second continue therefore
// waits for the first process's init instead of scanning from an offset
// that predates it and counting the first process's init as its own
// (AMUX-165). The kernel drops the lock if the holder dies.
func lockAmpThread(ctx context.Context, thread, logPath string) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return nil, fmt.Errorf("creating amp run state dir: %w", err)
	}
	f, err := os.OpenFile(logPath+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening amp run lock: %w", err)
	}
	for {
		flockErr := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if flockErr == nil {
			return func() {
				_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if flockErr != unix.EWOULDBLOCK && flockErr != unix.EAGAIN {
			_ = f.Close()
			return nil, fmt.Errorf("locking amp thread %s: %w", thread, flockErr)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("waiting to continue amp thread %s: %w", thread, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
}
