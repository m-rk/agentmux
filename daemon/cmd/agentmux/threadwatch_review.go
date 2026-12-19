package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/alerts"
	"github.com/m-rk/agentmux/daemon/internal/ampexec"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/threadwatch"
)

// defaultThreadwatchReviewBin is the binary path an installed review timer
// execs, matching the stable path `agentmux daemon install` copies itself
// to (internal/daemoninstall's unexported binPath). There is no exported
// getter for that constant, so it is duplicated here rather than adding
// one just for this.
const defaultThreadwatchReviewBin = "/usr/local/bin/agentmux"

// runThreadwatchReview is `agentmux threadwatch review`: the nightly
// aggregation + digest job (docs/design/thread-watch.md, "Nightly review
// and digest"), and its `install` subcommand that sets up the systemd
// timer running it. It is dispatched from threadwatch_cmd.go.
func runThreadwatchReview(args []string) {
	if len(args) > 0 && args[0] == "install" {
		runThreadwatchReviewInstall(args[1:])
		return
	}

	fs := flag.NewFlagSet("threadwatch review", flag.ExitOnError)
	since := fs.Duration("since", 24*time.Hour, "how far back to aggregate events/signals")
	runUser := fs.String("run-user", "", "OS user whose threadwatch state, Claude login, and Discord webhook to use (root jobs default like doctor)")
	configPath := fs.String("config", "", "threadwatch.yaml path (default ~/.config/agentmux/threadwatch.yaml for the resolved run user); mirrors `threadwatch serve`'s -config, mainly useful for testing a config change with -dry-run")
	agent := fs.String("agent", "", "analysis backend: claude or amp (default: threadwatch.yaml's review.agent, else claude)")
	model := fs.String("model", "", "optional Claude model override (empty uses the user's Claude default); unused for -agent amp")
	dryRun := fs.Bool("dry-run", false, "print the digest; skip Discord and the report file")
	noModel := fs.Bool("no-model", false, "skip the Claude review; build the digest from stats and cluster titles only")
	timeout := fs.Duration("timeout", 10*time.Minute, "overall review timeout")
	weeklyQuiet := fs.Bool("weekly-quiet", false, `on Sundays, if nothing is notable, send a one-line "all quiet" summary instead of nothing`)
	fs.Parse(args)

	identity, err := doctorIdentity(*runUser)
	if err != nil {
		log.Fatalf("threadwatch review: %v", err)
	}
	home := identity.HomeDir

	cfgPath := *configPath
	if cfgPath == "" {
		cfgPath = threadwatch.DefaultConfigPath(home)
	}
	cfg, err := threadwatch.LoadConfig(cfgPath)
	if errors.Is(err, alerts.ErrSettings) {
		log.Printf("threadwatch review: ignoring the alert switches until this is fixed: %v", err)
	} else if err != nil {
		log.Fatalf("threadwatch review: %v", err)
	}

	store, err := threadwatch.NewStore(threadwatch.StateDir(home))
	if err != nil {
		log.Fatalf("threadwatch review: opening state store: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	until := time.Now()
	sinceTime := until.Add(-*since)
	events, err := store.ReadEvents(sinceTime, until)
	if err != nil {
		log.Fatalf("threadwatch review: reading events: %v", err)
	}
	signals, err := store.ReadSignals(sinceTime, until)
	if err != nil {
		log.Fatalf("threadwatch review: reading signals: %v", err)
	}

	input := threadwatch.BuildReview(events, signals, cfg, sinceTime, until)

	reviewAgent := strings.TrimSpace(*agent)
	if reviewAgent == "" {
		reviewAgent = cfg.Review.Agent
	}
	if reviewAgent != "claude" && reviewAgent != "amp" {
		log.Fatalf("threadwatch review: invalid -agent %q (want claude or amp)", reviewAgent)
	}

	result, modelFailed := reviewResult(ctx, input, identity, home, reviewAgent, *model, *noModel, cfg.Review.Amp)

	host, _ := os.Hostname()
	digest := threadwatch.FormatDigest(host, input, result)
	if modelFailed {
		digest = prependWarning(digest, "⚠️ review model failed; falling back to stats-only insights")
	}
	report := threadwatch.FormatReport(host, input, result)
	if modelFailed {
		report = "⚠️ The review model failed, so this is counts only and wasn't sent to Discord.\n\n" + report
	}

	fmt.Println(digest)

	if *dryRun {
		return
	}

	reviewDir := threadwatch.ReviewDir(home)
	if err := os.MkdirAll(reviewDir, 0o700); err != nil {
		log.Fatalf("threadwatch review: creating %s: %v", reviewDir, err)
	}
	reportPath := filepath.Join(reviewDir, until.Format("2006-01-02")+".md")
	if err := os.WriteFile(reportPath, []byte(report), 0o600); err != nil {
		log.Fatalf("threadwatch review: writing %s: %v", reportPath, err)
	}

	outbound := ""
	switch {
	case threadwatch.Notable(result):
		outbound = digest
	case *weeklyQuiet && until.Weekday() == time.Sunday:
		outbound = threadwatch.FormatAllQuiet(host, input)
	}
	if outbound == "" {
		return
	}
	// Without the model it is only counts, which aren't worth a message. The
	// report file still has them.
	if modelFailed {
		log.Printf("threadwatch review: the model failed, so the digest wasn't sent; see %s", reportPath)
		return
	}

	outcome, err := alertSender(identity, "threadwatch review").Send(alerts.NightlyReview, "", outbound)
	if err != nil {
		log.Fatalf("threadwatch review: sending Discord digest: %v", err)
	}
	if outcome == alerts.NoWebhook {
		fmt.Fprintln(os.Stderr, "threadwatch review: notable result, but Discord is not configured for this user")
	}
}

// reviewResult runs the bounded model escalation (Claude or amp, per agent)
// unless noModel is set, falling back to FallbackReview either way it can't
// run: -no-model itself, or any failure from the model (network, auth, a
// bad reply — the design doc's "never alert less" principle applies here
// too: a broken model step must not silence the review). The second return
// reports whether a model was attempted and failed, so the caller can flag
// it in the digest.
func reviewResult(ctx context.Context, input threadwatch.ReviewInput, identity *user.User, home, agent, model string, noModel bool, ampCfg threadwatch.AmpConfig) (threadwatch.ReviewResult, bool) {
	if noModel {
		return threadwatch.FallbackReview(input), false
	}
	if agent == "amp" {
		return ampReviewResult(ctx, input, identity, home, ampCfg)
	}
	return claudeReviewResult(ctx, input, identity, home, model)
}

func claudeReviewResult(ctx context.Context, input threadwatch.ReviewInput, identity *user.User, home, model string) (threadwatch.ReviewResult, bool) {
	command := threadwatch.CommandFactory(runas.CurrentUserCommandContext)
	if os.Geteuid() == 0 {
		command = func(ctx context.Context, name string, args ...string) *exec.Cmd {
			return runas.CommandContext(ctx, identity.Username, name, args...)
		}
	}
	reviewer := threadwatch.ClaudeReviewer{Command: command, Model: model, Dir: home}
	result, err := reviewer.Review(ctx, input)
	if err != nil {
		fmt.Fprintf(os.Stderr, "threadwatch review: Claude review failed, falling back to stats only: %v\n", err)
		return threadwatch.FallbackReview(input), true
	}
	return result, false
}

func ampReviewResult(ctx context.Context, input threadwatch.ReviewInput, identity *user.User, home string, ampCfg threadwatch.AmpConfig) (threadwatch.ReviewResult, bool) {
	logAmpRunnerWarning("threadwatch review", ampCfg.Executor)

	command := ampexec.CommandFactory(runas.CurrentUserCommandContext)
	var owner *user.User
	if os.Geteuid() == 0 {
		command = func(ctx context.Context, name string, args ...string) *exec.Cmd {
			return runas.CommandContext(ctx, identity.Username, name, args...)
		}
		owner = identity
	}

	apiKey, keyNote := ampAPIKey(ctx, ampCfg)
	log.Println("threadwatch review: " + keyNote)

	reviewer := threadwatch.AmpReviewer{Command: command, Config: ampExecConfig(ampCfg, home, apiKey, owner)}
	result, err := reviewer.Review(ctx, input)
	if err != nil {
		fmt.Fprintf(os.Stderr, "threadwatch review: amp review failed, falling back to stats only: %v\n", err)
		return threadwatch.FallbackReview(input), true
	}
	return result, false
}

// prependWarning adds a warning line ahead of an already-formatted (and
// already reviewDigestCap-bounded) digest, re-truncating on a UTF-8
// boundary if the combined message would exceed the same cap FormatDigest
// uses.
func prependWarning(digest, warning string) string {
	combined := warning + "\n" + digest
	const limit = 1900 // matches threadwatch.reviewDigestCap
	if len(combined) <= limit {
		return combined
	}
	cut := limit
	for cut > 0 && (combined[cut]&0xC0) == 0x80 {
		cut--
	}
	return combined[:cut] + "…"
}

func runThreadwatchReviewInstall(args []string) {
	fs := flag.NewFlagSet("threadwatch review install", flag.ExitOnError)
	at := fs.String("at", "07:00", "local time (HH:MM) to run the nightly review, after the doctor")
	runUser := fs.String("run-user", "", "OS user to run the review as (default: auto-detected like doctor)")
	bin := fs.String("bin", defaultThreadwatchReviewBin, "agentmux binary path the installed unit execs")
	print := fs.Bool("print", false, "print the systemd units without installing them")
	fs.Parse(args)

	identity, err := doctorIdentity(*runUser)
	if err != nil {
		log.Fatalf("threadwatch review install: %v", err)
	}

	if err := installThreadwatchReviewTimer(identity.Username, *bin, *at, *print); err != nil {
		log.Fatalf("threadwatch review install: %v", err)
	}
}
