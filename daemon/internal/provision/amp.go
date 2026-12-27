package provision

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/m-rk/agentmux/daemon/internal/runas"
)

const defaultAmpInstance = "amp"

// maxAmpRunnerIDLen is the DNS label limit. amp's own docs only say
// "Runner IDs must be valid hostnames and are case-insensitive. Amp
// preserves the casing you provide." — no length is stated, and the
// installed CLI (0.0.1789300838-gde32db) accepts any string locally and
// only validates server-side once authenticated, so the limit that a
// "valid hostname" implies is applied here rather than discovered.
const maxAmpRunnerIDLen = 63

// AmpRunnerIDForInstance derives the --runner-id for an instance: the
// instance name with any trailing -<agent> suffix stripped (so the runner
// on ampcode.com is the clean project name, not the agentmux-suffixed
// instance name), plus the host name.
//
// The host suffix keeps runner IDs unique across hosts. amp's runner
// registry is shared, so two hosts creating instances with the same name
// would otherwise register the same runner ID and the second runner exits
// shortly after starting (confirmed live: a duplicate `mergentic` runner on
// a second host exited with code 130 about a second after starting, with
// nothing logged — fixed by hand-suffixing the registry to
// `mergentic-host-a`). Runner IDs already stored in existing
// registries keep working unchanged: the session layer prefers the recorded
// value and only derives for registries that predate the field, and that
// fallback deliberately does not add a host suffix (those old instances
// registered their plain IDs).
//
// An empty host means "no suffix" (the historical derivation); a host with
// no usable characters is an error rather than a silently unsuffixed ID.
func AmpRunnerIDForInstance(instance, agent, host string) (string, error) {
	base, err := AmpRunnerID(strings.TrimSuffix(instance, "-"+agent))
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(host) == "" {
		return base, nil
	}
	hostID, err := AmpRunnerID(host)
	if err != nil {
		return "", fmt.Errorf("host name %q contains no characters usable in an amp runner ID: %w", host, err)
	}
	// Re-sanitize the join rather than concatenating blindly: the result
	// must still fit the single-label length limit.
	return AmpRunnerID(base + "-" + hostID)
}

// AmpRunnerID converts an agentmux instance name into the value passed to
// `amp --runner-id`. agentmux's own validateIdentifier accepts dots and
// underscores (`[A-Za-z0-9._-]+`), neither of which belongs in a single DNS
// label: an underscore is not a legal hostname character at all, and a dot
// would silently turn one instance name into a multi-label name. So this is
// deliberately stricter than validateIdentifier rather than reusing it —
// see amp's runner docs (ampcode.com/docs/cli/runners) for the hostname
// requirement.
//
// The result is lowercased (amp treats IDs case-insensitively, so folding
// the case costs nothing and makes the value stable), has every character
// outside [a-z0-9-] replaced with a hyphen, collapses runs of hyphens, and
// is trimmed of leading/trailing hyphens — a label may not start or end
// with one. It is idempotent: feeding an already-valid ID back through it
// returns the same string, which is what lets callers sanitize a registry
// value they didn't compute themselves without having to tell the two cases
// apart.
//
// An input that sanitizes away to nothing is an error rather than a
// silently-invented fallback: a runner ID is how a human finds this machine
// in ampcode.com's runner list, so quietly substituting something
// unrecognizable would be worse than refusing.
func AmpRunnerID(instance string) (string, error) {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(instance)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			// Everything else — '.', '_', and anything a hand-edited
			// registry might hold — becomes a hyphen, collapsed below.
			b.WriteByte('-')
		}
	}
	id := b.String()
	for strings.Contains(id, "--") {
		id = strings.ReplaceAll(id, "--", "-")
	}
	id = strings.Trim(id, "-")
	if len(id) > maxAmpRunnerIDLen {
		// Trim again: truncation can leave a trailing hyphen behind.
		id = strings.Trim(id[:maxAmpRunnerIDLen], "-")
	}
	if id == "" {
		return "", fmt.Errorf("instance name %q contains no characters usable in an amp runner ID (which must be a valid hostname)", instance)
	}
	return id, nil
}

