package ops

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

// runEnv is an amp instance registry entry plus a fake HOME for state.
type runEnv struct {
	home string
}

func newRunEnv(t *testing.T, extra ...string) *runEnv {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "home")
	workdir := filepath.Join(root, "work")
	for _, d := range []string{home, workdir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	envDir := filepath.Join(root, "env")
	if err := os.Mkdir(envDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := discovery.EnvDir
	discovery.EnvDir = envDir
	t.Cleanup(func() { discovery.EnvDir = old })
	withTestHostModeAt(t, home)
	lines := []string{"AGENTMUX_AGENT=amp", "AGENTMUX_WORKDIR=" + workdir, "AGENTMUX_AMP_RUNNER_ID=probe"}
	lines = append(lines, extra...)
	if err := os.WriteFile(filepath.Join(envDir, "probe.env"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &runEnv{home: home}
}

// withTestHostModeAt writes a host amp.yaml with the test mode into an
// existing home dir, so ops.Run's Require resolves. Tests whose home is
// fixed (newRunEnv/newSendEnv build home under the temp root) use this;
// withTestHostMode is the standalone variant.
func withTestHostModeAt(t *testing.T, home string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, ".config", "agentmux"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "agentmux", "amp.yaml"), []byte("mode: high\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// withTestHostMode points HOME at a temp dir carrying a host amp.yaml
// with the test mode, so ops.Run's Require resolves. ampconfig
// DefaultPath reads $HOME, and t.Setenv restores it after the test.
func withTestHostMode(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	withTestHostModeAt(t, home)
	t.Setenv("HOME", home)
}

func localAddr(thread string) string {
	a := "probe@" + address.LocalHostName()
	if thread != "" {
		a += "#" + thread
	}
	return a
}

func TestRunStartsThread(t *testing.T) {
	c := newRunEnv(t)
	id := "T-11111111-1111-4111-8111-111111111111"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	res, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "do the thing"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if !res.OK || res.ThreadID != id || res.State != "running" {
		t.Fatalf("result = %+v", res)
	}
	if res.ThreadURL != "https://ampcode.com/threads/"+id {
		t.Fatalf("url = %q", res.ThreadURL)
	}
	if res.Address != localAddr(id) {
		t.Fatalf("address = %q", res.Address)
	}
	flat := strings.Join(fake.Argv, " ")
	if !strings.HasPrefix(flat, "--stream-json") || !strings.HasSuffix(flat, "-x do the thing") {
		t.Fatalf("argv = %q", flat)
	}
	if strings.Contains(flat, "--title") {
		t.Fatalf("untitled run names a thread: %q", flat)
	}
	if fake.RenameSeen {
		t.Fatalf("untitled run renamed: %q", fake.Renamed)
	}
	// The log moved under the thread's own name.
	if _, err := os.Stat(session.AmpRunLogPath(c.home, "probe", id)); err != nil {
		t.Fatalf("thread log missing: %v", err)
	}
	// The run stamps its own instance on the child for the live guard.
	if fake.Instance != "probe" {
		t.Fatalf("spawn instance = %q, want probe", fake.Instance)
	}
}

func TestRunOpencodeDryRun(t *testing.T) {
	c := newRunEnv(t)
	workdir := filepath.Join(filepath.Dir(c.home), "work")
	registry := filepath.Join(discovery.EnvDir, "probe.env")
	if err := os.WriteFile(registry, []byte("AGENTMUX_AGENT=opencode\nAGENTMUX_WORKDIR="+workdir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := (Env{}).Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hello", DryRun: true})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !res.OK || !res.DryRun || res.Agent != "opencode" || len(res.Plan) != 1 {
		t.Fatalf("result = %+v", res)
	}
}

func TestRunPassesConfiguredMode(t *testing.T) {
	newRunEnv(t, "AGENTMUX_AMP_MODE=high")
	id := "T-22222222-2222-4222-8222-222222222222"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	res, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	_ = res
	if fake.Mode != "high" {
		t.Fatalf("mode = %q", fake.Mode)
	}
	if !strings.Contains(strings.Join(fake.Argv, " "), "-m high") {
		t.Fatalf("no -m high in %q", fake.Argv)
	}
	if m := AmpModeOf("probe"); m.Mode != "high" || m.Source != "instance" {
		t.Fatalf("AmpModeOf = %+v", m)
	}
}

func TestRunContinuesThread(t *testing.T) {
	newRunEnv(t)
	id := "T-33333333-3333-4333-8333-333333333333"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	res, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(id), Text: "again"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	_ = res
	if flat := strings.Join(fake.Argv, " "); !strings.HasPrefix(flat, "threads continue "+id+" --stream-json") || !strings.HasSuffix(flat, "-x again") {
		t.Fatalf("argv = %q", flat)
	}
}

// TestRunTitlesNewThread passes --title plus --no-archive-after-execute
// for a new thread, opens the prompt with a one-line "<title>" header so
// the kickoff notification names the task, and re-applies the title once
// it exists; a continue re-applies a given title too (see
// TestRunContinueReappliesTitle), since the worker's own turns overwrite
// it in between.
func TestRunTitlesNewThread(t *testing.T) {
	newRunEnv(t)
	id := "T-77777777-7777-4777-8777-777777777777"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi", Title: "AMUX-17 do the thing"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	flat := strings.Join(fake.Argv, " ")
	if !strings.Contains(flat, "--title AMUX-17 do the thing --no-archive-after-execute") || !strings.HasSuffix(flat, "-x AMUX-17 do the thing\n\nhi") {
		t.Fatalf("argv = %q", flat)
	}
	if !fake.RenameSeen || fake.Renamed != "AMUX-17 do the thing" {
		t.Fatalf("rename = %v %q", fake.RenameSeen, fake.Renamed)
	}
	if !fake.RetitleSeen || fake.Retitled.Thread != id || fake.Retitled.Title != "AMUX-17 do the thing" {
		t.Fatalf("retitle = %v %+v", fake.RetitleSeen, fake.Retitled)
	}
	if !strings.HasSuffix(fake.Retitled.LogPath, "amp-run-"+id+".jsonl") {
		t.Fatalf("retitle log = %q, want the thread's own log", fake.Retitled.LogPath)
	}
}

// TestRunContinueReappliesTitle continues without --title (amp names a
// thread only at creation) but re-applies the rename after the run, since
// the worker's own turns overwrite it in between. The continued prompt
// carries no title header.
func TestRunContinueReappliesTitle(t *testing.T) {
	newRunEnv(t)
	id := "T-88888888-8888-4888-8888-888888888888"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(id), Text: "again", Title: "AMUX-17 do the thing"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if flat := strings.Join(fake.Argv, " "); strings.Contains(flat, "--title") {
		t.Fatalf("continue names a thread: %q", flat)
	}
	if strings.Contains(fake.Argv[len(fake.Argv)-1], "AMUX-17") {
		t.Fatalf("continue carries a title header: %q", fake.Argv)
	}
	if !fake.RenameSeen || fake.Renamed != "AMUX-17 do the thing" {
		t.Fatalf("rename = %v %q", fake.RenameSeen, fake.Renamed)
	}
}

// TestRunContinueWithoutTitleRenamesNothing continues with no title and
// no rename: the thread keeps whatever name it had.
func TestRunContinueWithoutTitleRenamesNothing(t *testing.T) {
	newRunEnv(t)
	id := "T-88888888-8888-4888-8888-888888888899"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(id), Text: "again"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if fake.RenameSeen {
		t.Fatalf("continue renamed: %q", fake.Renamed)
	}
}

// TestRunLabelsRideBothRuns passes -l on a new thread and on a continue,
// and names them in the dry-run plan; junk labels are dropped, never a
// refusal.
func TestRunLabelsRideBothRuns(t *testing.T) {
	newRunEnv(t)
	id := "T-99999999-9999-4999-8999-999999999991"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi", Labels: []string{"agentmux-task", "  ", "a\nb"}})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if flat := strings.Join(fake.Argv, " "); !strings.Contains(flat, "-l agentmux-task --no-archive-after-execute") {
		t.Fatalf("new run labels: %q", flat)
	}
	_, rerr = Env{}.Run(context.Background(), RunRequest{Address: localAddr(id), Text: "again", Labels: []string{"agentmux-task"}})
	if rerr != nil {
		t.Fatalf("continue: %v", rerr)
	}
	if flat := strings.Join(fake.Argv, " "); !strings.Contains(flat, "threads continue "+id+" --stream-json -m high -l agentmux-task --no-archive-after-execute") {
		t.Fatalf("continue labels: %q", flat)
	}
	res, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi", Labels: []string{"agentmux-task"}, DryRun: true})
	if rerr != nil {
		t.Fatalf("dry run: %v", rerr)
	}
	if flat := strings.Join(res.Plan, "; "); !strings.Contains(flat, "with labels agentmux-task") {
		t.Fatalf("plan = %q", flat)
	}
}

// TestRunRejectsBadTitle refuses an overlong title before spawning.
func TestRunRejectsBadTitle(t *testing.T) {
	newRunEnv(t)
	restore, fake := session.AmpSwapForTest("T-99999999-9999-4999-8999-999999999999", nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi", Title: strings.Repeat("x", 300)})
	wantReason(t, rerr, safesend.ReasonInvalid)
	if fake.Argv != nil {
		t.Fatalf("refused run spawned: %q", fake.Argv)
	}
}

func TestRunRefusals(t *testing.T) {
	newRunEnv(t)
	for _, tc := range []struct {
		name string
		addr string
		text string
		want safesend.Reason
	}{
		{"empty text", localAddr(""), "", safesend.ReasonInvalid},
		{"bad thread id", localAddr("bogus"), "hi", safesend.ReasonInvalid},
		{"unknown instance", "ghost@" + address.LocalHostName(), "hi", safesend.ReasonNotFound},
		{"other host", "probe@elsewhere", "hi", safesend.ReasonNotLocal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore, _ := session.AmpSwapForTest("T-44444444-4444-4444-8444-444444444444", nil)
			defer restore()
			_, rerr := Env{}.Run(context.Background(), RunRequest{Address: tc.addr, Text: tc.text})
			wantReason(t, rerr, tc.want)
		})
	}
	// An agent without a run path is unsupported, not invalid.
	workdir := filepath.Join(t.TempDir(), "w")
	if err := os.Mkdir(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(discovery.EnvDir, "cc.env"), []byte("AGENTMUX_AGENT=zero\nAGENTMUX_WORKDIR="+workdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	restore, _ := session.AmpSwapForTest("T-55555555-5555-4555-8555-555555555555", nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: "cc@" + address.LocalHostName(), Text: "hi"})
	wantReason(t, rerr, safesend.ReasonUnsupported)
}

func TestRunModeRejection(t *testing.T) {
	// A shape-bad mode is refused by the check before anything spawns: no
	// probe thread, no turn spent. (A newline can't ride the KEY=VALUE
	// registry file, so the overlong value stands in for a hostile one.)
	// The fake check runs the real validation, so the refusal comes from
	// the check itself rather than an injected error.
	newRunEnv(t, "AGENTMUX_AMP_MODE="+strings.Repeat("x", 300))
	restore, fake := session.AmpSwapForTest("T-66666666-6666-4666-8666-666666666666", nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi"})
	wantReason(t, rerr, safesend.ReasonInvalid)
	if !strings.Contains(AsError(rerr).Detail, "limit") {
		t.Fatalf("detail quotes the check: %v", rerr)
	}
	if fake.Checked != 1 {
		t.Fatalf("checks = %d, want 1", fake.Checked)
	}
	if fake.Argv != nil {
		t.Fatalf("refused run spawned: %q", fake.Argv)
	}
}

// TestRunModeCheckSpawnsNothing covers the shape check passing through:
// a configured mode reaches the real run's argv (which is where amp
// itself rejects an unknown mode, quoting its own error) without any
// throwaway thread first — the check records no spawn of its own.
func TestRunModeCheckSpawnsNothing(t *testing.T) {
	newRunEnv(t, "AGENTMUX_AMP_MODE=bogus-mode")
	restore, fake := session.AmpSwapForTest("T-66666666-6666-4666-8666-666666666666", nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if fake.Checked != 1 {
		t.Fatalf("checks = %d, want 1", fake.Checked)
	}
	if fake.Mode != "bogus-mode" {
		t.Fatalf("mode = %q", fake.Mode)
	}
	if !strings.Contains(strings.Join(fake.Argv, " "), "-m bogus-mode") {
		t.Fatalf("no -m bogus-mode in %q", fake.Argv)
	}
}

// TestRunBadModeFailsAtRealRun covers the real run refusing a mode amp
// rejects: the spawn writes amp's own error to the log and exits before
// any init record, so the run is refused as invalid quoting amp — with no
// throwaway check thread first.
func TestRunBadModeFailsAtRealRun(t *testing.T) {
	newRunEnv(t, "AGENTMUX_AMP_MODE=bogus-mode")
	restore, fake := session.AmpSwapSpawnForTest("T-66666666-6666-4666-8666-666666666666",
		[]byte("Error: Unexpected error inside Amp CLI.\n"), nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi"})
	wantReason(t, rerr, safesend.ReasonInvalid)
	if !strings.Contains(AsError(rerr).Detail, `amp rejected mode "bogus-mode"`) {
		t.Fatalf("detail quotes amp: %v", rerr)
	}
	if fake.Checked != 1 {
		t.Fatalf("checks = %d, want 1", fake.Checked)
	}
	if !strings.Contains(strings.Join(fake.Argv, " "), "-m bogus-mode") {
		t.Fatalf("no -m bogus-mode in %q", fake.Argv)
	}
}

// TestRunContinueUnarchivesAndKeepsUnarchived continues a thread with an
// unarchive before the spawn (amp archives a thread when an -x run ends,
// and continuing an archived one refuses), and the continued argv keeps
// --no-archive-after-execute so the thread stays unarchived. A fresh start
// unarchives nothing.
func TestRunContinueUnarchivesAndKeepsUnarchived(t *testing.T) {
	newRunEnv(t)
	id := "T-aaaaaaaaaaaaaaaa-4aaa-8aaa-aaaaaaaaaaaa"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(id), Text: "again"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if !fake.UnarchiveSeen || fake.Unarchived != id {
		t.Fatalf("unarchive = %v %q", fake.UnarchiveSeen, fake.Unarchived)
	}
	if fake.UnarchivedAt != 0 {
		t.Fatalf("unarchive ran after spawn: %d", fake.UnarchivedAt)
	}
	if flat := strings.Join(fake.Argv, " "); !strings.Contains(flat, "--no-archive-after-execute") {
		t.Fatalf("continued run archives: %q", flat)
	}
}

// TestRunContinueWaitingStopsFirst covers answering a pending
// ask_user_choice question: the continue stops the stuck process first,
// then unarchives, then spawns — stop, unarchive, spawn in that order.
// The fake log carries a pending question (no result record after it).
func TestRunContinueWaitingStopsFirst(t *testing.T) {
	newRunEnv(t)
	id := "T-bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	// Write the waiting log under the thread's own name before continuing.
	home := os.Getenv("HOME")
	dir := filepath.Join(home, ".local", "state", "agentmux", "sessions", "probe")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	log := strings.Join([]string{
		`{"type":"system","subtype":"init","session_id":"` + id + `"}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"TU-1","name":"ask_user_choice","input":{"question":"Tabs or spaces?","options":["Tabs","Spaces"]}}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "amp-run-"+id+".jsonl"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(id), Text: "Spaces"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if !fake.StopSeen || fake.Stopped != id {
		t.Fatalf("stop = %v %q", fake.StopSeen, fake.Stopped)
	}
	if fake.StopWorkdir == "" {
		t.Fatal("stop ran without the instance workdir scope")
	}
	if !fake.UnarchiveSeen || fake.Unarchived != id {
		t.Fatalf("unarchive = %v %q", fake.UnarchiveSeen, fake.Unarchived)
	}
	if !(fake.StoppedAt == 0 && fake.UnarchivedAt == 0) {
		t.Fatalf("stop/unarchive ran after spawn: stopped=%d unarchived=%d", fake.StoppedAt, fake.UnarchivedAt)
	}
}

// TestRunContinueRunningStopsNothing covers the normal continue: no
// pending question in the log means no stop — only the unarchive runs
// before the spawn.
func TestRunContinueRunningStopsNothing(t *testing.T) {
	newRunEnv(t)
	id := "T-cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(id), Text: "again"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if fake.StopSeen {
		t.Fatalf("stop ran with no pending question: %q", fake.Stopped)
	}
	if !fake.UnarchiveSeen || fake.Unarchived != id {
		t.Fatalf("unarchive = %v %q", fake.Unarchived, fake.Unarchived)
	}
}

// stalledRunLog writes a running-state stream log for id under the
// probe instance's state dir and ages it past AmpRunStalledAfter, so a
// send-originated continue sees a stuck turn: still working, long quiet.
func stalledRunLog(t *testing.T, id string) {
	t.Helper()
	home := os.Getenv("HOME")
	dir := filepath.Join(home, ".local", "state", "agentmux", "sessions", "probe")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "amp-run-"+id+".jsonl")
	log := `{"type":"system","subtype":"init","session_id":"` + id + `"}` + "\n" +
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"working"}]}}` + "\n"
	if err := os.WriteFile(p, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-session.AmpRunStalledAfter - time.Minute)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
}

// TestSendResumedContinueStopsStalledRun is the AMUX-46 guard: a send to
// an amp instance whose run is still working yet gone quiet past
// AmpRunStalledAfter stops the stuck local run child before the continue
// spawns — the nudge starts a fresh turn instead of queuing behind one
// that never ends — then unarchives and spawns in that order.
func TestSendResumedContinueStopsStalledRun(t *testing.T) {
	newSendEnv(t)
	id := "T-dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	stalledRunLog(t, id)
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	res := Env{}.Send(context.Background(), sendReq(localAddr(id), "nudge"))
	if !res.OK {
		t.Fatalf("send: %+v", res)
	}
	if !fake.StopSeen || fake.Stopped != id {
		t.Fatalf("stop = %v %q, want the stalled run stopped", fake.StopSeen, fake.Stopped)
	}
	if fake.StopWorkdir == "" {
		t.Fatal("stop ran without the instance workdir scope")
	}
	if !fake.UnarchiveSeen || fake.Unarchived != id {
		t.Fatalf("unarchive = %v %q", fake.UnarchiveSeen, fake.Unarchived)
	}
	if !(fake.StoppedAt == 0 && fake.UnarchivedAt == 0) {
		t.Fatalf("stop/unarchive ran after spawn: stopped=%d unarchived=%d", fake.StoppedAt, fake.UnarchivedAt)
	}
}

// TestSendResumedContinueSparesFreshRun is the other half: the same send
// against a run whose log is fresh stops nothing — a healthy turn is
// never preempted, the nudge queues behind it as usual.
func TestSendResumedContinueSparesFreshRun(t *testing.T) {
	c := newSendEnv(t)
	_ = c
	id := "T-eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	home := os.Getenv("HOME")
	dir := filepath.Join(home, ".local", "state", "agentmux", "sessions", "probe")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	log := `{"type":"system","subtype":"init","session_id":"` + id + `"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "amp-run-"+id+".jsonl"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	res := Env{}.Send(context.Background(), sendReq(localAddr(id), "nudge"))
	if !res.OK {
		t.Fatalf("send: %+v", res)
	}
	if fake.StopSeen {
		t.Fatalf("stop ran on a fresh run: %q", fake.Stopped)
	}
}

// TestRunContinueStalledStopsNothingWithoutFlag covers the explicit
// continue: the same stalled log with InterruptStalled unset stops
// nothing — only a send may preempt a running turn, never a human's
// `sessions run -thread`.
func TestRunContinueStalledStopsNothingWithoutFlag(t *testing.T) {
	newRunEnv(t)
	id := "T-ffffffff-ffff-4fff-8fff-ffffffffffff"
	stalledRunLog(t, id)
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(id), Text: "again"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	if fake.StopSeen {
		t.Fatalf("explicit continue stopped a running turn: %q", fake.Stopped)
	}
	if !fake.UnarchiveSeen || fake.Unarchived != id {
		t.Fatalf("unarchive = %v %q", fake.UnarchiveSeen, fake.Unarchived)
	}
}

// TestRunDryRunStartsNothing exercises the deploy smoke path: a dry run
// validates the run but starts no amp thread — the fake spawn must see no
// argv, no log is written, and the result carries DryRun and Plan.
// See AMUX-24.
func TestRunDryRunStartsNothing(t *testing.T) {
	newRunEnv(t)
	id := "T-44444444-4444-4444-8444-444444444444"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	res, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "smoke check", DryRun: true})
	if rerr != nil {
		t.Fatalf("dry run: %v", rerr)
	}
	if !res.OK || !res.DryRun || len(res.Plan) == 0 {
		t.Fatalf("result = %+v, want ok dry run with a plan", res)
	}
	if len(fake.Argv) != 0 {
		t.Fatalf("dry run spawned amp: %q", fake.Argv)
	}
	if fake.RenameSeen || fake.UnarchiveSeen || fake.StopSeen {
		t.Fatal("dry run touched rename, unarchive or stop")
	}
	// A dry run refuses a bad address exactly like a real run.
	_, rerr = Env{}.Run(context.Background(), RunRequest{Address: "bogus", Text: "x", DryRun: true})
	if rerr == nil {
		t.Fatal("dry run of a bad address succeeded")
	}
	wantReason(t, rerr, safesend.ReasonInvalid)
}

// TestRunDryTemplateValidatesMissingTarget covers the deploy smoke shape
// (AMUX-27): a templated dry run of a name that doesn't exist validates
// the template's registry, workdir, mode and thread checks without
// reporting the target as not_found — the dry-run create made nothing,
// so the smoke name can never exist yet. The plan names the smoke target
// and the template it was validated against.
func TestRunDryTemplateValidatesMissingTarget(t *testing.T) {
	newRunEnv(t)
	restore, fake := session.AmpSwapForTest("T-44444444-4444-4444-8444-444444444444", nil)
	defer restore()
	target := "task-smoke-probe@" + address.LocalHostName()
	res, rerr := Env{}.Run(context.Background(), RunRequest{
		Address: target, Text: "smoke check", Template: "probe", DryRun: true,
	})
	if rerr != nil {
		t.Fatalf("templated dry run: %v", rerr)
	}
	if !res.OK || !res.DryRun || len(res.Plan) == 0 {
		t.Fatalf("result = %+v, want ok dry run with a plan", res)
	}
	if res.Address != target {
		t.Fatalf("address = %q, want %q", res.Address, target)
	}
	flat := strings.Join(res.Plan, "; ")
	if !strings.Contains(flat, "task-smoke-probe@") || !strings.Contains(flat, "probe") {
		t.Fatalf("plan = %q, want the smoke target and template", flat)
	}
	if len(fake.Argv) != 0 {
		t.Fatalf("dry run spawned amp: %q", fake.Argv)
	}
}

// TestRunDryTemplateRefusesMissingTemplate keeps the template honest: a
// templated dry run against a template that doesn't exist refuses as
// not_found for the template — it must never pass as a missing target.
func TestRunDryTemplateRefusesMissingTemplate(t *testing.T) {
	newRunEnv(t)
	restore, _ := session.AmpSwapForTest("T-44444444-4444-4444-8444-444444444444", nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{
		Address: "task-smoke-probe@" + address.LocalHostName(),
		Text:    "smoke check", Template: "ghost", DryRun: true,
	})
	wantReason(t, rerr, safesend.ReasonNotFound)
	if !strings.Contains(AsError(rerr).Detail, "ghost") {
		t.Fatalf("refusal names the target, not the template: %v", rerr)
	}
}

// TestRunTemplateIsDryRunOnly refuses Template on a real run and on a
// templated continue: a continue needs the thread's own instance, not a
// stand-in, and a real run must never validate against someone else's
// workdir.
func TestRunTemplateIsDryRunOnly(t *testing.T) {
	newRunEnv(t)
	restore, fake := session.AmpSwapForTest("T-44444444-4444-4444-8444-444444444444", nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{
		Address: localAddr(""), Text: "hi", Template: "probe",
	})
	wantReason(t, rerr, safesend.ReasonInvalid)
	_, rerr = Env{}.Run(context.Background(), RunRequest{
		Address: localAddr("T-44444444-4444-4444-8444-444444444444"),
		Text:    "again", Template: "probe", DryRun: true,
	})
	wantReason(t, rerr, safesend.ReasonInvalid)
	if len(fake.Argv) != 0 {
		t.Fatalf("refused run spawned amp: %q", fake.Argv)
	}
}

// TestRunRefusesWithoutMode is the AMUX-36 guard on the run path: with
// no host mode, no instance override and no -mode flag, the run is
// refused instead of starting on amp's default model — and nothing
// spawns.
func TestRunRefusesWithoutMode(t *testing.T) {
	c := newRunEnv(t)
	_ = c
	// Wipe the host mode the fixture writes: HOME's amp.yaml goes away,
	// and the registry carries no instance override.
	if err := os.Remove(filepath.Join(os.Getenv("HOME"), ".config", "agentmux", "amp.yaml")); err != nil {
		t.Fatal(err)
	}
	restore, fake := session.AmpSwapForTest("T-44444444-4444-4444-8444-444444444444", nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi"})
	wantReason(t, rerr, safesend.ReasonFailed)
	if !strings.Contains(AsError(rerr).Detail, "no amp mode configured") {
		t.Fatalf("refusal = %v, want the no-mode refusal", rerr)
	}
	if len(fake.Argv) != 0 {
		t.Fatalf("refused run spawned amp: %q", fake.Argv)
	}
	if fake.Checked != 0 {
		t.Fatalf("refused run checked a mode: %d", fake.Checked)
	}
}

// TestRunFlagModeOverridesUnconfiguredHost covers the explicit -mode
// flag: a run with Mode set starts with that -m even when no host mode
// or instance override exists anywhere.
func TestRunFlagModeOverridesUnconfiguredHost(t *testing.T) {
	newRunEnv(t)
	if err := os.Remove(filepath.Join(os.Getenv("HOME"), ".config", "agentmux", "amp.yaml")); err != nil {
		t.Fatal(err)
	}
	id := "T-55555555-5555-4555-8555-555555555555"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	res, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi", Mode: "high"})
	if rerr != nil {
		t.Fatalf("run: %v", rerr)
	}
	_ = res
	if fake.Mode != "high" {
		t.Fatalf("mode = %q, want high", fake.Mode)
	}
	if !strings.Contains(strings.Join(fake.Argv, " "), "-m high") {
		t.Fatalf("no -m high in %q", fake.Argv)
	}
}

// TestAmpModeOfExposesDisplayKeys pins that AmpModeOf carries the host's
// display keys (label/short/emoji) alongside mode/source, and stays empty
// when the host sets none.
func TestAmpModeOfExposesDisplayKeys(t *testing.T) {
	env := newRunEnv(t)
	if err := os.WriteFile(filepath.Join(env.home, ".config", "agentmux", "amp.yaml"),
		[]byte("mode: high\nlabel: Full Display Name\nshort: hi\nemoji: [prov-a, mod-b]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := AmpModeOf("probe")
	if m.Mode != "high" || m.Source != "host" {
		t.Fatalf("mode/source = %+v", m)
	}
	if m.Label != "Full Display Name" || m.Short != "hi" || len(m.Emoji) != 2 || m.Emoji[0] != "prov-a" || m.Emoji[1] != "mod-b" {
		t.Fatalf("display = %+v", m)
	}
	js, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"label":"Full Display Name"`, `"short":"hi"`, `"emoji":["prov-a","mod-b"]`} {
		if !strings.Contains(string(js), want) {
			t.Fatalf("amp_mode json %s misses %s", js, want)
		}
	}
}

// TestAmpModeOfWithoutDisplayKeys pins the unchanged shape: no display
// keys in the host file means no display keys in amp_mode.
func TestAmpModeOfWithoutDisplayKeys(t *testing.T) {
	newRunEnv(t) // host mode "high", no display keys
	m := AmpModeOf("probe")
	if m.Mode != "high" || m.Source != "host" {
		t.Fatalf("mode/source = %+v", m)
	}
	if m.Label != "" || m.Short != "" || len(m.Emoji) != 0 {
		t.Fatalf("unexpected display = %+v", m)
	}
	js, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"label", "short", "emoji"} {
		if strings.Contains(string(js), want) {
			t.Fatalf("amp_mode json %s carries %s", js, want)
		}
	}
}

// An amp -model runs a provider/name model with no mode written for it
// (AMUX-171): it rides -m in place of the configured mode, with -effort
// as --effort on a new thread only.
func TestRunAmpModel(t *testing.T) {
	newRunEnv(t, "AGENTMUX_AMP_MODE=high")
	id := "T-44444444-4444-4444-8444-444444444444"
	restore, fake := session.AmpSwapForTest(id, nil)
	defer restore()
	if _, err := (Env{}).Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi", Model: "subco/mdl-2", Effort: "low"}); err != nil {
		t.Fatalf("run: %v", err)
	}
	flat := strings.Join(fake.Argv, " ")
	if fake.Mode != "subco/mdl-2" || !strings.Contains(flat, "-m subco/mdl-2") || strings.Contains(flat, "-m high") ||
		!strings.HasSuffix(flat, "--no-archive-after-execute --effort low -x hi") {
		t.Fatalf("argv = %q mode %q", flat, fake.Mode)
	}
	// A continue keeps the model and passes no effort.
	if _, err := (Env{}).Run(context.Background(), RunRequest{Address: localAddr(id), Text: "again", Model: "subco/mdl-2", Effort: "low"}); err != nil {
		t.Fatalf("continue: %v", err)
	}
	if flat := strings.Join(fake.Argv, " "); !strings.Contains(flat, "-m subco/mdl-2") || strings.Contains(flat, "--effort") {
		t.Fatalf("continue argv = %q", flat)
	}
}

func TestRunAmpModelRefusals(t *testing.T) {
	newRunEnv(t, "AGENTMUX_AMP_MODE=high")
	restore, fake := session.AmpSwapForTest("T-55555555-5555-4555-8555-555555555555", nil)
	defer restore()
	for name, req := range map[string]RunRequest{
		"no slash":        {Model: "mdl-2"},
		"both":            {Model: "subco/mdl-2", Mode: "high"},
		"bad effort":      {Model: "subco/mdl-2", Effort: "extreme"},
		"effort no model": {Effort: "low"},
	} {
		req.Address, req.Text = localAddr(""), "hi"
		if _, err := (Env{}).Run(context.Background(), req); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(fake.Argv) != 0 {
		t.Errorf("a refused run spawned amp: %q", fake.Argv)
	}
}

// Amp refusing a -model run (such as an effort the model does not take)
// is reported as a rejected model, not a mode.
func TestRunAmpModelRejectedSaysModel(t *testing.T) {
	newRunEnv(t, "AGENTMUX_AMP_MODE=high")
	restore, _ := session.AmpSwapSpawnForTest("T-77777777-7777-4777-8777-777777777777",
		[]byte("Error: Unexpected error inside Amp CLI.\n"), nil)
	defer restore()
	_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi", Model: "subco/mdl-2", Effort: "low"})
	wantReason(t, rerr, safesend.ReasonInvalid)
	if !strings.Contains(AsError(rerr).Detail, `amp rejected model "subco/mdl-2"`) {
		t.Fatalf("detail: %v", rerr)
	}
}

// An Amp -model runs only when a provider connected to the instance's
// Amp account serves it (AMUX-172): one only Amp serves, or one nobody
// can place without a run, is refused before anything spawns.
func TestRunAmpModelNeedsConnectedProvider(t *testing.T) {
	newRunEnv(t, "AGENTMUX_AMP_MODE=high")
	restore, fake := session.AmpSwapForTest("T-88888888-8888-4888-8888-888888888888", nil)
	defer restore()
	fake.Connections = `[{"type":"model_provider_claude_sub","active":true,"priority":0,"config":{}},
	 {"type":"model_provider_subco","active":true,"priority":1,"config":{"modelMapping":"subco/mdl-2"}}]`
	for model, want := range map[string]string{
		"other/own-1":          "no connected provider serves it",
		"anthropic/claude-new": "discover",
	} {
		_, rerr := Env{}.Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi", Model: model})
		wantReason(t, rerr, safesend.ReasonUnsupported)
		if !strings.Contains(AsError(rerr).Detail, want) {
			t.Errorf("%s: %v", model, rerr)
		}
	}
	if len(fake.Argv) != 0 {
		t.Fatalf("a refused model spawned amp: %q", fake.Argv)
	}
	// Once discovery's check confirmed the subscription served it, it runs.
	home := os.Getenv("HOME")
	path := catalogue.ModelTestsPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"models":{},"amp_routes":{"anthropic/claude-new":{"connection":"model_provider_claude_sub"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := (Env{}).Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi", Model: "anthropic/claude-new"}); err != nil {
		t.Fatalf("confirmed model refused: %v", err)
	}
	// A hand-written mode never reads the connections.
	reads := fake.ConnectionsRead
	if _, err := (Env{}).Run(context.Background(), RunRequest{Address: localAddr(""), Text: "hi"}); err != nil {
		t.Fatalf("mode run: %v", err)
	}
	if fake.ConnectionsRead != reads {
		t.Error("a mode run read the connection list")
	}
}
