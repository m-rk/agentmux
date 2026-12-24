package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/alerts"
	"github.com/m-rk/agentmux/daemon/internal/allowfiles"
	"github.com/m-rk/agentmux/daemon/internal/liveguard"
	"github.com/m-rk/agentmux/daemon/internal/provision"
	"github.com/m-rk/agentmux/daemon/internal/runas"
)

const (
	// idleStableWindow mirrors discovery's own idle threshold: how long a
	// pane's content must sit unchanged before we consider the agent done
	// responding and safe to type into.
	idleStableWindow = 30 * time.Second
	// idleWaitTimeout is generous because this runs unattended overnight —
	// blocking a few minutes for a long tool-use loop to finish is fine.
	idleWaitTimeout = 5 * time.Minute
	// compactTimeout accommodates a large (hundreds-of-thousands-of-tokens)
	// session taking a while to compact.
	compactTimeout = 10 * time.Minute
	// remoteControlIdleStable/-Timeout gate ensureClaudeRemoteControl's
	// keystrokes behind a much shorter idle check than waitForPaneIdle's
	// overnight-friendly defaults above: this runs on every periodic tick
	// (every few minutes on macOS), so a busy pane just means "try again
	// next tick" rather than something worth blocking on.
	remoteControlIdleStable  = 5 * time.Second
	remoteControlIdleTimeout = 15 * time.Second
	// authExpiryWarnWindow is how far ahead of a refresh-token expiry
	// ensureClaudeAuthNotified fires its "expiring soon" warning — long
	// enough that the user has a real chance to re-authenticate (run
	// `claude` once) before the session actually breaks.
	authExpiryWarnWindow = 48 * time.Hour
)

// claudeRemoteFooterIndicator is the exact footer token Claude Code shows
// while Remote Control is actually connected in versions through 2.1.247.
// Versions 2.1.248+ moved this token out of the footer — see
// claudeRemoteBodyIndicator and claudeRemoteBodyScanLines for the
// replacement.
const claudeRemoteFooterIndicator = "/rc"

// claudeRemoteBodyIndicator is the substring Claude Code shows in the
// body (just below the welcome box) when Remote Control is connected in
// versions 2.1.248+, where the footer no longer carries the /rc token.
// Confirmed live against 2.1.268; the line is literally
// "/remote-control is active · Continue here, on your phone, or at
// https://claude.ai/code/session_<id>". The literal "/remote-control"
// (without the surrounding "is active" phrase) is enough — neither the
// welcome box nor the Remote Control menu's body items render the bare
// token in a way that would false-positive the check.
const claudeRemoteBodyIndicator = "/remote-control"

// claudeFooterScanLines bounds Remote Control status/menu detection to the
// bottom of Claude Code's TUI. The status area is not a single fixed row: mode,
// model, effort, and keyboard-hint rows can render below /rc or the menu prompt.
// Six rows covers the observed variants while staying well clear of the
// welcome box, where workdir text must not be mistaken for connection state.
const claudeFooterScanLines = 6

// claudeRemoteBodyScanLines bounds the secondary, body-text scan added for
// claude 2.1.248+. It only fires when the footer check misses; keeping the
// window small keeps the cost negligible and the false-positive surface
// minimal (the body is mostly conversation content that mentions neither
// indicator while the session is idle).
const claudeRemoteBodyScanLines = 30

// compactOnUpdateEnabled reports whether the nightly update should compact
// and always restart (true, the default — preserves behavior for any
// instance that doesn't set this field, including everything provisioned
// before this setting existed) or fall back to the old
// version-change-only restart behavior (false). See
// CreateInstanceRequest.compact_on_update's doc comment in the proto for
// this field's values.
func compactOnUpdateEnabled(fields map[string]string) bool {
	switch fields["AGENTMUX_COMPACT_ON_UPDATE"] {
	case "off", "0", "false", "no":
		return false
	default:
		return true
	}
}

