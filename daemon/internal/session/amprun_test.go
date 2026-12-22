package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunDurationSkipsLegacyAndIncompleteRecords(t *testing.T) {
	p := filepath.Join(t.TempDir(), "codex-run-test.jsonl")
	data := "{\"type\":\"agentmux.start\",\"run\":\"old\"}\n" +
		"{\"type\":\"agentmux.exit\",\"run\":\"old\"}\n" +
		"{\"type\":\"agentmux.start\",\"run\":\"new\",\"at\":\"2026-01-01T00:00:00Z\"}\n" +
		"{\"type\":\"agentmux.exit\",\"run\":\"new\",\"at\":\"2026-01-01T00:01:30Z\"}\n"
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := RunDuration(p); got != 90*time.Second {
		t.Fatalf("RunDuration = %s, want 1m30s", got)
	}
}

func writeLog(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "run.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// stubAmpUnarchive swaps the unarchive hook for tests that call
// StartAmpRun directly with a continue argv, so no real amp CLI runs, and
// returns the thread ids it was asked to unarchive.
func stubAmpUnarchive(t *testing.T) *[]string {
	t.Helper()
	var calls []string
	old := unarchiveAmpThread
	unarchiveAmpThread = func(_ context.Context, _, threadID string) {
		calls = append(calls, threadID)
	}
	t.Cleanup(func() { unarchiveAmpThread = old })
	return &calls
}

// TestAmpRunArgs covers the argv shape: flags before -x with the prompt
// last, -m only with a mode, --title plus --no-archive-after-execute for
// a new titled thread, and --no-archive-after-execute on every run
// (untitled starts and continues included) so finished threads stay
// unarchived and continuable.
func TestAmpRunArgs(t *testing.T) {
	// Flags before -x, prompt last: -x eats the next argument as its
	// message even when it names a flag (confirmed live against the amp
	// CLI 2026-10-05).
	got := AmpRunArgs("do it", "high", "", "", nil)
	want := []string{"--stream-json", "-m", "high", "--no-archive-after-execute", "-x", "do it"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("start: %q want %q", got, want)
	}
	got = AmpRunArgs("again", "", "T-1", "", nil)
	want = []string{"threads", "continue", "T-1", "--stream-json", "--no-archive-after-execute", "-x", "again"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("continue: %q want %q", got, want)
	}
	got = AmpRunArgs("do it", "", "", "", nil)
	if len(got) != 4 || got[0] != "--stream-json" || got[1] != "--no-archive-after-execute" {
		t.Fatalf("no mode: %q", got)
	}
	// A title names a new thread and leaves it unarchived so it stays
	// findable and renamable; a continue ignores it but still stays
	// unarchived.
	got = AmpRunArgs("do it", "", "", "AMUX-17 do the thing", nil)
	want = []string{"--stream-json", "--title", "AMUX-17 do the thing", "--no-archive-after-execute", "-x", "do it"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("title: %q want %q", got, want)
	}
	got = AmpRunArgs("again", "", "T-1", "AMUX-17 do the thing", nil)
	if strings.Contains(strings.Join(got, " "), "--title") {
		t.Fatalf("continue takes no title: %q", got)
	}
	if !strings.Contains(strings.Join(got, " "), "--no-archive-after-execute") {
		t.Fatalf("continue is archived: %q", got)
	}
	// Labels ride -l on both new and continued runs, before
	// --no-archive-after-execute; junk entries are dropped, never a
	// refusal.
	got = AmpRunArgs("do it", "", "", "", []string{"agentmux-task", "  ", "a\nb"})
	want = []string{"--stream-json", "-l", "agentmux-task", "--no-archive-after-execute", "-x", "do it"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("labels: %q want %q", got, want)
	}
	got = AmpRunArgs("again", "", "T-1", "", []string{"agentmux-task"})
	want = []string{"threads", "continue", "T-1", "--stream-json", "-l", "agentmux-task", "--no-archive-after-execute", "-x", "again"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("continue labels: %q want %q", got, want)
	}
}

// TestAmpRunLogStalled gates the send-path preempt: a run log untouched
// for AmpRunStalledAfter (or its .done sentinel likewise stale) reads as
// stalled; a fresh log, a fresh sentinel, a missing log (spawn still in
// flight), or a missing file's error never does — a send must never
// interrupt a turn that may still be making progress.
func TestAmpRunLogStalled(t *testing.T) {
	old := time.Now().Add(-AmpRunStalledAfter - time.Minute)
	mk := func(age time.Time, withDone string) string {
		p := filepath.Join(t.TempDir(), "run.jsonl")
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, age, age); err != nil {
			t.Fatal(err)
		}
		if withDone != "" {
			dp := p + ".done"
			if err := os.WriteFile(dp, []byte{}, 0o600); err != nil {
				t.Fatal(err)
			}
			ts := age
			if withDone == "fresh" {
				ts = time.Now()
			}
			if err := os.Chtimes(dp, ts, ts); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	if !AmpRunLogStalled(mk(old, "")) {
		t.Fatal("stale log without sentinel reads fresh")
	}
	if !AmpRunLogStalled(mk(old, "stale")) {
		t.Fatal("stale log with stale sentinel reads fresh")
	}
	if AmpRunLogStalled(mk(time.Now(), "")) {
		t.Fatal("fresh log reads stalled")
	}
	if AmpRunLogStalled(mk(old, "fresh")) {
		t.Fatal("stale log with a fresh sentinel reads stalled")
	}
	if AmpRunLogStalled(filepath.Join(t.TempDir(), "missing.jsonl")) {
		t.Fatal("missing log reads stalled")
	}
}

// TestCleanAmpTitle trims, caps length, and rejects control bytes: the
// title rides argv through a sh double-fork, so a newline could smuggle
// a second command.
func TestCleanAmpTitle(t *testing.T) {
	if got, err := CleanAmpTitle("  AMUX-17 do the thing  "); err != nil || got != "AMUX-17 do the thing" {
		t.Fatalf("trim: %q %v", got, err)
	}
	for _, raw := range []string{"", "   "} {
		if got, err := CleanAmpTitle(raw); err != nil || got != "" {
			t.Fatalf("empty %q: %q %v", raw, got, err)
		}
	}
	if _, err := CleanAmpTitle(strings.Repeat("x", 300)); err == nil {
		t.Fatal("overlong title accepted")
	}
	for _, raw := range []string{"a\nb", "a\rb", "a\x00b"} {
		if _, err := CleanAmpTitle(raw); err == nil {
			t.Fatalf("control title %q accepted", raw)
		}
	}
}

// TestCleanAmpLabels trims and drops junk: empty, overlong, or carrying
// line breaks, NUL bytes, or commas never reach argv — and never refuse.
func TestCleanAmpLabels(t *testing.T) {
	got := CleanAmpLabels([]string{"  agentmux-task  ", "", "   ", "a\nb", "a,b", "a\x00b", strings.Repeat("x", 65)})
	if len(got) != 1 || got[0] != "agentmux-task" {
		t.Fatalf("labels = %q", got)
	}
	if got := CleanAmpLabels(nil); len(got) != 0 {
		t.Fatalf("nil = %q", got)
	}
	if got := CleanAmpLabels([]string{"a", "b"}); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("pair = %q", got)
	}
}

// TestFirstAssistantAndRetitle covers the background re-title: an
// assistant record in the stream log counts as the first turn, and
// RetitleAmpThreadFor renames through it — while an empty wait, an empty
// title, or an empty thread id renames nothing.
func TestFirstAssistantAndRetitle(t *testing.T) {
	p := writeLog(t,
		`{"type":"system","subtype":"init","session_id":"T-s"}`,
		`{"type":"assistant","message":{"role":"assistant"}}`,
	)
	if !ampFirstAssistant(p) {
		t.Fatal("assistant record not detected")
	}
	quiet := writeLog(t, `{"type":"system","subtype":"init","session_id":"T-s"}`)
	if ampFirstAssistant(quiet) {
		t.Fatal("init-only log reads as a first turn")
	}
	if ampFirstAssistant(filepath.Join(t.TempDir(), "missing.jsonl")) {
		t.Fatal("missing log reads as a first turn")
	}
	old := renameAmpThread
	defer func() { renameAmpThread = old }()
	var seen []string
	renameAmpThread = func(_ context.Context, _, threadID, title string) {
		seen = append(seen, threadID+"\x00"+title)
	}
	RetitleAmpThreadFor(func(context.Context, string) bool { return true },
		context.Background(), "", "T-s", "AMUX-43 do the thing", p)
	RetitleAmpThreadFor(func(context.Context, string) bool { return false },
		context.Background(), "", "T-s", "AMUX-43 do the thing", p)
	RetitleAmpThreadFor(func(context.Context, string) bool { return true },
		context.Background(), "", "T-s", "", p)
	RetitleAmpThreadFor(func(context.Context, string) bool { return true },
		context.Background(), "", "", "AMUX-43 do the thing", p)
	if len(seen) != 1 || seen[0] != "T-s\x00AMUX-43 do the thing" {
		t.Fatalf("renames = %q", seen)
	}
}

// TestScanAmpInit reads the thread id out of the stream log, skips
// non-init lines, and tells "not yet" from "exited without init".
func TestScanAmpInit(t *testing.T) {
	p := writeLog(t,
		`{"type":"assistant","message":{"role":"assistant"}}`,
		`not json at all`,
		`{"type":"system","subtype":"init","session_id":"T-abc"}`,
	)
	if id, done, err := scanAmpInit(p, 0); err != nil || done || id != "T-abc" {
		t.Fatalf("init: %q %v %v", id, done, err)
	}
	pending := writeLog(t, `{"type":"assistant"}`)
	if id, done, err := scanAmpInit(pending, 0); err != nil || done || id != "" {
		t.Fatalf("pending: %q %v %v", id, done, err)
	}
	if _, err := os.Create(pending + ".done"); err != nil {
		t.Fatal(err)
	}
	if id, done, err := scanAmpInit(pending, 0); err != nil || !done || id != "" {
		t.Fatalf("failed: %q %v %v", id, done, err)
	}
	if id, done, err := scanAmpInit(filepath.Join(t.TempDir(), "missing.jsonl"), 0); err != nil || done || id != "" {
		t.Fatalf("missing: %q %v %v", id, done, err)
	}
	// A continued thread's old init record is before the new run's
	// offset and does not count; the new segment's own init does.
	old := writeLog(t, `{"type":"system","subtype":"init","session_id":"T-old"}`)
	from := ampLogSize(old)
	appendLog(t, old,
		`{"type":"agentmux.start","at":"2026-01-01T00:00:00Z"}`,
		`Error: This thread is already open and active in another Amp (PID 4242).`,
		`{"type":"agentmux.exit","at":"2026-01-01T00:00:01Z","code":1}`,
	)
	if id, done, err := scanAmpInit(old, from); err != nil || done || id != "" {
		t.Fatalf("failed continue: %q %v %v", id, done, err)
	}
	if _, err := os.Create(old + ".done"); err != nil {
		t.Fatal(err)
	}
	if id, done, err := scanAmpInit(old, from); err != nil || !done || id != "" {
		t.Fatalf("failed continue done: %q %v %v", id, done, err)
	}
	appendLog(t, old, `{"type":"system","subtype":"init","session_id":"T-new"}`)
	if id, done, err := scanAmpInit(old, from); err != nil || done || id != "T-new" {
		t.Fatalf("new init: %q %v %v", id, done, err)
	}
}

func appendLog(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := appendLogLines(path, lines...); err != nil {
		t.Fatal(err)
	}
}

func appendLogLines(path string, lines ...string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// TestStartAmpRunReturnsOnInit fakes the spawn: the "child" writes an init
// record to the log, and startAmpRun returns its thread id.
func TestStartAmpRunReturnsOnInit(t *testing.T) {
	old := ampStartNew
	ampStartNew = func(_ context.Context, instance, envFile string, argv []string, workdir, logPath string) (*os.Process, error) {
		if envFile != "" || argv[0] != "-x" || workdir != "/work/proj" {
			t.Fatalf("spawn: env %q argv %q in %q", envFile, argv, workdir)
		}
		if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
			t.Fatal(err)
		}
		init, _ := json.Marshal(ampStreamInit{Type: "system", Subtype: "init", SessionID: "T-run"})
		if err := os.WriteFile(logPath, append(init, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		return fakeRunProcess()
	}
	t.Cleanup(func() { ampStartNew = old })
	id, err := StartAmpRun(context.Background(), "probe", "", []string{"-x", "hi"}, "/work/proj", filepath.Join(t.TempDir(), "run.jsonl"))
	if err != nil || id != "T-run" {
		t.Fatalf("run: %q %v", id, err)
	}
}

// TestStartAmpRunFailedLaunch surfaces the child's stderr tail when it
// exits before printing init (e.g. amp rejecting the mode).
func TestStartAmpRunFailedLaunch(t *testing.T) {
	old := ampStartNew
	ampStartNew = func(_ context.Context, _, _ string, _ []string, _, logPath string) (*os.Process, error) {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(logPath, []byte("Error: Unexpected error inside Amp CLI.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Create(logPath + ".done"); err != nil {
			t.Fatal(err)
		}
		return fakeRunProcess()
	}
	t.Cleanup(func() { ampStartNew = old })
	_, err := StartAmpRun(context.Background(), "", "", []string{"-x"}, "/w", filepath.Join(t.TempDir(), "run.jsonl"))
	if err == nil || !strings.Contains(err.Error(), "Unexpected error") {
		t.Fatalf("failed launch: %v", err)
	}
}

// TestStartAmpRunContinueIgnoresEarlierInitOnFailure is AMUX-164's
// regression: the thread log already holds an earlier run's init record,
// and the new continue prints Amp's active-process error and exits 1. The
// old init must not count as this run starting.
func TestStartAmpRunContinueIgnoresEarlierInitOnFailure(t *testing.T) {
	stubAmpUnarchive(t)
	old := ampStartNew
	ampStartNew = func(_ context.Context, _, _ string, argv []string, _, logPath string) (*os.Process, error) {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
			t.Fatal(err)
		}
		appendLog(t, logPath,
			`{"type":"agentmux.start","at":"2026-01-01T00:00:00Z","pid":4242}`,
			`Error: This thread is already open and active in another Amp (PID 4242).`,
			`Send the message from that Amp, or quit it and retry.`,
			`{"type":"agentmux.exit","at":"2026-01-01T00:00:01Z","code":1}`,
		)
		if err := os.WriteFile(logPath+".done", nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return fakeRunProcess()
	}
	defer func() { ampStartNew = old }()

	logPath := writeLog(t,
		`{"type":"system","subtype":"init","session_id":"T-old"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"working"}]}}`,
	)
	id, err := StartAmpRun(context.Background(), "probe", "", []string{"threads", "continue", "T-old"}, "/w", logPath)
	if err == nil || id != "" {
		t.Fatalf("continue = %q %v, want failure, not the old init", id, err)
	}
	if !strings.Contains(err.Error(), "already open and active in another Amp") {
		t.Fatalf("error = %v, want Amp's active-process message", err)
	}
}

// TestStartAmpRunConcurrentContinuesSerialize is AMUX-165's regression:
// two continues to one thread start together. The first process has not
// printed its init yet when the second is launched; without serialization
// the second captures its log offset before that init and counts the first
// process's init as its own success. The second must instead wait for the
// first init, launch while the thread is still held open, and fail.
func TestStartAmpRunConcurrentContinuesSerialize(t *testing.T) {
	stubAmpUnarchive(t)
	logPath := writeLog(t,
		`{"type":"system","subtype":"init","session_id":"T-old"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"working"}]}}`,
	)
	firstSpawned := make(chan struct{})
	releaseInit := make(chan struct{})
	initWritten := make(chan struct{})
	var mu sync.Mutex
	spawns := 0
	old := ampStartNew
	ampStartNew = func(_ context.Context, _, _ string, argv []string, _, path string) (*os.Process, error) {
		if len(argv) < 3 || argv[0] != "threads" || argv[1] != "continue" || argv[2] != "T-old" {
			return nil, fmt.Errorf("unexpected argv %q", argv)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		mu.Lock()
		spawns++
		n := spawns
		mu.Unlock()
		if n == 1 {
			if err := appendLogLines(path, `{"type":"agentmux.start","at":"2026-01-01T00:00:00Z","pid":4242}`); err != nil {
				t.Errorf("append first start: %v", err)
			}
			close(firstSpawned)
			go func() {
				<-releaseInit
				if err := appendLogLines(path,
					`{"type":"system","subtype":"init","session_id":"T-old"}`,
					`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"working"}]}}`,
				); err != nil {
					t.Errorf("append first init: %v", err)
				}
				close(initWritten)
			}()
			return fakeRunProcess()
		}
		go func() {
			// The second process starts while the thread is open, then
			// exits 1 with Amp's active-process error after the first init.
			<-initWritten
			if err := appendLogLines(path,
				`Error: This thread is already open and active in another Amp (PID 4242).`,
				`Send the message from that Amp, or quit it and retry.`,
				`{"type":"agentmux.exit","at":"2026-01-01T00:00:01Z","code":1}`,
			); err != nil {
				t.Errorf("append second error: %v", err)
			}
			if err := os.WriteFile(path+".done", nil, 0o600); err != nil {
				t.Errorf("write done: %v", err)
			}
		}()
		return fakeRunProcess()
	}
	defer func() { ampStartNew = old }()

	type result struct {
		id  string
		err error
	}
	firstCh := make(chan result, 1)
	secondCh := make(chan result, 1)
	run := func(dst chan<- result) {
		id, err := StartAmpRun(context.Background(), "probe", "", []string{"threads", "continue", "T-old"}, "/w", logPath)
		dst <- result{id, err}
	}
	go run(firstCh)
	<-firstSpawned
	go run(secondCh)
	// With serialization the second continue is still waiting on the
	// thread lock here; without it the second spawn has already run and
	// captured its offset before the first init.
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	beforeInit := spawns
	mu.Unlock()
	close(releaseInit)

	first := <-firstCh
	second := <-secondCh
	if first.err != nil || first.id != "T-old" {
		t.Fatalf("first continue = %q %v, want success on T-old", first.id, first.err)
	}
	if second.err == nil || second.id != "" {
		t.Fatalf("second continue = %q %v, want failure, not the first process's init", second.id, second.err)
	}
	if !strings.Contains(second.err.Error(), "already open and active in another Amp") {
		t.Fatalf("second error = %v, want Amp's active-process message", second.err)
	}
	if beforeInit != 1 {
		t.Fatalf("spawns before first init = %d, want 1: the second continue must wait for the first init", beforeInit)
	}
}

// TestStartAmpRunRefusesLiveThreadWithoutTouchingLog is AMUX-166's
// regression: a thread with a live run (a running segment plus a live
// launcher pid marker) refuses a second continue as busy without spawning
// amp, writing start/exit or error lines into the active log, or touching
// .done; the log still reports running. Once the live run ends normally, a
// later continue works.
func TestStartAmpRunRefusesLiveThreadWithoutTouchingLog(t *testing.T) {
	unarchived := stubAmpUnarchive(t)
	old := ampStartNew
	spawns := 0
	ampStartNew = func(_ context.Context, _, _ string, _ []string, _, path string) (*os.Process, error) {
		spawns++
		appendLog(t, path, `{"type":"system","subtype":"init","session_id":"T-live"}`)
		return fakeRunProcess()
	}
	defer func() { ampStartNew = old }()

	logPath := writeLog(t,
		fmt.Sprintf(`{"type":"agentmux.start","at":"2026-01-01T00:00:00Z","pid":%d}`, os.Getpid()),
		`{"type":"system","subtype":"init","session_id":"T-live"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"working"}]}}`,
	)
	if err := os.WriteFile(ampRunPIDPath(logPath), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}

	id, err := StartAmpRun(context.Background(), "probe", "", []string{"threads", "continue", "T-live"}, "/w", logPath)
	if err == nil || id != "" {
		t.Fatalf("second continue = %q %v, want a busy failure", id, err)
	}
	if !strings.Contains(err.Error(), "already open and active in another Amp") {
		t.Fatalf("busy error = %v, want Amp's active-thread wording", err)
	}
	if spawns != 0 {
		t.Fatalf("spawns = %d, want no amp process launched for a live thread", spawns)
	}
	if len(*unarchived) != 0 {
		t.Fatalf("busy refusal unarchived the thread: %q", *unarchived)
	}
	after, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("active log changed on busy refusal:\nbefore %s\nafter %s", before, after)
	}
	if _, err := os.Stat(logPath + ".done"); !os.IsNotExist(err) {
		t.Fatalf("busy refusal touched .done (stat err %v)", err)
	}
	if st := AmpRunStateOf(logPath); st.State != "running" {
		t.Fatalf("state after busy refusal = %+v, want running", st)
	}

	// The live run ends normally: its launcher removes the pid marker and
	// amp writes its result. A continue must work again.
	if err := os.Remove(ampRunPIDPath(logPath)); err != nil {
		t.Fatal(err)
	}
	appendLog(t, logPath, `{"type":"result","subtype":"success","is_error":false,"result":"finished"}`)
	if st := AmpRunStateOf(logPath); st.State != "done" {
		t.Fatalf("state after run ended = %+v, want done", st)
	}
	id, err = StartAmpRun(context.Background(), "probe", "", []string{"threads", "continue", "T-live"}, "/w", logPath)
	if err != nil || id != "T-live" {
		t.Fatalf("continue after live run ended = %q %v, want success", id, err)
	}
	if spawns != 1 {
		t.Fatalf("spawns = %d, want 1 after the live run ended", spawns)
	}
}

// TestStartAmpRunTakesOverIdleLiveThread is AMUX-167's session-level
// regression: a thread whose run segment has finished (done) is still held
// open by a live amp process. A continue must stop that lingering holder,
// wait for it to exit, unarchive and launch its own process instead of
// refusing busy forever. A holder whose segment is still running stays
// refused by TestStartAmpRunRefusesLiveThreadWithoutTouchingLog above.
func TestStartAmpRunTakesOverIdleLiveThread(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("no /proc (non-Linux)")
	}
	unarchived := stubAmpUnarchive(t)
	workdir := t.TempDir()
	logPath := writeLog(t,
		`{"type":"system","subtype":"init","session_id":"T-idle"}`,
		`{"type":"result","subtype":"success","is_error":false,"result":"finished"}`,
	)
	holder := exec.Command("bash", "-c", "while true; do sleep 0.05; done", "amp", "threads", "continue", "T-idle")
	holder.Dir = workdir
	if err := holder.Start(); err != nil {
		t.Fatalf("starting live holder: %v", err)
	}
	holderExited := make(chan struct{})
	go func() { _ = holder.Wait(); close(holderExited) }()
	t.Cleanup(func() {
		select {
		case <-holderExited:
			return
		default:
		}
		_ = holder.Process.Kill()
		select {
		case <-holderExited:
		case <-time.After(time.Second):
		}
	})
	if err := os.WriteFile(ampRunPIDPath(logPath), []byte(fmt.Sprintf("%d\n", holder.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := AmpRunStateOf(logPath); st.State != "done" {
		t.Fatalf("holder log state = %+v, want done", st)
	}

	spawned := 0
	old := ampStartNew
	ampStartNew = func(_ context.Context, _, _ string, _ []string, _, path string) (*os.Process, error) {
		spawned++
		appendLog(t, path, `{"type":"system","subtype":"init","session_id":"T-idle"}`)
		return fakeRunProcess()
	}
	t.Cleanup(func() { ampStartNew = old })

	id, err := StartAmpRun(context.Background(), "probe", "", []string{"threads", "continue", "T-idle"}, workdir, logPath)
	if err != nil || id != "T-idle" {
		t.Fatalf("continue after idle holder = %q %v, want success on T-idle", id, err)
	}
	if spawned != 1 {
		t.Fatalf("spawns = %d, want 1 fresh continue", spawned)
	}
	select {
	case <-holderExited:
		if holder.ProcessState == nil || holder.ProcessState.Success() {
			t.Fatal("old holder exited cleanly, want it stopped")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old holder still alive after handoff")
	}
	if _, err := os.Stat(ampRunPIDPath(logPath)); !os.IsNotExist(err) {
		t.Fatalf("stale pid marker survived handoff (stat err %v)", err)
	}
	if len(*unarchived) != 1 || (*unarchived)[0] != "T-idle" {
		t.Fatalf("unarchive calls = %q, want T-idle once", *unarchived)
	}
	if st := AmpRunStateOf(logPath); st.State != "running" {
		t.Fatalf("state after handoff = %+v, want running", st)
	}
}

// TestAmpRunStateOfIgnoresDoneWhileLauncherLive covers the false failure
// a stray .done caused on an active run: while the launcher pid marker is
// live the run stays running even if a .done sentinel is present; once the
// launcher is gone the sentinel decides failure again (AMUX-166).
func TestAmpRunStateOfIgnoresDoneWhileLauncherLive(t *testing.T) {
	logPath := writeLog(t,
		`{"type":"system","subtype":"init","session_id":"T-live"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"working"}]}}`,
	)
	if err := os.WriteFile(logPath+".done", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if st := AmpRunStateOf(logPath); st.State != "failed" {
		t.Fatalf("without a live launcher: %+v, want failed", st)
	}
	if err := os.WriteFile(ampRunPIDPath(logPath), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := AmpRunStateOf(logPath); st.State != "running" {
		t.Fatalf("with a live launcher: %+v, want running despite .done", st)
	}
	if err := os.Remove(ampRunPIDPath(logPath)); err != nil {
		t.Fatal(err)
	}
	if st := AmpRunStateOf(logPath); st.State != "failed" {
		t.Fatalf("after the launcher ended: %+v, want failed", st)
	}
}

// TestAmpRunClearStalePID removes a marker left by a dead launcher before
// a continue starts, while never removing a live run's marker.
func TestAmpRunClearStalePID(t *testing.T) {
	logPath := writeLog(t, `{"type":"assistant"}`)
	if err := os.WriteFile(ampRunPIDPath(logPath), []byte("2147483647\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ampClearStaleRunPID(logPath)
	if _, err := os.Stat(ampRunPIDPath(logPath)); !os.IsNotExist(err) {
		t.Fatalf("stale pid marker not removed (stat err %v)", err)
	}
	if err := os.WriteFile(ampRunPIDPath(logPath), []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	ampClearStaleRunPID(logPath)
	if _, err := os.Stat(ampRunPIDPath(logPath)); err != nil {
		t.Fatalf("live pid marker removed: %v", err)
	}
}

// TestRenameAmpRunLogMovesPIDMarker covers a new thread's pending log
// moving to its thread name: the active-run marker moves with it so a
// send to the new thread sees the still-live run.
func TestRenameAmpRunLogMovesPIDMarker(t *testing.T) {
	dir := t.TempDir()
	oldPath := filepath.Join(dir, "amp-run-pending.jsonl")
	newPath := filepath.Join(dir, "amp-run-T-new.jsonl")
	if err := os.WriteFile(oldPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ampRunPIDPath(oldPath), []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RenameAmpRunLog(oldPath, newPath); err != nil {
		t.Fatalf("rename: %v", err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old log still exists (stat err %v)", err)
	}
	data, err := os.ReadFile(ampRunPIDPath(newPath))
	if err != nil || strings.TrimSpace(string(data)) != "4242" {
		t.Fatalf("moved marker = %q %v, want 4242", data, err)
	}
}

// fakeRunProcess stands in for the detached middle child: already
// released, so Release is a no-op. Uses the test binary itself (which
// always exists) rather than a fixed /bin path.
func fakeRunProcess() (*os.Process, error) {
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		return nil, err
	}
	// Release detaches; on our own pid it fails, which startAmpRun
	// ignores — the point is only that the value is non-nil.
	_ = p.Release()
	// Re-find so the returned process was never released.
	return os.FindProcess(os.Getpid())
}

// TestCheckAmpModeValidation accepts an empty mode and a well-formed one
// and rejects hostile modes, all without spawning: the check never starts
// a thread (a bad mode would otherwise cost a turn and a junk thread).
func TestCheckAmpModeValidation(t *testing.T) {
	if err := checkAmpMode(context.Background(), "", ""); err != nil {
		t.Fatalf("empty: %v", err)
	}
	if err := checkAmpMode(context.Background(), "", "high"); err != nil {
		t.Fatalf("plain mode: %v", err)
	}
	if err := checkAmpMode(context.Background(), "", strings.Repeat("x", 300)); err == nil {
		t.Fatal("overlong mode accepted")
	}
	if err := checkAmpMode(context.Background(), "", "a\nb"); err == nil {
		t.Fatal("newline mode accepted")
	}
	// Through the public entry too, with an env-file set: it must not
	// matter, since the check spawns nothing.
	if err := CheckAmpMode(context.Background(), "/nonexistent.env", "high"); err != nil {
		t.Fatalf("public plain mode: %v", err)
	}
	if err := CheckAmpMode(context.Background(), "/nonexistent.env", "a\nb"); err == nil {
		t.Fatal("public newline mode accepted")
	}
}

// TestAmpRunStateOf covers the log states: running mid-turn, waiting on
// a pending ask_user_choice question, done on a success result, failed on
// an error result (including error_during_execution with an "error"
// field) or a launch-failure sentinel, and running when the log doesn't
// exist yet.
func TestAmpRunStateOf(t *testing.T) {
	init, _ := json.Marshal(ampStreamInit{Type: "system", Subtype: "init", SessionID: "T-s"})
	mk := func(lines ...string) string {
		p := filepath.Join(t.TempDir(), "run.jsonl")
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ok, _ := json.Marshal(map[string]any{"type": "result", "subtype": "success", "is_error": false, "result": "did it"})
	errRes, _ := json.Marshal(map[string]any{"type": "result", "subtype": "error", "is_error": true, "result": "boom"})

	if st := AmpRunStateOf(filepath.Join(t.TempDir(), "missing.jsonl")); st.State != "running" {
		t.Fatalf("missing: %+v", st)
	}
	if st := AmpRunStateOf(mk(string(init))); st.State != "running" || st.ThreadID != "T-s" {
		t.Fatalf("mid-turn: %+v", st)
	}
	if st := AmpRunStateOf(mk(string(init), string(ok))); st.State != "done" || st.ThreadID != "T-s" {
		t.Fatalf("done: %+v", st)
	}
	st := AmpRunStateOf(mk(string(init), string(errRes)))
	if st.State != "failed" || !strings.Contains(st.Reason, "boom") {
		t.Fatalf("error result: %+v", st)
	}
	// error_during_execution carries its message in "error", not "result":
	// a crashed run still reports failed with the reason.
	crashed, _ := json.Marshal(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "error": "InvalidModelOutputError: bad output"})
	if st := AmpRunStateOf(mk(string(init), string(crashed))); st.State != "failed" || !strings.Contains(st.Reason, "InvalidModelOutputError") {
		t.Fatalf("error_during_execution: %+v", st)
	}
	p := mk("Error: Unexpected error inside Amp CLI.")
	if _, err := os.Create(p + ".done"); err != nil {
		t.Fatal(err)
	}
	if st := AmpRunStateOf(p); st.State != "failed" || !strings.Contains(st.Reason, "Unexpected error") {
		t.Fatalf("launch failure: %+v", st)
	}
}

// TestAmpRunStateOfResume covers a resumed run: an error result, then a
// fresh system init (the continue appending to the same log), then more
// work — the state is running again, not the first segment's failure.
// A later success ends the resumed segment as done; a later error fails
// it with the latest reason, not the first.
func TestAmpRunStateOfResume(t *testing.T) {
	init := `{"type":"system","subtype":"init","session_id":"T-resume"}`
	firstErr, _ := json.Marshal(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "error": "stream ended unexpectedly"})
	work := `{"type":"assistant","message":{"role":"assistant"}}`
	ok := `{"type":"result","subtype":"success","is_error":false,"result":"did it"}`
	secondErr, _ := json.Marshal(map[string]any{"type": "result", "subtype": "error", "is_error": true, "result": "second boom"})
	mk := func(lines ...string) string {
		p := filepath.Join(t.TempDir(), "run.jsonl")
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if st := AmpRunStateOf(mk(init, string(firstErr), init, work)); st.State != "running" || st.Reason != "" {
		t.Fatalf("resumed running: %+v", st)
	}
	if st := AmpRunStateOf(mk(init, string(firstErr), init, ok)); st.State != "done" {
		t.Fatalf("resumed done: %+v", st)
	}
	st := AmpRunStateOf(mk(init, string(firstErr), init, string(secondErr)))
	if st.State != "failed" || !strings.Contains(st.Reason, "second boom") || strings.Contains(st.Reason, "stream ended") {
		t.Fatalf("resumed failed: %+v", st)
	}
}

// TestAmpRunStateOfResumeWaiting covers a question asked after a resume:
// the earlier segment's outcome doesn't decide the state, and the
// pending question reports waiting.
func TestAmpRunStateOfResumeWaiting(t *testing.T) {
	init := `{"type":"system","subtype":"init","session_id":"T-resume"}`
	firstErr, _ := json.Marshal(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "error": "stream ended unexpectedly"})
	ask := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"TU-7","name":"ask_user_choice","input":{"question":"Proceed?","options":["Yes","No"]}}]}}`
	mk := func(lines ...string) string {
		p := filepath.Join(t.TempDir(), "run.jsonl")
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	st := AmpRunStateOf(mk(init, string(firstErr), init, ask))
	if st.State != "waiting" || st.WaitingOn == nil || st.WaitingOn.ToolUseID != "TU-7" {
		t.Fatalf("resumed waiting: %+v", st)
	}
}

// TestAmpRunStateOfStaleDone covers a .done sentinel left over from an
// earlier segment: once the run has resumed and appended (the log is
// newer than the marker), the marker is ignored. The launcher also
// removes the marker on every start, so a new run never inherits it.
func TestAmpRunStateOfStaleDone(t *testing.T) {
	init := `{"type":"system","subtype":"init","session_id":"T-resume"}`
	mk := func(lines ...string) string {
		p := filepath.Join(t.TempDir(), "run.jsonl")
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := mk(init)
	if _, err := os.Create(p + ".done"); err != nil {
		t.Fatal(err)
	}
	// Marker is fresh relative to an untouched log: still a failure.
	if st := AmpRunStateOf(p); st.State != "failed" {
		t.Fatalf("fresh sentinel: %+v", st)
	}
	// The run resumes and appends: the marker predates the log and no
	// longer decides the state. Explicit mtimes keep the ordering exact
	// regardless of filesystem timestamp granularity.
	now := time.Now()
	if err := os.Chtimes(p+".done", now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, now, now); err != nil {
		t.Fatal(err)
	}
	if st := AmpRunStateOf(p); st.State != "running" {
		t.Fatalf("stale sentinel: %+v", st)
	}
	// The launcher clears the marker on start.
	if _, err := os.Create(p + ".done"); err != nil {
		t.Fatal(err)
	}
	ampClearRunSentinel(p)
	if _, err := os.Stat(p + ".done"); !os.IsNotExist(err) {
		t.Fatalf("sentinel not cleared")
	}
}

// TestAmpRunStateOfWaitingFailedRun covers a failed run that ends at a
// pending question: the error_during_execution result (e.g. the operator
// killing the stuck process with SIGINT/SIGTERM) reports failed with the
// error, not waiting — the question is answered-by-hand.
func TestAmpRunStateOfWaitingFailedRun(t *testing.T) {
	init := `{"type":"system","subtype":"init","session_id":"T-s"}`
	ask := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"TU-1","name":"ask_user_choice","input":{"question":"Tabs or spaces?","options":["Tabs","Spaces"]}}]}}`
	cancelled, _ := json.Marshal(map[string]any{"type": "result", "subtype": "error_during_execution", "is_error": true, "error": "User cancelled (SIGINT/SIGTERM)"})
	mk := func(lines ...string) string {
		p := filepath.Join(t.TempDir(), "run.jsonl")
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	st := AmpRunStateOf(mk(init, ask, string(cancelled)))
	if st.State != "failed" || !strings.Contains(st.Reason, "User cancelled") || st.WaitingOn != nil {
		t.Fatalf("cancelled wait: %+v", st)
	}
}

// TestAmpRunStateOfWaiting covers the stuck-question state: the latest
// assistant record is a pending ask_user_choice tool_use with no result
// record after it, so the run waits with the question, options, and
// tool_use id. A result record after it ends the run instead, and a
// non-question tool_use stays running.
func TestAmpRunStateOfWaiting(t *testing.T) {
	init := `{"type":"system","subtype":"init","session_id":"T-s"}`
	ask := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"TU-1","name":"ask_user_choice","input":{"question":"Tabs or spaces?","options":["Tabs","Spaces"],"allowOther":true}}]}}`
	mk := func(lines ...string) string {
		p := filepath.Join(t.TempDir(), "run.jsonl")
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	st := AmpRunStateOf(mk(init, ask))
	if st.State != "waiting" || st.WaitingOn == nil {
		t.Fatalf("waiting: %+v", st)
	}
	w := st.WaitingOn
	if w.Tool != "ask_user_choice" || w.ToolUseID != "TU-1" || w.Question != "Tabs or spaces?" || !w.AllowOther {
		t.Fatalf("question: %+v", w)
	}
	if len(w.Options) != 2 || w.Options[0] != "Tabs" || w.Options[1] != "Spaces" {
		t.Fatalf("options: %+v", w)
	}
	ok := `{"type":"result","subtype":"success","is_error":false,"result":"done"}`
	if st := AmpRunStateOf(mk(init, ask, ok)); st.State != "done" || st.WaitingOn != nil {
		t.Fatalf("answered by result: %+v", st)
	}
	other := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"TU-9","name":"shell_command","input":{"command":"ls"}}]}}`
	if st := AmpRunStateOf(mk(init, other)); st.State != "running" || st.WaitingOn != nil {
		t.Fatalf("other tool: %+v", st)
	}
	// A second question supersedes the first.
	ask2 := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"TU-2","name":"ask_user_choice","input":{"question":"Second?","options":["Yes","No"]}}]}}`
	if st := AmpRunStateOf(mk(init, ask, ask2)); st.State != "waiting" || st.WaitingOn.ToolUseID != "TU-2" {
		t.Fatalf("second question: %+v", st)
	}
}
