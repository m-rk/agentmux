package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/selfupdate"
)

func (f *fakeBackend) SelfUpdateCheck(_ context.Context, commits map[string]string) (map[string]gatewayapi.SelfUpdateCheckResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.checkReqs = append(f.checkReqs, commits)
	return f.checks, nil
}

const checkSHA = "2fe1a235a6f68f54bafcdcf2479e85c97b47a32e"

// A hub that may publish may also check first: ship-publish allows the
// check, so adding it needs no policy change. Without either it is refused.
func TestSelfUpdateCheckGrants(t *testing.T) {
	body := `{"commits":{"agentmux":"` + checkSHA + `"}}`
	for _, tc := range []struct {
		grant string
		code  int
	}{
		{gatewayapi.OpSelfUpdateCheck, 200},
		{gatewayapi.OpShipPublish, 200},
		{gatewayapi.OpVersions, 403},
	} {
		h := newHarness(t, all(tc.grant))
		h.backend.checks = map[string]gatewayapi.SelfUpdateCheckResult{"agentmux": {SHA: checkSHA, State: selfupdate.CheckPass}}
		rec := h.post(gatewayapi.OpSelfUpdateCheck, body)
		if rec.Code != tc.code {
			t.Errorf("grant %s: %d %s", tc.grant, rec.Code, rec.Body)
			continue
		}
		if tc.code != 200 {
			continue
		}
		var res gatewayapi.SelfUpdateCheckResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if res.Host != "hostA" || res.Checks["agentmux"].State != selfupdate.CheckPass {
			t.Errorf("grant %s: reply %+v", tc.grant, res)
		}
	}
}

func TestSelfUpdateCheckRequestsOnceAndStartsTheUpdater(t *testing.T) {
	home := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	starts := 0
	start := func() { starts++ }
	commits := map[string]string{"agentmux": checkSHA}

	got, err := SelfUpdateCheck(home, commits, now, start)
	if err != nil {
		t.Fatal(err)
	}
	if got["agentmux"].State != selfupdate.CheckRequested || got["agentmux"].SHA != checkSHA || starts != 1 {
		t.Fatalf("first request = %+v, starts %d", got, starts)
	}
	pending, err := selfupdate.PendingChecks(home, now)
	if err != nil || len(pending) != 1 || pending[0].Repo != "agentmux" {
		t.Fatalf("pending = %+v, %v", pending, err)
	}

	// The updater picks it up: polling reports running without asking again.
	c := pending[0]
	c.State, c.Started = selfupdate.CheckRunning, now.Add(time.Minute)
	if err := selfupdate.SaveCheck(home, c); err != nil {
		t.Fatal(err)
	}
	got, _ = SelfUpdateCheck(home, commits, now.Add(2*time.Minute), start)
	if got["agentmux"].State != selfupdate.CheckRunning || starts != 1 {
		t.Fatalf("while running = %+v, starts %d", got, starts)
	}

	// A finished check is reported as is, however old.
	c.State, c.Detail, c.Finished = selfupdate.CheckFail, "smoke: daemon list: refused", now.Add(3*time.Minute)
	if err := selfupdate.SaveCheck(home, c); err != nil {
		t.Fatal(err)
	}
	got, _ = SelfUpdateCheck(home, commits, now.Add(48*time.Hour), start)
	if got["agentmux"].State != selfupdate.CheckFail || !strings.Contains(got["agentmux"].Detail, "refused") || starts != 1 {
		t.Fatalf("finished = %+v, starts %d", got, starts)
	}
}

// A check whose updater died is asked for again.
func TestSelfUpdateCheckRestartsAStaleCheck(t *testing.T) {
	home := t.TempDir()
	now := time.Unix(1_700_000_000, 0)
	c := selfupdate.Check{Repo: "agentmux", SHA: checkSHA, State: selfupdate.CheckRunning, Requested: now, Started: now}
	if err := selfupdate.SaveCheck(home, c); err != nil {
		t.Fatal(err)
	}
	starts := 0
	got, err := SelfUpdateCheck(home, map[string]string{"agentmux": checkSHA}, now.Add(selfupdate.CheckStale+time.Minute), func() { starts++ })
	if err != nil {
		t.Fatal(err)
	}
	if got["agentmux"].State != selfupdate.CheckRequested || starts != 1 {
		t.Fatalf("stale check = %+v, starts %d", got, starts)
	}
}

func TestSelfUpdateCheckRefusesBadCommits(t *testing.T) {
	home := t.TempDir()
	for _, commits := range []map[string]string{
		nil,
		{"agentmux": "abc123"},
		{"other": checkSHA},
	} {
		if _, err := SelfUpdateCheck(home, commits, time.Now(), nil); err == nil {
			t.Errorf("%v accepted", commits)
		}
	}
}
