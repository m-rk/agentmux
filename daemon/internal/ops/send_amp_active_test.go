package ops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

// TestSendAmpActiveThreadRefused is AMUX-164's regression at the send
// path: the thread log already holds an earlier init record, and the new
// continue process exits with Amp's already-open-and-active error. The
// send must fail as busy with that reason, never report resumed or write
// a resumed audit outcome.
func TestSendAmpActiveThreadRefused(t *testing.T) {
	c := newSendEnv(t)
	id := "T-99999999-9999-4999-8999-999999999999"
	dir := filepath.Join(c.home, ".local", "state", "agentmux", "sessions", "probe")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "amp-run-"+id+".jsonl")
	earlier := `{"type":"system","subtype":"init","session_id":"` + id + `"}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"working"}]}}` + "\n"
	if err := os.WriteFile(logPath, []byte(earlier), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(c.home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeAmp := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = \"--unarchive\" ]; then exit 0; fi\n" +
		"done\n" +
		"echo \"Error: This thread is already open and active in another Amp (PID 4242).\" >&2\n" +
		"echo \"Send the message from that Amp, or quit it and retry.\" >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "amp"), []byte(fakeAmp), 0o755); err != nil {
		t.Fatal(err)
	}

	res := Env{}.Send(context.Background(), sendReq(localAddr(id), "carry on"))
	if res.OK || res.Reason != safesend.ReasonBusy {
		t.Fatalf("send result = %+v, want a busy failure", res)
	}
	if !strings.Contains(res.Detail, "already open and active in another Amp") {
		t.Fatalf("detail = %q, want Amp's active-process error", res.Detail)
	}
	audit, err := os.ReadFile(auditLog(c.home))
	if err != nil {
		t.Fatalf("reading audit log: %v", err)
	}
	if !strings.Contains(string(audit), `"outcome":"busy"`) || strings.Contains(string(audit), `"outcome":"resumed"`) {
		t.Fatalf("audit = %s, want a busy outcome, never resumed", audit)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), `"type":"system"`) != 1 {
		t.Fatalf("log = %s, want the old init only", data)
	}
	if !strings.Contains(string(data), "already open and active in another Amp") {
		t.Fatalf("log = %s, want the new process's error", data)
	}
}

