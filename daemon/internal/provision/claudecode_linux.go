package provision

import (
	"fmt"
	"github.com/m-rk/agentmux/daemon/internal/allowfiles"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"

	"github.com/m-rk/agentmux/daemon/internal/runas"
)

const defaultClaudeCodeInstance = "claude-code"

// Restart=on-failure below: `session run` can fail transiently — e.g. a
// big session resuming slowly after a needrestart sweep losing the race
// against ensureClaudeRemoteControl's 5s reconnect window. Without it,
// one transient failure leaves the unit in failed state and the session
// dead until the nightly update timer (or a human) restarts it. Valid
// for Type=oneshot (only Restart=always is forbidden).
//
// TimeoutStartSec=90: a start reads the whole chat it resumes for its model
// (8 to 11 seconds for 1.7 GB on a busy host) and then gives Remote Control
// up to about 20 seconds, which together can pass 30. The health check does
// the same work when it finds the session gone, so it has the same limit.
//
// KillMode=process: the tmux server this unit's ExecStart launches must
// survive the unit stopping/restarting (a Type=oneshot unit has no
// long-lived main process, so at stop time systemd's default
// KillMode=control-group would SIGTERM every process still in the unit's
// cgroup — including the long-lived tmux server that ExecStart left
// behind, and any unrelated process that happened to be adopted into it,
// confirmed live 2026-09-17 when restarting agentmux-minecraft.service
// killed the PaperMC game server's tmux session, which had been adopted
// into that cgroup, with only the owning unit's ExecStart around to bring
// its own session back). KillMode=none would leave ExecStop as the only
// stop path; KillMode=process keeps systemd's own SIGTERM to the main
// process while leaving the cgroup's other members alone.
const claudeCodeUnitTemplate = `[Unit]
Description=Persistent agentmux Claude Code session (%[1]s / %[2]s)
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
User=%[3]s
ExecStart=%[4]s session run --instance %[1]s
ExecStop=%[4]s session stop --instance %[1]s
TimeoutStartSec=90
KillMode=process
Restart=on-failure
RestartSec=30

[Install]
WantedBy=multi-user.target
`

const claudeCodeUpdateUnitTemplate = `[Unit]
Description=Update Claude Code CLI and restart the %[1]s / %[2]s session
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=%[3]s session update --instance %[1]s
TimeoutStartSec=1200
`

const claudeCodeTimerTemplate = `[Unit]
Description=Periodic Claude Code update for %[1]s / %[2]s

[Timer]
OnCalendar=%[3]s
Persistent=true
RandomizedDelaySec=120

[Install]
WantedBy=timers.target
`

// ExecCondition skips this run (a clean no-op, not a failure) while the
// nightly update/compact is active for the same instance: it can hold
// this session's tmux pane for 10+ minutes (idleWaitTimeout +
// compactTimeout in daemon/internal/session/claudecode.go), and the tick
// timer's own 5-minute interval has no awareness of that window at all —
// left unguarded, several ticks fire squarely inside it every single
// night. The daemon's own per-instance tmux-input lock (withTmuxInputLock)
// already makes that harmless — a tick that does fire mid-update just
// skips its own send-keys and retries next time — but skipping the
// attempt entirely here avoids the wasted invocation and its log noise.
//
// It reads the state rather than asking is-active: the update is a oneshot,
// which is "activating" for as long as it runs, and is-active doesn't count
// that. If the state can't be read, the check goes on to the next line.
//
// That line, in every family's check, brings back a session whose tmux has
// died: as root ("+"), because it restarts the session's main unit. The check
// itself then runs only if tmux was alive. See session.Repair. The unit keeps
// the default KillMode, so nothing that a check starts outlives it.
const claudeCodeTickServiceTemplate = `[Unit]
Description=Periodic health check for %[1]s / %[2]s
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
User=%[3]s
ExecCondition=/bin/sh -c '! systemctl show --property=ActiveState --value %[5]s | grep -qxE "active|activating|deactivating"'
ExecCondition=+%[4]s session repair --instance %[1]s
ExecStart=%[4]s session run --instance %[1]s
TimeoutStartSec=90
`

const claudeCodeTickTimerTemplate = `[Unit]
Description=Periodic health check timer for %[1]s / %[2]s

[Timer]
OnUnitActiveSec=%[3]d
OnBootSec=%[3]d

[Install]
WantedBy=timers.target
`

const defaultOnCalendar = "*-*-* 03:00:00 Australia/Perth"

// defaultTickIntervalSecs matches the macOS LaunchAgent's own
// defaultStartInterval: how often `session run --instance NAME` re-checks
// that the tmux session is still up and (claude-code only) that Remote
// Control is still connected — see ensureClaudeRemoteControl in
// daemon/internal/session/claudecode.go. Linux's systemd unit only ever ran
// this once at boot before, so a dead session or a dropped Remote Control
// connection (anthropics/claude-code#31853) just sat broken until someone
// noticed and restarted it by hand.
const defaultTickIntervalSecs = 300

