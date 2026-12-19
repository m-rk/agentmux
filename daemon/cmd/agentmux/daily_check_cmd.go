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
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/alerts"
	"github.com/m-rk/agentmux/daemon/internal/ampexec"
	"github.com/m-rk/agentmux/daemon/internal/daemoninstall"
	"github.com/m-rk/agentmux/daemon/internal/dailycheck"
	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/threadwatch"
	"github.com/m-rk/agentmux/daemon/internal/tuiclient"
)

// runDoctorCmd is `agentmux doctor`: the manual form of the one-shot job
// installed alongside agentmuxd. It is intentionally local-host only; one
// scheduled doctor runs on each host shortly after that host's refresh window.
func runDoctorCmd(args []string) {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	socketPath := fs.String("socket", daemoninstall.SocketPath(), "Unix socket agentmuxd is listening on")
	runUser := fs.String("run-user", "", "OS user whose Claude login and Discord webhook to use (Linux root jobs default to the first Claude Code instance owner)")
	checker := fs.String("checker", "claude", "analysis CLI used only when deterministic probes find trouble: claude (default), amp, or another claude-compatible binary name")
	model := fs.String("model", "", "optional Claude model override (empty uses the user's Claude default); unused for -checker amp")
	ampExecutorFlag := fs.String("amp-executor", "", "-checker amp only: override review.amp.executor (local or runner:<id>) from threadwatch.yaml")
	ampWorkdirFlag := fs.String("amp-workdir", "", "-checker amp only: override review.amp.workdir from threadwatch.yaml (default: the run user's home)")
	paneLines := fs.Int("lines", 20, "trailing pane lines to include in each capped snapshot")
	maxPaneBytes := fs.Int("max-pane-bytes", 12*1024, "maximum pane bytes sent per session")
	dryRun := fs.Bool("dry-run", false, "report proposed repairs without applying them")
	timeout := fs.Duration("timeout", 10*time.Minute, "overall check timeout")
	fs.Parse(args)

	identity, err := doctorIdentity(*runUser)
	if err != nil {
		log.Fatalf("doctor: %v", err)
	}
	if *paneLines < 0 || *maxPaneBytes < 1024 {
		log.Fatal("doctor: -lines must be non-negative and -max-pane-bytes must be at least 1024")
	}
	statePath := defaultDoctorStatePath(identity)
	previousState, stateErr := dailycheck.LoadNotificationState(statePath)

	client, err := tuiclient.Dial("local", "unix://"+*socketPath)
	if err != nil {
		log.Fatalf("doctor: %v", err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	var analyzer dailycheck.Analyzer
	if *checker == "amp" {
		analyzer, err = ampDoctorAnalyzer(ctx, identity, *ampExecutorFlag, *ampWorkdirFlag)
		if err != nil {
			log.Fatalf("doctor: %v", err)
		}
	} else {
		command := dailycheck.CommandFactory(runas.CurrentUserCommandContext)
		if os.Geteuid() == 0 {
			command = func(ctx context.Context, name string, args ...string) *exec.Cmd {
				return runas.CommandContext(ctx, identity.Username, name, args...)
			}
		}
		analyzer = dailycheck.ClaudeAnalyzer{
			Command: command,
			Binary:  *checker,
			Model:   *model,
			Dir:     identity.HomeDir,
		}
	}
	report, runErr := dailycheck.Run(ctx, client, analyzer, dailycheck.Options{
		PaneLines:      int32(*paneLines),
		MaxPaneBytes:   *maxPaneBytes,
		DryRun:         *dryRun,
		PlatformProber: dailycheck.NewPlatformProber(),
		VerifyDelay:    750 * time.Millisecond,
		RepairAttempts: previousState.RepairAttempts,
	})
	// A broken Paseo supervisor crash loops silently; nothing else surfaces it.
	if problem := paseoSupervisorProblem(ctx, identity.HomeDir); problem != "" {
		report.Problems = append(report.Problems, problem)
	}
	if problem := gatewayLaunchdProblem(identity.HomeDir); problem != "" {
		report.Problems = append(report.Problems, problem)
	}
	if problem := codexSandboxProblem(ctx); problem != "" {
		report.Problems = append(report.Problems, problem)
	}
	if stateErr != nil {
		report.Problems = append(report.Problems, "loading notification state: "+stateErr.Error())
	}
	// A failure before Run could build a normal report (for example, the
	// daemon socket is unavailable) is itself an incident. Fold it into the
	// report before debouncing so it can never masquerade as recovery from a
	// previously reported session problem.
	if runErr != nil {
		recorded := false
		for _, problem := range report.Problems {
			if strings.HasPrefix(problem, "doctor escalation failed:") {
				recorded = true
				break
			}
		}
		if !recorded {
			report.Problems = append(report.Problems, "doctor run failed: "+runErr.Error())
		}
	}

	host, _ := os.Hostname()
	decision := dailycheck.DecideNotification(report, previousState)
	// What's broken, fixed or recovered is always printed. Discord only hears
	// about something newly broken or a repair that didn't work.
	message := dailycheck.FormatNotification(host, report, runErr)
	if decision.Recovery {
		message = dailycheck.FormatRecoveryNotification(host, previousState)
	}
	fmt.Println(message)
	if len(report.Stopped) > 0 {
		fmt.Printf("Stopped on purpose, not checked (%d): %s\n", len(report.Stopped), strings.Join(report.Stopped, ", "))
	}
	// Dry-run is genuinely side-effect free: proposed lifecycle repairs and
	// the Discord post are both suppressed, while the same report is printed.
	if !*dryRun {
		outbound := ""
		nextState := dailycheck.AdvanceNotificationState(report, previousState)
		if decision.Notify {
			outbound = message
		} else if previousState.PendingMessage != "" {
			outbound = previousState.PendingMessage
		}
		var notifyErr error
		if outbound != "" {
			notifyErr = sendDoctorNotification(alertSender(identity, "doctor"), statePath, outbound, nextState)
		} else {
			if err := dailycheck.SaveNotificationState(statePath, nextState); err != nil {
				notifyErr = fmt.Errorf("saving doctor state: %w", err)
			}
		}
		if notifyErr != nil {
			if runErr == nil {
				runErr = notifyErr
			} else {
				fmt.Fprintf(os.Stderr, "doctor: %v\n", notifyErr)
			}
		}
	}
	if runErr != nil {
		log.Fatalf("doctor: %v", runErr)
	}
}

func sendDoctorNotification(sender alerts.Sender, statePath, message string, nextState dailycheck.NotificationState) error {
	// Persist the outbound message before posting it. If Discord or the host
	// disappears mid-send, the next doctor run retries the incident instead of
	// silently losing a problem that is no longer new by then.
	nextState.PendingMessage = message
	if err := dailycheck.SaveNotificationState(statePath, nextState); err != nil {
		return fmt.Errorf("saving pending Discord report: %w", err)
	}
	outcome, err := sender.Send(alerts.Doctor, "", message)
	if err != nil {
		return fmt.Errorf("sending Discord report: %w", err)
	}
	if outcome == alerts.NoWebhook {
		fmt.Fprintln(os.Stderr, "doctor: notable result, but Discord is not configured for this user")
	}
	nextState.PendingMessage = ""
	if err := dailycheck.SaveNotificationState(statePath, nextState); err != nil {
		return fmt.Errorf("clearing pending Discord report: %w", err)
	}
	return nil
}

// ampDoctorAnalyzer builds the amp-backed doctor escalation for `agentmux
// doctor -checker amp`: it reads review.amp from the run user's own
// threadwatch.yaml (documented in docs/doctor.md as the same block the
// nightly review's -agent amp uses), applies -amp-executor/-amp-workdir
// overrides, resolves the optional amp key the same way the review does,
// and — matching the claude path just above — drops root privilege via
// runas for the amp subprocess itself when doctor runs as root.
func ampDoctorAnalyzer(ctx context.Context, identity *user.User, executorFlag, workdirFlag string) (dailycheck.Analyzer, error) {
	twCfg, err := threadwatch.LoadConfig(threadwatch.DefaultConfigPath(identity.HomeDir))
	if err != nil && !errors.Is(err, alerts.ErrSettings) {
		return nil, fmt.Errorf("loading %s for amp settings: %w", threadwatch.DefaultConfigPath(identity.HomeDir), err)
	}
	ampCfg := twCfg.Review.Amp
	if executorFlag != "" {
		ampCfg.Executor = executorFlag
	}
	if workdirFlag != "" {
		ampCfg.Workdir = workdirFlag
	}

	logAmpRunnerWarning("doctor", ampCfg.Executor)

	command := ampexec.CommandFactory(runas.CurrentUserCommandContext)
	var owner *user.User
	if os.Geteuid() == 0 {
		command = func(ctx context.Context, name string, args ...string) *exec.Cmd {
			return runas.CommandContext(ctx, identity.Username, name, args...)
		}
		owner = identity
	}

	apiKey, keyNote := ampAPIKey(ctx, ampCfg)
	log.Println("doctor: " + keyNote)

	return dailycheck.AmpAnalyzer{Command: command, Config: ampExecConfig(ampCfg, identity.HomeDir, apiKey, owner)}, nil
}

func doctorIdentity(explicit string) (*user.User, error) {
	if explicit != "" {
		return user.Lookup(explicit)
	}
	if os.Geteuid() != 0 {
		return user.Current()
	}
	instances, err := discovery.List()
	if err != nil {
		return nil, fmt.Errorf("finding a Claude/Discord user: %w", err)
	}
	for _, instance := range instances {
		if instance.Agent == "claude-code" && instance.RunUser != "" {
			return user.Lookup(instance.RunUser)
		}
	}
	for _, instance := range instances {
		if instance.RunUser != "" {
			return user.Lookup(instance.RunUser)
		}
	}
	if len(instances) == 0 {
		return user.Current()
	}
	return nil, fmt.Errorf("could not infer a run user; create an instance or pass -run-user USER")
}
