package catalogue

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildNeverDropsAFailedHost(t *testing.T) {
	c, err := Parse([]byte(`offerings:
  - {id: a, runner: codex, model: m, label: A, usage: chatgpt, tier: easy, hosts: [local, far, gone, bare]}
`))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cat := Build(c, map[string]HostReport{
		"local": {Runners: map[string]bool{"codex": true}, CheckedAt: now},
		"far":   {Err: "host unreachable", CheckedAt: now},
		"bare":  {Runners: map[string]bool{"codex": false}, CheckedAt: now},
	}, "box1", nil)
	av := cat.Offerings[0].Availability
	if len(av) != 4 {
		t.Fatalf("got %d results: %+v", len(av), av)
	}
	if av[0].Label != "box1" || av[1].Label != "far" {
		t.Errorf("labels: %q %q", av[0].Label, av[1].Label)
	}
	if !av[0].Available || av[0].CheckedAt != "2026-01-01T00:00:00Z" {
		t.Errorf("local: %+v", av[0])
	}
	if av[1].Available || av[1].Reason != "host unreachable" {
		t.Errorf("far: %+v", av[1])
	}
	if av[2].Available || !strings.Contains(av[2].Reason, "not checked") {
		t.Errorf("gone: %+v", av[2])
	}
	if av[3].Available || av[3].Reason != "codex is not installed" {
		t.Errorf("bare: %+v", av[3])
	}
	if cat.Version != FormatVersion || cat.Offerings[0].Icon != "codex" {
		t.Errorf("cat: %+v", cat)
	}
}

func TestHostsSortedUnique(t *testing.T) {
	c := Config{Offerings: []Offering{{Hosts: []string{"b", "a"}}, {Hosts: []string{"a", "c"}}}}
	if got := strings.Join(c.Hosts(), ","); got != "a,b,c" {
		t.Errorf("hosts = %s", got)
	}
}

// A daemon or gateway under launchd has only the system dirs on PATH; a
// runner installed in the user's own bin dir must still count (AMUX-144).
func TestLocalRunnersFindsUserInstallDirsWithMinimalPath(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/usr/bin:/bin:/usr/sbin:/sbin")
	got := LocalRunners()
	if !got[RunnerClaudeCode] {
		t.Errorf("claude in ~/.local/bin was not found with launchd's PATH: %v", got)
	}
}

// fakeRunnerLookups replaces the runner lookup with one where claude is
// missing for the given number of looks after the first, and every other
// runner is never installed. Time moves only when the check sleeps.
func fakeRunnerLookups(t *testing.T, missingLooks int) (sleeps *int) {
	t.Helper()
	oldLook, oldSleep, oldNow := runnerLookPath, runnerSleep, runnerNow
	t.Setenv("HOME", t.TempDir())
	resetRunnerMemory(t, true)
	t.Cleanup(func() { runnerLookPath, runnerSleep, runnerNow = oldLook, oldSleep, oldNow })
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	looks, n := 0, 0
	runnerNow = func() time.Time { return clock }
	runnerSleep = func(d time.Duration) { n++; clock = clock.Add(d) }
	runnerLookPath = func(bin string) (string, error) {
		if bin != "claude" {
			return "", os.ErrNotExist
		}
		looks++
		if looks > 1 && looks <= 1+missingLooks {
			return "", os.ErrNotExist
		}
		return "/fake/claude", nil
	}
	return &n
}

// Claude Code's self-update removes its executable for a few seconds; a
// runner seen on the last check must not read as not installed then.
func TestLocalRunnersRidesOutARunnerUpdate(t *testing.T) {
	sleeps := fakeRunnerLookups(t, 12) // 3 s at the 250 ms interval
	if !LocalRunners()[RunnerClaudeCode] {
		t.Fatal("first check: claude not found")
	}
	if *sleeps != 0 {
		t.Errorf("first check slept %d times; nothing was seen before", *sleeps)
	}
	got := LocalRunners()
	if !got[RunnerClaudeCode] {
		t.Errorf("claude read as not installed during its update: %v", got)
	}
	if got[RunnerKilo] {
		t.Errorf("kilo was never installed: %v", got)
	}
}

func TestLocalRunnersReportsARunnerGonePastTheWindow(t *testing.T) {
	fakeRunnerLookups(t, 1000)
	LocalRunners()
	if LocalRunners()[RunnerClaudeCode] {
		t.Fatal("claude gone for longer than the window still reads as installed")
	}
	// Once reported missing it is not waited for again.
	sleeps := fakeRunnerLookups(t, 1000)
	runnersMu.Lock()
	lastRunners[RunnerClaudeCode] = false
	runnersMu.Unlock()
	LocalRunners()
	if *sleeps != 0 {
		t.Errorf("a runner already missing was waited for: %d sleeps", *sleeps)
	}
}

// The same through real files: claude's executable is taken away and put
// back 300 ms later, as an update does. One look on main said not installed.
func TestLocalRunnersWaitsForAnExecutablePutBack(t *testing.T) {
	resetRunnerMemory(t, false)
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(bin, "claude")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/nonexistent")
	if !LocalRunners()[RunnerClaudeCode] {
		t.Fatal("first check: claude not found")
	}
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		done <- os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755)
	}()
	got := LocalRunners()[RunnerClaudeCode]
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !got {
		t.Error("claude read as not installed while its executable was being replaced")
	}
}

// resetRunnerMemory forgets the last check, as a new process would, and
// restores it after the test. loaded: don't read the state file either.
func resetRunnerMemory(t *testing.T, loaded bool) {
	t.Helper()
	runnersMu.Lock()
	oldLast, oldLoaded := lastRunners, runnersLoaded
	lastRunners, runnersLoaded = map[string]bool{}, loaded
	runnersMu.Unlock()
	t.Cleanup(func() {
		runnersMu.Lock()
		lastRunners, runnersLoaded = oldLast, oldLoaded
		runnersMu.Unlock()
	})
}

// `agentmux models list` is one process per check: the next one must
// know claude was there from the state file, and wait for it.
func TestLocalRunnersRemembersAcrossProcesses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root does not keep the state file")
	}
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(bin, "claude")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/nonexistent")
	resetRunnerMemory(t, false)
	if !LocalRunners()[RunnerClaudeCode] {
		t.Fatal("first check: claude not found")
	}
	if !loadRunnersSeen(RunnersSeenPath(home))[RunnerClaudeCode] {
		t.Fatal("state file does not record claude")
	}
	resetRunnerMemory(t, false) // a new process
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		time.Sleep(300 * time.Millisecond)
		done <- os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755)
	}()
	got := LocalRunners()[RunnerClaudeCode]
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !got {
		t.Error("a new process read claude as not installed during its update")
	}
}
