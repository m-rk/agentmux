package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/usagehook"
)

const ampUsageThread = "T-11111111-1111-4111-8111-111111111111"

// ampUsageHome gives the hook its own home, lock and stand-in export.
func ampUsageHome(t *testing.T, export func(thread string) ([]byte, error)) (home string, calls *int) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(usagehook.PathEnv, "")
	calls = new(int)
	oldRun, oldLock := ampExportThread, ampExportLockPath
	ampExportThread = func(_ context.Context, _, thread string) ([]byte, error) {
		*calls++
		return export(thread)
	}
	ampExportLockPath = filepath.Join(home, "export.lock")
	t.Cleanup(func() { ampExportThread, ampExportLockPath = oldRun, oldLock })
	return home, calls
}

func ampUsageLog(t *testing.T, text string) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "run.jsonl")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func ampUsageEvents(t *testing.T, home string) []usagehook.Event {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(home, usagehook.DefaultPath))
	var out []usagehook.Event
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		var e usagehook.Event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func ampUsageErrors(home string) string {
	data, _ := os.ReadFile(filepath.Join(home, strings.TrimSuffix(usagehook.DefaultPath, ".jsonl")+".errors"))
	return string(data)
}

func ampUsageExport(at time.Time) []byte {
	return []byte(`{"messages":[{"role":"assistant","protocolMessageID":"m1","state":{"type":"complete","stopReason":"end_turn"},"usage":{"model":"mdl-a","timestamp":"` +
		at.UTC().Format(time.RFC3339Nano) + `","inputTokens":3,"outputTokens":5}}]}`)
}

const ampUsageInit = `{"type":"system","subtype":"init","session_id":"` + ampUsageThread + `"}` + "\n"

func TestUsageHookAmpRecordsTheRun(t *testing.T) {
	now := time.Now()
	home, calls := ampUsageHome(t, func(string) ([]byte, error) { return ampUsageExport(now.Add(-time.Second)), nil })
	// An earlier run's init on the same log is not this run's.
	prior := `{"type":"system","subtype":"init","session_id":"T-0"}` + "\n"
	UsageHookAmp("task-p-p-1", int64(len(prior)), now.Add(-time.Minute), ampUsageLog(t, prior+ampUsageInit))
	ev := ampUsageEvents(t, home)
	if len(ev) != 1 || ev[0].TurnID != "amp:"+ampUsageThread+":m1" || ev[0].Model != "mdl-a" || ev[0].Task != "P-1" || ev[0].Input != 3 {
		t.Fatalf("events = %+v, errors = %s", ev, ampUsageErrors(home))
	}
	// The same turn reported again (by the plugin, say) is not counted again.
	if err := usagehook.QueueAmp(filepath.Join(home, usagehook.AmpPendingDir), usagehook.AmpPending{Thread: ampUsageThread, Instance: "task-p-p-1", Since: now.Add(-time.Minute), Until: now}); err != nil {
		t.Fatal(err)
	}
	tickAmpUsage()
	if n := len(ampUsageEvents(t, home)); n != 1 || *calls != 2 {
		t.Errorf("%d events after %d exports", n, *calls)
	}
	tickAmpUsage()
	if *calls != 2 {
		t.Error("an export ran with nothing pending")
	}
}

func TestUsageHookAmpWithoutAThread(t *testing.T) {
	home, calls := ampUsageHome(t, func(string) ([]byte, error) { return nil, nil })
	UsageHookAmp("site", 0, time.Now(), ampUsageLog(t, "amp: bad mode\n"))
	if *calls != 0 || ampUsageErrors(home) != "" {
		t.Errorf("calls = %d, errors = %s", *calls, ampUsageErrors(home))
	}
}

func TestAmpUsageRetriesOnceThenLeavesOut(t *testing.T) {
	home, calls := ampUsageHome(t, func(string) ([]byte, error) { return nil, errors.New("exit status 1") })
	dir := filepath.Join(home, usagehook.AmpPendingDir)
	UsageHookAmp("site", 0, time.Now().Add(-time.Minute), ampUsageLog(t, ampUsageInit))
	tickAmpUsage()
	if *calls != 1 {
		t.Fatalf("%d exports before the retry was due", *calls)
	}
	due := usagehook.DueAmp(dir, time.Now().Add(ampRetryAfter+time.Second))
	if len(due) != 1 || due[0][0].Tries != 1 {
		t.Fatalf("due = %+v", due)
	}
	recordAmpThread(context.Background(), home, due[0])
	if left, _ := os.ReadDir(dir); *calls != 2 || len(left) != 0 {
		t.Errorf("%d exports, %d still queued", *calls, len(left))
	}
	if e := ampUsageErrors(home); !strings.Contains(e, "tried twice, turn left out") || len(ampUsageEvents(t, home)) != 0 {
		t.Errorf("errors = %s", e)
	}
}

func TestAmpUsageOneExportAtATime(t *testing.T) {
	_, calls := ampUsageHome(t, func(string) ([]byte, error) { return []byte(`{}`), nil })
	unlock, ok := lockAmpExport(0)
	if !ok {
		t.Fatal("no lock")
	}
	home, _ := usageHookHome()
	_ = usagehook.QueueAmp(filepath.Join(home, usagehook.AmpPendingDir), usagehook.AmpPending{Thread: ampUsageThread, Instance: "site", Until: time.Now()})
	tickAmpUsage()
	if *calls != 0 {
		t.Error("exported while another export held the lock")
	}
	unlock()
	tickAmpUsage()
	if *calls != 1 {
		t.Errorf("%d exports once it was free", *calls)
	}
}

// The launcher hands the hook the run's log and is gone without waiting for it.
func TestAmpLauncherStartsUsageHook(t *testing.T) {
	bin, out, work := t.TempDir(), t.TempDir(), t.TempDir()
	hook := filepath.Join(out, "agentmux")
	write := func(p, s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(bin, "amp"), "#!/bin/sh\necho '"+strings.TrimSpace(ampUsageInit)+"'\n")
	write(hook, "#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+out+"/args'\ncat > '"+out+"/stdin'\nsleep 3\ntouch '"+out+"/finished'\n")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	oldHook, oldScope := usageHookBinary, scopeCommand
	usageHookBinary = func() string { return hook }
	defer func() { usageHookBinary, scopeCommand = oldHook, oldScope }()

	logPath := filepath.Join(work, "amp-run-"+ampUsageThread+".jsonl")
	write(logPath, "earlier\n")
	proc, err := startAmpProcessDetached(context.Background(), "task-p-p-3", "", []string{"--stream-json", "-x", "hi"}, work, logPath)
	if err != nil {
		t.Fatal(err)
	}
	go proc.Wait()
	if !waitForLog(filepath.Join(out, "stdin"), "agentmux.exit", 15*time.Second) {
		t.Fatalf("the hook didn't get the log: %q", readLog(logPath))
	}
	args := readLog(filepath.Join(out, "args"))
	if !strings.HasPrefix(args, "usage-hook\namp\n--instance\ntask-p-p-3\n--offset\n8\n--since\n20") {
		t.Errorf("hook args = %q", args)
	}
	for i := 0; i < 20; i++ {
		if _, live := ampRunActive(logPath); !live {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, statErr := os.Stat(filepath.Join(out, "finished"))
	if pid, live := ampRunActive(logPath); live || statErr == nil {
		t.Errorf("pid %d still holds the thread while the hook works (hook finished: %v)", pid, statErr == nil)
	}
}
