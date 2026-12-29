package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

const okJobReply = `{"status":"ok","reply":{"contract":1,"job":null}}`

// jobHarness is a gateway whose settings name mac-one, with a stand-in for the
// job command: a script that keeps its stdin and arguments, then runs body.
type jobHarness struct {
	*harness
	dir, settings string
}

func newJobHarness(t *testing.T, body string) *jobHarness {
	t.Helper()
	j := &jobHarness{harness: newHarness(t, all(gatewayapi.OpJobNext, gatewayapi.OpJobReport)), dir: t.TempDir()}
	j.id.Node, j.id.NodeID = "Mac-One", "node-1"
	j.settings = filepath.Join(j.dir, "jobs.yaml")
	j.srv.jobSettings = j.settings
	j.script(body)
	j.configure("mac-one", "node-1")
	return j
}

func (j *jobHarness) script(body string) {
	j.t.Helper()
	src := fmt.Sprintf("#!/bin/sh\ncd '%s'\nprintf '%%s\\n' \"$@\" > args\ncat > stdin\necho run >> runs\n%s\n", j.dir, body)
	if err := os.WriteFile(filepath.Join(j.dir, "cmd"), []byte(src), 0o700); err != nil {
		j.t.Fatal(err)
	}
}

func (j *jobHarness) configure(name, nodeID string) {
	j.t.Helper()
	j.write(fmt.Sprintf("machine:\n  name: %s\n  node_id: %s\ncommand: [%q, job, gateway]\n", name, nodeID, filepath.Join(j.dir, "cmd")))
}

func (j *jobHarness) write(settings string) {
	j.t.Helper()
	if err := os.WriteFile(j.settings, []byte(settings), 0o600); err != nil {
		j.t.Fatal(err)
	}
}

func (j *jobHarness) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(j.dir, name))
	return string(b)
}

func (j *jobHarness) runs() int { return strings.Count(j.read("runs"), "run") }

func (j *jobHarness) want(rec *httptest.ResponseRecorder, code int, reason safesend.Reason) {
	j.t.Helper()
	if rec.Code != code {
		j.t.Fatalf("status = %d %s, want %d", rec.Code, rec.Body, code)
	}
	if reason != "" && errReason(j.t, rec) != reason {
		j.t.Fatalf("reason = %s, want %s", rec.Body, reason)
	}
}

func TestJobRequestsReachTheCommand(t *testing.T) {
	j := newJobHarness(t, `echo '{"status":"ok","reply":{"contract":1,"new":"a<b"},"extra":1}'`)
	for _, op := range []string{gatewayapi.OpJobNext, gatewayapi.OpJobReport} {
		body := `{"contract":1,"machine":{"name":"other"},"unknown":["<x>"],"output":"secret-looking; $(touch pwned)"}`
		rec := j.post(op, body)
		j.want(rec, 200, "")
		if got := strings.TrimSpace(rec.Body.String()); got != `{"contract":1,"new":"a<b"}` {
			t.Errorf("reply = %s", got)
		}
		var in struct {
			Contract int
			Request  string
			Machine  gatewayapi.JobMachine
			Body     json.RawMessage
		}
		if err := json.Unmarshal([]byte(j.read("stdin")), &in); err != nil {
			t.Fatal(err)
		}
		if in.Contract != 1 || in.Request != op || in.Machine != (gatewayapi.JobMachine{Name: "mac-one", NodeID: "node-1"}) {
			t.Errorf("stdin = %+v", in)
		}
		if string(in.Body) != body {
			t.Errorf("body = %s, want it untouched", in.Body)
		}
		if got := j.read("args"); got != "job\ngateway\n" {
			t.Errorf("args = %q", got)
		}
	}
	if strings.Contains(j.logs.String(), "secret-looking") {
		t.Error("the log holds the body")
	}
}