// RunClaudeCode is `agentmux session run --instance NAME` for the
// claude-code agent: idempotently ensures the instance's tmux session is
// running the claude CLI with Remote Control (and --resume, if the
// registry has one), matching backends/claude-code/rc-start.sh. Runs as
// the instance's target user already (the unit's User= directive), so no
// privilege dropping is needed here.
func RunClaudeCode(name string) error {
	fields, err := registry(name)
	if err != nil {
		return err
	}
	session := sessionNameOf(fields, "agentmux")
	socket := tmuxSocket(name)
	workdir := fields["AGENTMUX_WORKDIR"]
	display := fields["AGENTMUX_DISPLAY_NAME"]
	if display == "" {
		display = session
	}
	resume := fields["AGENTMUX_RESUME"]

	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return fmt.Errorf("creating workdir %s: %w", workdir, err)
	}

	tmux := func(args ...string) *exec.Cmd { return withPath("tmux", args...) }

	if hasSession(socket, session) {
		ensureClaudeAuthNotified(name, fields["AGENTMUX_RUN_USER"], display)
		return ensureClaudeRemoteControl(tmux, name, socket, session)
	}

	model := fields[provision.ClaudeModelKey]
	if home, err := os.UserHomeDir(); err == nil {
		model = claudeModelForLaunch(name, home, workdir, resume, fields)
	}
	claudeArgs := claudeLaunchArgs(display, resume, prepareClaudeSettings(name, workdir, fields), model, fields[provision.ClaudeEffortKey])
	// exec.Command takes args as a slice, not a shell string, so unlike
	// rc-start.sh there's no manual shell-quoting to get right here.
	// Task instances stamp the session with the task identity (see
	// liveguard): only via -e flags, never argv, so the name stays out of
	// the world-readable process table. tmux 3.x's new-session takes one
	// -e per variable before the command, applying to that session's
	// initial pane (confirmed live against tmux 3.4).
	tmuxArgs := append([]string{"-L", socket, "new-session", "-d", "-s", session, "-c", workdir}, taskSessionEnvArgs(name)...)
	tmuxArgs = append(tmuxArgs, launchEnvArgs(fields)...)
	tmuxArgs = append(tmuxArgs, append([]string{"claude"}, claudeArgs...)...)
	cmd := withPath("tmux", tmuxArgs...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("starting tmux session %s: %w: %s", session, err, out)
	}
	// A fresh --resume can itself land on Claude Code's own Remote Control
	// confirmation menu (see ensureClaudeRemoteControl's doc comment) with no
	// self-recovery of its own, and the periodic tick that would otherwise
	// catch it may be minutes away. Give it one immediate chance here too —
	// ensureClaudeRemoteControl already defers harmlessly (returns nil) if
	// the pane is still busy replaying a large transcript, in which case the
	// next tick covers it exactly as before.
	return ensureClaudeRemoteControl(tmux, name, socket, session)
}

// taskSessionEnvArgs is the tmux new-session -e pair stamping the task
// identity (see liveguard) on a task-* instance's pane: one -e per
// variable, before the command. Non-task instances get nothing — the
// guard ignores them either way. Amp run children get the same pair via
// AmpRunEnv in amprun.go.
func taskSessionEnvArgs(name string) []string {
	if !strings.HasPrefix(name, liveguard.TaskPrefix) {
		return nil
	}
	return []string{"-e", liveguard.InstanceEnv + "=" + name, "-e", liveguard.TaskEnv + "=1"}
}

// claudeUpdaterOffEnv turns off Claude Code's own background updater in an
// instance's pane. Every instance of a run user shares one install, and
// each running claude otherwise reinstalls it on its own schedule: the
// package is briefly missing mid-reinstall, so `claude` vanishes for every
// other session and shell, and two sessions updating at once race each
// other. The nightly update (updateClaudeCode) is the one path that updates,
// one instance at a time under the npm lock. Claude Code's docs say this
// variable stops only the background check: `claude update` still works,
// and the nightly run doesn't inherit the pane's environment anyway.
const claudeUpdaterOffEnv = "DISABLE_AUTOUPDATER=1"

// launchEnvArgs is one tmux new-session -e pair per variable stored with the
// instance (see provision.EnvKeyPrefix), so the agent has its telemetry
// settings from its first moment and again after every restart, then the
// pair turning off claude's own updater (claudeUpdaterOffEnv). That pair
// comes last so a stored variable of the same name can't turn the updater
// back on. Values go only through -e, never claude's argv. An instance made
// before the updater pair existed gets it at its next restart, which the
// nightly update already does, since nothing here is stored.
func launchEnvArgs(fields map[string]string) []string {
	var args []string
	for _, kv := range provision.EnvFromRegistry(fields) {
		args = append(args, "-e", kv)
	}
	return append(args, "-e", claudeUpdaterOffEnv)
}

// claudeLaunchArgs builds the arguments after `claude`. settingsPath is
// the per-instance allow-file settings file, or "" for none. model is
// claudeModelForLaunch's answer and effort the instance's pin, or "" for none; with
// neither pin or allow-files the arguments are what instances always got.
func claudeLaunchArgs(display, resume, settingsPath, model, effort string) []string {
	args := []string{"--remote-control", display}
	if model != "" {
		args = append(args, "--model", model)
	}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	if resume != "" {
		args = append(args, "--resume", resume)
	}
	if settingsPath != "" {
		args = append(args, "--settings", settingsPath)
	}
	return args
}

