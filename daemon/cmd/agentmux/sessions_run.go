package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/daemoninstall"
	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/gatewayclient"
	"github.com/m-rk/agentmux/daemon/internal/hostsconfig"
	"github.com/m-rk/agentmux/daemon/internal/liveguard"
	"github.com/m-rk/agentmux/daemon/internal/ops"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

// runOutput is `sessions run -json` on success.
type runOutput struct {
	OK bool `json:"ok"`
	ops.RunResult
}

// runSessionsRun is `agentmux sessions run`: start a worker turn on an
// instance (or continue one with -thread) by running a prompt through the
// amp CLI in the instance's workdir, locally or through that host's
// gateway. -template is dry-run only: validate against an existing amp
// instance instead of the target, for targets that don't exist yet (the
// deploy smoke test's dry-run create makes nothing). See docs/amp-run.md
// and ops.Env.Run. Exit 0 ran, 1 refused or failed, 2 usage.
func runSessionsRun(args []string) {
	fs := flag.NewFlagSet("sessions run", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print machine-readable JSON (also on refusal)")
	file := fs.String("file", "", "read the prompt from this file (\"-\" for stdin) instead of the argument (required)")
	thread := fs.String("thread", "", "continue this amp thread id instead of starting a new thread")
	title := fs.String("title", "", "title the thread (\"<task id> <task name>\" from the dispatcher); re-applied after every run since amp's auto-title overwrites it")
	var labels labelFlags
	fs.Var(&labels, "label", "amp thread label; repeatable, rides -l on every run so `amp threads list --label X` finds it")
	mode := fs.String("mode", "", "explicit amp -m/--mode for this run only, overriding the host file and the instance override")
	model := fs.String("model", "", "codex or claude-code: model for this run (codex default: the instance's model; claude-code: pinned on the instance and the session relaunched when it differs, unknown values refused); amp: provider/name, run on whichever connected provider serves it, instead of -mode. Refused unless `agentmux models list` shows it on, tested ok and available for that runner and host")
	speed := fs.String("speed", "", "claude-code: standard or fast (fast mode, set at launch through the session's settings); other agents refuse it")
	effort := fs.String("effort", "", "codex: reasoning effort for this run (-c model_reasoning_effort=...); claude-code: low, medium, high, xhigh or max (claude --effort); amp: the same, with -model on a new thread (amp --effort)")
	sandbox := fs.String("sandbox", "", "codex only: read-only or workspace-write (default); danger-full-access needs AGENTMUX_CODEX_ALLOW_UNSAFE_SANDBOX=1 on the instance")
	dryRun := fs.Bool("dry-run", false, "validate the run without starting any amp thread (deploy smoke test)")
	template := fs.String("template", "", "dry-run only: validate against this existing amp instance instead of the target, which may not exist yet (deploy smoke test)")
	socketPath := fs.String("socket", daemoninstall.SocketPath(), "Unix socket of the local agentmuxd")
	hostsPath := fs.String("hosts", hostsconfig.DefaultPath(), "hosts.yaml with the gateway URL of other hosts")
	fs.Parse(args)
	if fs.NArg() != 1 || *file == "" {
		fmt.Fprintln(os.Stderr, "usage: agentmux sessions run [-json] [-dry-run] [-socket PATH] [-hosts PATH] [-thread THREAD_ID] [-title TEXT] [-label LABEL ...] [-mode MODE] [-model MODEL] [-effort EFFORT] [-speed standard|fast] [-sandbox MODE] [-template NAME] -file PATH|- <instance>@<host>[#<thread>]")
		os.Exit(2)
	}
	// Task sessions refuse unless this is itself a dry run (see liveguard),
	// so a task instance cannot start threads on another session.
	if !*dryRun {
		if err := liveguard.Check(); err != nil {
			failRun(*jsonOut, fs.Arg(0), safesend.ReasonForbidden, err.Error())
		}
	}
	addrText := fs.Arg(0)
	if *thread != "" {
		addr, err := address.Parse(addrText)
		if err != nil {
			failRun(*jsonOut, addrText, safesend.ReasonInvalid, err.Error())
		}
		if addr.Thread != "" && addr.Thread != *thread {
			failRun(*jsonOut, addrText, safesend.ReasonInvalid,
				fmt.Sprintf("address names thread %s but -thread says %s", addr.Thread, *thread))
		}
		addr.Thread = *thread
		addrText = addr.String()
	}

	text, err := readRunText(fs.Arg(0), *file)
	if err != nil {
		failRun(*jsonOut, addrText, safesend.ReasonInvalid, err.Error())
	}

	req := ops.RunRequest{Address: addrText, Text: text, Title: *title, Labels: labels, Mode: *mode, DryRun: *dryRun, Template: *template, Model: *model, Effort: *effort, Sandbox: *sandbox, Speed: *speed}
	var res ops.RunResult
	route, rerr := resolveRoute(req.Address, *hostsPath, address.LocalHostName())
	switch {
	case rerr != nil:
		e := ops.AsError(rerr)
		failRunError(*jsonOut, req.Address, e)
	case route.Remote != nil:
		ctx, cancel := context.WithTimeout(context.Background(), gatewayclient.RunTimeout+time.Minute)
		defer cancel()
		var rerr error
		res, rerr = runRemote(ctx, route.Remote, gatewayapi.RunRequest{Address: req.Address, Text: req.Text, Title: req.Title, Labels: req.Labels, Mode: req.Mode, DryRun: req.DryRun, Template: req.Template, Model: req.Model, Effort: req.Effort, Sandbox: req.Sandbox, Speed: req.Speed})
		if rerr != nil {
			e := ops.AsError(rerr)
			failRunError(*jsonOut, req.Address, e)
		}
	default:
		ctx, cancel := context.WithTimeout(context.Background(), gatewayclient.RunTimeout+time.Minute)
		defer cancel()
		var rerr error
		res, rerr = ops.Env{SocketPath: *socketPath}.Run(ctx, req)
		if rerr != nil {
			e := ops.AsError(rerr)
			failRunError(*jsonOut, req.Address, e)
		}
	}

	if *jsonOut {
		writeJSON(runOutput{OK: true, RunResult: res})
		return
	}
	if res.DryRun {
		fmt.Printf("would run on %s\n", res.Address)
		for _, step := range res.Plan {
			fmt.Printf("  - %s\n", step)
		}
		return
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	if res.ThreadURL == "" {
		fmt.Printf("thread   %s\nstate    %s\n", res.Address, res.State)
		return
	}
	fmt.Printf("thread   %s\nurl      %s\nstate    %s\n", res.Address, res.ThreadURL, res.State)
}

// remoteRunner is the gateway call runRemote makes.
type remoteRunner interface {
	Run(ctx context.Context, req gatewayapi.RunRequest) (gatewayapi.RunResponse, error)
}

// runRemote runs on another host through its gateway. That host usually has
// no catalogue, so a -model is checked here first against this machine's
// (AMUX-183). Which agent the instance runs is only known there: a dry run
// says so and starts nothing.
func runRemote(ctx context.Context, c remoteRunner, req gatewayapi.RunRequest) (gatewayapi.RunResponse, error) {
	if strings.TrimSpace(req.Model) == "" {
		return c.Run(ctx, req)
	}
	addr, err := address.Parse(req.Address)
	if err != nil {
		return gatewayapi.RunResponse{}, ops.Refuse(safesend.ReasonInvalid, "%v", err)
	}
	dry := req
	dry.DryRun = true
	plan, err := c.Run(ctx, dry)
	if err != nil {
		return gatewayapi.RunResponse{}, err
	}
	if err := ops.CheckRunModel(plan.Agent, addr.Host, req.Model); err != nil {
		return gatewayapi.RunResponse{}, err
	}
	if req.DryRun {
		return plan, nil
	}
	return c.Run(ctx, req)
}

// labelFlags is a repeatable -label flag.
type labelFlags []string

func (l *labelFlags) String() string     { return "LABEL" }
func (l *labelFlags) Set(v string) error { *l = append(*l, v); return nil }

// failRun reports a refusal in the requested shape and exits 1.
func failRun(jsonOut bool, addr string, reason safesend.Reason, detail string) {
	failRunError(jsonOut, addr, &ops.Error{Reason: reason, Detail: detail})
}

func failRunError(jsonOut bool, addr string, e *ops.Error) {
	if jsonOut {
		out := map[string]any{"ok": false, "address": addr, "reason": e.Reason, "detail": e.Detail}
		if e.StuckSHA256 != "" {
			out["stuck_sha256"] = e.StuckSHA256
		}
		writeJSON(out)
	} else {
		fmt.Fprintf(os.Stderr, "not run on %s: %s: %s\n", addr, e.Reason, e.Detail)
	}
	os.Exit(1)
}

// readRunText reads the prompt from file ("-" for stdin). The address
// argument is unused except for symmetry with readSendText; the prompt
// never comes from the command line, so shell history can't leak it.
func readRunText(_ string, file string) (string, error) {
	if file == "-" {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, safesend.MaxTextBytes+1))
		if err != nil {
			return "", err
		}
		if err := checkRunText(string(data)); err != nil {
			return "", err
		}
		return string(data), nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	if err := checkRunText(string(data)); err != nil {
		return "", err
	}
	return string(data), nil
}

// checkRunText applies the send text limits without the provenance
// wrapper: a run prompt is a fresh thread start, not a paste into a TUI.
func checkRunText(raw string) error {
	if _, err := ops.CleanText(raw); err != nil {
		return err
	}
	return nil
}
