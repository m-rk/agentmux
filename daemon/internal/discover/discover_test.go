package discover

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/probe"
)

const testCatalogue = `# hand-written header comment
offerings:
  - id: claude-alpha-5-5
    runner: claude-code
    model: claude-alpha-5-5
    label: Alpha 5.5
    family: claude-alpha
    efforts: [low, medium, high]
    speeds: [standard, fast]
    usage: claude
    tier: hardest
    hosts: [local, far]
  - id: codex-mdl-6-sun
    runner: codex
    model: mdl-6-sun
    label: Sun 6 # operator's own label
    family: mdl-6-sun
    efforts: [low, medium, high]
    usage: chatgpt
    tier: hard
    hosts: [local]
  - id: codex-mdl-5-old
    runner: codex
    model: mdl-5-old
    label: Old 5
    usage: chatgpt
    tier: easy
    hosts: [local]
  - id: oc-go-m1
    runner: opencode
    model: go/m1
    label: M1
    usage: provider
    tier: easy
    hosts: [local]
    instances: [inst-a]
  - id: oc-custom
    runner: opencode
    model: custom/thing
    label: Thing
    usage: provider
    tier: easy
    hosts: [local]
    instances: [inst-b]
  - id: amp-one
    runner: amp
    mode: some-mode
    label: One
    usage: amp
    tier: easy
    hosts: [local]
`

const codexList = `{"models":[
 {"slug":"mdl-6-sun","display_name":"MDL-6 Sun","visibility":"list","supported_reasoning_levels":[{"effort":"low"}]},
 {"slug":"mdl-6.1-sun","display_name":"MDL-6.1 Sun","visibility":"list","additional_speed_tiers":["fast"],
  "supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"high"},{"effort":"ultra"}]},
 {"slug":"mdl-7-moon","display_name":"MDL-7 Moon","visibility":"list","supported_reasoning_levels":[{"effort":"medium"}]},
 {"slug":"mdl-7-broken","display_name":"MDL-7 Broken","visibility":"list"},
 {"slug":"mdl-5.9-sun","display_name":"MDL-5.9 Sun","visibility":"list"},
 {"slug":"secret-internal","visibility":"hide"}
]}`

type fakeEnv struct {
	outputs map[string]string
	tries   []probe.Target
	fail    map[string]bool
	resolve map[string]string // claude alias -> model
	exists  map[string]bool   // claude models that answer by name
}

func (f *fakeEnv) env() Env {
	return Env{
		Installed: func(string) bool { return true },
		Output: func(_ context.Context, runner string, args ...string) ([]byte, error) {
			out, ok := f.outputs[runner+" "+strings.Join(args, " ")]
			if !ok {
				return nil, fmt.Errorf("no output")
			}
			return []byte(out), nil
		},
		Try: func(_ context.Context, t probe.Target) probe.Attempt {
			f.tries = append(f.tries, t)
			a := probe.Attempt{}
			if m := f.resolve[t.Model]; m != "" {
				a.Models = []string{m}
			} else if t.Runner == catalogue.RunnerClaudeCode {
				if !f.exists[t.Model] {
					a.Err = &probe.Failure{Kind: catalogue.ErrKindOther}
					return a
				}
				a.Models = []string{t.Model}
			}
			if f.fail[t.Model] {
				a.Err = &probe.Failure{Kind: catalogue.ErrKindOther}
			}
			return a
		},
		Now: func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) },
	}
}

func newFake() *fakeEnv {
	return &fakeEnv{
		outputs: map[string]string{
			"codex debug models":                    codexList,
			"opencode models":                       "go/m1\ngo/m2\nother/x\nother/y\n",
			"amp plugins show-agent-options --json": `{"models":[{"id":"p/a"},{"id":"p/b"}]}`,
		},
		fail:    map[string]bool{"mdl-7-broken": true},
		resolve: map[string]string{"alpha": "claude-alpha-5-6"},
	}
}

