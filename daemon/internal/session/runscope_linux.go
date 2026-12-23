//go:build linux

package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// scopeProbeTimeout bounds the one-time check that systemd-run can create a
// scope, so a host with a broken or absent user manager falls back quickly
// instead of delaying a run.
const scopeProbeTimeout = 5 * time.Second

var (
	scopeOnce sync.Once
	scopeOK   bool
	scopeBin  string
	scopeRoot bool
)

// buildScopeCommand returns the systemd-run wrapper for cmd, placing the
// launcher in a transient scope (a `.scope` unit named for instance) rather
// than letting it inherit the cgroup of whichever service called the send.
// cmd.Env is passed through untouched: scope mode inherits the launcher's
// environment, so secrets resolved through an op env-file never enter argv
// or unit properties.
func buildScopeCommand(ctx context.Context, instance string, cmd *exec.Cmd) (*exec.Cmd, bool) {
	bin, ok := systemdScopeAvailable()
	if !ok {
		return nil, false
	}
	args := systemdScopeArgs(scopeRoot, scopeUnitName(instance), CPUWeight(CPURoleOf(instance)))
	args = append(args, "--", cmd.Path)
	args = append(args, cmd.Args[1:]...)
	scope := exec.CommandContext(ctx, bin, args...)
	scope.Env = cmd.Env
	if !scopeRoot {
		scope.Env = withUserSystemdBusEnv(cmd.Env)
	}
	scope.Dir = cmd.Dir
	scope.Stdin = cmd.Stdin
	scope.Stdout = cmd.Stdout
	scope.Stderr = cmd.Stderr
	return scope, true
}

// systemdScopeArgs is the systemd-run flag list shared by the availability
// probe and real run scopes. A non-zero weight sets the scope's CPUWeight,
// so a builder's run yields like its session does (see CPURoleKey).
func systemdScopeArgs(root bool, unit string, weight int) []string {
	mode := "--user"
	if root {
		mode = "--system"
	}
	args := []string{mode, "--quiet", "--no-ask-password", "--collect", "--scope"}
	if unit != "" {
		args = append(args, "--unit="+unit)
	}
	if weight > 0 {
		args = append(args, "--property=CPUWeight="+strconv.Itoa(weight))
	}
	return args
}

// scopeUnitName names one run's transient scope for the instance it runs
// for: agentmux-<instance>-run-<random>.scope. It returns "" when there is
// no usable instance name, leaving systemd-run's own generated name in
// place. The random suffix keeps concurrent runs on one instance distinct.
func scopeUnitName(instance string) string {
	var b strings.Builder
	for _, r := range instance {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.TrimLeft(b.String(), ".")
	if name == "" {
		return ""
	}
	if len(name) > 100 {
		name = name[:100]
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return ""
	}
	return "agentmux-" + name + "-run-" + hex.EncodeToString(rnd[:]) + ".scope"
}

// systemdScopeAvailable probes once whether systemd-run can create a
// transient scope as this user. The daemon and most services run without a
// login session; setting the runtime bus variables lets a command invoked
// from a system unit reach the run user's own manager.
func systemdScopeAvailable() (string, bool) {
	scopeOnce.Do(func() {
		bin := findSystemdRun()
		if bin == "" {
			return
		}
		root := os.Geteuid() == 0
		ctx, cancel := context.WithTimeout(context.Background(), scopeProbeTimeout)
		defer cancel()
		args := append(systemdScopeArgs(root, "", 0), "--", "/bin/sh", "-c", "exit 0")
		probe := exec.CommandContext(ctx, bin, args...)
		if root {
			probe.Env = os.Environ()
		} else {
			probe.Env = withUserSystemdBusEnv(os.Environ())
		}
		if probe.Run() == nil {
			scopeBin, scopeOK, scopeRoot = bin, true, root
		}
	})
	return scopeBin, scopeOK
}

func findSystemdRun() string {
	for _, p := range []string{"/usr/bin/systemd-run", "/bin/systemd-run"} {
		if info, err := os.Stat(p); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return p
		}
	}
	if p, err := exec.LookPath("systemd-run"); err == nil {
		return p
	}
	return ""
}

// withUserSystemdBusEnv makes sure env can reach the calling user's systemd
// manager. User services normally get both variables from the manager, but
// a system unit running as a user (the gateway, say) has neither.
func withUserSystemdBusEnv(env []string) []string {
	runtime := envValue(env, "XDG_RUNTIME_DIR")
	uidRuntime := filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
	if runtime == "" || !fileExists(filepath.Join(runtime, "bus")) {
		if fileExists(filepath.Join(uidRuntime, "bus")) {
			runtime = uidRuntime
		} else if runtime == "" {
			runtime = uidRuntime
		}
	}
	var add []string
	if envValue(env, "XDG_RUNTIME_DIR") != runtime {
		add = append(add, "XDG_RUNTIME_DIR="+runtime)
	}
	if envValue(env, "DBUS_SESSION_BUS_ADDRESS") == "" {
		add = append(add, "DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(runtime, "bus"))
	}
	if len(add) == 0 {
		return env
	}
	out := make([]string, 0, len(env)+len(add))
	out = append(out, env...)
	return append(out, add...)
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
