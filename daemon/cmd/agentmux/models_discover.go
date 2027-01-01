package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/discover"
	"github.com/m-rk/agentmux/daemon/internal/probe"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/session"
	"github.com/m-rk/agentmux/daemon/internal/usagehook"
)

const modelsDiscoverUsage = "usage: agentmux models discover [-json] [-dry-run] [-catalogue PATH] [-proposals PATH]\n       agentmux models accept [-catalogue PATH] [-proposals PATH] [-dry-run] all|ID..."

// runModelsDiscover is `agentmux models discover`: ask each installed
// runner what it offers, test each new model with one tiny run, and write
// proposals for `models accept`. It never edits the catalogue.
func runModelsDiscover(args []string) {
	fs := flag.NewFlagSet("models discover", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print the report as JSON")
	catPath := fs.String("catalogue", catalogue.DefaultPath(), "model catalogue config path")
	repPath := fs.String("proposals", discover.ReportPath(runas.CurrentUserHome()), "where the proposals are written")
	dryRun := fs.Bool("dry-run", false, "list what would be checked and run none of it: only listing commands run, and nothing is saved")
	_ = fs.Parse(args)
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, modelsDiscoverUsage)
		os.Exit(2)
	}
	cfg, err := catalogue.Load(*catPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "models discover: %v\n", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *dryRun {
		rep := discoverDry(ctx, cfg, *repPath)
		if *jsonOut {
			_ = json.NewEncoder(os.Stdout).Encode(rep)
			return
		}
		printDryRun(os.Stdout, rep)
		return
	}
	rep, err := discoverAndSave(ctx, cfg, *repPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "models discover: %v\n", err)
		os.Exit(1)
	}
	if *jsonOut {
		_ = json.NewEncoder(os.Stdout).Encode(rep)
		return
	}
	printDiscoverReport(os.Stdout, rep)
}

// discoverAndSave runs discovery and keeps its report for `models accept`.
func discoverAndSave(ctx context.Context, cfg catalogue.Config, path string) (discover.Report, error) {
	prev, _ := discover.LoadReport(path)
	env := discoverEnv()
	rep := discover.Run(ctx, env, cfg, prev)
	// Provider-first: every model of every signed-in provider (AMUX-171).
	home := runas.CurrentUserHome()
	testsPath := catalogue.ModelTestsPath(home)
	st := discover.LoadTestState(testsPath)
	health, _ := catalogue.LoadHealth(catalogue.HealthPath(home))
	amp := &discover.AmpChecker{Output: func(ctx context.Context, args ...string) ([]byte, error) {
		return runnerOutput(ctx, catalogue.RunnerAmp, args...)
	}}
	rep.ModelProposals = discover.RunModels(ctx, discover.ModelEnv{
		Env: env, AmpCheck: amp.Check, Health: health.Providers,
		Pause: func(ctx context.Context) { sleepCtx(ctx, 2*time.Second) },
	}, cfg, &st, &rep)
	amp.Close(context.Background())
	if err := discover.SaveTestState(testsPath, st); err != nil {
		rep.Errors = append(rep.Errors, "saving model tests: "+err.Error())
	}
	if err := discover.SaveReport(path, rep); err != nil {
		return rep, fmt.Errorf("saving proposals: %w", err)
	}
	return rep, nil
}

// discoverDry is discovery with every model run replaced by a line in
// WouldCheck (AMUX-172): only listing commands run (model lists and
// Amp's connection list, none of which uses a model), and neither the
// report nor the test state is saved.
func discoverDry(ctx context.Context, cfg catalogue.Config, path string) discover.Report {
	prev, _ := discover.LoadReport(path)
	home := runas.CurrentUserHome()
	st := discover.LoadTestState(catalogue.ModelTestsPath(home))
	health, _ := catalogue.LoadHealth(catalogue.HealthPath(home))
	return discover.DryRun(ctx, discoverEnv(), cfg, prev, st, health.Providers)
}

