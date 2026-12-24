package ops

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/pb"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

// boxDaemon is an agentmuxd with one Claude Code instance, "inst", whose
// input box behaves like the real one: a paste shows as unsent text until
// Enter comes 0.3 seconds later, then a turn runs. Text pasted onto text
// already in the box joins it.
type boxDaemon struct {
	pb.UnimplementedAgentmuxDaemonServer
	turn time.Duration // how long each turn runs
	// oneAtATime makes SendText calls wait for each other, as the real
	// daemon does. Off by default: live senders must not need it.
	oneAtATime bool
	typing     sync.Mutex

	mu        sync.Mutex
	deaf      int    // how many more Enters are ignored
	label     string // shown in place of the box's text, if set
	started   time.Time
	boxAt     time.Time // until then the pane shows a chat and no input box
	early     int       // pastes that came before boxAt
	enters    int       // presses after a paste's own
	box       string
	busyUntil time.Time
	submitted []string
	pasted    chan struct{} // gets a value at each paste, if set
}

func (d *boxDaemon) ListInstances(context.Context, *pb.ListInstancesRequest) (*pb.ListInstancesResponse, error) {
	res, err := (&draftDaemon{}).ListInstances(nil, nil)
	if !d.started.IsZero() {
		res.Instances[0].StartedAtUnix = d.started.Unix()
	}
	return res, err
}

func (d *boxDaemon) ViewPane(context.Context, *pb.ViewPaneRequest) (*pb.ViewPaneResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	rule := strings.Repeat("─", 40)
	footer := "  ⏵⏵ auto mode on"
	if time.Now().Before(d.busyUntil) {
		footer += " · esc to interrupt"
	}
	if time.Now().Before(d.boxAt) {
		return &pb.ViewPaneResponse{Content: "❯ an old message in the chat\n⏺ and its answer\n"}, nil
	}
	box := strings.ReplaceAll(d.box, "\n", "\n  ")
	if d.label != "" && box != "" {
		box = d.label
	}
	return &pb.ViewPaneResponse{Content: "⏺ Done.\n" + rule + "\n❯ " + box + "\n" + rule + "\n" + footer + "\n"}, nil
}

func (d *boxDaemon) SendText(_ context.Context, req *pb.SendTextRequest) (*pb.SendTextResponse, error) {
	if d.oneAtATime {
		d.typing.Lock()
		defer d.typing.Unlock()
	}
	time.Sleep(50 * time.Millisecond) // finding the pane
	d.mu.Lock()
	d.box += req.Text
	if time.Now().Before(d.boxAt) {
		d.early++
	}
	d.mu.Unlock()
	if d.pasted != nil {
		d.pasted <- struct{}{}
	}
	time.Sleep(300 * time.Millisecond)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.enter()
	return &pb.SendTextResponse{Ok: true}, nil
}

func (d *boxDaemon) enter() {
	if d.deaf > 0 {
		d.deaf--
		return
	}
	if d.box != "" {
		d.submitted = append(d.submitted, d.box)
		d.box, d.busyUntil = "", time.Now().Add(d.turn)
	}
}

func (d *boxDaemon) SendKeys(_ context.Context, req *pb.SendKeysRequest) (*pb.SendKeysResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(req.Keys) != 1 || req.Keys[0] != "Enter" {
		return &pb.SendKeysResponse{Message: "not an Enter"}, nil
	}
	d.enters++
	d.enter()
	return &pb.SendKeysResponse{Ok: true}, nil
}

func (d *boxDaemon) set(box string, busy time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.box, d.busyUntil = box, time.Now().Add(busy)
}

// got returns the messages submitted so far, without their prefix line.
func (d *boxDaemon) got() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, s := range d.submitted {
		out = append(out, strings.TrimPrefix(s, "[sent by alice]\n"))
	}
	return out
}

// sender is a send running in a process of its own.
type sender struct {
	cmd *exec.Cmd
	out strings.Builder
}

