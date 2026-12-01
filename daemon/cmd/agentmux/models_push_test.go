package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
)

// The hub hands each catalogue host its probe targets through that host's
// gateway, so a host with no catalogue of its own still probes (AMUX-145).
func TestPushProbeTargetsSendsEachHostItsOwn(t *testing.T) {
	var mu sync.Mutex
	got := map[string]gatewayapi.RunnersRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req gatewayapi.RunnersRequest
		if r.URL.Path != gatewayapi.Path(gatewayapi.OpRunners) || json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		mu.Lock()
		got[r.Host] = req
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(gatewayapi.RunnersResponse{Host: "box", Runners: map[string]gatewayapi.RunnerStatus{}, Probes: nil})
	}))
	defer srv.Close()

	hostsPath := filepath.Join(t.TempDir(), "hosts.yaml")
	yaml := "hosts:\n  - name: box\n    gateway: " + srv.URL + "\n  - name: offline\n    gateway: http://127.0.0.1:1\n"
	if err := os.WriteFile(hostsPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := catalogue.Config{Offerings: []catalogue.Offering{
		{ID: "c", Runner: catalogue.RunnerClaudeCode, Model: "m", Tier: catalogue.TierHard, Hosts: []string{"local", "box", "offline"}},
		{ID: "a", Runner: catalogue.RunnerAmp, Mode: "local-only", Tier: catalogue.TierEasy, Hosts: []string{"local"}},
		{ID: "k", Runner: catalogue.RunnerKilo, Model: "prov/m", Instances: []string{"box-kilo"}, Tier: catalogue.TierEasy, Hosts: []string{"box"}},
		{ID: "n", Runner: catalogue.RunnerAmp, Mode: "m", Tier: catalogue.TierEasy, Hosts: []string{"no-gateway"}},
	}}
	var errs bytes.Buffer
	pushProbeTargets(context.Background(), cfg, hostsPath, &errs)

	if len(got) != 1 {
		t.Fatalf("requests = %+v, want one to box", got)
	}
	for _, req := range got {
		if len(req.ProbeTargets) != 2 || req.ProbeTargets[0].Provider != "claude" || req.ProbeTargets[1].Provider != "prov" || req.ProbeTargets[1].Instance != "box-kilo" {
			t.Errorf("box got %+v, want its claude and prov targets only", req.ProbeTargets)
		}
	}
	out := errs.String()
	if want := "models probe: handing offline its probe targets: check failed: host \"offline\" is up, but its gateway isn't running (connection refused)\n"; !strings.Contains(out, want) {
		t.Errorf("stderr = %q, want %q", out, want)
	}
	if !strings.Contains(out, "handing offline") || !strings.Contains(out, "handing no-gateway") || strings.Contains(out, "handing box") {
		t.Errorf("stderr = %q, want one line each for the unreachable hosts", out)
	}
}