func mustParse(t *testing.T, s string) catalogue.Config {
	t.Helper()
	c, err := catalogue.Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func proposal(rep Report, kind, id string) *Proposal {
	for i, p := range rep.Proposals {
		if p.Kind == kind && p.ID == id {
			return &rep.Proposals[i]
		}
	}
	return nil
}

func TestRunProposesTestedNewModels(t *testing.T) {
	f := newFake()
	rep := Run(context.Background(), f.env(), mustParse(t, testCatalogue), Report{})

	// Claude: the family alias resolves to a newer model, which copies
	// its sibling's settings.
	c := proposal(rep, KindAdd, "claude-alpha-5-6")
	if c == nil {
		t.Fatalf("no claude proposal: %+v", rep.Proposals)
	}
	o := c.Offering
	if o.Label != "Alpha 5.6" || o.Version != "5.6" || o.Tier != "hardest" || o.Usage != "claude" ||
		strings.Join(o.Hosts, ",") != "local,far" || strings.Join(o.Speeds, ",") != "standard,fast" || len(c.Guessed) != 0 {
		t.Errorf("claude offering: %+v guessed %v", o, c.Guessed)
	}

	// Codex: a new version of a line copies that line's settings, with
	// efforts narrowed to what siblings offer and the provider supports.
	s := proposal(rep, KindAdd, "codex-mdl-6-1-sun")
	if s == nil {
		t.Fatalf("no codex proposal: %+v", rep.Proposals)
	}
	if s.Offering.Label != "MDL-6.1 Sun" || s.Offering.Family != "mdl-6-sun" || s.Offering.Tier != "hard" ||
		strings.Join(s.Offering.Efforts, ",") != "low,medium,high" || len(s.Guessed) != 0 {
		t.Errorf("codex offering: %+v guessed %v", s.Offering, s.Guessed)
	}
	// A new line has no sibling: its tier is a guess, and says so.
	m := proposal(rep, KindAdd, "codex-mdl-7-moon")
	if m == nil || strings.Join(m.Guessed, ",") != "tier" || m.Offering.Family != "" {
		t.Errorf("new line: %+v", m)
	}
	// Failed probes, hidden models and listed ones are not proposed.
	for _, id := range []string{"codex-mdl-7-broken", "codex-secret-internal", "codex-mdl-6-sun"} {
		if proposal(rep, KindAdd, id) != nil {
			t.Errorf("%s was proposed", id)
		}
	}
	if !seen(rep, "mdl-5.9-sun", "older than mdl-6-sun") || proposal(rep, KindAdd, "codex-mdl-5-9-sun") != nil {
		t.Errorf("older model on a line: %+v", rep.Seen)
	}
	if !seen(rep, "mdl-7-broken", "test run failed") {
		t.Errorf("failed probe not reported: %+v", rep.Seen)
	}
	// A model the provider dropped is marked, not deleted.
	if r := proposal(rep, KindRetire, "codex-mdl-5-old"); r == nil || !strings.Contains(r.Reason, "no longer lists") {
		t.Errorf("no retire: %+v", rep.Proposals)
	}

	// opencode: a provider with an entry gets its new model, borrowing
	// that entry's instance for the test; one without is only reported;
	// an instance-defined provider is never judged.
	g := proposal(rep, KindAdd, "opencode-go-m2")
	if g == nil || strings.Join(g.Offering.Instances, ",") != "inst-a" {
		t.Errorf("opencode: %+v", rep.Proposals)
	}
	if !seen(rep, "other/*", "no catalogue entry") {
		t.Errorf("unoffered provider not reported: %+v", rep.Seen)
	}
	if proposal(rep, KindRetire, "oc-custom") != nil {
		t.Error("instance-defined provider was judged")
	}

	// Every test is one tiny run: one per Claude family, one per new model.
	var models []string
	for _, tr := range f.tries {
		models = append(models, tr.Model)
	}
	// Claude: the alias, then the next minor and major past 5.6.
	if got := strings.Join(models, ","); got != "alpha,claude-alpha-5-7,claude-alpha-6,mdl-6.1-sun,mdl-7-moon,mdl-7-broken,go/m2" {
		t.Errorf("tries = %s", got)
	}
	if f.tries[3].Effort != "low" || f.tries[6].Instance != "inst-a" {
		t.Errorf("try targets: %+v", f.tries)
	}

	// Amp: the first run sets the baseline and reports nothing new.
	if strings.Join(rep.AmpModels, ",") != "p/a,p/b" || seen(rep, "p/a", "") {
		t.Errorf("amp baseline: %v %+v", rep.AmpModels, rep.Seen)
	}
	rep2 := Run(context.Background(), newFake().env(), mustParse(t, testCatalogue), Report{AmpModels: []string{"p/a"}})
	if !seen(rep2, "p/b", "Amp modes") || seen(rep2, "p/a", "") {
		t.Errorf("amp new model: %+v", rep2.Seen)
	}
}

func seen(rep Report, model, why string) bool {
	for _, s := range rep.Seen {
		if s.Model == model && strings.Contains(s.Why, why) {
			return true
		}
	}
	return false
}

func TestRunRestoresAndSkipsUninstalled(t *testing.T) {
	cfg := mustParse(t, strings.Replace(testCatalogue, "    label: Sun 6 # operator's own label\n",
		"    label: Sun 6\n    unavailable: dropped\n", 1))
	f := newFake()
	env := f.env()
	env.Installed = func(r string) bool { return r == catalogue.RunnerCodex }
	rep := Run(context.Background(), env, cfg, Report{})
	if proposal(rep, KindRestore, "codex-mdl-6-sun") == nil {
		t.Errorf("no restore: %+v", rep.Proposals)
	}
	for _, p := range rep.Proposals {
		if p.Runner != catalogue.RunnerCodex {
			t.Errorf("uninstalled runner proposed: %+v", p)
		}
	}
	// A failed listing is an error, never a reason to retire anything.
	delete(f.outputs, "codex debug models")
	rep = Run(context.Background(), env, cfg, Report{})
	if len(rep.Proposals) != 0 || len(rep.Errors) != 1 {
		t.Errorf("failed listing: %+v %v", rep.Proposals, rep.Errors)
	}
}

func TestAcceptEditsInPlace(t *testing.T) {
	f := newFake()
	rep := Run(context.Background(), f.env(), mustParse(t, testCatalogue), Report{})
	out, applied, err := Accept([]byte(testCatalogue), rep, []string{"codex-mdl-6-1-sun", "codex-mdl-5-old"})
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 2 {
		t.Fatalf("applied %+v", applied)
	}
	s := string(out)
	for _, want := range []string{"# hand-written header comment", "# operator's own label", "id: codex-mdl-6-1-sun", "unavailable: codex no longer lists mdl-5-old"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	cfg, err := catalogue.Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Offerings) != 7 {
		t.Errorf("entries = %d", len(cfg.Offerings))
	}
	cat := catalogue.Build(cfg, map[string]catalogue.HostReport{"local": {Runners: map[string]bool{"codex": true}}}, "", nil)
	for _, o := range cat.Offerings {
		if o.ID == "codex-mdl-5-old" && (o.Availability[0].Available || !strings.Contains(o.Availability[0].Reason, "no longer lists")) {
			t.Errorf("retired entry: %+v", o.Availability)
		}
		// Nobody recorded whether its provider trains, so it comes in off.
		if o.ID == "codex-mdl-6-1-sun" && (o.Availability[0].Available || !strings.Contains(o.Availability[0].Reason, catalogue.NoTrainingRecord)) {
			t.Errorf("added entry: %+v", o.Availability)
		}
	}
	// Restore clears the mark.
	back, _, err := Accept(out, Report{Proposals: []Proposal{{ID: "codex-mdl-5-old", Kind: KindRestore}}}, []string{"all"})
	if err != nil || strings.Contains(string(back), "unavailable") {
		t.Errorf("restore: %v\n%s", err, back)
	}
	if _, _, err := Accept([]byte(testCatalogue), rep, []string{"nope"}); err == nil {
		t.Error("unknown id accepted")
	}
	if _, _, err := Accept([]byte(testCatalogue), rep, nil); err == nil {
		t.Error("no ids accepted")
	}
}

func TestAcceptFileKeepsBackupAndDropsApplied(t *testing.T) {
	dir := t.TempDir()
	cat, repPath := filepath.Join(dir, "catalogue.yaml"), filepath.Join(dir, "state", "p.json")
	if err := os.WriteFile(cat, []byte(testCatalogue), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := Run(context.Background(), newFake().env(), mustParse(t, testCatalogue), Report{})
	if err := SaveReport(repPath, rep); err != nil {
		t.Fatal(err)
	}
	if _, err := AcceptFile(cat, repPath, []string{"claude-alpha-5-6"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(cat + ".bak"); string(b) != testCatalogue {
		t.Error("backup is not the old file")
	}
	if fi, _ := os.Stat(cat); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode changed to %v", fi.Mode().Perm())
	}
	left, _ := LoadReport(repPath)
	if len(left.Proposals) != len(rep.Proposals)-1 || proposal(left, KindAdd, "claude-alpha-5-6") != nil {
		t.Errorf("proposals left: %+v", left.Proposals)
	}
}

func TestVersionsReportsOutdatedRunner(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/@openai%2Fcodex/latest" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"version":"0.170.0"}`)
	}))
	defer srv.Close()
	old := NPMRegistry
	NPMRegistry = srv.URL
	defer func() { NPMRegistry = old }()
	out := func(_ context.Context, r string, _ ...string) ([]byte, error) {
		return []byte("codex-cli 0.160.1\n"), nil
	}
	v := Versions(out, srv.Client())(context.Background(), catalogue.RunnerCodex)
	if !v.Outdated || v.Installed != "0.160.1" || v.Latest != "0.170.0" {
		t.Errorf("codex: %+v", v)
	}
	v = Versions(out, srv.Client())(context.Background(), catalogue.RunnerAmp)
	if v.Outdated || v.Err == "" {
		t.Errorf("unreadable latest: %+v", v)
	}
}

