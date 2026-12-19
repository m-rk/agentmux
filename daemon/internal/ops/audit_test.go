package ops

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/pb"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

// draftDaemon is an agentmuxd that lists one idle instance, "inst", whose
// Claude Code input box holds unsent text. Nothing may be pasted into it.
type draftDaemon struct {
	pb.UnimplementedAgentmuxDaemonServer
	sent atomic.Int32
}

func (d *draftDaemon) ListInstances(context.Context, *pb.ListInstancesRequest) (*pb.ListInstancesResponse, error) {
	return &pb.ListInstancesResponse{Instances: []*pb.Instance{{Name: "inst", Agent: "claude-code", TmuxSession: "inst", Status: pb.Status_STATUS_IDLE}}}, nil
}

func (d *draftDaemon) ViewPane(context.Context, *pb.ViewPaneRequest) (*pb.ViewPaneResponse, error) {
	return &pb.ViewPaneResponse{Content: "⏺ Done.\n" +
		"────────────────────────────────────────\n" +
		"❯ half a message someone is still typing\n" +
		"────────────────────────────────────────\n" +
		"  ⏵⏵ auto mode on\n"}, nil
}

func (d *draftDaemon) SendText(context.Context, *pb.SendTextRequest) (*pb.SendTextResponse, error) {
	d.sent.Add(1)
	return &pb.SendTextResponse{Ok: true}, nil
}

// startDraftDaemon serves d on a unix socket and returns an Env that dials it.
func startDraftDaemon(t *testing.T, d pb.AgentmuxDaemonServer) Env {
	t.Helper()
	dir, err := os.MkdirTemp("", "amux-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	pb.RegisterAgentmuxDaemonServer(srv, d)
	go srv.Serve(l)
	t.Cleanup(srv.Stop)
	return Env{SocketPath: sock}
}

// auditEntries reads the send audit log of home.
func auditEntries(t *testing.T, home string) []safesend.AuditEntry {
	t.Helper()
	b, err := os.ReadFile(auditLog(home))
	if os.IsNotExist(err) || len(b) == 0 && err == nil {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []safesend.AuditEntry
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var e safesend.AuditEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("audit line %q: %v", line, err)
		}
		out = append(out, e)
	}
	return out
}

// TestRunDraftRefusalIsAudited is AMUX-154: on 9 Dec a `sessions run` to a
// Claude Code chat was refused as a draft and left no audit line, because
// the run path never wrote one. Both run and send now log the refusal.
func TestRunDraftRefusalIsAudited(t *testing.T) {
	home := runas.CurrentUserHome()
	for _, tc := range []struct {
		name, via string
		do        func(Env, string) error
	}{
		{"run", "run", func(e Env, addr string) error {
			_, err := e.Run(context.Background(), RunRequest{Address: addr, Text: "hello"})
			return err
		}},
		{"send", "relayed", func(e Env, addr string) error {
			res := e.Send(context.Background(), SendRequest{Address: addr, Text: "hello", By: "mark", Via: "relayed", Correlation: "c1"})
			if res.OK {
				return nil
			}
			return Refuse(res.Reason, "%s", res.Detail)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := newModelRunEnv(t, "claude-code")
			d := &draftDaemon{}
			env := startDraftDaemon(t, d)
			before := len(auditEntries(t, home))

			err := tc.do(env, addr)
			if AsError(err).Reason != safesend.ReasonDraft {
				t.Fatalf("err = %v, want a draft refusal", err)
			}
			if d.sent.Load() != 0 {
				t.Fatal("text was pasted over the draft")
			}
			got := auditEntries(t, home)[before:]
			if len(got) != 1 {
				t.Fatalf("audit entries = %+v, want exactly one", got)
			}
			e := got[0]
			if e.Outcome != "draft" || !strings.Contains(e.Detail, "unsent text") || e.Via != tc.via || e.Address != addr {
				t.Errorf("audit entry = %+v", e)
			}
			if n, sum := safesend.Digest("hello"); tc.name == "run" && (e.Bytes != n || e.SHA256 != sum) {
				t.Errorf("run entry digest = %d %s, want the text's", e.Bytes, e.SHA256)
			}
		})
	}
}

// TestEarlyRefusalsAreAudited: refusals before the instance is found go to
// the caller's own log, so no refusal goes unrecorded.
func TestEarlyRefusalsAreAudited(t *testing.T) {
	home := runas.CurrentUserHome()
	newModelRunEnv(t, "claude-code")
	for _, tc := range []struct {
		name    string
		do      func() error
		outcome string
	}{
		{"run to a missing instance", func() error {
			_, err := Env{}.Run(context.Background(), RunRequest{Address: "nosuch@" + address.LocalHostName(), Text: "hi"})
			return err
		}, "not_found"},
		{"run with a bad address", func() error {
			_, err := Env{}.Run(context.Background(), RunRequest{Address: "not an address", Text: "hi"})
			return err
		}, "invalid"},
		{"send with a bad principal", func() error {
			res := Env{}.Send(context.Background(), SendRequest{Address: "inst@x", Text: "hi", By: "", Via: "relayed"})
			if res.OK {
				return nil
			}
			return Refuse(res.Reason, "%s", res.Detail)
		}, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(auditEntries(t, home))
			if err := tc.do(); err == nil {
				t.Fatal("not refused")
			}
			got := auditEntries(t, home)[before:]
			if len(got) != 1 || got[0].Outcome != tc.outcome {
				t.Fatalf("audit entries = %+v, want one %q", got, tc.outcome)
			}
		})
	}
}

// TestDryRunIsNotAudited: a dry run sends nothing, so it leaves no entry.
func TestDryRunIsNotAudited(t *testing.T) {
	home := runas.CurrentUserHome()
	addr := newModelRunEnv(t, "claude-code")
	before := len(auditEntries(t, home))
	if _, err := (Env{}).Run(context.Background(), RunRequest{Address: addr, Text: "hi", DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if got := auditEntries(t, home)[before:]; len(got) != 0 {
		t.Fatalf("dry run audited: %+v", got)
	}
}

// TestAuditCheckAtOnce: sends at the same moment each find the log writable
// (AMUX-162). They used to share a probe file and remove each other's.
func TestAuditCheckAtOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "send-audit.jsonl")
	errs := make(chan error)
	for range 8 {
		go func() {
			var err error
			for i := 0; i < 200 && err == nil; i++ {
				err = checkAuditWritable(path)
			}
			errs <- err
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}
