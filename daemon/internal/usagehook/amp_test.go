package usagehook

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var ampT0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func ampAt(sec int) time.Time { return ampT0.Add(time.Duration(sec) * time.Second) }

func ampMsg(id string, sec int, model, stop string) string {
	return fmt.Sprintf(`{"role":"assistant","messageId":7,"protocolMessageID":%q,"content":[{"type":"text","text":"SECRET WORDS"}],"state":{"type":"complete","stopReason":%q},"usage":{"model":%q,"reasoningEffort":"low","timestamp":%q,"inputTokens":1,"outputTokens":2,"cacheReadInputTokens":30,"cacheCreationInputTokens":4,"totalInputTokens":35}}`,
		id, stop, model, ampAt(sec).Format(time.RFC3339Nano))
}

func ampExport(t *testing.T, msgs ...string) AmpThread {
	t.Helper()
	th, err := ParseAmpExport([]byte(`{"id":"T-1","creatorUserID":"alice@example.com","meta":{"agentSelection":{"pluginAgentModeKey":"mode-x"}},"messages":[{"role":"user","content":[]},` + strings.Join(msgs, ",") + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	return th
}

func ampRun(since, until int) AmpPending {
	return AmpPending{Thread: "T-1", Instance: "site", Identity: Identity{Instance: "site", Task: "SITE-1", Project: "p/site"}, Since: ampAt(since), Until: ampAt(until)}
}

func ampSummary(events []Event) string {
	var out []string
	for _, e := range events {
		out = append(out, fmt.Sprintf("%s %s/%s mode=%s n=%d in=%d out=%d r=%d w=%d", e.TurnID, e.Model, e.Effort, e.Mode, e.Requests, e.Input, e.Output, e.CacheRead, e.CacheWrite))
	}
	return strings.Join(out, "\n")
}

func TestAmpEvents(t *testing.T) {
	one := []string{ampMsg("a1", 10, "mdl-a", "tool_use"), ampMsg("a2", 20, "mdl-a", "end_turn")}
	for name, c := range map[string]struct {
		msgs []string
		runs []AmpPending
		last time.Time
		want string
	}{
		"one turn": {one, []AmpPending{ampRun(0, 21)}, time.Time{}, "amp:T-1:a2 mdl-a/low mode= n=2 in=2 out=4 r=60 w=8"},
		"two models": {[]string{ampMsg("a1", 10, "mdl-a", "tool_use"), ampMsg("a2", 20, "mdl-b", "end_turn")}, []AmpPending{ampRun(0, 21)}, time.Time{},
			"amp:T-1:a2:mdl-a mdl-a/low mode= n=1 in=1 out=2 r=30 w=4\namp:T-1:a2:mdl-b mdl-b/low mode= n=1 in=1 out=2 r=30 w=4"},
		"no model":         {[]string{ampMsg("a1", 10, "", "end_turn")}, []AmpPending{ampRun(0, 21)}, time.Time{}, "amp:T-1:a1 /low mode=mode-x n=1 in=1 out=2 r=30 w=4"},
		"already recorded": {one, []AmpPending{ampRun(0, 21)}, ampAt(20), ""},
		"same turn twice":  {one, []AmpPending{ampRun(0, 21), ampRun(5, 21)}, time.Time{}, "amp:T-1:a2 mdl-a/low mode= n=2 in=2 out=4 r=60 w=8"},
		"older turns stay as they are": {append([]string{ampMsg("old", 1, "mdl-a", "end_turn")}, one...), []AmpPending{ampRun(5, 21)}, time.Time{},
			"amp:T-1:a2 mdl-a/low mode= n=2 in=2 out=4 r=60 w=8"},
		"a turn cut short": {one[:1], []AmpPending{ampRun(0, 15)}, time.Time{}, "amp:T-1:a1 mdl-a/low mode= n=1 in=1 out=2 r=30 w=4"},
		"the next turn is not counted early": {append(one[:2:2], ampMsg("b1", 25, "mdl-a", "tool_use")), []AmpPending{ampRun(0, 21)}, time.Time{},
			"amp:T-1:a2 mdl-a/low mode= n=2 in=2 out=4 r=60 w=8"},
		"a clock running behind": {one, []AmpPending{ampRun(0, 18)}, time.Time{}, "amp:T-1:a2 mdl-a/low mode= n=2 in=2 out=4 r=60 w=8"},
		"two turns, one export": {append(one[:2:2], ampMsg("b1", 40, "mdl-a", "end_turn")), []AmpPending{ampRun(0, 21), ampRun(30, 41)}, time.Time{},
			"amp:T-1:a2 mdl-a/low mode= n=2 in=2 out=4 r=60 w=8\namp:T-1:b1 mdl-a/low mode= n=1 in=1 out=2 r=30 w=4"},
	} {
		events, last := AmpEvents(ampExport(t, c.msgs...), c.runs, c.last)
		if got := ampSummary(events); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, c.want)
		}
		again, _ := AmpEvents(ampExport(t, c.msgs...), c.runs, last)
		if len(again) != 0 {
			t.Errorf("%s: counted twice: %s", name, ampSummary(again))
		}
		for _, e := range events {
			line, _ := json.Marshal(e)
			if s := string(line); strings.Contains(s, "SECRET") || strings.Contains(s, "alice") || e.Task != "SITE-1" || e.Runner != "amp" || e.Session != "T-1" {
				t.Errorf("%s: event = %s", name, line)
			}
		}
	}
}

func TestParseAmpExportNeverQuotesIt(t *testing.T) {
	if _, err := ParseAmpExport([]byte(`{"email":"alice@example.com",`)); err == nil || strings.Contains(err.Error(), "alice") {
		t.Errorf("err = %v", err)
	}
}

func TestAmpQueue(t *testing.T) {
	dir := t.TempDir()
	a, b := ampRun(0, 21), ampRun(30, 41)
	other := ampRun(0, 50)
	other.Thread = "T-2"
	for _, p := range []AmpPending{b, a, other} {
		if err := QueueAmp(dir, p); err != nil {
			t.Fatal(err)
		}
	}
	// What the plugin writes, and a file nothing can be read from.
	os.WriteFile(filepath.Join(dir, "9-x.json"), []byte(`{"thread":"T-3","instance":"site","since":"2026-12-01T10:00:00.000Z","until":"2026-12-01T10:01:00.000Z"}`), 0o600)
	bad := filepath.Join(dir, "1-bad.json")
	os.WriteFile(bad, []byte(`{"thread":"../x","instance":"site"}`), 0o600)
	due := DueAmp(dir, ampAt(100))
	if len(due) != 3 || len(due[0]) != 2 || !due[0][0].Until.Equal(a.Until) || due[2][0].Thread != "T-3" || due[2][0].Until.IsZero() {
		t.Fatalf("due = %+v", due)
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Error("the unreadable entry is still there")
	}
	if err := due[0][0].Tried(ampAt(200)); err != nil {
		t.Fatal(err)
	}
	if again := DueAmp(dir, ampAt(100)); len(again[0]) != 1 {
		t.Errorf("an entry was due before its next try: %+v", again)
	}
	if later := DueAmp(dir, ampAt(200)); len(later[0]) != 2 || later[0][0].Tries != 1 {
		t.Errorf("later = %+v", later)
	}
}