// claudeAllowSettingsPath is where an instance's generated settings live:
// outside the workdir (so they can't be committed or edited by the agent's
// git operations), in a dot directory so no instance's default workdir
// (~/.agentmux/<name>) can collide with it.
func claudeAllowSettingsPath(home, name string) string {
	return filepath.Join(home, ".agentmux", ".settings", name+".claude.json")
}

// prepareClaudeSettings (re)writes the instance's generated settings from
// the registry and returns their path, or "" when there is nothing to
// say (only when the agentmux binary can't be found for the usage hook and
// there are no usable allow-files and no pinned speed), in which case any
// stale settings file is removed. It never fails the launch: a problem is logged
// and the session starts without that part. Runs as the instance's own
// user, so the files are owned by it without any chown.
//
// The file carries three things: the read/edit grant for allow-files, the
// pinned speed, and the completed-turn usage Stop hook (see usagehook.go),
// which every instance gets. Claude Code has no fast-mode flag, only the fastMode
// setting, so "fast" writes fastMode: true and "standard" writes
// fastMode: false (which also overrides a fast mode the account saved).
func prepareClaudeSettings(name, workdir string, fields map[string]string) string {
	home, herr := os.UserHomeDir()
	if herr != nil {
		fmt.Fprintf(os.Stderr, "%s: settings: resolving home: %v\n", name, herr)
		return ""
	}
	path := claudeAllowSettingsPath(home, name)
	var data []byte
	files, err := allowfiles.Decode(fields[allowfiles.RegistryKey])
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: allow-file: %v\n", name, err)
	}
	files, warns := allowfiles.Existing(files)
	for _, w := range warns {
		fmt.Fprintf(os.Stderr, "%s: allow-file: skipping: %s\n", name, w)
	}
	if len(files) > 0 {
		blocked := allowfiles.ClaudeBlocksOutsideReads(
			filepath.Join(home, ".claude", "settings.json"),
			filepath.Join(workdir, ".claude", "settings.json"),
			filepath.Join(workdir, ".claude", "settings.local.json"),
		)
		var warns []string
		data, warns, err = allowfiles.ClaudeSettings(files, blocked)
		for _, w := range warns {
			fmt.Fprintf(os.Stderr, "%s: allow-file: %s\n", name, w)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: allow-file: rendering settings: %v\n", name, err)
			data = nil
		}
	}
	data, err = claudeSettingsWithSpeed(data, fields[provision.ClaudeSpeedKey])
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: settings: speed %q: %v\n", name, fields[provision.ClaudeSpeedKey], err)
	}
	if withHook, err := claudeSettingsWithUsageHook(data, claudeUsageHookCommand(name)); err != nil {
		fmt.Fprintf(os.Stderr, "%s: settings: usage hook: %v\n", name, err)
	} else {
		data = withHook
	}
	if len(data) == 0 {
		_ = os.Remove(path)
		return ""
	}
	if err := writeFileAtomic(path, data); err != nil {
		fmt.Fprintf(os.Stderr, "%s: settings: writing %s: %v\n", name, path, err)
		return ""
	}
	return path
}

// claudeSettingsWithSpeed adds the fastMode setting for a pinned speed to
// the rendered settings JSON (empty means none yet). No pin, or an unknown
// one, returns data unchanged.
func claudeSettingsWithSpeed(data []byte, speed string) ([]byte, error) {
	var fast bool
	switch speed {
	case provision.ClaudeSpeedFast:
		fast = true
	case provision.ClaudeSpeedStandard:
	default:
		return data, nil
	}
	doc := map[string]any{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &doc); err != nil {
			return data, err
		}
	}
	doc["fastMode"] = fast
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return data, err
	}
	return append(out, '\n'), nil
}

// writeFileAtomic writes data to path (0600) via a rename, creating its
// directory 0700, so claude never reads a half-written settings file.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// StopClaudeCode is the instance unit's ExecStop.
func StopClaudeCode(name string) error {
	fields, err := registry(name)
	if err != nil {
		return err
	}
	session := sessionNameOf(fields, "agentmux")
	socket := tmuxSocket(name)
	_ = withPath("tmux", "-L", socket, "kill-session", "-t", session).Run()
	return nil
}

