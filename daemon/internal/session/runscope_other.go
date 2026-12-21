//go:build !linux

package session

import (
	"context"
	"os/exec"
)

// buildScopeCommand has no systemd scope outside Linux; runs keep their
// plain detached launch.
func buildScopeCommand(context.Context, string, *exec.Cmd) (*exec.Cmd, bool) {
	return nil, false
}