// opTokenFileName is the service account token file both the provisioner's
// auth probes and the session launcher read, relative to the run user's
// home.
const opTokenFileName = ".config/op/service_account_token"

// ampOpAuthCmd builds `amp usage` run the way an amp instance's runner
// will run (see session.ExecAmp): through `op run` with the instance's
// op env-file, so an instance authenticated by an injected AMP_API_KEY is
// checked against that key and not the stored login. It returns nil when
// the instance has no env-file under home. buildCmd constructs the
// privilege-dropped (Linux) or current-user (macOS) command; the token is
// appended to its environment so the probe authenticates to 1Password
// without the value ever touching argv.
func ampOpAuthCmd(home, name string, buildCmd func(name string, args ...string) *exec.Cmd) (*exec.Cmd, error) {
	envFile := filepath.Join(home, ".agentmux", "env", name+".env")
	if info, err := os.Stat(envFile); err != nil || !info.Mode().IsRegular() {
		return nil, nil
	}
	tokPath := filepath.Join(home, opTokenFileName)
	tok, err := os.ReadFile(tokPath)
	if err != nil || strings.TrimSpace(string(tok)) == "" {
		return nil, fmt.Errorf("1Password service account token %s is missing or empty; needed by %s", tokPath, envFile)
	}
	cmd := buildCmd("op", "run", "--env-file="+envFile, "--", "/usr/bin/env", "-u", "OP_SERVICE_ACCOUNT_TOKEN", "amp", "usage")
	cmd.Env = append(cmd.Environ(), "OP_SERVICE_ACCOUNT_TOKEN="+strings.TrimSpace(string(tok)), runas.AmpUpdaterOff)
	return cmd, nil
}

// AmpSplitDirs splits a comma-separated --dir list into trimmed non-empty
// paths, in order. Exported so the session layer resolves the same registry
// value the provisioner wrote, without either side reimplementing the
// split (see ampLaunchArgs). It does not validate: the provisioner rejects
// non-absolute paths up front, and the session layer skips them defensively
// for hand-edited registries that bypassed provisioning.
func AmpSplitDirs(dirs string) []string {
	var out []string
	for _, d := range strings.Split(dirs, ",") {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, d)
		}
	}
	return out
}

// discoverFlag renders AmpDiscoverDirs for the registry: "1" or "". The
// session layer treats "1" as on, anything else as off.
func discoverFlag(discover bool) string {
	if discover {
		return "1"
	}
	return ""
}

// ampManagedUpdate reports whether the nightly agentmux-driven `amp
// update` unit should be installed for the instance: "" or "on" (the
// default, current behavior) means yes; "off" means the runner
// self-updates via amp.runner.autoUpdate.enabled and an agentmux-driven
// update would fight its own updater. Anything else is a caller error,
// refused here rather than silently treated as on.
func ampManagedUpdate(update string) (bool, error) {
	switch update {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("amp update mode must be \"\", \"on\", or \"off\", got %q", update)
	}
}

// rejectUnsupportedAmpOptions refuses the provider-family knobs on an amp
// instance instead of silently ignoring them. amp's headless runner takes
// its model and account entirely from the signed-in Amp account
// (`amp --no-tui --runner-id <id> --remote-control-terminal` has no
// provider/model/base-URL/API-key arguments at all), and amp has no
// --resume equivalent, so a caller passing any of these has misunderstood
// something and deserves to be told rather than to watch the setting
// vanish. This is amp's counterpart to validateSupportedAgentProvider,
// which only guards the zero/opencode/kilo family that actually has a
// provider to validate.
func rejectUnsupportedAmpOptions(opts Options) error {
	for _, unsupported := range []struct{ flag, value string }{
		{"-provider", opts.Provider},
		{"-model", opts.Model},
		{"-provider-base-url", opts.BaseURL},
		{"-provider-api-key-env", opts.APIKeyEnv},
		{"-resume", opts.ResumeSessionID},
		{"-compact", opts.CompactOnUpdate},
	} {
		if strings.TrimSpace(unsupported.value) != "" {
			return fmt.Errorf("%s is not supported for the amp agent (amp's headless runner takes its account and model from the signed-in Amp account, and has no resume/compact concept)", unsupported.flag)
		}
	}
	return nil
}

