package gateway

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

const okPictureReply = `{"status":"ok","reply":{"piece":null}}`

var pictureOpNames = []string{gatewayapi.OpPictureNext, gatewayapi.OpPictureReport}

// newPictureHarness is a job harness whose settings are for pictures instead,
// with jobs off.
func newPictureHarness(t *testing.T, body string) *jobHarness {
	t.Helper()
	j := newJobHarness(t, body)
	j.srv.jobSettings, j.srv.pictureSettings = "", j.settings
	j.id.Grants = []gatewayapi.Grant{all(pictureOpNames...)}
	j.flush()
	return j
}

func TestPictureRequestsReachTheCommand(t *testing.T) {
	j := newPictureHarness(t, `echo '{"status":"ok","reply":{"piece":"a<b"}}'`)
	for _, op := range pictureOpNames {
		rec := j.post(op, `{"machine":"other","piece":"private-words"}`)
		j.want(rec, 200, "")
		if got := rec.Body.String(); got != `{"piece":"a<b"}`+"\n" {
			t.Errorf("reply = %s", got)
		}
		if got, want := j.read("stdin"), `{"contract":1,"request":"`+op+`","machine":{"name":"mac-one","node_id":"node-1"},"body":{"machine":"other","piece":"private-words"}}`+"\n"; got != want {
			t.Errorf("stdin = %s\nwant %s", got, want)
		}
		if got := j.read("args"); got != "job\ngateway\n" {
			t.Errorf("args = %q", got)
		}
	}
	if strings.Contains(j.logs.String(), "private-words") {
		t.Error("the log holds the body")
	}
}

// The largest request arrives whole and the largest reply comes back whole;
// one byte more is refused.
func TestPictureSizes(t *testing.T) {
	const most = 1572864
	object := func(size int) string { return `{"a":"` + strings.Repeat("x", size-8) + `"}` }
	const head, tail = `{"status":"ok","reply":`, `}`
	for _, op := range pictureOpNames {
		j := newPictureHarness(t, "cat answer")
		answer := func(size int) string {
			reply := object(size - len(head) - len(tail))
			if err := os.WriteFile(filepath.Join(j.dir, "answer"), []byte(head+reply+tail), 0o600); err != nil {
				t.Fatal(err)
			}
			return reply
		}
		reply, body := answer(most), object(most)
		rec := j.post(op, body)
		j.want(rec, 200, "")
		if rec.Body.String() != reply+"\n" {
			t.Errorf("%s: %d bytes came back, want %d unchanged", op, rec.Body.Len(), len(reply)+1)
		}
		if !strings.HasSuffix(j.read("stdin"), `"body":`+body+"}\n") {
			t.Errorf("%s: the body did not arrive whole", op)
		}
		runs := j.runs()
		j.want(j.post(op, object(most+1)), 413, safesend.ReasonInvalid)
		if j.runs() != runs {
			t.Errorf("%s: the command ran for a body that is too big", op)
		}
		answer(most + 1)
		j.want(j.post(op, `{}`), 503, safesend.ReasonUnavailable)
	}
}

func TestPicturesOffByDefault(t *testing.T) {
	j := newPictureHarness(t, "echo '"+okPictureReply+"'")
	if err := os.Remove(j.settings); err != nil {
		t.Fatal(err)
	}
	for _, settings := range []string{"", j.settings} {
		j.srv.pictureSettings = settings
		for _, op := range pictureOpNames {
			rec := j.post(op, `{}`)
			j.want(rec, 503, safesend.ReasonUnavailable)
			if !strings.Contains(rec.Body.String(), "pictures are not turned on") {
				t.Errorf("detail = %s", rec.Body)
			}
		}
	}
	j.write("machine: {name: mac-one}\n")
	j.want(j.post(gatewayapi.OpPictureNext, `{}`), 503, safesend.ReasonUnavailable)
	if j.runs() != 0 {
		t.Error("the command ran")
	}
	// Turning it on needs no restart.
	j.configure("mac-one", "node-1")
	j.want(j.post(gatewayapi.OpPictureNext, `{}`), 200, "")
}

