package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// deadPID is the pid of a process that has exited and been reaped.
func deadPID(t *testing.T) int {
	t.Helper()
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	return c.Process.Pid
}

// writeAmpRunLog writes a run log whose launcher started at `at` with pid,
// and its pid marker, as the launcher does before amp starts.
func writeAmpRunLog(t *testing.T, pid int, at time.Time, extra string) string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "amp-run-T-1.jsonl")
	p := strconv.Itoa(pid)
	body := `{"type":"agentmux.start","at":"` + at.UTC().Format(time.RFC3339) + `","pid":` + p + `}` + "\n" +
		`{"type":"system","subtype":"init","session_id":"T-1"}` + "\n" + extra
	if err := os.WriteFile(log, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log+".pid", []byte(p), 0o600); err != nil {
		t.Fatal(err)
	}
	return log
}

func fakeBootTime(t *testing.T, boot time.Time) {
	t.Helper()
	old := machineBootTime
	machineBootTime = func() time.Time { return boot }
	t.Cleanup(func() { machineBootTime = old })
}

// A launcher killed mid-run leaves no exit record and no result; the run
// must read failed with a reason, not running forever (AMUX-168).
func TestAmpRunStateKilledLauncherIsFailed(t *testing.T) {
	log := writeAmpRunLog(t, deadPID(t), time.Now().Add(-6*time.Hour), "")
	old := time.Now().Add(-6 * time.Hour)
	_ = os.Chtimes(log, old, old)
	st := AmpRunStateOf(log)
	if st.State != "failed" || !strings.Contains(st.Reason, "launcher is gone") {
		t.Fatalf("killed launcher: state %q reason %q", st.State, st.Reason)
	}
	if st.ThreadID != "T-1" {
		t.Errorf("thread id = %q", st.ThreadID)
	}
}

// After a restart the old pid may name another live process: a launcher
// whose pid marker predates the boot is gone all the same.
func TestAmpRunStateLauncherFromBeforeRebootIsFailed(t *testing.T) {
	fakeBootTime(t, time.Now().Add(-time.Hour))
	log := writeAmpRunLog(t, os.Getpid(), time.Now().Add(-2*time.Hour), "")
	before := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(log+".pid", before, before); err != nil {
		t.Fatal(err)
	}
	if st := AmpRunStateOf(log); st.State != "failed" {
		t.Fatalf("launcher from before boot: state %q", st.State)
	}
}

func TestAmpRunStateLiveLauncherIsRunning(t *testing.T) {
	fakeBootTime(t, time.Now().Add(-time.Hour))
	log := writeAmpRunLog(t, os.Getpid(), time.Now().Add(-time.Minute), "")
	if st := AmpRunStateOf(log); st.State != "running" {
		t.Fatalf("live launcher: state %q reason %q", st.State, st.Reason)
	}
}

// A run just starting, before its launcher writes its pid, and one from
// before pid records existed are not judged.
func TestAmpRunStateWithNoLauncherPIDIsRunning(t *testing.T) {
	dir := t.TempDir()
	starting := filepath.Join(dir, "starting.jsonl")
	_ = os.WriteFile(starting, nil, 0o600)
	legacy := filepath.Join(dir, "legacy.jsonl")
	_ = os.WriteFile(legacy, []byte(`{"type":"system","subtype":"init","session_id":"T-2"}`+"\n"), 0o600)
	for _, p := range []string{starting, legacy, filepath.Join(dir, "missing.jsonl")} {
		if st := AmpRunStateOf(p); st.State != "running" {
			t.Errorf("%s: state %q", filepath.Base(p), st.State)
		}
	}
}

// A finished run is untouched by its launcher being gone.
func TestAmpRunStateDoneRunIgnoresDeadLauncher(t *testing.T) {
	log := writeAmpRunLog(t, deadPID(t), time.Now(), `{"type":"result","subtype":"success","result":"ok"}`+"\n")
	if st := AmpRunStateOf(log); st.State != "done" {
		t.Fatalf("done run: state %q", st.State)
	}
}

// A run asked to stop whose launcher then died without its exit record
// reads stopped, not failed.
func TestAmpRunStateStoppedThenKilledIsStopped(t *testing.T) {
	log := writeAmpRunLog(t, deadPID(t), time.Now(), `{"type":"agentmux.stop","by":"operator","at":"2026-12-22T00:00:00Z"}`+"\n")
	if st := AmpRunStateOf(log); st.State != "stopped" {
		t.Fatalf("stopped then killed: state %q reason %q", st.State, st.Reason)
	}
}
