//go:build linux

package session

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestScopeUnitName pins the per-run transient scope name: prefixed with the
// agentmux- and instance name, ending in a random .scope unit name, and
// sanitised when the instance has characters a unit name cannot carry.
func TestScopeUnitName(t *testing.T) {
	got := scopeUnitName("probe")
	if !strings.HasPrefix(got, "agentmux-probe-run-") || !strings.HasSuffix(got, ".scope") {
		t.Fatalf("scopeUnitName(probe) = %q", got)
	}
	if again := scopeUnitName("probe"); again == got {
		t.Fatalf("two scopes for one instance share the name %q", got)
	}
	if bad := scopeUnitName("a/b c"); strings.ContainsAny(bad, "/ ") || !strings.HasPrefix(bad, "agentmux-") {
		t.Fatalf("scopeUnitName with unsafe characters = %q", bad)
	}
	if empty := scopeUnitName(""); empty != "" {
		t.Fatalf("scopeUnitName(\"\") = %q, want no custom unit name", empty)
	}
}

// TestScopeArgs pins the systemd-run flags used for a run scope.
func TestScopeArgs(t *testing.T) {
	user := strings.Join(systemdScopeArgs(false, "agentmux-probe-run-1.scope", 0), " ")
	for _, want := range []string{"--user", "--quiet", "--collect", "--scope", "--unit=agentmux-probe-run-1.scope"} {
		if !strings.Contains(user, want) {
			t.Errorf("user scope args = %q, missing %q", user, want)
		}
	}
	if strings.Contains(user, "--system") {
		t.Errorf("user scope args should not use --system: %q", user)
	}
	root := strings.Join(systemdScopeArgs(true, "", 0), " ")
	if !strings.Contains(root, "--system") || strings.Contains(root, "--unit") {
		t.Errorf("root scope args = %q", root)
	}
	if strings.Contains(user+root, "CPUWeight") {
		t.Errorf("no role, but a weight: %q / %q", user, root)
	}
	builder := strings.Join(systemdScopeArgs(false, "", CPUWeight(CPURoleBuilder)), " ")
	if !strings.Contains(builder, "--property=CPUWeight=20") {
		t.Errorf("builder scope args = %q", builder)
	}
}

// TestStartRunProcessFallsBackWithoutScope checks that a run still starts
// when no scope can be created (non-systemd hosts and tests).
func TestStartRunProcessFallsBackWithoutScope(t *testing.T) {
	old := scopeCommand
	scopeCommand = func(context.Context, string, *exec.Cmd) (*exec.Cmd, bool) { return nil, false }
	defer func() { scopeCommand = old }()

	logPath := t.TempDir() + "/out"
	cmd := exec.Command("/bin/sh", "-c", "echo fell-back > \"$0\"", logPath)
	proc, err := startRunProcess(context.Background(), "probe", cmd)
	if err != nil {
		t.Fatalf("startRunProcess: %v", err)
	}
	_ = proc.Release()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(logPath)
		if err == nil && strings.Contains(string(data), "fell-back") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("fallback run did not execute; output %q (%v)", data, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