// UpdateClaudeCode is `agentmux session update --instance NAME`: checks for
// a new Claude Code version and restarts the session only if it changed or
// the session isn't running. Platform-specific (claudecode_linux.go /
// claudecode_darwin.go): Linux runs as root and needs runas to drop to the
// instance's run user plus systemctl to restart; macOS runs as the
// instance's own user already and restarts by calling StopClaudeCode/
// RunClaudeCode directly, with no service manager involved.
func UpdateClaudeCode(name string) error {
	return updateClaudeCode(name)
}

// claudeRemoteConnected checks the bottom of the pane for either the
// legacy /rc footer token (claude <= 2.1.247) or the body substring
// claude 2.1.248+ uses instead. Checking the whole pane is unsafe:
// workdir text renders in the welcome box and can contain lookalike
// "rc" strings, so the footer check stays narrow. The body check uses
// a still-bounded window for the /remote-control substring.
func claudeRemoteConnected(tmux func(args ...string) *exec.Cmd, socket, session string) bool {
	return ClaudePaneRemoteConnected(lastPaneLines(tmux, socket, session, claudeRemoteBodyScanLines))
}

// ClaudePaneRemoteConnected reports whether a captured Claude Code pane
// shows Remote Control as connected. It is exported for the host-wide
// doctor so health checks and the per-instance self-heal use exactly the
// same detection rule.
//
// Currently always true — both known indicators (claudeRemoteFooterIndicator
// for claude-code <= 2.1.247, claudeRemoteBodyIndicator for 2.1.248 through
// roughly 2.1.268) have stopped appearing. Confirmed live against
// claude-code 2.1.271 on a Linux host (2026-09-15): three genuinely
// Remote-Control-connected sessions (verified with their own user) showed
// NEITHER indicator anywhere in a full-width (220-column), 200-line
// scrollback capture, well past every scan window either constant was ever
// bounded to. 2.1.269-2.1.271's changelogs record ongoing Remote Control UI
// churn with no line calling out a removed indicator, so this is presumed
// an undocumented rendering change rather than Remote Control itself going
// away.
//
// Returning false here instead (the pre-2026-09-15 behavior, and the
// naive-looking "fix" of resurrecting the old footer/body scan) reproduced
// as confirmed active production harm rather than a mere false alarm: this
// function also gates ensureClaudeRemoteControl's reconnect attempt, so
// every up-to-date instance looked permanently disconnected and got real
// `/remote-control` keystrokes sent into its live, already-connected
// session on every idle tick — confirmed via journalctl: "remote control
// still not connected after toggling" logged every 5 minutes for every
// claude-code instance on this host, all day. Non-destructive (the
// resulting confirmation menu dismisses via Escape/"Continue", per
// claudeRemoteMenuFooter) but real, visible disruption for anyone watching
// live via phone or browser — and the same false "disconnected" also
// silently blocked Discord collaboration delivery (collaborationPaneSafe)
// and false-alarmed the doctor (remote-disconnected) on every host running
// a current CLI.
//
// This trades away the ability to detect a genuine disconnect until a
// reliable current-version indicator is found, in exchange for stopping
// that confirmed active harm now. Whoever restores real detection can
// reintroduce a bounded footer/body scan for the new indicator (if any) the
// same way claudeRemoteMenuOpen still does for the still-working menu
// check below.
func ClaudePaneRemoteConnected(pane string) bool {
	return true
}

// claudeRemoteMenuFooter is the prompt on Claude Code's Remote Control
// confirmation menu (Disconnect this session / Show QR code / Continue),
// which /remote-control opens whenever it's invoked while already connected
// (confirmed live against v2.1.220 — this is not the same as the plain
// connect/disconnect toggle applied when currently disconnected, which takes
// effect immediately with no menu). While this menu is up it covers the
// footer window claudeRemoteConnected reads, so a disconnected-looking pane
// may really just be this menu sitting on top of a still-live connection.
const claudeRemoteMenuFooter = "Esc to continue"

func claudeRemoteMenuOpen(tmux func(args ...string) *exec.Cmd, socket, session string) bool {
	return ClaudePaneRemoteMenuOpen(lastPaneLines(tmux, socket, session, claudeFooterScanLines))
}

// ClaudePaneRemoteMenuOpen reports the known Remote Control confirmation menu
// that safely closes with Escape.
func ClaudePaneRemoteMenuOpen(pane string) bool {
	return strings.Contains(pane, claudeRemoteMenuFooter)
}

