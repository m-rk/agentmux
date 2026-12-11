package selfupdate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// A candidate check (AMUX-91) is the dry run of an update: the host builds
// a candidate commit and runs the same smoke checks an install would, against
// its real config, without installing anything. The hub asks for one before
// it publishes the commit to the host's ship gate, so a build that would fail
// on the host is caught before it ships instead of by a rollback loop.
//
// The hub's request lands as a file per repo and commit under checks/; the
// pull updater runs requested checks and writes the result back to the same
// file, plus one line in the updater log.

// Check states.
const (
	CheckRequested = "requested" // waiting for the updater to pick it up
	CheckRunning   = "running"   // the updater is building or smoke-checking it
	CheckPass      = "pass"      // the candidate built and passed the smoke check
	CheckFail      = "fail"      // it did not; Detail says why
)

// CheckStale is how long a requested or running check may sit before a new
// request starts it again: the updater that held it has died or hung.
const CheckStale = 30 * time.Minute

// JobLabel is the per-user LaunchAgent that runs the pull updater. The
// gateway kickstarts it when the hub requests a check, so the check need not
// wait for the next 10-minute run.
const JobLabel = "com.m-rk.agentmux.self-update"

// Check is the state of one candidate check.
type Check struct {
	Repo      string    `json:"repo"`
	SHA       string    `json:"sha"`
	State     string    `json:"state"`
	Detail    string    `json:"detail,omitempty"`
	Warnings  []string  `json:"warnings,omitempty"`
	Requested time.Time `json:"requested"`
	Started   time.Time `json:"started,omitempty"`
	Finished  time.Time `json:"finished,omitempty"`
}

// Done reports whether the check has a result.
func (c Check) Done() bool { return c.State == CheckPass || c.State == CheckFail }

// Stale reports whether an unfinished check has been waiting or running
// longer than CheckStale.
func (c Check) Stale(now time.Time) bool {
	if c.Done() {
		return false
	}
	since := c.Requested
	if !c.Started.IsZero() {
		since = c.Started
	}
	return now.Sub(since) > CheckStale
}

// ChecksDir holds one file per requested check.
func ChecksDir(home string) string { return filepath.Join(BaseDir(home), "checks") }

// CheckPath is the state file for repo at sha.
func CheckPath(home, repo, sha string) string {
	return filepath.Join(ChecksDir(home), repo+"@"+sha+".json")
}

// LoadCheck reads the check for repo at sha. ok is false when none was
// requested.
func LoadCheck(home, repo, sha string) (c Check, ok bool, err error) {
	b, err := os.ReadFile(CheckPath(home, repo, sha))
	if os.IsNotExist(err) {
		return Check{}, false, nil
	}
	if err != nil {
		return Check{}, false, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return Check{}, false, fmt.Errorf("%s: %w", CheckPath(home, repo, sha), err)
	}
	return c, true, nil
}

// SaveCheck writes c atomically. Only known repos and full shas are kept.
func SaveCheck(home string, c Check) error {
	if !KnownRepo(c.Repo) || !ValidSHA(c.SHA) {
		return fmt.Errorf("check for %q@%q: want a known repo and a 40-hex sha", c.Repo, c.SHA)
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	path := CheckPath(home, c.Repo, c.SHA)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// PendingChecks lists the checks the updater should run: requested ones,
// and running ones that went stale. Oldest request first.
func PendingChecks(home string, now time.Time) ([]Check, error) {
	entries, err := os.ReadDir(ChecksDir(home))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Check
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		repo, sha, ok := strings.Cut(name, "@")
		if !ok || !KnownRepo(repo) || !ValidSHA(sha) {
			continue
		}
		c, found, err := LoadCheck(home, repo, sha)
		if err != nil || !found {
			continue
		}
		if c.State == CheckRequested || (c.State == CheckRunning && c.Stale(now)) {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Requested.Before(out[j].Requested) })
	return out, nil
}

// CheckedLine is the updater log line for a finished check, on one line.
func CheckedLine(c Check) string {
	if c.State == CheckPass {
		line := fmt.Sprintf("checked %s@%s: pass", c.Repo, c.SHA)
		if n := len(c.Warnings); n > 0 {
			line += fmt.Sprintf(" with %d warning(s): %s", n, strings.Join(c.Warnings, "; "))
		}
		return oneLine(line)
	}
	return oneLine(fmt.Sprintf("check failed %s@%s: %s", c.Repo, c.SHA, c.Detail))
}

func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }), " | ")
}