func TestJobsOnlyForTheNamedMachine(t *testing.T) {
	j := newJobHarness(t, "echo '"+okJobReply+"'")
	grants := j.id.Grants
	for name, id := range map[string]Identity{
		"another machine":        {Node: "mac-two", NodeID: "node-2", Grants: grants},
		"same name, other node":  {Node: "mac-one", NodeID: "node-2", Grants: grants},
		"same node, other name":  {Node: "mac-two", NodeID: "node-1", Grants: grants},
		"no node ID":             {Node: "mac-one", Grants: grants},
		"no grant":               {Node: "mac-one", NodeID: "node-1"},
		"grant for other things": {Node: "mac-one", NodeID: "node-1", Grants: []gatewayapi.Grant{all("list", "send")}},
	} {
		j.id = id
		j.flush()
		for _, op := range []string{gatewayapi.OpJobNext, gatewayapi.OpJobReport} {
			if rec := j.post(op, `{}`); rec.Code != 403 || errReason(t, rec) != safesend.ReasonForbidden {
				t.Errorf("%s, %s: %d %s", name, op, rec.Code, rec.Body)
			}
		}
	}
	if j.runs() != 0 {
		t.Error("the command ran")
	}
}

func TestJobsOffUntilSettingsNameAMachine(t *testing.T) {
	j := newJobHarness(t, "echo '"+okJobReply+"'")
	cmd := filepath.Join(j.dir, "cmd")
	for name, settings := range map[string]string{
		"empty":            "",
		"no machine":       "command: [" + cmd + "]\n",
		"no node ID":       "machine: {name: mac-one}\ncommand: [" + cmd + "]\n",
		"bad name":         "machine: {name: Mac One, node_id: node-1}\ncommand: [" + cmd + "]\n",
		"no command":       "machine: {name: mac-one, node_id: node-1}\n",
		"relative command": "machine: {name: mac-one, node_id: node-1}\ncommand: [cmd]\n",
		"unknown field":    "machine: {name: mac-one, node_id: node-1}\nmachines: []\ncommand: [" + cmd + "]\n",
	} {
		j.write(settings)
		if rec := j.post(gatewayapi.OpJobNext, `{}`); rec.Code != 503 || errReason(t, rec) != safesend.ReasonUnavailable {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	j.configure("mac-one", "node-1")
	if err := os.Chmod(j.settings, 0o620); err != nil {
		t.Fatal(err)
	}
	j.want(j.post(gatewayapi.OpJobNext, `{}`), 503, safesend.ReasonUnavailable)
	if err := os.Remove(j.settings); err != nil {
		t.Fatal(err)
	}
	j.want(j.post(gatewayapi.OpJobNext, `{}`), 503, safesend.ReasonUnavailable)
	if j.runs() != 0 {
		t.Error("the command ran")
	}
	// Turning it on needs no restart.
	j.configure("mac-one", "node-1")
	j.want(j.post(gatewayapi.OpJobNext, `{}`), 200, "")
}

func TestJobBodies(t *testing.T) {
	j := newJobHarness(t, "echo '"+okJobReply+"'")
	object := func(size int) string { return `{"a":"` + strings.Repeat("x", size-8) + `"}` }
	for _, c := range []struct {
		op, body string
		code     int
	}{
		{gatewayapi.OpJobNext, object(4 << 10), 200},
		{gatewayapi.OpJobNext, object(4<<10 + 1), 413},
		{gatewayapi.OpJobReport, object(128 << 10), 200},
		{gatewayapi.OpJobReport, object(128<<10 + 1), 413},
		{gatewayapi.OpJobReport, ``, 400},
		{gatewayapi.OpJobReport, `[]`, 400},
		{gatewayapi.OpJobReport, `null`, 400},
		{gatewayapi.OpJobReport, `{"a":1`, 400},
		{gatewayapi.OpJobReport, `{} {}`, 400},
	} {
		before := j.runs()
		rec := j.post(c.op, c.body)
		if rec.Code != c.code {
			t.Errorf("%s with %d bytes: %d %s, want %d", c.op, len(c.body), rec.Code, rec.Body, c.code)
		}
		if ran := j.runs() > before; ran != (c.code == 200) {
			t.Errorf("%s with %d bytes: command ran = %v", c.op, len(c.body), ran)
		}
	}
}

// A repeat is the command's to spot: it gets every report, and its answer goes
// back as it is.
func TestRepeatedJobReport(t *testing.T) {
	j := newJobHarness(t, `if cmp -s stdin last; then c=false; else c=true; fi; cp stdin last
echo '{"status":"ok","reply":{"accepted":true,"changed":'$c'}}'`)
	for i, changed := range []string{"true", "false", "false"} {
		rec := j.post(gatewayapi.OpJobReport, `{"call":"0a1b2c3d","seq":7}`)
		j.want(rec, 200, "")
		if got := strings.TrimSpace(rec.Body.String()); got != `{"accepted":true,"changed":`+changed+`}` {
			t.Errorf("report %d: %s", i+1, got)
		}
	}
	if j.runs() != 3 {
		t.Errorf("runs = %d", j.runs())
	}
}

func TestJobCommandRefuses(t *testing.T) {
	for reason, code := range map[safesend.Reason]int{safesend.ReasonInvalid: 400, safesend.ReasonForbidden: 403} {
		j := newJobHarness(t, `echo '{"status":"refused","reason":"`+string(reason)+`","detail":"not for this machine"}'`)
		rec := j.post(gatewayapi.OpJobReport, `{}`)
		j.want(rec, code, reason)
		if !strings.Contains(rec.Body.String(), "not for this machine") {
			t.Errorf("detail missing: %s", rec.Body)
		}
	}
}

func TestJobCommandAway(t *testing.T) {
	for name, body := range map[string]string{
		"fails":           `echo '` + okJobReply + `'; exit 1`,
		"says nothing":    `:`,
		"not JSON":        `echo private-words`,
		"two objects":     `echo '` + okJobReply + okJobReply + `'`,
		"unknown status":  `echo '{"status":"later"}'`,
		"unknown reason":  `echo '{"status":"refused","reason":"busy"}'`,
		"no reply":        `echo '{"status":"ok"}'`,
		"reply not a map": `echo '{"status":"ok","reply":[]}'`,
		"too long":        `printf '{"status":"ok","reply":{"a":"'; head -c 65536 /dev/zero | tr '\0' x; echo '"}}'`,
	} {
		j := newJobHarness(t, body)
		if rec := j.post(gatewayapi.OpJobReport, `{}`); rec.Code != 503 || errReason(t, rec) != safesend.ReasonUnavailable {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if strings.Contains(j.logs.String(), "private-words") {
			t.Errorf("%s: the log holds what the command printed", name)
		}
	}

	j := newJobHarness(t, "echo '"+okJobReply+"'")
	if err := os.Remove(filepath.Join(j.dir, "cmd")); err != nil {
		t.Fatal(err)
	}
	j.want(j.post(gatewayapi.OpJobNext, `{}`), 503, safesend.ReasonUnavailable)
}

func TestJobCommandTimesOut(t *testing.T) {
	// The child would write "late" if only its parent were stopped.
	j := newJobHarness(t, `(sleep 2; echo x > late) & wait`)
	j.srv.jobTimeout = 300 * time.Millisecond
	j.want(j.post(gatewayapi.OpJobNext, `{}`), 503, safesend.ReasonUnavailable)
	time.Sleep(2200 * time.Millisecond)
	if j.read("late") != "" {
		t.Error("what the command started outlived the timeout")
	}
}

func TestJobLookupFailureIsUnavailable(t *testing.T) {
	j := newJobHarness(t, "echo '"+okJobReply+"'")
	j.err = errors.New("whois failed")
	j.want(j.post(gatewayapi.OpJobReport, `{}`), 503, safesend.ReasonUnavailable)
	j.want(j.post(gatewayapi.OpList, `{}`), 403, safesend.ReasonForbidden)
	if j.runs() != 0 {
		t.Error("the command ran")
	}
}

func TestJobLimits(t *testing.T) {
	j := newJobHarness(t, "echo '"+okJobReply+"'")
	j.id.Grants = []gatewayapi.Grant{all("list", gatewayapi.OpJobNext, gatewayapi.OpJobReport)}
	for i := 0; i < DefaultJobLimit.Burst; i++ {
		j.want(j.post(gatewayapi.OpJobNext, `{}`), 200, "")
	}
	rec := j.post(gatewayapi.OpJobReport, `{}`)
	j.want(rec, http.StatusTooManyRequests, safesend.ReasonRateLimited)
	if rec.Header().Get("Retry-After") != "1" {
		t.Errorf("Retry-After = %q", rec.Header().Get("Retry-After"))
	}
	j.want(j.post(gatewayapi.OpList, `{}`), 200, "") // its own allowance
	j.now = j.now.Add(time.Second)
	j.want(j.post(gatewayapi.OpJobReport, `{}`), 200, "")

	j.now = j.now.Add(time.Minute)
	for i := 0; i < maxJobCommands; i++ {
		j.srv.jobSlots <- struct{}{}
	}
	j.want(j.post(gatewayapi.OpJobReport, `{}`), 503, safesend.ReasonUnavailable)
}
