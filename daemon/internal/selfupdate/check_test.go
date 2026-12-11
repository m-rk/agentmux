package selfupdate

import (
	"strings"
	"testing"
	"time"
)

func TestPendingChecks(t *testing.T) {
	home := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	for _, ch := range []Check{
		{Repo: "agentmux", SHA: b, State: CheckRequested, Requested: now.Add(-time.Minute)},
		{Repo: "mergentic", SHA: a, State: CheckRequested, Requested: now.Add(-2 * time.Minute)},
		{Repo: "agentmux", SHA: a, State: CheckRunning, Requested: now, Started: now},
		{Repo: "agentmux", SHA: c, State: CheckRunning, Requested: now.Add(-time.Hour), Started: now.Add(-time.Hour)},
		{Repo: "mergentic", SHA: b, State: CheckPass, Requested: now},
	} {
		if err := SaveCheck(home, ch); err != nil {
			t.Fatal(err)
		}
	}
	got, err := PendingChecks(home, now)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, ch := range got {
		names = append(names, ch.Repo+"@"+ch.SHA[:1])
	}
	// Oldest first; a fresh running check is left alone, a stale one is
	// picked up again, and a finished one is never re-run.
	if want := "agentmux@c mergentic@a agentmux@b"; strings.Join(names, " ") != want {
		t.Errorf("pending = %v, want %s", names, want)
	}
}

func TestCheckedLineIsOneLine(t *testing.T) {
	sha := strings.Repeat("a", 40)
	fail := CheckedLine(Check{Repo: "agentmux", SHA: sha, State: CheckFail, Detail: "go vet: exit 1:\n./x.go:1: bad\n./y.go:2: worse"})
	if strings.Contains(fail, "\n") || !strings.HasPrefix(fail, "check failed agentmux@"+sha+": go vet") || !strings.Contains(fail, "worse") {
		t.Errorf("fail line = %q", fail)
	}
	pass := CheckedLine(Check{Repo: "agentmux", SHA: sha, State: CheckPass, Warnings: []string{"template x: no git"}})
	if pass != "checked agentmux@"+sha+": pass with 1 warning(s): template x: no git" {
		t.Errorf("pass line = %q", pass)
	}
}

func TestSaveCheckRefusesBadNames(t *testing.T) {
	if err := SaveCheck(t.TempDir(), Check{Repo: "../x", SHA: strings.Repeat("a", 40)}); err == nil {
		t.Error("unknown repo saved")
	}
}
