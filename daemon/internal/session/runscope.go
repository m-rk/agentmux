package session

import (
	"context"
	"os"
	"os/exec"
)

// scopeCommand wraps a detached run launcher in a transient systemd scope
// on Linux, named for the instance the run belongs to; ok is false where no
// scope can be created (other platforms, no systemd, no manager reachable).
// Replaced in tests.
var scopeCommand = buildScopeCommand

// startRunProcess starts a detached headless-run launcher so the agent
// outlives both this process and whichever service called it. On Linux a
// systemd transient scope puts the run outside the caller's unit cgroup, so
// restarting the sender's service cannot SIGTERM the run (AMUX-163).
// Elsewhere, or when no systemd manager is reachable, it falls back to the
// plain detached start in its own session.
func startRunProcess(ctx context.Context, instance string, cmd *exec.Cmd) (*os.Process, error) {
	if wrapper, ok := scopeCommand(ctx, instance, cmd); ok {
		detachSession(wrapper)
		if err := wrapper.Start(); err == nil {
			return wrapper.Process, nil
		}
	}
	detachSession(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd.Process, nil
}