func TestPicturesOnlyForTheNamedMachine(t *testing.T) {
	j := newPictureHarness(t, "echo '"+okPictureReply+"'")
	grants := j.id.Grants
	for name, id := range map[string]Identity{
		"another machine":       {Node: "mac-two", NodeID: "node-2", Grants: grants},
		"same name, other node": {Node: "mac-one", NodeID: "node-2", Grants: grants},
		"no grant":              {Node: "mac-one", NodeID: "node-1"},
		"grant for jobs only":   {Node: "mac-one", NodeID: "node-1", Grants: []gatewayapi.Grant{all(gatewayapi.OpJobNext, gatewayapi.OpJobReport)}},
	} {
		j.id = id
		j.flush()
		for _, op := range pictureOpNames {
			if rec := j.post(op, `{}`); rec.Code != 403 || errReason(t, rec) != safesend.ReasonForbidden {
				t.Errorf("%s, %s: %d %s", name, op, rec.Code, rec.Body)
			}
		}
	}
	j.err = errors.New("whois failed")
	j.flush()
	j.want(j.post(gatewayapi.OpPictureReport, `{}`), 503, safesend.ReasonUnavailable)
	if j.runs() != 0 {
		t.Error("the command ran")
	}
}

func TestPictureCommandTimesOut(t *testing.T) {
	j := newPictureHarness(t, `(sleep 2; echo x > late) & wait`)
	if j.srv.jobTimeout != 10*time.Second {
		t.Errorf("timeout = %s", j.srv.jobTimeout)
	}
	j.srv.jobTimeout = 300 * time.Millisecond
	j.want(j.post(gatewayapi.OpPictureNext, `{}`), 503, safesend.ReasonUnavailable)
	time.Sleep(2200 * time.Millisecond)
	if j.read("late") != "" {
		t.Error("what the command started outlived the timeout")
	}
}

// Jobs, pictures and everything else each have their own allowance and, for
// jobs and pictures, their own command slots.
func TestPictureLimitsAreTheirOwn(t *testing.T) {
	if DefaultPictureLimit != (Limit{PerMinute: 240, Burst: 20}) {
		t.Errorf("limit = %+v", DefaultPictureLimit)
	}
	j := newPictureHarness(t, "echo '"+okPictureReply+"'")
	j.srv.jobSettings = j.settings
	j.id.Grants = []gatewayapi.Grant{all("list", gatewayapi.OpJobNext, gatewayapi.OpJobReport, gatewayapi.OpPictureNext, gatewayapi.OpPictureReport)}
	j.flush()
	for i := 0; i < DefaultPictureLimit.Burst; i++ {
		j.want(j.post(pictureOpNames[i%2], `{}`), 200, "")
	}
	j.want(j.post(gatewayapi.OpPictureReport, `{}`), http.StatusTooManyRequests, safesend.ReasonRateLimited)
	j.want(j.post(gatewayapi.OpList, `{}`), 200, "")
	for i := 0; i < DefaultJobLimit.Burst; i++ {
		j.want(j.post(gatewayapi.OpJobNext, `{}`), 200, "")
	}
	j.want(j.post(gatewayapi.OpJobNext, `{}`), http.StatusTooManyRequests, safesend.ReasonRateLimited)

	j.now = j.now.Add(time.Minute)
	for i := 0; i < maxPictureCommands; i++ {
		j.srv.pictureSlots <- struct{}{}
	}
	j.want(j.post(gatewayapi.OpPictureNext, `{}`), 503, safesend.ReasonUnavailable)
	j.want(j.post(gatewayapi.OpJobReport, `{}`), 200, "")
	<-j.srv.pictureSlots
	j.want(j.post(gatewayapi.OpPictureNext, `{}`), 200, "")
	for i := 0; i < maxJobCommands; i++ {
		j.srv.jobSlots <- struct{}{}
	}
	j.want(j.post(gatewayapi.OpPictureNext, `{}`), 200, "")
}
