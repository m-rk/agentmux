package session

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// AMUX-194: an update whose first start fails goes by how systemd's own
// retry ends.
func TestRestartUnitWaitsForSystemdsRetry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		restartErr error
		states     []string // one per look; the last one repeats
		want       string   // "" means the update succeeds
	}{
		{name: "starts first time"},
		{name: "back on the retry", restartErr: errors.New("exit status 1"),
			states: []string{"failed", "activating", "activating", "active"}},
		{name: "back on the second retry", restartErr: errors.New("exit status 1"),
			states: []string{"activating", "failed", "activating", "inactive", "activating", "active"}},
		{name: "no retry", restartErr: errors.New("exit status 1"),
			states: []string{"activating", "failed"}, want: "isn't retrying (failed)"},
		{name: "never back", restartErr: errors.New("exit status 1"),
			states: []string{"activating"}, want: "wasn't back"},
		{name: "state can't be read", restartErr: errors.New("exit status 1"),
			states: []string{""}, want: "wasn't back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			looks := 0
			r := unitRestart{wait: 300 * time.Millisecond, settled: 60 * time.Millisecond, poll: 5 * time.Millisecond}
			r.systemctl = func(args ...string) ([]byte, error) {
				if args[len(args)-1] != "agentmux-example.service" {
					t.Errorf("systemctl %v", args)
				}
				if args[0] == "restart" {
					return []byte("job failed\n"), tc.restartErr
				}
				looks++
				return []byte(tc.states[min(looks, len(tc.states))-1] + "\n"), nil
			}
			err := r.do("agentmux-example.service")
			if tc.want == "" {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !errors.Is(err, tc.restartErr) {
				t.Fatalf("err = %v, want %q with the first failure", err, tc.want)
			}
		})
	}
}