// dismissClaudeRemoteMenuIfOpen closes the Remote Control menu via Escape —
// the same as selecting its default-highlighted "Continue" entry, which
// leaves the connection exactly as it already was. That makes this always
// safe to call speculatively: it's a no-op if the menu isn't open, and a
// no-op on connection state if it is.
func dismissClaudeRemoteMenuIfOpen(tmux func(args ...string) *exec.Cmd, socket, session string) (bool, error) {
	if !claudeRemoteMenuOpen(tmux, socket, session) {
		return false, nil
	}
	if err := tmux("-L", socket, "send-keys", "-t", session, "Escape").Run(); err != nil {
		return false, fmt.Errorf("dismissing remote control menu in %s: %w", session, err)
	}
	return true, nil
}

// claudeTrustDialogIndicator is the distinctive prompt text on Claude
// Code's workspace-trust confirmation screen ("Do you trust the files in
// this folder?"), shown on the very first launch against a workdir the
// trust store (~/.claude.json's per-project hasTrustDialogAccepted) doesn't
// yet recognize — e.g. right after the workdir is renamed/moved, which
// changes its key in that store even though nothing about the project
// itself changed. Unlike claudeRemoteMenuFooter this isn't confined to the
// footer, so the check below scans the whole pane rather than a bounded
// window.
const claudeTrustDialogIndicator = "Is this a project you created or one you trust?"

// claudeTrustDialogOpen reports whether session's pane is sitting on the
// workspace-trust screen. See ensureClaudeRemoteControl's use of this: that
// screen is a selection menu defaulted to "No, exit", not a running Claude
// Code session, so blindly sending the reconnect keystrokes into it (as
// happened before this check existed) submits Enter on that default and
// kills the process outright — confirmed live as the actual cause of an
// instance repeatedly, silently dying seconds after every restart with no
// error, right after a workdir rename left it looking "dead" for reasons
// that had nothing to do with Remote Control at all.
func claudeTrustDialogOpen(tmux func(args ...string) *exec.Cmd, socket, session string) bool {
	out, err := tmux("-L", socket, "capture-pane", "-p", "-t", session).Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), claudeTrustDialogIndicator)
}

func lastPaneLines(tmux func(args ...string) *exec.Cmd, socket, session string, count int) string {
	if count <= 0 {
		return ""
	}
	out, err := tmux("-L", socket, "capture-pane", "-p", "-t", session).Output()
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) == 0 {
		return ""
	}
	start := len(lines) - count
	if start < 0 {
		start = 0
	}
	return strings.Join(lines[start:], "\n")
}

// ensureClaudeRemoteControl works around Claude Code's own Remote Control
// bug (anthropics/claude-code#31853): the server drops the websocket every
// ~25 minutes and, after the third drop, gives up reconnecting for good with
// no client-side recovery. The fix is a single idempotent slash command, so
// it's cheap enough to run on every periodic `session run` tick rather than
// waiting for the nightly update.
//
// It also guards against Claude Code's confirmation menu (see
// claudeRemoteMenuFooter): if a previous toggle — ours or a human's/another
// agent's — left that menu open, claudeRemoteConnected can't see the "/rc"
// footer behind it and would otherwise report "disconnected" forever and
// leave the pane visibly wedged on the menu. Dismissing it before and after
// toggling makes this self-healing regardless of how the menu got there.
// errRemoteControlUnconfirmed marks ensureClaudeRemoteControl's own "gave
// up waiting for the reconnect to show up" case, as distinct from a real
// tmux/OS failure: claudeRemoteConnected can't see any indicator at all in
// a long-scrolled pane (Claude Code only prints it once, right after the
// welcome box, not as persistent footer chrome the way older versions
// did), so this case is expected to fire on healthy, already-connected,
// long-running sessions -- not just genuinely disconnected ones -- and
// isn't reliable enough to fail the tick over.
var errRemoteControlUnconfirmed = errors.New("remote control reconnect unconfirmed")

// errClaudeTrustDialogOpen marks ensureClaudeRemoteControl's refusal to type
// into a pane sitting on the workspace-trust screen — see
// claudeTrustDialogOpen's doc comment for why sending keystrokes there is
// actively dangerous rather than merely unhelpful.
var errClaudeTrustDialogOpen = errors.New("claude workspace trust dialog is open")

// claudeTrustDialogNotifyField debounces the Discord notification in
// handleClaudeTrustDialog so a still-open trust dialog doesn't re-notify on
// every few-minute tick, and gets cleared once the dialog is resolved so a
// future occurrence notifies again instead of staying silenced forever —
// mirroring ensureClaudeAuthNotified's own debounce fields below.
const claudeTrustDialogNotifyField = "AGENTMUX_TRUST_DIALOG_NOTIFIED"