// createClaudeCode is the native Go port of
// backends/claude-code/install.sh's Linux path: validate, resolve
// defaults, check login, pre-accept workspace trust, write the registry
// file, and install+enable the systemd unit/timer.
func createClaudeCode(opts Options) (string, error) {
	name := opts.InstanceName
	if name == "" {
		name = defaultInstanceName(opts.Agent, opts.Workdir)
	}
	if err := validateIdentifier("instance name", name); err != nil {
		return "", err
	}
	claudeModel, err := CleanClaudeModel(opts.ClaudeModel)
	if err != nil {
		return "", err
	}
	claudeEffort, err := CleanClaudeEffort(opts.ClaudeEffort)
	if err != nil {
		return "", err
	}
	claudeSpeed, err := CleanClaudeSpeed(opts.ClaudeSpeed)
	if err != nil {
		return "", err
	}
	if opts.ResumeSessionID != "" {
		if err := validateIdentifier("resume session ID", opts.ResumeSessionID); err != nil {
			return "", err
		}
	}

	sessionName := name
	if name == defaultClaudeCodeInstance {
		sessionName = "agentmux"
	}
	if err := validateIdentifier("tmux session name", sessionName); err != nil {
		return "", err
	}

	runUser := opts.RunUser
	if runUser == "" {
		return "", fmt.Errorf("run_user is required")
	}
	u, err := user.Lookup(runUser)
	if err != nil {
		return "", fmt.Errorf("looking up user %q: %w", runUser, err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)

	workdir := opts.Workdir
	if workdir == "" {
		workdir = filepath.Join(u.HomeDir, ".agentmux", name)
	}
	hostName, err := resolveHostName(opts.HostName)
	if err != nil {
		return "", err
	}

	claudeJSON := claudeJSONPath(u.HomeDir)
	displayName := DisplayNameForHost(runUser, hostName, workdir)

	if err := claudeLoggedIn(runUser); err != nil {
		return "", err
	}

	if err := ensureWorkdirForUser(workdir, u); err != nil {
		return "", err
	}

	chown := func(path string) error { return os.Chown(path, uid, gid) }
	if err := preacceptWorkspaceTrust(claudeJSON, workdir, chown); err != nil {
		fmt.Printf("warning: could not pre-accept workspace trust: %v\n", err)
	}

	serviceName := "agentmux-" + name + ".service"
	updateServiceName := "agentmux-" + name + "-update.service"
	timerName := "agentmux-" + name + "-update.timer"
	tickServiceName := "agentmux-" + name + "-tick.service"
	tickTimerName := "agentmux-" + name + "-tick.timer"

	allowFiles, err := prepareAllowFiles(opts, workdir)
	if err != nil {
		return "", err
	}

	envFields, err := telemetryEnvFor(opts)
	if err != nil {
		return "", err
	}
	regPath, err := writeRegistry(name, append([]kv{
		{"AGENTMUX_INSTANCE_NAME", name},
		{"AGENTMUX_SESSION_NAME", sessionName},
		{"AGENTMUX_TMUX_SESSION_NAME", sessionName},
		{"AGENTMUX_DISPLAY_NAME", displayName},
		{"AGENTMUX_HOST_NAME", hostName},
		{"AGENTMUX_RUN_USER", runUser},
		{"AGENTMUX_SERVICE_NAME", serviceName},
		{"AGENTMUX_WORKDIR", workdir},
		{allowfiles.RegistryKey, allowFiles},
		{"AGENTMUX_RESUME", opts.ResumeSessionID},
		{"AGENTMUX_COMPACT_ON_UPDATE", opts.CompactOnUpdate},
		{ClaudeModelKey, claudeModel},
		{ClaudeModelAtKey, ClaudePinTime(claudeModel)},
		{ClaudeEffortKey, claudeEffort},
		{ClaudeSpeedKey, claudeSpeed},
	}, envFields...))
	if err != nil {
		return "", err
	}
	if err := chownRegistryForUser(name, u); err != nil {
		return "", err
	}

	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolving current executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}

	if err := installClaudeCodeUnits(name, sessionName, runUser, self, serviceName, updateServiceName, timerName, tickServiceName, tickTimerName); err != nil {
		return "", err
	}

	return fmt.Sprintf("Created instance %q (registry: %s). Reattach with: sudo -u %s tmux -L agentmux-%s attach -t %s",
		name, regPath, runUser, name, sessionName), nil
}

// claudeLoggedIn checks login (with one retry) by dropping privileges to
// runUser, since this provisioner runs as root; see checkClaudeLogin.
func claudeLoggedIn(runUser string) error {
	return checkClaudeLogin(fmt.Sprintf(" for user %q", runUser), func() *exec.Cmd {
		return runas.Command(runUser, "claude", "auth", "status", "--json")
	})
}

func installClaudeCodeUnits(name, sessionName, runUser, binPath, serviceName, updateServiceName, timerName, tickServiceName, tickTimerName string) error {
	unit := fmt.Sprintf(claudeCodeUnitTemplate, name, sessionName, runUser, binPath)
	updateUnit := fmt.Sprintf(claudeCodeUpdateUnitTemplate, name, sessionName, binPath)
	timer := fmt.Sprintf(claudeCodeTimerTemplate, name, sessionName, defaultOnCalendar)
	tickService := fmt.Sprintf(claudeCodeTickServiceTemplate, name, sessionName, runUser, binPath, updateServiceName)
	tickTimer := fmt.Sprintf(claudeCodeTickTimerTemplate, name, sessionName, defaultTickIntervalSecs)

	if err := os.WriteFile("/etc/systemd/system/"+serviceName, []byte(unit), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile("/etc/systemd/system/"+updateServiceName, []byte(updateUnit), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile("/etc/systemd/system/"+timerName, []byte(timer), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile("/etc/systemd/system/"+tickServiceName, []byte(tickService), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile("/etc/systemd/system/"+tickTimerName, []byte(tickTimer), 0o644); err != nil {
		return err
	}

	if err := runSystemctl("daemon-reload"); err != nil {
		return err
	}
	if err := runSystemctl("enable", "--now", serviceName); err != nil {
		return err
	}
	if err := runSystemctl("enable", "--now", timerName); err != nil {
		return err
	}
	if err := runSystemctl("enable", "--now", tickTimerName); err != nil {
		return err
	}
	return nil
}

func runSystemctl(args ...string) error {
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl %v: %w: %s", args, err, out)
	}
	return nil
}