func printDryRun(w io.Writer, rep discover.Report) {
	fmt.Fprintln(w, "Dry run: nothing was run or saved.")
	if len(rep.WouldCheck) == 0 {
		fmt.Fprintln(w, "Would check nothing.")
	} else {
		fmt.Fprintf(w, "Would check %d, one at a time:\n", len(rep.WouldCheck))
		for _, c := range rep.WouldCheck {
			fmt.Fprintln(w, "  "+c)
		}
		fmt.Fprintln(w, "  (The Claude search steps after its first depend on its answers, so they are not listed.)")
	}
	fmt.Fprintf(w, "Amp: %d model(s) served by a connected provider; %d served only by Amp itself, left out unchecked.\n", rep.AmpServed, rep.AmpLeftOut)
	for _, s := range rep.Seen {
		if s.Runner == catalogue.RunnerAmp && strings.HasPrefix(s.Why, "skipped:") {
			fmt.Fprintf(w, "  skipped %s: %s\n", s.Model, strings.TrimPrefix(s.Why, "skipped: "))
		}
	}
	for _, p := range rep.Payers {
		fmt.Fprintln(w, "  who pays: "+p)
	}
	for _, e := range rep.Errors {
		fmt.Fprintln(w, "  error: "+e)
	}
}

// discoverDaily runs discovery from the hourly probe once a day, on a host
// whose catalogue lists entries (the one an operator edits). Failures are
// logged; they never fail the probe.
func discoverDaily(ctx context.Context, cfg catalogue.Config, log io.Writer) {
	path := discover.ReportPath(runas.CurrentUserHome())
	if len(cfg.Offerings) == 0 || !discover.Due(path, time.Now()) {
		return
	}
	rep, err := discoverAndSave(ctx, cfg, path)
	if err != nil {
		fmt.Fprintf(log, "models probe: model discovery: %v\n", err)
		return
	}
	if n := len(rep.Proposals); n > 0 {
		fmt.Fprintf(log, "models probe: model discovery proposes %d catalogue change(s); see `agentmux models discover` or accept with `agentmux models accept`\n", n)
	} else if n := len(rep.ModelProposals); n > 0 {
		fmt.Fprintf(log, "models probe: model discovery proposes %d provider batch(es); accept with `agentmux models accept models:<provider>`\n", n)
	}
}

func discoverEnv() discover.Env {
	try := probe.Exec(session.ProbeSetup)
	eventsPath, evErr := usagehook.EventsPath()
	return discover.Env{
		Installed: func(r string) bool { return catalogue.LocalRunners()[r] },
		Output:    runnerOutput,
		Try: func(ctx context.Context, t probe.Target) probe.Attempt {
			a := try(ctx, t)
			if ev, ok := probe.UsageEvent(t, "local", 1, a, time.Now()); ok && evErr == nil {
				_ = usagehook.Append(eventsPath, ev)
			}
			return a
		},
		Versions: discover.Versions(runnerOutput, &http.Client{Timeout: 20 * time.Second}),
		Now:      time.Now,
	}
}