// ampAuthProblemVia reports why amp isn't usable for the target user, or ""
// when it is. The command is built per-platform (a privilege-dropped
// runas.Command on Linux, a same-user runas.CurrentUserCommand on macOS),
// mirroring how claudeLoggedInVia is shared between the two claude-code
// provisioners.
//
// `amp usage` is the probe because it is the only auth-dependent amp
// subcommand confirmed (against 0.0.1789300838-gde32db) to fail *cleanly*
// when no API key is stored: it exits 1 with "Invalid or missing API key.
// Run 'amp login' to authenticate." Most other subcommands — `amp threads
// list`, `amp tools list`, and crucially `amp --no-tui` itself — instead
// start an interactive device-code login flow and block forever waiting for
// a human. That is exactly the failure this preflight exists to prevent: an
// unauthenticated amp instance would otherwise sit at "Would you like to log
// in to Amp? [(y)es, (n)o]:" inside its tmux pane until systemd's
// TimeoutStartSec killed the unit with a bare "start operation timed out"
// and no hint that auth was the problem (the same shape as the kilo
// missing-login incident recorded in session.kiloInstanceXDGEnvForHome).
//
// An unrecognized failure (network down, a broken install) is reported as
// "could not confirm" rather than "not logged in", so the operator is not
// sent chasing a login that isn't actually missing. Both cases still block
// provisioning: failing closed here is cheap (creation is a one-off,
// interactive operation) and much kinder than the hang it prevents.
func ampAuthProblemVia(cmd *exec.Cmd) string {
	out, err := cmd.CombinedOutput()
	if err == nil {
		return ""
	}
	if strings.Contains(strings.ToLower(string(out)), "api key") {
		return "amp does not appear to be logged in (`amp usage` reports a missing or invalid API key)"
	}
	return fmt.Sprintf("could not confirm amp's login state (`amp usage` failed: %v: %s)", err, firstLine(string(out), 200))
}

// ampInstallPackageProblemVia reports "" when amp is installed in a way its
// own self-updater can maintain, or a description of the problem otherwise.
//
// `amp update`'s self-updater always runs `npm install -g @ampcode/cli@...`
// (confirmed via `npm view @sourcegraph/amp dependencies`: @sourcegraph/amp
// is a thin wrapper whose only dependency is @ampcode/cli, the package amp
// actually manages). A host where amp was installed the seemingly obvious
// way — `npm install -g @sourcegraph/amp` directly — ends up with its `amp`
// bin symlink owned by the wrong top-level package, so every self-update
// EEXIST's trying to reclaim that symlink under @ampcode/cli's name.
// Confirmed live on a Linux host: two amp instances' update units both
// failed with an identical EEXIST on every single run — not a race, since it
// reproduced run after run even one at a time — until `npm uninstall -g
// @sourcegraph/amp && npm install -g @ampcode/cli@latest` made the installed
// package match what `amp update` itself manages. Checked at provisioning
// time (like ampAuthProblemVia) so a host gets a clear, actionable error up
// front instead of a permanently broken nightly update discovered later via
// the doctor.
//
// cmd is `npm ls -g @sourcegraph/amp --depth=0`, which exits 0 (with the
// package in its output) when that package is present and non-zero
// otherwise — confirmed live in both states. A failure to even run npm
// (missing binary, etc.) is treated as "could not confirm" rather than
// "problem", the same fail-open posture ampAuthProblemVia takes for an
// unrecognized amp failure: this check exists to catch one specific known
// misinstall, not to gate provisioning on npm's general availability.
func ampInstallPackageProblemVia(cmd *exec.Cmd) string {
	_, err := cmd.CombinedOutput()
	if err == nil {
		return "amp is installed via the @sourcegraph/amp npm package, which amp's own self-updater does not manage (it always installs @ampcode/cli) — every `amp update` will EEXIST on the amp bin symlink forever; fix with: npm uninstall -g @sourcegraph/amp && npm install -g @ampcode/cli@latest"
	}
	return ""
}

// firstLine reduces a command's output to a single, length-capped line so an
// error message stays readable in a systemd journal and can't smuggle
// newlines into a multi-line report.
func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len(s) > max {
		s = s[:max] + "..."
	}
	return s
}
