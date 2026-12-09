package main

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/gatewayclient"
	"github.com/m-rk/agentmux/daemon/internal/hostsconfig"
	"github.com/m-rk/agentmux/daemon/internal/ops"
)

// slowGateway answers /v1/list after delay with one session named name.
func slowGateway(t *testing.T, delay time.Duration, name string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		json.NewEncoder(w).Encode(gatewayapi.ListResponse{Sessions: []ops.Session{{Name: name, Address: name + "@h"}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestListHostsAsksHostsAtOnceAndKeepsOrder(t *testing.T) {
	const delay = 400 * time.Millisecond
	a := slowGateway(t, delay, "a")
	b := slowGateway(t, delay, "b")
	// A port nothing listens on: the host is up but its gateway is not.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	down := "http://" + l.Addr().String()
	l.Close()

	start := time.Now()
	got := listHosts([]hostsconfig.Host{
		{Name: "a", Gateway: a.URL},
		{Name: "down", Gateway: down},
		{Name: "b", Gateway: b.URL},
	})
	if elapsed := time.Since(start); elapsed >= 2*delay {
		t.Errorf("listHosts took %s; hosts were asked one after another", elapsed)
	}
	if len(got) != 3 || got[0].Host != "a" || got[1].Host != "down" || got[2].Host != "b" {
		t.Fatalf("results not in hosts order: %+v", got)
	}
	for _, i := range []int{0, 2} {
		if !got[i].OK || got[i].Instances != 1 || len(got[i].rows) != 1 || got[i].Error != "" {
			t.Errorf("host %s: %+v", got[i].Host, got[i])
		}
	}
	if got[1].OK || got[1].Error == "" || got[1].Instances != 0 {
		t.Errorf("down host: %+v", got[1])
	}

	rows, errs := flattenResults(got)
	if len(rows) != 2 || rows[0].Name != "a" || rows[1].Name != "b" {
		t.Errorf("rows = %+v", rows)
	}
	if len(errs) != 1 || !strings.HasPrefix(errs[0], "down: ") {
		t.Errorf("errs = %q", errs)
	}

	// The JSON a host result prints carries no rows of its own.
	b2, err := json.Marshal(got[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b2, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"host", "ok", "error", "instances", "elapsed_ms"} {
		if _, ok := m[k]; !ok {
			t.Errorf("host result JSON lacks %q: %s", k, b2)
		}
	}
	if len(m) != 5 {
		t.Errorf("host result JSON has extra keys: %s", b2)
	}
}

// TestGatewayDialGivesUpQuickly dials an address from TEST-NET-1, which no
// host answers: the dial either times out or is refused at once by the
// network, and must not wait for the OS's own connect timeout.
func TestGatewayDialGivesUpQuickly(t *testing.T) {
	if testing.Short() {
		t.Skip("dials the network")
	}
	start := time.Now()
	_, err := gatewayRows(hostsconfig.Host{Name: "gone", Gateway: "http://192.0.2.1:4288"})
	if err == nil {
		t.Fatal("listing an unreachable gateway succeeded")
	}
	if elapsed := time.Since(start); elapsed > gatewayclient.DialTimeout+2*time.Second {
		t.Errorf("unreachable gateway took %s to fail; dial timeout is %s", elapsed, gatewayclient.DialTimeout)
	}
}