// handleClaudeTrustDialog reports whether session's pane is on the
// workspace-trust screen and, the first time it sees this for name, sends a
// Discord notification if one is configured: unlike errRemoteControlUnconfirmed,
// this genuinely blocks the instance until a human accepts the prompt once,
// so it's worth surfacing rather than silently retrying forever.
func handleClaudeTrustDialog(tmux func(args ...string) *exec.Cmd, name, socket, session string) bool {
	open := claudeTrustDialogOpen(tmux, socket, session)
	fields, err := registry(name)
	if err != nil {
		return open
	}
	notified := fields[claudeTrustDialogNotifyField] == "true"
	switch {
	case open && !notified:
		msg := fmt.Sprintf("🟡 %s: stuck on Claude Code's workspace-trust prompt (often follows a workdir rename) — accept it once interactively (run `claude` in that workdir) to unblock.", session)
		outcome, sendErr := alerts.Sender{Home: runas.CurrentUserHome(), Logf: logAlert(name)}.Send(alerts.WorkspaceTrust, name, msg)
		if sendErr != nil {
			fmt.Printf("warning: sending Discord notification for %s: %v\n", name, sendErr)
		} else if outcome == alerts.Sent {
			_ = SetRegistryField(name, claudeTrustDialogNotifyField, "true")
		}
	case !open && notified:
		_ = SetRegistryField(name, claudeTrustDialogNotifyField, "false")
	}
	return open
}