// TestSendAmpOverlappingContinuesOneBusy is AMUX-165's regression: two
// sends to one idle Amp thread start together, through separate sender
// processes. The first opens the thread; the second used to capture its
// log offset before the first's init record landed, count that init as its
// own, return success and audit resumed while its own Amp process exited
// with "already open and active". Now the second waits for the first to
// print its init and then fails as busy: one resumed, one busy, never two
// resumed. The active run's marker also makes that refusal happen before
// a second amp spawns, so the active log and .done marker are left alone
// (AMUX-166).
func TestSendAmpOverlappingContinuesOneBusy(t *testing.T) {
	c := newSendEnv(t)
	id := "T-88888888-8888-4888-8888-888888888888"
	dir := filepath.Join(c.home, ".local", "state", "agentmux", "sessions", "probe")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "amp-run-"+id+".jsonl")
	earlier := `{"type":"system","subtype":"init","session_id":"` + id + `"}` + "\n" +
		`{"type":"result","subtype":"success","is_error":false,"result":"done"}` + "\n"
	if err := os.WriteFile(logPath, []byte(earlier), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(c.home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(filepath.Dir(c.home), "amp-state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(state, "release-init"), nil, 0o600)
		_ = os.WriteFile(filepath.Join(state, "stop"), nil, 0o600)
	})
	const script = `#!/bin/sh
for a in "$@"; do
  [ "$a" = "--unarchive" ] && exit 0
done
state="@STATE@"
if mkdir "$state/active" 2>/dev/null; then
  : > "$state/first-started"
  i=0
  while [ ! -e "$state/release-init" ] && [ "$i" -lt 200 ]; do sleep 0.05; i=$((i+1)); done
  printf '%s\n' '{"type":"system","subtype":"init","session_id":"@ID@"}'
  : > "$state/first-init"
  i=0
  while [ ! -e "$state/stop" ] && [ "$i" -lt 200 ]; do sleep 0.05; i=$((i+1)); done
  printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"finished"}'
  rmdir "$state/active" 2>/dev/null || true
  exit 0
fi
: > "$state/second-started"
i=0
while [ ! -e "$state/first-init" ] && [ "$i" -lt 100 ]; do sleep 0.02; i=$((i+1)); done
sleep 0.2
echo "Error: This thread is already open and active in another Amp (PID 4242)." >&2
echo "Send the message from that Amp, or quit it and retry." >&2
exit 1
`
	fakeAmp := strings.NewReplacer("@STATE@", state, "@ID@", id).Replace(script)
	if err := os.WriteFile(filepath.Join(bin, "amp"), []byte(fakeAmp), 0o755); err != nil {
		t.Fatal(err)
	}

	first := startSender(t, Env{}, localAddr(id), "first nudge", 0)
	waitForPath(t, filepath.Join(state, "first-started"), 10*time.Second)
	second := startSender(t, Env{}, localAddr(id), "second nudge", 0)
	// Give the second sender a chance to reach the thread while the first
	// is waiting to print its init (where the old race captured the offset).
	time.Sleep(250 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(state, "release-init"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	res1 := first.result(t)
	res2 := second.result(t)
	if !res1.OK || res1.Thread != id {
		t.Fatalf("first send = %+v, want resumed on %s", res1, id)
	}
	if res2.OK || res2.Reason != safesend.ReasonBusy {
		t.Fatalf("second send = %+v, want a busy refusal", res2)
	}
	if !strings.Contains(res2.Detail, "already open and active in another Amp") {
		t.Fatalf("second detail = %q, want Amp's active-process error", res2.Detail)
	}

	prov := safesend.Provenance{Via: "sent", By: "alice"}
	_, firstSHA := safesend.Digest(prov.Compose("first nudge"))
	_, secondSHA := safesend.Digest(prov.Compose("second nudge"))
	entries := auditEntries(t, c.home)
	if len(entries) != 2 {
		t.Fatalf("audit = %+v, want two entries", entries)
	}
	outcomes := map[string]string{}
	for _, e := range entries {
		outcomes[e.SHA256] = e.Outcome
	}
	if outcomes[firstSHA] != "resumed" {
		t.Fatalf("first audit outcome = %q, want resumed (all %+v)", outcomes[firstSHA], entries)
	}
	if outcomes[secondSHA] != string(safesend.ReasonBusy) {
		t.Fatalf("second audit outcome = %q, want busy, never resumed (all %+v)", outcomes[secondSHA], entries)
	}
	if _, err := os.Stat(filepath.Join(state, "second-started")); !os.IsNotExist(err) {
		t.Fatalf("second sender launched a second amp process (stat err %v)", err)
	}
	if _, err := os.Stat(logPath + ".done"); !os.IsNotExist(err) {
		t.Fatalf("busy refusal touched the active run's .done sentinel (stat err %v)", err)
	}
	if _, err := os.Stat(logPath + ".pid"); err != nil {
		t.Fatalf("live run pid marker missing: %v", err)
	}
	if st := session.AmpRunStateOf(logPath); st.State != "running" {
		t.Fatalf("active run state = %+v, want running after the busy refusal", st)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), `"subtype":"init"`) != 2 {
		t.Fatalf("log = %s, want the old init plus the first sender's init only", data)
	}
	if strings.Count(string(data), `"type":"agentmux.start"`) != 1 {
		t.Fatalf("log = %s, want only the live run's start record", data)
	}
	if strings.Contains(string(data), "already open and active in another Amp") {
		t.Fatalf("log = %s, want no busy error written into the active run log", data)
	}

	// End the live run normally: it writes its result, exits 0 and removes
	// its pid marker. Once idle, a send continues the thread again.
	if err := os.WriteFile(filepath.Join(state, "stop"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForPathGone(t, logPath+".pid", 10*time.Second)
	if st := session.AmpRunStateOf(logPath); st.State != "done" {
		t.Fatalf("finished run state = %+v, want done", st)
	}
	third := startSender(t, Env{}, localAddr(id), "third nudge", 0)
	res3 := third.result(t)
	if !res3.OK || res3.Thread != id {
		t.Fatalf("send after run ended = %+v, want resumed on %s", res3, id)
	}
	_, thirdSHA := safesend.Digest(prov.Compose("third nudge"))
	entries = auditEntries(t, c.home)
	if len(entries) != 3 {
		t.Fatalf("audit = %+v, want three entries", entries)
	}
	outcomes = map[string]string{}
	for _, e := range entries {
		outcomes[e.SHA256] = e.Outcome
	}
	if outcomes[thirdSHA] != "resumed" {
		t.Fatalf("third audit outcome = %q, want resumed (all %+v)", outcomes[thirdSHA], entries)
	}
	if _, err := os.Stat(logPath + ".done"); !os.IsNotExist(err) {
		t.Fatalf("successful continues touched .done (stat err %v)", err)
	}
}

// TestSendAmpTakesOverIdleLiveThread is AMUX-167's send-path regression:
// a live amp process holding the thread open while its run segment is
// still working refuses a send as busy and is left alone (AMUX-166). Once
// its turn ends (the run log reads done) the live holder must not keep the
// thread busy forever: the held retry stops the lingering holder, launches
// a fresh continue that prints its own init, and audits resumed; a later
// send after that run ends goes normally too.
func TestSendAmpTakesOverIdleLiveThread(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("no /proc (non-Linux)")
	}
	c := newSendEnv(t)
	id := "T-77777777-7777-4777-8777-777777777777"
	workdir := filepath.Join(filepath.Dir(c.home), "work")
	dir := filepath.Join(c.home, ".local", "state", "agentmux", "sessions", "probe")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "amp-run-"+id+".jsonl")
	earlier := `{"type":"system","subtype":"init","session_id":"` + id + `"}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"working"}]}}` + "\n"
	if err := os.WriteFile(logPath, []byte(earlier), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(c.home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(filepath.Dir(c.home), "amp-state")
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/sh
state="@STATE@"
id="@ID@"
for a in "$@"; do
  if [ "$a" = "--unarchive" ]; then
    echo "unarchive" >> "$state/calls"
    exit 0
  fi
done
echo "continue" >> "$state/calls"
printf '%s\n' "{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"$id\"}"
printf '%s\n' '{"type":"result","subtype":"success","is_error":false,"result":"done"}'
exit 0
`
	fakeAmp := strings.NewReplacer("@STATE@", state, "@ID@", id).Replace(script)
	if err := os.WriteFile(filepath.Join(bin, "amp"), []byte(fakeAmp), 0o755); err != nil {
		t.Fatal(err)
	}

	// A live process holding the thread open in the pre-pid-marker shape
	// the bug was seen with: its argv names the run log and the continue
	// command, and its cwd is the instance workdir.
	holder := exec.Command("bash", "-c", "while true; do sleep 0.05; done",
		"amp", logPath, workdir, "threads", "continue", id, "-x", "earlier")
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

	// While the holder's segment is still running, a send is refused busy
	// and must not stop the holder or invoke amp at all.
	res := Env{}.Send(context.Background(), sendReq(localAddr(id), "first nudge"))
	if res.OK || res.Reason != safesend.ReasonBusy {
		t.Fatalf("send while live run works = %+v, want busy", res)
	}
	if _, err := os.Stat(filepath.Join(state, "calls")); !os.IsNotExist(err) {
		t.Fatalf("busy send invoked amp (stat err %v)", err)
	}
	select {
	case <-holderExited:
		t.Fatal("busy send stopped the working live holder")
	default:
	}
	entries := auditEntries(t, c.home)
	if len(entries) != 1 || entries[0].Outcome != "busy" {
		t.Fatalf("audit after busy send = %+v, want one busy outcome", entries)
	}

	// The turn ends: result success lands in the log while the live
	// process still holds the thread lock. The held retry now takes over.
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"type":"result","subtype":"success","is_error":false,"result":"finished"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if st := session.AmpRunStateOf(logPath); st.State != "done" {
		t.Fatalf("log state after result = %+v, want done", st)
	}

	res = Env{}.Send(context.Background(), sendReq(localAddr(id), "held retry"))
	if !res.OK || res.Thread != id || !res.Confirmed {
		t.Fatalf("retry after turn ended = %+v, want resumed on %s", res, id)
	}
	select {
	case <-holderExited:
		if holder.ProcessState == nil || holder.ProcessState.Success() {
			t.Fatal("old holder exited cleanly, want it stopped")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old holder still alive after the retry")
	}
	calls, err := os.ReadFile(filepath.Join(state, "calls"))
	if err != nil {
		t.Fatalf("reading amp calls: %v", err)
	}
	if got := strings.TrimSpace(string(calls)); got != "unarchive\ncontinue" {
		t.Fatalf("amp calls = %q, want unarchive then one continue", got)
	}
	entries = auditEntries(t, c.home)
	if len(entries) != 2 || entries[0].Outcome != "busy" || entries[1].Outcome != "resumed" {
		t.Fatalf("audit after retry = %+v, want busy then resumed", entries)
	}

	// The fresh run ends normally; a later send continues the thread
	// without any handoff or busy refusal.
	waitForPathGone(t, logPath+".pid", 10*time.Second)
	if st := session.AmpRunStateOf(logPath); st.State != "done" {
		t.Fatalf("fresh run state after exit = %+v, want done", st)
	}
	res = Env{}.Send(context.Background(), sendReq(localAddr(id), "after run"))
	if !res.OK || res.Thread != id {
		t.Fatalf("send after fresh run ended = %+v, want resumed on %s", res, id)
	}
	waitForPathGone(t, logPath+".pid", 10*time.Second)
	entries = auditEntries(t, c.home)
	if len(entries) != 3 || entries[2].Outcome != "resumed" {
		t.Fatalf("audit after third send = %+v, want resumed", entries)
	}
}

func waitForPathGone(t *testing.T, path string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still exists after %s", path, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitForPath(t *testing.T, path string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not appear within %s", path, within)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
