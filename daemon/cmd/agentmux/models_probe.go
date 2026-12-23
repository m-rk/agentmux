package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/hostsconfig"
	"github.com/m-rk/agentmux/daemon/internal/probe"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/session"
	"github.com/m-rk/agentmux/daemon/internal/usagehook"
)

const modelsProbeUsage = "usage: agentmux models probe [-json] [-dry-run] [-host H] [-catalogue PATH]"

// runModelsProbe is `agentmux models probe`: one tiny request to each
// provider tank this host's catalogue lists (for amp, only `amp usage`), saved for `models list`. It
// probes this host only; other hosts run their own and report through
// their gateway.
func runModelsProbe(args []string) {
	fs := flag.NewFlagSet("models probe", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print the rows as JSON")
	dryRun := fs.Bool("dry-run", false, "print the targets this host would probe, and probe nothing")
	host := fs.String("host", "local", "host to probe: only this host (\"local\" or its own name)")
	catPath := fs.String("catalogue", catalogue.DefaultPath(), "model catalogue config path")
	_ = fs.Parse(args)
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, modelsProbeUsage)
		os.Exit(2)
	}
	localName := address.LocalHostName()
	if *host != "local" && *host != localName {
		fmt.Fprintf(os.Stderr, "models probe: %s probes itself (its own timer) and reports through its gateway; run this on the host it checks\n", *host)
		os.Exit(2)
	}
	cfg, err := catalogue.Load(*catPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "models probe: %v\n", err)
		os.Exit(1)
	}
	home := runas.CurrentUserHome()
	hub, herr := probe.LoadHubTargets(probe.HubTargetsPath(home))
	if herr != nil {
		fmt.Fprintf(os.Stderr, "models probe: reading the hub's targets: %v\n", herr)
	}
	targets := probe.HostTargets(cfg, localName, hub.Targets)
	if *dryRun {
		printProbeTargets(os.Stdout, targets, *jsonOut)
		return
	}
	statePath := catalogue.HealthPath(home)
	st, err := catalogue.LoadHealth(statePath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "models probe: reading state: %v\n", err)
		os.Exit(1)
	}
	eventsPath, evErr := usagehook.EventsPath()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	probe.RetireAmpThread(ctx, probe.AmpThreadPath(runas.CurrentUserHome()), probe.ArchiveAmpThread,
		func(line string) { fmt.Fprintln(os.Stderr, "models probe: "+line) })
	opts := probe.Options{
		Try:     probe.Exec(session.ProbeSetup),
		Sleep:   sleepCtx,
		Now:     time.Now,
		Backoff: probe.DefaultBackoff,
		Logged: func(t probe.Target, try int, a probe.Attempt) {
			ev, ok := probe.UsageEvent(t, "local", try, a, time.Now())
			if !ok || evErr != nil {
				return
			}
			if err := usagehook.Append(eventsPath, ev); err != nil {
				fmt.Fprintf(os.Stderr, "models probe: usage line for %s: %v\n", t.Provider, err)
			}
		},
	}
	// Hand every other host in the catalogue its targets before probing
	// here, so a host without a catalogue of its own has them for its
	// next hourly probe even when nobody runs `models list`.
	pushProbeTargets(ctx, cfg, hostsconfig.DefaultPath(), os.Stderr)
	rows := probe.Run(ctx, opts, targets, "local", localName, st.Providers)
	st.Providers = probe.Merge(st.Providers, "local", rows)
	if err := catalogue.SaveHealth(statePath, st); err != nil {
		fmt.Fprintf(os.Stderr, "models probe: saving state: %v\n", err)
		os.Exit(1)
	}
	// Once a day, look for models the catalogue doesn't offer yet; it
	// only writes proposals (AMUX-170).
	discoverDaily(ctx, cfg, os.Stderr)
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"providers": rows})
		return
	}
	if len(rows) == 0 {
		fmt.Println("No providers configured for this host: the catalogue lists none and the hub has sent none.")
		return
	}
	printProviders(rows)
}

// ProbeTargetsDryRun is `models probe -dry-run -json`'s output. The
// self-update smoke check reads it (AMUX-145).
type ProbeTargetsDryRun struct {
	Targets []probe.Target `json:"targets"`
}

func printProbeTargets(w io.Writer, targets []probe.Target, jsonOut bool) {
	if jsonOut {
		if targets == nil {
			targets = []probe.Target{}
		}
		_ = json.NewEncoder(w).Encode(ProbeTargetsDryRun{Targets: targets})
		return
	}
	if len(targets) == 0 {
		fmt.Fprintln(w, "No providers configured for this host: the catalogue lists none and the hub has sent none.")
		return
	}
	for _, t := range targets {
		line := fmt.Sprintf("%s: %s %s", t.Provider, t.Runner, t.Model)
		if t.Effort != "" {
			line += " effort " + t.Effort
		}
		if t.Instance != "" {
			line += " via " + t.Instance
		}
		fmt.Fprintln(w, line)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// printProviders is the plain-text view of probe rows.
func printProviders(rows []catalogue.ProviderHealth) {
	for _, r := range rows {
		status := r.Status
		if r.Status == catalogue.HealthOK {
			status = fmt.Sprintf("ok (%dms)", r.LatencyMS)
		} else if r.Error != "" {
			status += ": " + r.Error
		}
		lastOK := r.LastOKAt
		if lastOK == "" {
			lastOK = "-"
		}
		fmt.Printf("provider\t%s\t%s\t%s\t%s\tlast ok %s\n", r.Provider, r.Model, r.HostLabel, status, lastOK)
	}
}
