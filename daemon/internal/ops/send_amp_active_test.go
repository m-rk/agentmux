package ops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/safesend"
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
