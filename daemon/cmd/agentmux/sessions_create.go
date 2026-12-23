package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/daemoninstall"
	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/gatewayclient"
	"github.com/m-rk/agentmux/daemon/internal/hostsconfig"
	"github.com/m-rk/agentmux/daemon/internal/ops"
)

// createOutput is `sessions create -json` on success; a refusal prints
// {"ok": false, "reason", "detail"}.
type createOutput struct {
	OK bool `json:"ok"`
	ops.CreateResult
}

// runSessionsCreate is `agentmux sessions create`: start a task session in a
// new Git worktree on the template's host, locally or through that host's
// gateway. See docs/design/gateway.md (phase 4b) and ops.Env.Create. Exit 0
// created or reused, 1 refused or failed, 2 usage.
func runSessionsCreate(args []string) {
	fs := flag.NewFlagSet("sessions create", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print machine-readable JSON (also on refusal)")
	template := fs.String("template", "", "address of an existing instance on the target host to copy agent, model and provider from (required)")
	instance := fs.String("instance", "", "name of the new instance (required)")
	branch := fs.String("branch", "", "branch the worktree is on; created if it doesn't exist (required)")
	base := fs.String("base", "", "origin branch a new worktree branch starts from: fetched first, refused if the fetch fails or origin/BASE is missing (default: origin/HEAD's target, else HEAD)")
	worktree := fs.String("worktree", "", "worktree directory name (default: the instance name)")
	var allowFiles stringList
	fs.Var(&allowFiles, "allow-file", "absolute path, on the target host, of one file outside the worktree the agent may read and edit (repeatable)")
	model := fs.String("model", "", "claude-code: pin the instance's model (an alias or a full id); opencode: provider/model, any the run user's opencode is signed in to; default: the template's")
	speed := fs.String("speed", "", "claude-code only: pin the instance's speed (standard or fast; fast starts it in fast mode); default: the template's")
	effort := fs.String("effort", "", "claude-code only: pin the instance's effort (low, medium, high, xhigh, max); default: the template's")
	var envPairs stringList
	fs.Var(&envPairs, "env", "launch environment KEY=VALUE for the new instance, claude-code and codex only; only OTEL_* keys and CLAUDE_CODE_ENABLE_TELEMETRY are accepted (repeatable; values are never printed)")
	task := fs.String("task", "", "task key the instance works on (KEY-N, e.g. AMUX-147): stored on the instance and shown by agentmux list -json as task_id")
	cpuRole := fs.String("cpu-role", "", "builder (the default) or chat: how much of the processor the instance gets when the host is busy; see docs/cpu-weight.md")
	dryRun := fs.Bool("dry-run", false, "check template, names and origin base without creating anything (deploy smoke test)")
	socketPath := fs.String("socket", daemoninstall.SocketPath(), "Unix socket of the local agentmuxd")
	hostsPath := fs.String("hosts", hostsconfig.DefaultPath(), "hosts.yaml with the gateway URL of other hosts")
	fs.Parse(args)
	if fs.NArg() != 0 || *template == "" || *instance == "" || *branch == "" {
		fmt.Fprintln(os.Stderr, "usage: agentmux sessions create [-json] [-dry-run] [-socket PATH] [-hosts PATH] -template <instance>@<host> -instance NAME -branch B [-base BRANCH] [-worktree NAME] [-allow-file PATH ...] [-model MODEL] [-effort EFFORT] [-speed standard|fast] [-env KEY=VALUE ...] [-task KEY-N] [-cpu-role builder|chat]")
		os.Exit(2)
	}

	req := ops.CreateRequest{
		Template: *template, Instance: *instance, Branch: *branch,
		Base: *base, Worktree: *worktree, AllowFiles: allowFiles,
		DryRun: *dryRun, Model: *model, Effort: *effort, Speed: *speed, Env: envPairs,
		Task: *task, CPURole: *cpuRole,
	}
	var res ops.CreateResult
	route, err := resolveRoute(req.Template, *hostsPath, address.LocalHostName())
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), gatewayclient.CreateTimeout+time.Minute)
		defer cancel()
		if route.Remote != nil {
			res, err = route.Remote.Create(ctx, gatewayapi.CreateRequest{
				Template: req.Template, Instance: req.Instance, Branch: req.Branch,
				Base: req.Base, Worktree: req.Worktree, AllowFiles: req.AllowFiles,
				DryRun: req.DryRun, Model: req.Model, Effort: req.Effort, Speed: req.Speed, Env: req.Env,
				Task: req.Task, CPURole: req.CPURole,
			})
		} else {
			res, err = ops.Env{SocketPath: *socketPath}.Create(ctx, req)
		}
	}

	if err != nil {
		e := ops.AsError(err)
		if *jsonOut {
			writeJSON(map[string]any{"ok": false, "reason": e.Reason, "detail": e.Detail})
		} else {
			fmt.Fprintf(os.Stderr, "not created: %s: %s\n", e.Reason, e.Detail)
		}
		os.Exit(1)
	}
	if *jsonOut {
		writeJSON(createOutput{OK: true, CreateResult: res})
		return
	}
	verb := "created"
	if !res.Created {
		verb = "reused existing"
	}
	if res.DryRun {
		fmt.Printf("would create %s\nworkdir  %s\nbranch   %s\n", res.Address, res.Workdir, res.Branch)
		for _, step := range res.Plan {
			fmt.Printf("  - %s\n", step)
		}
	} else {
		fmt.Printf("%s %s\nworkdir  %s\nbranch   %s\n", verb, res.Address, res.Workdir, res.Branch)
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}
	if res.BaseCommit != "" {
		fmt.Printf("base     origin/%s @ %s\n", res.Base, res.BaseCommit)
	}
}
