package session

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// cpuDropIn is the drop-in file, under each of an instance's service units,
// that carries its CPU weight.
const cpuDropIn = "50-agentmux-cpu.conf"

// cpuInstanceName is the shape of an instance name whose units this may
// touch; anything else, such as a name with a slash or "..", is skipped.
var cpuInstanceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// cpuDropInBody is the drop-in for a weight.
func cpuDropInBody(role string, weight int) []byte {
	return fmt.Appendf(nil, "# Written by agentmux from %s=%s; see docs/cpu-weight.md.\n[Service]\nCPUWeight=%d\n", CPURoleKey, role, weight)
}

// ApplyCPUWeights brings each instance's service units in unitDir in line
// with the CPU role in its registry file in envDir: a role with a weight
// gets a drop-in setting it on the instance's main, tick and update
// services (whichever exist), and any other role, or none, has the drop-in
// removed, leaving systemd's default. Units are never rewritten, started or
// restarted. It returns the drop-ins it wrote or removed; after any, the
// caller runs `systemctl daemon-reload`, which applies the new weight to
// running units without restarting them.
func ApplyCPUWeights(envDir, unitDir string) (changed []string, err error) {
	entries, err := os.ReadDir(envDir)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".env")
		if !ok || e.IsDir() || !cpuInstanceName.MatchString(name) || strings.Contains(name, "..") {
			continue
		}
		fields, err := ReadRegistryAt(filepath.Join(envDir, e.Name()))
		if err != nil {
			continue
		}
		role := fields[CPURoleKey]
		weight := CPUWeight(role)
		for _, unit := range []string{"agentmux-" + name + ".service", "agentmux-" + name + "-tick.service", "agentmux-" + name + "-update.service"} {
			if info, err := os.Lstat(filepath.Join(unitDir, unit)); err != nil || !info.Mode().IsRegular() {
				continue
			}
			path := filepath.Join(unitDir, unit+".d", cpuDropIn)
			did, err := syncDropIn(path, role, weight)
			if err != nil {
				errs = append(errs, err)
			}
			if did {
				changed = append(changed, path)
			}
		}
	}
	// A retired instance's units are gone but its drop-ins stay behind:
	// remove agentmux's own drop-in from any agentmux unit that no longer
	// exists, and its folder once that leaves it empty.
	dirs, _ := filepath.Glob(filepath.Join(unitDir, "agentmux-*.service.d"))
	for _, d := range dirs {
		unit := strings.TrimSuffix(filepath.Base(d), ".d")
		if _, err := os.Lstat(filepath.Join(unitDir, unit)); err == nil || !errors.Is(err, os.ErrNotExist) {
			continue
		}
		path := filepath.Join(d, cpuDropIn)
		if err := os.Remove(path); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
			continue
		}
		changed = append(changed, path)
		_ = os.Remove(d) // only succeeds when empty
	}
	return changed, errors.Join(errs...)
}

// syncDropIn makes the drop-in at path match weight (0: no drop-in), and
// reports whether it changed anything.
func syncDropIn(path, role string, weight int) (bool, error) {
	cur, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if weight == 0 {
		if !exists {
			return false, nil
		}
		if err := os.Remove(path); err != nil {
			return false, err
		}
		return true, nil
	}
	want := cpuDropInBody(role, weight)
	if exists && bytes.Equal(cur, want) {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, want, 0o644); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return false, err
	}
	return true, nil
}