// runnerOutput runs a runner's listing command (no model use) in an empty
// directory and returns its stdout.
func runnerOutput(ctx context.Context, runner string, args ...string) ([]byte, error) {
	bin := catalogue.RunnerBinary(runner)
	if bin == "" {
		return nil, fmt.Errorf("unknown runner %s", runner)
	}
	dir, err := os.MkdirTemp("", "agentmux-discover-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := runas.CurrentUserCommandContext(ctx, bin, args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	// stdout comes back with a failure too: a failed Amp check exits 1
	// with the provider's reason in its JSON answer (AMUX-174), which was
	// lost when only a clean exit's output was kept.
	err = cmd.Run()
	return out.Bytes(), err
}

func printDiscoverReport(w io.Writer, rep discover.Report) {
	if len(rep.Proposals) == 0 && len(rep.ModelProposals) == 0 {
		fmt.Fprintln(w, "No catalogue changes proposed.")
	} else {
		fmt.Fprintln(w, "Proposed catalogue changes (accept with `agentmux models accept ID...` or `all`):")
		for _, p := range rep.Proposals {
			line := fmt.Sprintf("  %-7s %s", p.Kind, p.ID)
			if p.Offering != nil {
				o := p.Offering
				line += fmt.Sprintf("  %s: %s, tier %s, usage %s", o.Runner, o.Label, o.Tier, o.Usage)
				if len(o.Efforts) > 0 {
					line += ", efforts " + strings.Join(o.Efforts, "/")
				}
			}
			line += "  (" + p.Reason + ")"
			if len(p.Guessed) > 0 {
				line += "  guessed: " + strings.Join(p.Guessed, ", ")
			}
			fmt.Fprintln(w, line)
		}
	}
	for _, mp := range rep.ModelProposals {
		switch mp.Kind {
		case discover.KindModels:
			line := fmt.Sprintf("  models  %s  (%s)", mp.ID, mp.Reason)
			if mp.ProviderEntry != nil {
				b := mp.ProviderEntry.Billing
				if b == "" {
					b = "unknown"
				}
				line += fmt.Sprintf("  new provider, billing %s: %s", b, mp.Guessed)
			}
			fmt.Fprintln(w, line)
			unknown := map[string]bool{}
			for _, id := range mp.TrainingUnknown {
				unknown[id] = true
			}
			for _, m := range mp.Models {
				off := ""
				if unknown[m.ID()] {
					off = "  comes in off: " + catalogue.NoTrainingRecord
				}
				var rs []string
				for _, r := range m.Runners {
					rs = append(rs, r.Runner)
				}
				fmt.Fprintf(w, "          %s  %s  via %s%s\n", m.ID(), m.Label, strings.Join(rs, ", "), off)
			}
		default:
			fmt.Fprintf(w, "  %-7s %s  (%s)\n", "retire", mp.ID, mp.Reason)
		}
	}
	for _, s := range rep.Seen {
		fmt.Fprintf(w, "  seen    %s %s: %s\n", s.Runner, s.Model, s.Why)
	}
	for _, p := range rep.Payers {
		fmt.Fprintf(w, "  payer   %s\n", p)
	}
	for _, v := range rep.Runners {
		switch {
		case v.Outdated:
			fmt.Fprintf(w, "  update  %s %s is older than %s; an old runner can hide new models\n", v.Runner, v.Installed, v.Latest)
		case v.Err != "":
			fmt.Fprintf(w, "  version %s: %s\n", v.Runner, v.Err)
		}
	}
	for _, e := range rep.Errors {
		fmt.Fprintf(w, "  error   %s\n", e)
	}
}

// runModelsAccept is `agentmux models accept`: apply proposals from the
// last `models discover` to the catalogue in one step.
func runModelsAccept(args []string) {
	fs := flag.NewFlagSet("models accept", flag.ExitOnError)
	catPath := fs.String("catalogue", catalogue.DefaultPath(), "model catalogue config path")
	dryRun := fs.Bool("dry-run", false, "print the catalogue it would write, and change nothing")
	reportPath := discover.ReportPath(runas.CurrentUserHome())
	fs.StringVar(&reportPath, "proposals", reportPath, "the proposals file `models discover` wrote")
	_ = fs.Parse(args)
	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, modelsDiscoverUsage)
		os.Exit(2)
	}
	if *dryRun {
		rep, err := discover.LoadReport(reportPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "models accept: %v\n", err)
			os.Exit(1)
		}
		src, err := os.ReadFile(*catPath)
		if err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "models accept: %v\n", err)
			os.Exit(1)
		}
		out, _, err := discover.Accept(src, rep, fs.Args())
		if err != nil {
			fmt.Fprintf(os.Stderr, "models accept: %v\n", err)
			os.Exit(1)
		}
		_, _ = os.Stdout.Write(out)
		return
	}
	applied, err := discover.AcceptFile(*catPath, reportPath, fs.Args())
	if err != nil {
		fmt.Fprintf(os.Stderr, "models accept: %v\n", err)
		if applied == nil {
			os.Exit(1)
		}
	}
	for _, p := range applied {
		off := ""
		if p.TrainingUnknown {
			off = " (off: " + catalogue.NoTrainingRecord + ")"
			if strings.HasPrefix(p.ID, "models:") {
				off = " (some are off: " + catalogue.NoTrainingRecord + ")"
			}
		}
		fmt.Printf("accepted %s %s%s\n", p.Kind, p.ID, off)
	}
}