// startSender runs one send to inst in another process: this test binary,
// in TestSendProcess.
func startSender(t *testing.T, env Env, addr, text string, wait time.Duration) *sender {
	t.Helper()
	req, err := json.Marshal(SendRequest{Address: addr, Text: text, Via: "sent", By: "alice", Wait: wait, Confirm: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	s := &sender{cmd: exec.Command(os.Args[0], "-test.run=^TestSendProcess$")}
	s.cmd.Env = append(os.Environ(), "OPS_TEST_SEND="+string(req), "OPS_TEST_SOCKET="+env.SocketPath,
		"OPS_TEST_ENVDIR="+discovery.EnvDir, "OPS_TEST_ROOT="+testRoot)
	s.cmd.Stdout = &s.out
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	return s
}

func (s *sender) result(t *testing.T) SendResult {
	t.Helper()
	_ = s.cmd.Wait()
	var res SendResult
	line, _, _ := strings.Cut(s.out.String(), "\n")
	if err := json.Unmarshal([]byte(line), &res); err != nil {
		t.Fatalf("sender output %q: %v", s.out.String(), err)
	}
	return res
}

// TestSendProcess is the body of startSender's process, not a test.
func TestSendProcess(t *testing.T) {
	raw := os.Getenv("OPS_TEST_SEND")
	if raw == "" {
		t.Skip("only runs as a sender process")
	}
	var req SendRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	discovery.EnvDir = os.Getenv("OPS_TEST_ENVDIR")
	res := Env{SocketPath: os.Getenv("OPS_TEST_SOCKET")}.Send(context.Background(), req)
	_ = json.NewEncoder(os.Stdout).Encode(res)
}

func startBox(t *testing.T, d pb.AgentmuxDaemonServer) (Env, string) {
	t.Helper()
	addr := newModelRunEnv(t, "claude-code")
	t.Cleanup(func() { os.RemoveAll(filepath.Join(testRoot, "home")) })
	return startDraftDaemon(t, d), addr
}

// TestTwoSendsAtOnceBothArrive is AMUX-162's regression test: two processes
// send to one idle session, and both messages arrive, once each and whole.
// Started together, the two used to land in one message; with the second
// looking while the first's paste waits for Enter, it was refused as a draft.
func TestTwoSendsAtOnceBothArrive(t *testing.T) {
	for _, name := range []string{"together", "during the paste"} {
		t.Run(name, func(t *testing.T) {
			d := &boxDaemon{turn: time.Second, pasted: make(chan struct{}, 9)}
			env, addr := startBox(t, d)
			a := startSender(t, env, addr, "one", 20*time.Second)
			if name != "together" {
				<-d.pasted
			}
			b := startSender(t, env, addr, "two", 20*time.Second)
			for _, s := range []*sender{a, b} {
				if res := s.result(t); !res.OK {
					t.Errorf("refused: %s: %s", res.Reason, res.Detail)
				}
			}
			got := strings.Join(d.got(), "|")
			if got != "one|two" && (name != "together" || got != "two|one") {
				t.Fatalf("submitted %q, want each message once, whole and in order", got)
			}
		})
	}
}

// TestDraftIsNeverSentOver: real unsent text refuses, as retryable, and
// nothing is pasted.
func TestDraftIsNeverSentOver(t *testing.T) {
	d := &boxDaemon{}
	env, addr := startBox(t, d)
	d.set("half a message", 0)
	res := env.Send(context.Background(), SendRequest{Address: addr, Text: "x", Via: "sent", By: "alice", Wait: 5 * time.Second})
	if res.OK || res.Reason != safesend.ReasonDraft || !res.Retryable {
		t.Fatalf("res = %+v, want a retryable draft refusal", res)
	}
	if got := d.got(); len(got) != 0 || d.box != "half a message" {
		t.Fatalf("submitted %q, box %q", got, d.box)
	}
}

// TestCrashedSenderDoesNotBlock kills a sender while it waits at the front
// of the queue, and one while its paste waits for Enter. The next send goes
// in on time either way, and whole.
func TestCrashedSenderDoesNotBlock(t *testing.T) {
	t.Run("waiting", func(t *testing.T) {
		d := &boxDaemon{}
		env, addr := startBox(t, d)
		d.set("", time.Hour)
		a := startSender(t, env, addr, "one", time.Hour)
		waitQueued(t, 1)
		_ = a.cmd.Process.Kill()
		_ = a.cmd.Wait()
		d.set("", 0)
		res := env.Send(context.Background(), SendRequest{Address: addr, Text: "two", Via: "sent", By: "alice"})
		if got := strings.Join(d.got(), "|"); !res.OK || got != "two" {
			t.Fatalf("res = %+v, submitted %q", res, got)
		}
		waitQueued(t, 0)
	})
	t.Run("pasting", func(t *testing.T) {
		d := &boxDaemon{oneAtATime: true, pasted: make(chan struct{}, 9)}
		env, addr := startBox(t, d)
		a := startSender(t, env, addr, "one", 0)
		<-d.pasted
		_ = a.cmd.Process.Kill()
		_ = a.cmd.Wait()
		res := env.Send(context.Background(), SendRequest{Address: addr, Text: "two", Via: "sent", By: "alice"})
		if got := strings.Join(d.got(), "|"); !res.OK || got != "one|two" {
			t.Fatalf("res = %+v, submitted %q", res, got)
		}
	})
}

// waitQueued waits for n tickets in inst's send queue.
func waitQueued(t *testing.T, n int) {
	t.Helper()
	var entries []os.DirEntry
	for range 200 {
		entries, _ = os.ReadDir(filepath.Join(sendHome(""), ".agentmux", "inst", "send-queue"))
		if len(entries) == n {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("queue holds %d tickets, want %d", len(entries), n)
}

// TestQueuedSendKeepsItsTimeout: behind a send that waits an hour for the
// turn to end, others still give up when their own wait is over.
func TestQueuedSendKeepsItsTimeout(t *testing.T) {
	d := &boxDaemon{}
	env, addr := startBox(t, d)
	d.set("", time.Hour)
	startSender(t, env, addr, "one", time.Hour)
	waitQueued(t, 1)
	for _, wait := range []time.Duration{0, 2 * time.Second} {
		start := time.Now()
		res := env.Send(context.Background(), SendRequest{Address: addr, Text: "two", Via: "sent", By: "alice", Wait: wait})
		took := time.Since(start)
		if res.OK || res.Reason != safesend.ReasonBusy || !res.Retryable {
			t.Errorf("wait %s: res = %+v, want a busy refusal", wait, res)
		}
		if took < wait || took > wait+time.Second {
			t.Errorf("wait %s: refused after %s", wait, took)
		}
	}
	res := env.Send(context.Background(), SendRequest{Address: addr, Text: "wake", Via: "sent", By: "alice", Doorbell: true})
	if !res.OK || !res.Coalesced {
		t.Errorf("doorbell res = %+v, want coalesced", res)
	}
	waitQueued(t, 1)
}

// TestWaitingSendsGoInOrder: sends waiting for the same turn to end go in
// the order they arrived.
func TestWaitingSendsGoInOrder(t *testing.T) {
	d := &boxDaemon{turn: 100 * time.Millisecond}
	env, addr := startBox(t, d)
	d.set("", time.Hour)
	var senders []*sender
	for i, text := range []string{"one", "two", "three"} {
		senders = append(senders, startSender(t, env, addr, text, time.Minute))
		waitQueued(t, i+1)
	}
	d.set("", 0)
	for _, s := range senders {
		if res := s.result(t); !res.OK {
			t.Errorf("refused: %s: %s", res.Reason, res.Detail)
		}
	}
	if got := strings.Join(d.got(), "|"); got != "one|two|three" {
		t.Fatalf("submitted %q", got)
	}
}

// TestSendWaitsForOtherTypers: a send keeps out while something else in
// agentmux, such as a Remote Control reconnect, types into the session.
func TestSendWaitsForOtherTypers(t *testing.T) {
	d := &boxDaemon{}
	env, addr := startBox(t, d)
	unlock, err := session.TryTmuxInputLock(sendHome(""), nil, "inst")
	if err != nil || unlock == nil {
		t.Fatalf("lock: %v", err)
	}
	d.set("/remote-control", 0)
	time.AfterFunc(2*time.Second, func() {
		d.set("", 0)
		unlock()
	})
	start := time.Now()
	res := env.Send(context.Background(), SendRequest{Address: addr, Text: "one", Via: "sent", By: "alice"})
	if got := strings.Join(d.got(), "|"); !res.OK || got != "one" {
		t.Fatalf("res = %+v, submitted %q", res, got)
	}
	if took := time.Since(start); took < 2*time.Second {
		t.Fatalf("sent after %s, while the input was held", took)
	}
}
