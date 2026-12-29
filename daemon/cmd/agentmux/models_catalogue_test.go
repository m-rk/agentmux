package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/probe"
)

func TestCheckHostsRecordsFailures(t *testing.T) {
	local := func(context.Context, string) (hostCheck, error) {
		return hostCheck{Runners: map[string]bool{"codex": true}}, nil
	}
	remote := func(_ context.Context, h string) (hostCheck, error) {
		if h == "down" {
			return hostCheck{}, errors.New("check failed: unreachable")
		}
		return hostCheck{Runners: map[string]bool{"amp": true}}, nil
	}
	now := time.Unix(0, 0)
	got := checkHosts(context.Background(), []string{"local", "up", "down"}, now, local, remote)
	if len(got) != 3 {
		t.Fatalf("got %d reports", len(got))
	}
	if !got["local"].Runners["codex"] || !got["up"].Runners["amp"] {
		t.Errorf("reports: %+v", got)
	}
	if got["down"].Err != "check failed: unreachable" || got["down"].CheckedAt != now {
		t.Errorf("down: %+v", got["down"])
	}
}

func TestReadUsagePoolsReportsFailureOnTheTank(t *testing.T) {
	cat := catalogue.Catalogue{Usage: []catalogue.UsagePool{{Name: "chatgpt", CapPercent: 50, CapSource: "manual"}, {Name: "claude"}}}
	readUsagePools(context.Background(), &cat, true, func(context.Context) (string, error) { return "", catalogue.ErrUnmasked })
	if cat.Usage[0].Subscription == "" || cat.Usage[1].Subscription != "" {
		t.Errorf("usage: %+v", cat.Usage)
	}
	readUsagePools(context.Background(), &cat, true, func(context.Context) (string, error) { return "present", nil })
	if cat.Usage[0].Subscription != "present" || cat.Usage[0].CapPercent != 50 {
		t.Errorf("usage: %+v", cat.Usage)
	}
	cat.Usage[0].Subscription = ""
	readUsagePools(context.Background(), &cat, false, func(context.Context) (string, error) { return "present", nil })
	if cat.Usage[0].Subscription != "" {
		t.Error("read without amp")
	}
}

// `models list` shows a refused connection as a gateway that isn't running,
// in the offering's reason and its provider row. Other failures keep their
// short reason.
func TestModelsListShowsGatewayNotRunning(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	closed := srv.URL
	srv.Close()
	broken := httptest.NewServer(http.NotFoundHandler())
	defer broken.Close()
	hostsPath := filepath.Join(t.TempDir(), "hosts.yaml")
	yaml := "hosts:\n  - name: box\n    gateway: " + closed + "\n  - name: odd\n    gateway: " + broken.URL + "\n"
	if err := os.WriteFile(hostsPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := catalogue.Config{Offerings: []catalogue.Offering{
		{ID: "c", Runner: catalogue.RunnerClaudeCode, Model: "m", Tier: catalogue.TierHard, Hosts: []string{"box"}},
	}}
	reports := checkHosts(context.Background(), []string{"box", "odd"}, time.Unix(0, 0), nil, gatewayRunnerProbe(hostsPath, cfg))
	want := `check failed: host "box" is up, but its gateway isn't running (connection refused)`
	if got := reports["box"].Err; got != want {
		t.Errorf("box: %q, want %q", got, want)
	}
	if got := reports["odd"].Err; got != "check failed: failed" {
		t.Errorf("odd: %q", got)
	}
	rows := probe.Rows(cfg, reports, "hub")
	if len(rows) != 1 || rows[0].Error != "host "+want {
		t.Errorf("rows = %+v", rows)
	}
}