func ensureClaudeRemoteControl(tmux func(args ...string) *exec.Cmd, name, socket, session string) error {
	if claudeRemoteConnected(tmux, socket, session) {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolving home for %s: %w", session, err)
	}
	// Non-blocking: another routine (a Discord collab delivery, or the
	// nightly compact) may already be mid-send to this pane. Skip this
	// tick rather than risk our keystrokes landing in its still-unsubmitted
	// input line — the next tick, a few minutes away, retries.
	_, err = withTmuxInputLock(home, nil, name, false, func() error {
		if handleClaudeTrustDialog(tmux, name, socket, session) {
			return errClaudeTrustDialogOpen
		}
		if dismissed, dismissErr := dismissClaudeRemoteMenuIfOpen(tmux, socket, session); dismissErr != nil {
			return dismissErr
		} else if dismissed {
			time.Sleep(500 * time.Millisecond)
			if claudeRemoteConnected(tmux, socket, session) {
				return nil // the menu was hiding an already-live connection
			}
		}
		// Never type into a pane mid-response; if it's busy, skip this tick and
		// let the next one (a few minutes away) retry instead of blocking.
		if err := waitForPaneIdle(tmux, socket, session, remoteControlIdleStable, remoteControlIdleTimeout); err != nil {
			return nil
		}
		if claudeRemoteConnected(tmux, socket, session) {
			return nil // reconnected on its own while we were checking idle
		}
		if err := tmux("-L", socket, "send-keys", "-t", session, "/remote-control", "Enter").Run(); err != nil {
			return fmt.Errorf("sending /remote-control to %s: %w", session, err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if claudeRemoteConnected(tmux, socket, session) {
				return nil
			}
			// Disconnected really means disconnected here (unlike above), so
			// invoking /remote-control should reconnect immediately with no
			// menu. Seeing the menu instead means the state flipped to
			// connected in the race between our checks and the send-keys above;
			// dismissing leaves it connected, which is what we want.
			if dismissed, dismissErr := dismissClaudeRemoteMenuIfOpen(tmux, socket, session); dismissErr != nil {
				return dismissErr
			} else if dismissed {
				time.Sleep(300 * time.Millisecond)
				continue
			}
			time.Sleep(500 * time.Millisecond)
		}
		return errRemoteControlUnconfirmed
	})
	if errors.Is(err, errRemoteControlUnconfirmed) {
		// Not a failure: logged so it's still visible in the unit's journal
		// if someone goes looking, but doesn't fail the tick or page anyone
		// -- see errRemoteControlUnconfirmed's doc comment for why this
		// specific case can't be trusted as a real signal.
		fmt.Printf("warning: %s: remote control still not connected after toggling (detection is unreliable for long-scrolled sessions, not treated as a failure)\n", session)
		return nil
	}
	if errors.Is(err, errClaudeTrustDialogOpen) {
		// Also not a tick failure -- see errClaudeTrustDialogOpen's doc
		// comment. Loud on purpose: unlike the case above, this one genuinely
		// blocks the instance until a human accepts the prompt.
		fmt.Printf("warning: %s: workspace trust dialog is open, refusing to send Remote Control keystrokes into it (would select the default \"No, exit\" and kill the session); accept the prompt once interactively to unblock\n", session)
		return nil
	}
	return err
}

// ensureClaudeAuthNotified checks name's Claude Code OAuth token expiry
// (Linux only today — see provision.CheckTokenExpiry's doc comment on the
// macOS gap) and sends a Discord notification the first time it crosses
// into "expiring soon" or "already expired," debounced via two registry
// fields so a 5-minute tick doesn't resend the same notification forever.
// Never returns an error: a broken Discord webhook or an unsupported
// platform shouldn't stop RunClaudeCode's own tmux/remote-control self-heal,
// so problems here are logged, not propagated. The expiring/expired
// messages point at `agentmux auth login`, which prints the authorize URL
// for completion on another computer when this host has no browser.
func ensureClaudeAuthNotified(name, runUser, displayName string) {
	status, err := provision.CheckTokenExpiry("claude-code", runUser)
	if err != nil {
		fmt.Printf("warning: checking token expiry for %s: %v\n", name, err)
		return
	}
	if !status.Supported {
		return
	}

	fields, err := registry(name)
	if err != nil {
		fmt.Printf("warning: re-reading registry for %s: %v\n", name, err)
		return
	}

	now := time.Now()
	expired := !status.RefreshExpiresAt.IsZero() && now.After(status.RefreshExpiresAt)
	expiringSoon := !expired && !status.RefreshExpiresAt.IsZero() && status.RefreshExpiresAt.Sub(now) < authExpiryWarnWindow
	notifiedExpired := fields["AGENTMUX_AUTH_NOTIFIED_EXPIRED"] == "true"
	notifiedSoon := fields["AGENTMUX_AUTH_NOTIFIED_EXPIRING"] == "true"

	// done is whether this has been dealt with. Only a failed send is worth
	// another try on the next tick.
	notify := func(stage alerts.LoginStage, msg string) (done bool) {
		sender := alerts.Sender{Home: runas.CurrentUserHome(), Logf: logAlert(name)}
		if _, err := sender.SendLogin(name, stage, msg); err != nil {
			fmt.Printf("warning: sending Discord notification for %s: %v\n", name, err)
			return false
		}
		return true
	}

	switch {
	case expired && !notifiedExpired:
		if notify(alerts.LoginExpired, fmt.Sprintf("🔴 %s: Claude Code's refresh token has expired — the session will stop working on its next token refresh. Re-authenticate with: agentmux auth login -instance %s", displayName, name)) {
			_ = SetRegistryField(name, "AGENTMUX_AUTH_NOTIFIED_EXPIRED", "true")
		}
	case expiringSoon && !notifiedSoon:
		if notify(alerts.LoginExpiring, fmt.Sprintf("🟡 %s: Claude Code's refresh token expires %s — re-authenticate soon with `agentmux auth login -instance %s` to avoid an interruption.", displayName, status.RefreshExpiresAt.Format(time.RFC1123), name)) {
			_ = SetRegistryField(name, "AGENTMUX_AUTH_NOTIFIED_EXPIRING", "true")
		}
	case !expired && !expiringSoon:
		// Healthy again (e.g. the user re-authenticated) — clear both
		// flags so a future expiry gets a fresh notification instead of
		// staying silenced forever.
		if notifiedExpired {
			_ = SetRegistryField(name, "AGENTMUX_AUTH_NOTIFIED_EXPIRED", "false")
		}
		if notifiedSoon {
			_ = SetRegistryField(name, "AGENTMUX_AUTH_NOTIFIED_EXPIRING", "false")
		}
		if err := alerts.LogFor(runas.CurrentUserHome()).LoginGood(name); err != nil {
			fmt.Printf("warning: alert log for %s: %v\n", name, err)
		}
	}
}

// logAlert prints what the alert sender has to say to the tick's journal.
func logAlert(name string) func(string, ...any) {
	return func(format string, args ...any) {
		fmt.Printf("%s: "+format+"\n", append([]any{name}, args...)...)
	}
}

func hasSession(socket, session string) bool {
	return withPath("tmux", "-L", socket, "has-session", "-t", session).Run() == nil
}

func hasSessionAs(runUser, socket, session string) bool {
	return runAs(runUser, "tmux", "-L", socket, "has-session", "-t", session).Run() == nil
}

// compactAndResolveResume compacts the live session (if one is running and
// isn't already sitting on a compact boundary from a previous update — see
// below) via tmux send-keys, waiting for it to go idle first (so /compact
// doesn't land mid-response) and again afterward (so we don't restart
// before compaction finishes), then figures out which session ID a
// subsequent restart should --resume: the most recently modified session
// file for the instance's workdir (the same ~/.claude/projects scan
// ListResumableSessions uses), preferred over the registry's own
// AGENTMUX_RESUME field, which is only ever set once — at creation time,
// and only if the wizard's resume picker was used, so it's empty for most
// instances. Whatever's found gets persisted back into the registry, so
// the next restart doesn't need to look it up again.
//
// This is what keeps a long-lived session small enough that a later
// --resume never hits Claude Code's own "this session is huge, are you
// sure?" interactive prompt — which would otherwise leave the instance
// stuck waiting for input no one's there to give.
//
// If nothing happened in the session since the last time it was compacted
// (the common case for an instance that sat idle overnight-to-overnight),
// its transcript's last message is already the compact-boundary summary
// from that earlier run, and sending another /compact would be a pure
// no-op — Claude Code refuses it outright ("Not enough messages to
// compact."), which would otherwise burn idleWaitTimeout/compactTimeout
// waiting on a prompt that was never going anywhere. So that case skips
// straight to resolving the resume ID.
//
// tmux is the caller's own tmux-command builder, already carrying the
// right privilege-drop/PATH setup for its context (root-context Linux
// update vs. current-user-context macOS update).
func compactAndResolveResume(tmux func(args ...string) *exec.Cmd, name, workdir, runUser, socket, session string) (string, error) {
	if tmux("-L", socket, "has-session", "-t", session).Run() == nil {
		alreadyCompacted, err := provision.LastMessageIsCompactSummary(workdir, runUser)
		if err != nil {
			return "", fmt.Errorf("checking whether %s is already compacted: %w", session, err)
		}
		size := provision.LatestTranscriptBytes(workdir, runUser)
		if alreadyCompacted {
			fmt.Printf("%s: not compacting: nothing new since the last compact (transcript %d bytes)\n", name, size)
		} else {
			fmt.Printf("%s: compacting: new context since the last compact (transcript %d bytes before)\n", name, size)
			home, owner, err := tmuxLockHomeAndOwner(runUser)
			if err != nil {
				return "", err
			}
			// Blocking: unlike the periodic tick, this isn't time-boxed, and
			// skipping isn't an option — compaction has to happen before the
			// restart below. Waits out any Discord collab delivery or Remote
			// Control reconnect already mid-send to this pane rather than
			// racing it.
			if _, err := withTmuxInputLock(home, owner, name, true, func() error {
				if err := waitForPaneIdle(tmux, socket, session, idleStableWindow, idleWaitTimeout); err != nil {
					return fmt.Errorf("waiting for %s to go idle before compacting: %w", session, err)
				}
				if err := tmux("-L", socket, "send-keys", "-t", session, "/compact", "Enter").Run(); err != nil {
					return fmt.Errorf("sending /compact to %s: %w", session, err)
				}
				time.Sleep(3 * time.Second) // let compaction visibly start before polling for idle again
				if err := waitForPaneIdle(tmux, socket, session, idleStableWindow, compactTimeout); err != nil {
					return fmt.Errorf("waiting for %s to finish compacting: %w", session, err)
				}
				return nil
			}); err != nil {
				return "", err
			}
		}
	}

	sessions, err := provision.ListResumable(workdir, runUser)
	if err != nil {
		return "", fmt.Errorf("listing resumable sessions for %s: %w", workdir, err)
	}
	resumeID := ""
	if len(sessions) > 0 {
		resumeID = sessions[0].SessionID // newest first
	} else {
		fields, _ := registry(name)
		resumeID = fields["AGENTMUX_RESUME"]
	}
	if resumeID != "" {
		if err := SetRegistryField(name, "AGENTMUX_RESUME", resumeID); err != nil {
			return "", fmt.Errorf("persisting resume id for %s: %w", name, err)
		}
	}
	return resumeID, nil
}

// waitForPaneIdle polls session's pane content until it hasn't changed for
// stableFor, or returns an error once timeout elapses — a wedged/looping
// agent shouldn't block a nightly maintenance run forever.
func waitForPaneIdle(tmux func(args ...string) *exec.Cmd, socket, session string, stableFor, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastHash uint64
	lastChanged := time.Now()
	first := true
	for {
		out, err := tmux("-L", socket, "capture-pane", "-p", "-t", session).Output()
		if err != nil {
			return fmt.Errorf("capturing pane: %w", err)
		}
		h := fnv.New64a()
		h.Write(out)
		sum := h.Sum64()

		now := time.Now()
		if first || sum != lastHash {
			lastHash = sum
			lastChanged = now
			first = false
		}
		if now.Sub(lastChanged) >= stableFor {
			return nil
		}
		if now.After(deadline) {
			return fmt.Errorf("timed out after %s", timeout)
		}
		time.Sleep(2 * time.Second)
	}
}
