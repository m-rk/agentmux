package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/gatewayclient"
	"github.com/m-rk/agentmux/daemon/internal/hostsconfig"
	"github.com/m-rk/agentmux/daemon/internal/ops"
	"github.com/m-rk/agentmux/daemon/internal/probe"
	"github.com/m-rk/agentmux/daemon/internal/runas"
)

// hostCheck is what one host says about itself: its runners and, when it
// reports them, its own provider probe rows (Host "local" there).
type hostCheck struct {
	Runners map[string]bool
	// Probes is nil when the host does not report probes (an older
	// agentmux), empty when it has never probed.
	Probes []catalogue.ProviderHealth
}

// runnerProbe asks one host which runners it has.
type runnerProbe func(ctx context.Context, host string) (hostCheck, error)

// checkHosts probes every host in parallel and returns one report each.
// A failed probe is recorded as an error report, never dropped, so the
// catalogue can say why an offering is unavailable there.
func checkHosts(ctx context.Context, hosts []string, now time.Time, local, remote runnerProbe) map[string]catalogue.HostReport {
	var mu sync.Mutex
	var wg sync.WaitGroup
	out := make(map[string]catalogue.HostReport, len(hosts))
	for _, h := range hosts {
		wg.Add(1)
		go func(h string) {
			defer wg.Done()
			probe := remote
			if h == "local" || h == address.LocalHostName() {
				probe = local
			}
			rep := catalogue.HostReport{CheckedAt: now}
			hc, err := probe(ctx, h)
			if err != nil {
				rep.Err = err.Error()
			} else {
				rep.Runners, rep.Probes = hc.Runners, hc.Probes
			}
			mu.Lock()
			out[h] = rep
			mu.Unlock()
		}(h)
	}
	wg.Wait()
	return out
}

func localRunnerProbe(context.Context, string) (hostCheck, error) {
	st, _ := catalogue.LoadHealth(catalogue.HealthPath(runas.CurrentUserHome()))
	probes := st.Providers
	if probes == nil {
		probes = []catalogue.ProviderHealth{}
	}
	return hostCheck{Runners: catalogue.LocalRunners(), Probes: probes}, nil
}

// gatewayRunnerProbe asks a host's gateway (from hosts.yaml) for its
// runners, handing it the probe targets cat names for it (AMUX-145).
func gatewayRunnerProbe(hostsPath string, cat catalogue.Config) runnerProbe {
	cfg, cfgErr := hostsconfig.Load(hostsPath)
	return func(ctx context.Context, host string) (hostCheck, error) {
		if cfgErr != nil {
			return hostCheck{}, errString("host list unreadable")
		}
		var base string
		for _, h := range cfg.Hosts {
			if h.Name == host {
				base = h.Gateway
			}
		}
		if base == "" {
			return hostCheck{}, errString("host has no gateway in hosts.yaml")
		}
		c := &gatewayclient.Client{BaseURL: base, HTTP: &http.Client{}, Host: host}
		cctx, cancel := context.WithTimeout(ctx, gatewayclient.QueryTimeout)
		defer cancel()
		res, err := c.Runners(cctx, gatewayapi.RunnersRequest{ProbeTargets: probe.ValidTargets(probe.Targets(cat, host))})
		if err != nil {
			var down *gatewayclient.NotRunningError
			if errors.As(err, &down) {
				return hostCheck{}, errString("check failed: " + down.Detail())
			}
			e := ops.AsError(err)
			return hostCheck{}, errString("check failed: " + e.Reason)
		}
		out := map[string]bool{}
		for r, st := range res.Runners {
			out[r] = st.Present
		}
		return hostCheck{Runners: out, Probes: res.Probes}, nil
	}
}

// pushProbeTargets hands every other catalogue host that has targets its
// list through its gateway, in parallel, best effort: a host that cannot be
// reached is one line on w. The hub's hourly probe calls it, so a host
// without a catalogue gets its targets even when nobody runs `models list`.
func pushProbeTargets(ctx context.Context, cat catalogue.Config, hostsPath string, w io.Writer) {
	var hosts []string
	for _, h := range cat.Hosts() {
		if h != "local" && h != address.LocalHostName() && len(probe.ValidTargets(probe.Targets(cat, h))) > 0 {
			hosts = append(hosts, h)
		}
	}
	if len(hosts) == 0 {
		return
	}
	none := func(context.Context, string) (hostCheck, error) { return hostCheck{}, nil }
	reports := checkHosts(ctx, hosts, time.Now(), none, gatewayRunnerProbe(hostsPath, cat))
	for _, h := range hosts {
		if rep := reports[h]; rep.Err != "" {
			fmt.Fprintf(w, "models probe: handing %s its probe targets: %s\n", h, rep.Err)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// readUsagePools fills in what this host can say about a usage pool. Only the
// ChatGPT pool has a live source (Amp's providers list); a failure is
// reported on the pool, never hidden, and nothing from the output is kept.
func readUsagePools(ctx context.Context, cat *catalogue.Catalogue, ampPresent bool, read func(context.Context) (string, error)) {
	if !ampPresent {
		return
	}
	for i := range cat.Usage {
		if cat.Usage[i].Name != catalogue.UsageChatGPT {
			continue
		}
		v, err := read(ctx)
		if err != nil {
			cat.Usage[i].Subscription = "unreadable: " + err.Error()
			continue
		}
		cat.Usage[i].Subscription = v
	}
}
