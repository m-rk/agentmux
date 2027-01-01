package gateway

import (
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
)

// The job operations share their code with the picture operations. These are
// their answers word for word, and what their command is given, so a change
// made for pictures can't alter them unseen.
func TestJobAnswersWordForWord(t *testing.T) {
	ops := []string{gatewayapi.OpJobNext, gatewayapi.OpJobReport}
	refusal := func(reason, detail string) string {
		return fmt.Sprintf(`{"error":{"reason":%q,"detail":%q}}`, reason, detail)
	}
	check := func(what string, rec *httptest.ResponseRecorder, code int, body string) {
		t.Helper()
		if got := strings.Join(strings.Fields(rec.Body.String()), " "); rec.Code != code || got != body {
			t.Errorf("%s: %d %s\nwant %d %s", what, rec.Code, got, code, body)
		}
	}
	for _, op := range ops {
		j := newJobHarness(t, "echo '"+okJobReply+"'")
		check("ok", j.post(op, `{"a":1}`), 200, `{"contract":1,"job":null}`)
		if got, want := j.read("stdin"), `{"contract":1,"request":"`+op+`","machine":{"name":"mac-one","node_id":"node-1"},"body":{"a":1}}`+"\n"; got != want {
			t.Errorf("stdin = %s\nwant %s", got, want)
		}
		check("not an object", j.post(op, `[]`), 400, refusal("invalid", "request body must be one JSON object"))
		limit := map[string]int{gatewayapi.OpJobNext: 4096, gatewayapi.OpJobReport: 131072}[op]
		check("too big", j.post(op, strings.Repeat("x", limit+1)), 413, refusal("invalid", fmt.Sprintf("request body is over %d bytes", limit)))

		j.srv.jobSlots <- struct{}{}
		check("one busy", j.post(op, `{}`), 200, `{"contract":1,"job":null}`)
		j.srv.jobSlots <- struct{}{}
		check("both busy", j.post(op, `{}`), 503, refusal("unavailable", "too many job requests at once"))
		<-j.srv.jobSlots
		<-j.srv.jobSlots

		j.script("echo no")
		check("no answer", j.post(op, `{}`), 503, refusal("unavailable", "the job command gave no usable answer"))
		j.configure("mac-two", "node-1")
		check("other machine", j.post(op, `{}`), 403, refusal("forbidden", "caller is not the machine jobs are set up for"))
		j.write("")
		check("bad settings", j.post(op, `{}`), 503, refusal("unavailable", "the job settings on this host can't be used"))
		if err := os.Remove(j.settings); err != nil {
			t.Fatal(err)
		}
		check("off", j.post(op, `{}`), 503, refusal("unavailable", "jobs are not turned on"))
		j.id.Grants = []gatewayapi.Grant{all("list")}
		j.flush()
		check("no grant", j.post(op, `{}`), 403, refusal("forbidden", op+" is not permitted"))
		for _, want := range []string{"gateway: " + op + " command: answer is not one JSON object", "gateway: job settings: "} {
			if !strings.Contains(j.logs.String(), want) {
				t.Errorf("log lacks %q", want)
			}
		}
	}
}
