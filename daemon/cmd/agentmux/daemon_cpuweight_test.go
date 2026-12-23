package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestCPUWeightPassRetriesAFailedReload(t *testing.T) {
	env, units := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(env, "b.env"), []byte("AGENTMUX_CPU_ROLE=builder\n"), 0o644)
	os.WriteFile(filepath.Join(units, "agentmux-b.service"), []byte("[Service]\n"), 0o644)
	reloads := 0
	fail := func() error { reloads++; return errors.New("bus busy") }
	ok := func() error { reloads++; return nil }
	if !cpuWeightPass(env, units, false, fail) {
		t.Fatal("a failed reload isn't owed")
	}
	// Nothing changed since, but the reload is still owed.
	if cpuWeightPass(env, units, true, ok) {
		t.Fatal("still owed after a good reload")
	}
	// Nothing changed and nothing owed: no reload.
	if cpuWeightPass(env, units, false, ok) || reloads != 2 {
		t.Errorf("reloads %d, want 2", reloads)
	}
}