func TestDue(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.json")
	now := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	if !Due(p, now) {
		t.Error("no report: not due")
	}
	_ = SaveReport(p, Report{CheckedAt: now.Add(-time.Hour).Format(time.RFC3339)})
	if Due(p, now) {
		t.Error("an hour old: due")
	}
	_ = SaveReport(p, Report{CheckedAt: now.Add(-24 * time.Hour).Format(time.RFC3339)})
	if !Due(p, now) {
		t.Error("a day old: not due")
	}
}

// The alias can lag a model that already works: the next versions are
// tried by name, and only one that answers as itself is proposed.
func TestRunFindsClaudeModelAheadOfItsAlias(t *testing.T) {
	f := newFake()
	f.resolve = map[string]string{"alpha": "claude-alpha-5-5"}
	f.exists = map[string]bool{"claude-alpha-5-6": true, "claude-alpha-5-7": true}
	rep := Run(context.Background(), f.env(), mustParse(t, testCatalogue), Report{})
	for _, id := range []string{"claude-alpha-5-6", "claude-alpha-5-7"} {
		if p := proposal(rep, KindAdd, id); p == nil || p.Offering.Tier != "hardest" {
			t.Errorf("%s: %+v", id, rep.Proposals)
		}
	}
	var claude []string
	for _, tr := range f.tries {
		if tr.Runner == catalogue.RunnerClaudeCode {
			claude = append(claude, tr.Model)
		}
	}
	if got := strings.Join(claude, ","); got != "alpha,claude-alpha-5-6,claude-alpha-5-7,claude-alpha-5-8,claude-alpha-6" {
		t.Errorf("claude tries = %s", got)
	}
}

func TestNextClaudeModels(t *testing.T) {
	for in, want := range map[string]string{
		"claude-alpha-5-5": "claude-alpha-5-6,claude-alpha-6",
		"claude-alpha-6":   "claude-alpha-6-1,claude-alpha-7",
		"mdl-6":            "",
	} {
		if got := strings.Join(nextClaudeModels(in), ","); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}
