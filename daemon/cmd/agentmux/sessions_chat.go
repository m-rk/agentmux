package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/daemoninstall"
	"github.com/m-rk/agentmux/daemon/internal/ops"
)

// runSessionsChat is `agentmux sessions chat`: start an opencode chat
// instance on this host, on any catalogue model from a provider its run
// user's opencode is signed in to, with no branch or worktree (AMUX-176).
// Exit 0 created, 1 refused or failed, 2 usage.
func runSessionsChat(args []string) {
	fs := flag.NewFlagSet("sessions chat", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "print machine-readable JSON (also on refusal)")
	template := fs.String("template", "", "address of an opencode instance on this host whose run user the chat runs as (required)")
	instance := fs.String("instance", "", "name of the new instance (required)")
	model := fs.String("model", "", "provider/model: listed in the catalogue for opencode and switched on (required)")
	catPath := fs.String("catalogue", catalogue.DefaultPath(), "catalogue config")
	dryRun := fs.Bool("dry-run", false, "check the template, name and model without creating anything")
	socketPath := fs.String("socket", daemoninstall.SocketPath(), "Unix socket of the local agentmuxd")
	fs.Parse(args)
	if fs.NArg() != 0 || *template == "" || *instance == "" || *model == "" {
		fmt.Fprintln(os.Stderr, "usage: agentmux sessions chat [-json] [-dry-run] -template <opencode-instance>@<host> -instance NAME -model PROVIDER/MODEL")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := ops.Env{SocketPath: *socketPath}.CreateChat(ctx, ops.ChatRequest{
		Template: *template, Instance: *instance, Model: *model, DryRun: *dryRun, Catalogue: *catPath,
	})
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
	if res.DryRun {
		fmt.Printf("would create %s\n", res.Address)
		for _, step := range res.Plan {
			fmt.Printf("  - %s\n", step)
		}
		return
	}
	fmt.Printf("created %s (%s/%s)\nworkdir  %s\n", res.Address, res.Provider, res.Model, res.Workdir)
}
