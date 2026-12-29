//go:build linux

package provision

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

// AMUX-196: the health check leaves a session alone while its update runs.
// The update is a oneshot, so it is "activating" all that time.
func TestHealthCheckSkipsWhileTheUpdateRuns(t *testing.T) {
	const update = "agentmux-probe-update.service"
	bin := t.TempDir()
	fake := "#!/bin/sh\ncase \"$*\" in *" + update + ") echo \"$STATE\" ;; *) echo wrong unit >&2 ;; esac\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	// systemd takes the command between the single quotes as it stands: it
	// may hold no "$", "%" or backslash, which systemd would read first.
	guard := regexp.MustCompile(`(?m)^ExecCondition=/bin/sh -c '([^'$%\\]*)'$`)
	for name, unit := range map[string]string{
		"claude": fmt.Sprintf(claudeCodeTickServiceTemplate, "probe", "s", "alice", "/bin/agentmux", update),
		"other":  fmt.Sprintf(agentmuxTickServiceTemplate, "probe", "alice", "/bin/agentmux", update),
		"amp":    fmt.Sprintf(ampTickServiceTemplate, "probe", "alice", "/bin/agentmux", update),
	} {
		m := guard.FindStringSubmatch(unit)
		if m == nil {
			t.Errorf("%s: no usable guard in:\n%s", name, unit)
			continue
		}
		for state, runs := range map[string]bool{
			"activating": false, "active": false, "deactivating": false,
			"inactive": true, "failed": true, "": true,
		} {
			cmd := exec.Command("/bin/sh", "-c", m[1])
			cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "STATE="+state)
			if got := cmd.Run() == nil; got != runs {
				t.Errorf("%s: with the update %q the check runs = %v, want %v", name, state, got, runs)
			}
		}
	}
}
