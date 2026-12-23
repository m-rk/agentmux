package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type cpuHost struct{ env, units string }

func newCPUHost(t *testing.T) cpuHost {
	t.Helper()
	h := cpuHost{filepath.Join(t.TempDir(), "env"), filepath.Join(t.TempDir(), "units")}
	for _, d := range []string{h.env, h.units} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// add makes an instance with its main, tick and update units; role "-"
// writes no role line, as for an instance made before roles existed.
func (h cpuHost) add(t *testing.T, name, role string) {
	t.Helper()
	reg := "AGENTMUX_AGENT=claude-code\n"
	if role != "-" {
		reg += CPURoleKey + "=" + role + "\n"
	}
	if err := os.WriteFile(filepath.Join(h.env, name+".env"), []byte(reg), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"agentmux-" + name + ".service", "agentmux-" + name + "-tick.service", "agentmux-" + name + "-update.service"} {
		if err := os.WriteFile(filepath.Join(h.units, u), []byte("[Service]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func (h cpuHost) weight(t *testing.T, unit string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.units, unit+".d", cpuDropIn))
	if os.IsNotExist(err) {
		return "default"
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if w, ok := strings.CutPrefix(l, "CPUWeight="); ok {
			return w
		}
	}
	return "?"
}

func (h cpuHost) apply(t *testing.T) int {
	t.Helper()
	changed, err := ApplyCPUWeights(h.env, h.units)
	if err != nil {
		t.Fatal(err)
	}
	return len(changed)
}

func TestApplyCPUWeightsPerRole(t *testing.T) {
	h := newCPUHost(t)
	h.add(t, "task-b", CPURoleBuilder)
	h.add(t, "talk", CPURoleChat)
	h.add(t, "old", "-")
	h.add(t, "odd", "turbo")
	if n := h.apply(t); n != 3 {
		t.Errorf("changed %d drop-ins, want 3 (the builder's three units)", n)
	}
	for _, c := range []struct{ unit, want string }{
		{"agentmux-task-b.service", "20"},
		{"agentmux-task-b-tick.service", "20"},
		{"agentmux-task-b-update.service", "20"},
		{"agentmux-talk.service", "default"},
		{"agentmux-old.service", "default"},
		{"agentmux-odd.service", "default"},
	} {
		if got := h.weight(t, c.unit); got != c.want {
			t.Errorf("%s: weight %s, want %s", c.unit, got, c.want)
		}
	}
	// The units themselves are never rewritten.
	if b, _ := os.ReadFile(filepath.Join(h.units, "agentmux-task-b.service")); string(b) != "[Service]\n" {
		t.Errorf("unit rewritten: %q", b)
	}
	// Nothing changed: nothing to reload.
	if n := h.apply(t); n != 0 {
		t.Errorf("second pass changed %d", n)
	}
}

func TestApplyCPUWeightsRoleChanges(t *testing.T) {
	h := newCPUHost(t)
	h.add(t, "w", CPURoleBuilder)
	h.apply(t)
	// An instance made before roles existed that later becomes a builder,
	// and a builder turned into a chat.
	h.add(t, "w", CPURoleChat)
	h.add(t, "old", "-")
	h.apply(t)
	if got := h.weight(t, "agentmux-w.service"); got != "default" {
		t.Errorf("builder made chat: %s", got)
	}
	h.add(t, "old", CPURoleBuilder)
	if n := h.apply(t); n != 3 {
		t.Errorf("old made builder: changed %d", n)
	}
	if got := h.weight(t, "agentmux-old.service"); got != "20" {
		t.Errorf("old made builder: %s", got)
	}
}

func TestApplyCPUWeightsSkipsUnsafeAndMissing(t *testing.T) {
	h := newCPUHost(t)
	// No units at all (a macOS-style or half-made instance): nothing.
	if err := os.WriteFile(filepath.Join(h.env, "bare.env"), []byte(CPURoleKey+"=builder\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A unit that is a symlink is left alone.
	h.add(t, "lnk", CPURoleBuilder)
	main := filepath.Join(h.units, "agentmux-lnk.service")
	os.Remove(main)
	if err := os.Symlink("/dev/null", main); err != nil {
		t.Fatal(err)
	}
	// A registry file whose name isn't an instance name is skipped.
	if err := os.WriteFile(filepath.Join(h.env, ".hidden.env"), []byte(CPURoleKey+"=builder\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if n := h.apply(t); n != 2 {
		t.Errorf("changed %d, want 2 (lnk's tick and update only)", n)
	}
	if got := h.weight(t, "agentmux-lnk.service"); got != "default" {
		t.Errorf("symlinked unit got %s", got)
	}
}

func TestApplyCPUWeightsClearsRetiredInstances(t *testing.T) {
	h := newCPUHost(t)
	h.add(t, "gone", CPURoleBuilder)
	h.apply(t)
	// Someone else's drop-in on the same unit stays, so its folder does.
	keep := filepath.Join(h.units, "agentmux-gone-tick.service.d", "10-other.conf")
	if err := os.WriteFile(keep, []byte("[Service]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Retire: registry and units removed, drop-ins left behind.
	os.Remove(filepath.Join(h.env, "gone.env"))
	for _, u := range []string{"agentmux-gone.service", "agentmux-gone-tick.service", "agentmux-gone-update.service"} {
		os.Remove(filepath.Join(h.units, u))
	}
	if n := h.apply(t); n != 3 {
		t.Errorf("changed %d, want 3", n)
	}
	if _, err := os.Stat(filepath.Join(h.units, "agentmux-gone.service.d")); !os.IsNotExist(err) {
		t.Errorf("empty drop-in folder left: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("another drop-in was removed: %v", err)
	}
	if n := h.apply(t); n != 0 {
		t.Errorf("second pass changed %d", n)
	}
}
