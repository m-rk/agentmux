package discover

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/probe"
)

const modelsCatalogue = `offerings:
  - {id: claude-alpha-5-5, runner: claude-code, model: claude-alpha-5-5, label: Alpha 5.5, family: claude-alpha, usage: claude, tier: hardest, hosts: [local]}
  - {id: codex-mdl-6-sun, runner: codex, model: mdl-6-sun, label: Sun 6, usage: chatgpt, tier: hard, hosts: [local]}
providers:
  - {id: subgo, billing: subscription, amp_connection: model_provider_subgo}
models:
  - provider: subgo
    model: kept-1
    runners: [{runner: opencode, model: subgo/kept-1}]
  - provider: subgo
    model: dropped-1
    runners: [{runner: opencode, model: subgo/dropped-1}]
`

func ocEntry(provider, id string, cost float64, efforts ...string) string {
	v := ""
	for i, e := range efforts {
		if i > 0 {
			v += ","
		}
		v += fmt.Sprintf("%q: {\"reasoningEffort\": %q}", e, e)
	}
	return fmt.Sprintf("%s/%s\n{\n  \"id\": %q,\n  \"providerID\": %q,\n  \"name\": \"Name %s\",\n  \"family\": \"fam\",\n  \"status\": \"active\",\n  \"cost\": {\n    \"input\": %v,\n    \"output\": 0\n  },\n  \"release_date\": \"2026-05-01\",\n  \"variants\": {%s}\n}\n",
		provider, id, id, provider, id, cost, v)
}

type modelFake struct {
	fakeEnv
	ampConn  map[string]string // amp model -> connection
	ampCalls []string
	quotaAt  string // model whose test answers out of usage
}

func newModelFake() *modelFake {
	f := &modelFake{fakeEnv: *newFake()}
	f.resolve = map[string]string{"alpha": "claude-alpha-5-5"}
	f.exists = map[string]bool{}
	f.outputs["opencode models --verbose"] = ocEntry("subgo", "kept-1", 0) + ocEntry("subgo", "new-1", 0, "low", "high") +
		ocEntry("subgo", "new-2", 0) + ocEntry("subgo", "new-free", 0) + ocEntry("payg", "pricey", 3) + ocEntry("oddco", "thing", 0)
	f.outputs["amp plugins show-agent-options --json"] = `{"models":[
	 {"id":"lab/new-1","capabilities":{"efforts":["high","max"]}},
	 {"id":"lab/via-amp","capabilities":{"efforts":[]}},
	 {"id":"other/credit-1","capabilities":{"efforts":[]}},
	 {"id":"anthropic/claude-alpha-5-5","capabilities":{"efforts":["low"]}},
	 {"id":"anthropic/claude-unlisted","capabilities":{"efforts":[]}}]}`
	// Connected: the Claude subscription (no mapping) and subgo, whose
	// mapping names the Amp models it serves. other/credit-1 is Amp's own.
	// The fields routing never reads (owner) must not matter.
	f.outputs["amp config model-providers list --json"] = `[
	 {"id":"c1","type":"model_provider_claude_sub","active":true,"priority":0,"config":{"owner":"someone"}},
	 {"id":"c2","type":"model_provider_subgo","active":true,"priority":1,"config":{"modelMapping":"lab/new-1 -> new-1\nlab/via-amp -> via-amp\n"}},
	 {"id":"c3","type":"model_provider_offline","active":false,"priority":2,"config":{"modelMapping":"other/credit-1"}}]`
	f.ampConn = map[string]string{"lab/via-amp": "model_provider_subgo", "lab/new-1": "model_provider_subgo",
		"anthropic/claude-alpha-5-5": "model_provider_claude_sub"}
	return f
}

func (f *modelFake) modelEnv() ModelEnv {
	env := f.env()
	// OpenCode's short list of names is the detailed list's names, unless
	// a test set its own.
	output := env.Output
	env.Output = func(ctx context.Context, runner string, args ...string) ([]byte, error) {
		if runner == catalogue.RunnerOpencode && strings.Join(args, " ") == "models" && f.outputs["opencode models"] == newFake().outputs["opencode models"] {
			var names []string
			for _, m := range ParseOpencodeVerbose([]byte(f.outputs["opencode models --verbose"])) {
				names = append(names, m.ProviderID+"/"+m.ID)
			}
			return []byte(strings.Join(names, "\n") + "\n"), nil
		}
		return output(ctx, runner, args...)
	}
	try := env.Try
	env.Try = func(ctx context.Context, t probe.Target) probe.Attempt {
		if t.Model == f.quotaAt {
			f.tries = append(f.tries, t)
			return probe.Attempt{Err: &probe.Failure{Kind: catalogue.ErrKindQuota}}
		}
		if t.Runner == catalogue.RunnerOpencode || (t.Runner == catalogue.RunnerClaudeCode && t.Model == "claude-alpha-5-5") {
			f.tries = append(f.tries, t)
			if f.fail[t.Model] {
				return probe.Attempt{Err: &probe.Failure{Kind: catalogue.ErrKindOther}}
			}
			return probe.Attempt{}
		}
		return try(ctx, t)
	}
	return ModelEnv{Env: env, AmpCheck: func(_ context.Context, t probe.Target) (string, *probe.Failure) {
		f.ampCalls = append(f.ampCalls, t.Model)
		if t.Model == f.quotaAt {
			return "", &probe.Failure{Kind: catalogue.ErrKindQuota}
		}
		return f.ampConn[t.Model], nil
	}}
}

func modelProposal(mps []ModelProposal, id string) *ModelProposal {
	for i := range mps {
		if mps[i].ID == id {
			return &mps[i]
		}
	}
	return nil
}

func batchModel(mp *ModelProposal, id string) *catalogue.ModelConfig {
	if mp == nil {
		return nil
	}
	for i := range mp.Models {
		if mp.Models[i].ID() == id {
			return &mp.Models[i]
		}
	}
	return nil
}

func TestRunModelsProposesEveryProviderBatch(t *testing.T) {
	f := newModelFake()
	f.fail = map[string]bool{"subgo/new-2": true}
	st := LoadTestState("/nonexistent")
	rep := Report{}
	mps := RunModels(context.Background(), f.modelEnv(), mustParse(t, modelsCatalogue), &st, &rep)

	// subgo is a subscription: every model tested in its first pass, one
	// at a time, through opencode with the user's own sign-in.
	g := modelProposal(mps, "models:subgo")
	if g == nil || g.ProviderEntry != nil {
		t.Fatalf("subgo batch: %+v", mps)
	}
	n1 := batchModel(g, "subgo/new-1")
	if n1 == nil || len(n1.Runners) != 2 || n1.Runners[0].Model != "subgo/new-1" || n1.Runners[1].Runner != "amp" || n1.Runners[1].Model != "lab/new-1" ||
		strings.Join(n1.Runners[1].Efforts, ",") != "high,max" || strings.Join(n1.Efforts, ",") != "low,high" || n1.Label != "Name new-1" || n1.Maker != "lab" || n1.ReleaseDate != "2026-05-01" {
		t.Errorf("new-1: %+v", n1)
	}
	if batchModel(g, "subgo/new-2") != nil || !seen(rep, "subgo/new-2", "test run failed") {
		t.Errorf("a failed model was proposed: %+v %+v", g.Models, rep.Seen)
	}
	if batchModel(g, "subgo/kept-1") != nil {
		t.Error("a configured model was proposed again")
	}
	if st.FirstPass["subgo opencode"] == "" || st.FirstPass["subgo amp"] == "" || !st.Models["subgo/new-1"].OK || st.Models["subgo/new-2"].OK {
		t.Errorf("state: %+v", st)
	}
	for _, tr := range f.tries {
		if tr.Runner == catalogue.RunnerOpencode && !tr.SignedIn {
			t.Errorf("opencode test without the user's sign-in: %+v", tr)
		}
		if tr.Provider == "payg" || tr.Provider == "oddco" {
			t.Errorf("a per-use or unknown provider was test-run: %+v", tr)
		}
	}

	// Per-use and unknown providers are proposed untested, with a new
	// provider entry saying why, so they come in off.
	if p := modelProposal(mps, "models:payg"); p == nil || p.ProviderEntry == nil || p.ProviderEntry.Billing != catalogue.BillingPerUse || batchModel(p, "payg/pricey") == nil {
		t.Errorf("payg: %+v", p)
	}
	if p := modelProposal(mps, "models:oddco"); p == nil || p.ProviderEntry.Billing != "" || !strings.Contains(p.Guessed, "nobody could say") {
		t.Errorf("oddco: %+v", p)
	}
	// A model only Amp itself serves is never listed, proposed or
	// checked, and there is no provider for Amp's credits.
	for _, mp := range mps {
		for _, m := range mp.Models {
			for _, r := range m.Runners {
				if r.Model == "other/credit-1" {
					t.Errorf("Amp's own model proposed: %+v", m)
				}
			}
		}
	}
	if rep.AmpLeftOut != 1 || rep.AmpServed != 3 {
		t.Errorf("amp served %d, left out %d", rep.AmpServed, rep.AmpLeftOut)
	}
	// A model of a mapping-less subscription its runner lists is served
	// by it: the offering joins it as its claude-code route.
	c := batchModel(modelProposal(mps, "models:claude"), "claude/claude-alpha-5-5")
	if c == nil || len(c.Runners) != 2 {
		t.Errorf("claude via amp: %+v", c)
	}
	// One its runner does not list is skipped, reported, and not checked.
	if !seen(rep, "anthropic/claude-unlisted", "skipped") {
		t.Errorf("unlisted not reported: %+v", rep.Seen)
	}
	// A connected provider's model reachable only through Amp is checked
	// on Amp, billed to that provider, and offered.
	if v := batchModel(g, "subgo/via-amp"); v == nil || v.Runners[0].Runner != "amp" || v.Runners[0].Model != "lab/via-amp" {
		t.Errorf("via-amp: %+v", v)
	}
	// Only judged providers retire: subgo's full list no longer has it.
	if r := modelProposal(mps, "subgo/dropped-1"); r == nil || r.Kind != KindRetireModel {
		t.Errorf("retire: %+v", mps)
	}
	// Each Amp route is checked on its own (AMUX-175), never Amp's own
	// models or unlisted ones; routing came from the connection list.
	if strings.Join(f.ampCalls, ",") != "anthropic/claude-alpha-5-5,lab/new-1,lab/via-amp" || st.AmpRoutes["lab/via-amp"].Connection != "model_provider_subgo" {
		t.Errorf("amp checks: %v", f.ampCalls)
	}

	// Next run: routes are kept, the first pass is done, and only new or
	// failed models are tested.
	f2 := newModelFake()
	f2.outputs["opencode models --verbose"] += ocEntry("subgo", "new-3", 0)
	rep2 := Report{}
	RunModels(context.Background(), f2.modelEnv(), mustParse(t, modelsCatalogue), &st, &rep2)
	if len(f2.ampCalls) != 0 {
		t.Errorf("amp re-checked: %v", f2.ampCalls)
	}
	var tested []string
	for _, tr := range f2.tries {
		if tr.Runner == catalogue.RunnerOpencode {
			tested = append(tested, tr.Model)
		}
	}
	if strings.Join(tested, ",") != "subgo/new-2,subgo/new-3" {
		t.Errorf("second run tested %v", tested)
	}
}

func TestRunModelsStopsAtOutOfUsageAndLimitsDaily(t *testing.T) {
	f := newModelFake()
	f.quotaAt = "subgo/new-2"
	st := LoadTestState("/nonexistent")
	rep := Report{}
	mps := RunModels(context.Background(), f.modelEnv(), mustParse(t, modelsCatalogue), &st, &rep)
	var tested []string
	for _, tr := range f.tries {
		if tr.Provider == "subgo" {
			tested = append(tested, tr.Model)
		}
	}
	// new-2 answers out of usage, and nothing after it is tried.
	if strings.Join(tested, ",") != "subgo/kept-1,subgo/new-1,subgo/new-2" {
		t.Errorf("tested %v", tested)
	}
	if st.FirstPass["subgo opencode"] != "" || st.OutOfUsage["subgo"] == "" {
		t.Errorf("state after out of usage: %+v", st)
	}
	g := modelProposal(mps, "models:subgo")
	if g == nil || batchModel(g, "subgo/new-1") == nil || batchModel(g, "subgo/new-free") != nil {
		t.Errorf("only tested models proposed: %+v", g)
	}
	// The same day nothing of subgo is tested again.
	f.tries = nil
	RunModels(context.Background(), f.modelEnv(), mustParse(t, modelsCatalogue), &st, &Report{})
	for _, tr := range f.tries {
		if tr.Provider == "subgo" {
			t.Errorf("tested on an out-of-usage day: %+v", tr)
		}
	}
	// A provider the hourly probe found out of usage is skipped too.
	st2 := LoadTestState("/nonexistent")
	f3 := newModelFake()
	env := f3.modelEnv()
	env.Health = []catalogue.ProviderHealth{{Provider: "subgo", Status: catalogue.HealthDown, ErrorKind: catalogue.ErrKindQuota}}
	RunModels(context.Background(), env, mustParse(t, modelsCatalogue), &st2, &Report{})
	for _, tr := range f3.tries {
		if tr.Provider == "subgo" {
			t.Errorf("tested while the probe says out of usage: %+v", tr)
		}
	}

	// After the first pass, at most DailyTests a day.
	st3 := LoadTestState("/nonexistent")
	st3.FirstPass["subgo opencode"] = "2026-01-01T00:00:00Z"
	f4 := newModelFake()
	for i := 0; i < 8; i++ {
		f4.outputs["opencode models --verbose"] += ocEntry("subgo", fmt.Sprintf("more-%d", i), 0)
	}
	RunModels(context.Background(), f4.modelEnv(), mustParse(t, modelsCatalogue), &st3, &Report{})
	n := 0
	for _, tr := range f4.tries {
		if tr.Provider == "subgo" {
			n++
		}
	}
	if n != DailyTests {
		t.Errorf("tested %d after the first pass, want %d", n, DailyTests)
	}
}

func TestAcceptModelBatches(t *testing.T) {
	f := newModelFake()
	st := LoadTestState("/nonexistent")
	rep := Report{}
	rep.ModelProposals = RunModels(context.Background(), f.modelEnv(), mustParse(t, modelsCatalogue), &st, &rep)
	src := "# my catalogue\n" + modelsCatalogue
	out, applied, err := Accept([]byte(src), rep, []string{"models:subgo", "payg/pricey", "subgo/dropped-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 3 {
		t.Errorf("applied %+v", applied)
	}
	cfg, err := catalogue.Parse(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.HasPrefix(string(out), "# my catalogue") {
		t.Error("comment lost")
	}
	ids := map[string]catalogue.ModelConfig{}
	for _, m := range cfg.Models {
		ids[m.ID()] = m
	}
	if _, ok := ids["subgo/new-1"]; !ok {
		t.Errorf("batch not added: %v", ids)
	}
	if _, ok := ids["payg/pricey"]; !ok || len(cfg.Providers) != 2 {
		t.Errorf("single model and its provider entry: %v %+v", ids, cfg.Providers)
	}
	if ids["subgo/dropped-1"].Unavailable == "" {
		t.Error("retire not applied")
	}
	cat := catalogue.Build(cfg, nil, "", nil)
	for _, m := range cat.Models {
		if m.ID == "payg/pricey" && m.Enabled {
			t.Errorf("a per-use model came in on: %+v", m)
		}
	}
	left := dropAccepted(rep.ModelProposals, applied)
	if modelProposal(left, "models:subgo") != nil || modelProposal(left, "subgo/dropped-1") != nil || modelProposal(left, "models:payg") != nil {
		t.Errorf("left: %+v", left)
	}
	if modelProposal(left, "models:oddco") == nil {
		t.Error("an unaccepted batch was dropped")
	}
	// A runner added to a configured model joins its runners list.
	cfg2 := mustParse(t, string(out))
	rep2 := Report{ModelProposals: []ModelProposal{{ID: "models:subgo", Kind: KindModels, Provider: "subgo",
		Models: []catalogue.ModelConfig{{Provider: "subgo", Model: "kept-1", Runners: []catalogue.ModelRoute{{Runner: "amp", Model: "lab/kept-1"}}}}}}}
	out2, _, err := Accept(out, rep2, []string{"all"})
	if err != nil {
		t.Fatal(err)
	}
	_ = cfg2
	cfg3, _ := catalogue.Parse(out2)
	for _, m := range cfg3.Models {
		if m.ID() == "subgo/kept-1" && len(m.Runners) != 2 {
			t.Errorf("runner not added: %+v", m)
		}
	}
}

func TestParseOpencodeVerbose(t *testing.T) {
	got := ParseOpencodeVerbose([]byte("noise\n" + ocEntry("p", "a", 0, "low") + ocEntry("p", "b", 1)))
	if len(got) != 2 || got[0].ID != "a" || got[1].Cost.Input != 1 || len(got[0].Variants) != 1 {
		t.Errorf("got %+v", got)
	}
}

func TestAmpCheckerReadsOnlyTheConnection(t *testing.T) {
	var calls []string
	c := &AmpChecker{Output: func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		switch args[0] {
		case "threads":
			return []byte("https://example.invalid/threads/T-11111111-2222-4333-8444-555555555555\n"), nil
		}
		if strings.Contains(strings.Join(args, " "), "bad/m") {
			return []byte(`{"ok":false,"error":"rate limit exceeded"}`), nil
		}
		return []byte(`{"ok":true,"modelRouting":{"connectionType":"model_provider_x","connection":{"owner":"someone"}}}`), nil
	}}
	conn, fail := c.Check(context.Background(), probe.Target{Model: "lab/m"})
	if fail != nil || conn != "model_provider_x" {
		t.Errorf("check: %q %+v", conn, fail)
	}
	if _, fail := c.Check(context.Background(), probe.Target{Model: "bad/m"}); fail == nil || fail.Kind != catalogue.ErrKindQuota {
		t.Errorf("quota: %+v", fail)
	}
	if len(calls) != 3 || !strings.Contains(calls[1], "--thread T-11111111-2222-4333-8444-555555555555") {
		t.Errorf("calls: %v", calls)
	}
}

var _ = time.Second

func TestRunModelsAmpCheckServedByAmpStops(t *testing.T) {
	f := newModelFake()
	f.outputs["amp plugins show-agent-options --json"] = `{"models":[{"id":"lab/via-amp"},{"id":"lab/via-amp-2"}]}`
	f.outputs["amp config model-providers list --json"] = `[{"type":"model_provider_subgo","active":true,"priority":0,"config":{"modelMapping":"lab/via-amp\nlab/via-amp-2"}}]`
	f.ampConn = map[string]string{} // every check answers as Amp itself
	st := LoadTestState("/nonexistent")
	rep := Report{}
	mps := RunModels(context.Background(), f.modelEnv(), mustParse(t, modelsCatalogue), &st, &rep)
	if strings.Join(f.ampCalls, ",") != "lab/via-amp" {
		t.Errorf("checks after Amp served one: %v", f.ampCalls)
	}
	found := false
	for _, e := range rep.Errors {
		found = found || strings.Contains(e, "Amp checks stopped")
	}
	if !found {
		t.Errorf("not reported: %v", rep.Errors)
	}
	g := modelProposal(mps, "models:subgo")
	if batchModel(g, "subgo/via-amp") != nil || batchModel(g, "subgo/via-amp-2") != nil {
		t.Errorf("proposed after Amp served the check: %+v", g)
	}
	if st.FirstPass["subgo amp"] != "" {
		t.Error("first pass marked finished")
	}
}

func TestRunModelsAmpUnreadableConnectionsOffersNothing(t *testing.T) {
	f := newModelFake()
	delete(f.outputs, "amp config model-providers list --json")
	st := LoadTestState("/nonexistent")
	rep := Report{}
	mps := RunModels(context.Background(), f.modelEnv(), mustParse(t, modelsCatalogue), &st, &rep)
	for _, mp := range mps {
		for _, m := range mp.Models {
			for _, r := range m.Runners {
				if r.Runner == "amp" {
					t.Errorf("amp route offered without the connection list: %+v", m)
				}
			}
		}
	}
	if len(f.ampCalls) != 0 {
		t.Errorf("checked: %v", f.ampCalls)
	}
}

func TestDryRunListsChecksAndRunsNone(t *testing.T) {
	f := newModelFake()
	env := f.modelEnv().Env
	ran := 0
	env.Try = func(context.Context, probe.Target) probe.Attempt { ran++; return probe.Attempt{} }
	rep := DryRun(context.Background(), env, mustParse(t, modelsCatalogue), Report{}, LoadTestState("/nonexistent"), nil)
	if ran != 0 || len(f.ampCalls) != 0 {
		t.Fatalf("dry run ran %d tries, %d amp checks", ran, len(f.ampCalls))
	}
	all := strings.Join(rep.WouldCheck, "\n")
	for _, want := range []string{"opencode: test subgo/new-1 (subgo)", "amp: check-access lab/via-amp (subgo"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
	for _, never := range []string{"other/credit-1", "claude-unlisted", "payg/", "oddco/"} {
		if strings.Contains(all, never) {
			t.Errorf("would check %q:\n%s", never, all)
		}
	}
}

// Each route is tested on its own (AMUX-175): a model is offered on the
// runners whose test passed, and a failure on one never hides it on
// another.
func TestRunModelsTestsEachRoute(t *testing.T) {
	f := newModelFake()
	f.outputs["opencode models --verbose"] = ocEntry("subgo", "both", 0) + ocEntry("subgo", "oc-bad", 0) +
		ocEntry("subgo", "oc-only", 0) + ocEntry("subgo", "amp-bad", 0)
	f.outputs["amp plugins show-agent-options --json"] = `{"models":[{"id":"lab/both"},{"id":"lab/oc-bad"},{"id":"lab/amp-bad"},{"id":"lab/not-included"}]}`
	f.outputs["amp config model-providers list --json"] = `[{"type":"model_provider_subgo","active":true,"priority":0,
	 "config":{"modelMapping":"lab/both -> both\nlab/oc-bad -> oc-bad\nlab/amp-bad -> amp-bad\nlab/not-included -> not-included"}}]`
	f.ampConn = map[string]string{"lab/both": "model_provider_subgo", "lab/oc-bad": "model_provider_subgo"}
	f.fail = map[string]bool{"subgo/oc-bad": true}
	env := f.modelEnv()
	check := env.AmpCheck
	env.AmpCheck = func(ctx context.Context, tg probe.Target) (string, *probe.Failure) {
		if tg.Model == "lab/amp-bad" || tg.Model == "lab/not-included" {
			f.ampCalls = append(f.ampCalls, tg.Model)
			return "model_provider_subgo", &probe.Failure{Kind: catalogue.ErrKindOther, Words: "Model not-included isn't included in Sub Go"}
		}
		return check(ctx, tg)
	}
	st := LoadTestState("/nonexistent")
	rep := Report{}
	mps := RunModels(context.Background(), env, mustParse(t, modelsCatalogue), &st, &rep)
	g := modelProposal(mps, "models:subgo")
	runners := func(id string) string {
		m := batchModel(g, id)
		if m == nil {
			return "-"
		}
		var rs []string
		for _, r := range m.Runners {
			rs = append(rs, r.Runner)
		}
		return strings.Join(rs, ",")
	}
	for id, want := range map[string]string{
		"subgo/both":         "opencode,amp", // both pass
		"subgo/oc-bad":       "amp",          // opencode fails, Amp passes
		"subgo/oc-only":      "opencode",     // only opencode reaches it
		"subgo/amp-bad":      "opencode",     // Amp fails, opencode passes
		"subgo/not-included": "-",            // its only route failed
	} {
		if got := runners(id); got != want {
			t.Errorf("%s: runners %q, want %q", id, got, want)
		}
	}
	// The provider's own reason is passed on.
	if !seen(rep, "subgo/not-included", "isn't included in Sub Go") || !seen(rep, "subgo/oc-bad", "test run failed") {
		t.Errorf("reasons: %+v", rep.Seen)
	}
	if !st.Models["subgo/oc-bad"].OK || st.Routes[RouteKey("subgo/oc-bad", "opencode")].OK {
		t.Errorf("summary or route: %+v", st)
	}
	// When opencode works again, the failed route is retested and joins
	// the model on the next search.
	f2 := newModelFake()
	f2.outputs = f.outputs
	f2.ampConn = f.ampConn
	mps2 := RunModels(context.Background(), f2.modelEnv(), mustParse(t, modelsCatalogue), &st, &Report{})
	var retried []string
	for _, tr := range f2.tries {
		if tr.Runner == catalogue.RunnerOpencode {
			retried = append(retried, tr.Model)
		}
	}
	if strings.Join(retried, ",") != "subgo/oc-bad" {
		t.Errorf("retested %v", retried)
	}
	if m := batchModel(modelProposal(mps2, "models:subgo"), "subgo/oc-bad"); m == nil || len(m.Runners) != 2 {
		t.Errorf("recovered route not offered: %+v", m)
	}
}

// One expired sign-in costs one test: the runner is left for that
// provider until the next search, and the models stay offered on Amp.
func TestRunModelsSignInFailureStopsThatRunner(t *testing.T) {
	f := newModelFake()
	f.outputs["opencode models --verbose"] = ocEntry("subgo", "a", 0) + ocEntry("subgo", "b", 0) + ocEntry("subgo", "c", 0)
	f.outputs["amp plugins show-agent-options --json"] = `{"models":[{"id":"lab/a"},{"id":"lab/b"},{"id":"lab/c"}]}`
	f.outputs["amp config model-providers list --json"] = `[{"type":"model_provider_subgo","active":true,"priority":0,"config":{"modelMapping":"lab/a -> a\nlab/b -> b\nlab/c -> c"}}]`
	f.ampConn = map[string]string{"lab/a": "model_provider_subgo", "lab/b": "model_provider_subgo", "lab/c": "model_provider_subgo"}
	env := f.modelEnv()
	ocTries := 0
	env.Try = func(_ context.Context, tg probe.Target) probe.Attempt {
		if tg.Runner != catalogue.RunnerOpencode {
			return probe.Attempt{}
		}
		ocTries++
		return probe.Attempt{Err: &probe.Failure{Kind: catalogue.ErrKindAuth, Words: "the provider refused the sign-in"}}
	}
	st := LoadTestState("/nonexistent")
	rep := Report{}
	mps := RunModels(context.Background(), env, mustParse(t, modelsCatalogue), &st, &rep)
	if ocTries != 1 {
		t.Errorf("opencode tried %d times after a sign-in failure", ocTries)
	}
	g := modelProposal(mps, "models:subgo")
	for _, id := range []string{"subgo/a", "subgo/b", "subgo/c"} {
		m := batchModel(g, id)
		if m == nil || len(m.Runners) != 1 || m.Runners[0].Runner != "amp" {
			t.Errorf("%s: %+v", id, m)
		}
	}
	if st.FirstPass["subgo opencode"] != "" || st.FirstPass["subgo amp"] == "" {
		t.Errorf("first pass: %+v", st.FirstPass)
	}
	if _, ok := st.Routes[RouteKey("subgo/a", "opencode")]; ok {
		t.Error("a sign-in failure was recorded as the model's test")
	}
	found := false
	for _, e := range rep.Errors {
		found = found || strings.Contains(e, "sign-in failed")
	}
	if !found {
		t.Errorf("not reported: %v", rep.Errors)
	}
}

// A failed check answered by an unconnected type was served by Amp
// itself, and stops the Amp checks too.
func TestRunModelsAmpFailureAnsweredByAmpStops(t *testing.T) {
	f := newModelFake()
	f.outputs["amp plugins show-agent-options --json"] = `{"models":[{"id":"lab/via-amp"},{"id":"lab/via-amp-2"}]}`
	f.outputs["amp config model-providers list --json"] = `[{"type":"model_provider_subgo","active":true,"priority":0,"config":{"modelMapping":"lab/via-amp\nlab/via-amp-2"}}]`
	env := f.modelEnv()
	env.AmpCheck = func(_ context.Context, tg probe.Target) (string, *probe.Failure) {
		f.ampCalls = append(f.ampCalls, tg.Model)
		return "amp_credits", &probe.Failure{Kind: catalogue.ErrKindOther}
	}
	st := LoadTestState("/nonexistent")
	rep := Report{}
	RunModels(context.Background(), env, mustParse(t, modelsCatalogue), &st, &rep)
	if strings.Join(f.ampCalls, ",") != "lab/via-amp" {
		t.Errorf("checks: %v", f.ampCalls)
	}
}

func TestCleanReason(t *testing.T) {
	for in, want := range map[string]string{
		"400 Model hy-x isn't included in Sub Go. See the models it includes at https://example.invalid/docs/x": "Model hy-x isn't included in Sub Go",
		"Model old-1 is deprecated, use new-1":                                       "Model old-1 is deprecated, use new-1",
		"denied for someone@example.invalid on 12345678-1234-4234-8234-123456789012": "denied for on",
	} {
		if got := CleanReason(in); got != want {
			t.Errorf("CleanReason(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAmpCheckerReadsErrorObject(t *testing.T) {
	c := &AmpChecker{Output: func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "threads" {
			return []byte("T-11111111-2222-4333-8444-555555555555\n"), nil
		}
		return []byte(`{"ok":false,"error":{"code":"MODEL_PROVIDER_ERROR","message":"400 Model m isn't included in Sub Go. See the models it includes at https://example.invalid/x","status":400,
		 "details":{"connectionID":"12345678-1234-4234-8234-123456789012","connectionType":"model_provider_subgo"}},"modelRouting":{"connectionType":"model_provider_subgo"}}`), errors.New("exit 1")
	}}
	conn, fail := c.Check(context.Background(), probe.Target{Model: "lab/m"})
	if conn != "model_provider_subgo" || fail == nil || fail.Words != "Model m isn't included in Sub Go" {
		t.Errorf("got %q %+v", conn, fail)
	}
}

// A pass saved before routes were tested on their own stands for its
// first non-Amp runner; a saved failure is tested again on every route.
func TestRunModelsMigratesModelTests(t *testing.T) {
	f := newModelFake()
	st := LoadTestState("/nonexistent")
	st.Models["subgo/new-1"] = catalogue.ModelTest{OK: true, At: "2026-01-01T00:00:00Z"}
	st.Models["subgo/new-2"] = catalogue.ModelTest{OK: false, Reason: "auth", At: "2026-01-01T00:00:00Z"}
	RunModels(context.Background(), f.modelEnv(), mustParse(t, modelsCatalogue), &st, &Report{})
	for _, tr := range f.tries {
		if tr.Model == "subgo/new-1" {
			t.Error("a saved pass was tested again on opencode")
		}
	}
	if !st.Routes[RouteKey("subgo/new-1", "opencode")].OK {
		t.Errorf("not carried: %+v", st.Routes)
	}
	tested2 := false
	for _, tr := range f.tries {
		tested2 = tested2 || tr.Model == "subgo/new-2"
	}
	if !tested2 {
		t.Error("a saved failure was not tested again")
	}
	// The Amp route of new-1 is still checked on its own.
	if !strings.Contains(strings.Join(f.ampCalls, ","), "lab/new-1") {
		t.Errorf("amp route not checked: %v", f.ampCalls)
	}
}

// The expired key from the AMUX-174 search, in OpenCode's JSON error event.
const expiredKeyError = `{"name":"APIError","data":{"message":"AI_APICallError: This API key has expired. Create a new API key in Sub Console and replace it in your client or secret store. Signing in again will not renew this key. Manage your API keys at https://example.invalid/keys","statusCode":401}}`

// An expired key: the error says what fixes it in the runner's own words
// (without the link), the state keeps it for a dry run to name, the
// provider's other models wait instead of being dropped, and a model it
// no longer lists is not proposed for retiring on the strength of it.
func TestRunModelsExpiredKey(t *testing.T) {
	f := newModelFake()
	f.outputs["opencode models --verbose"] = ocEntry("subgo", "kept-1", 0) + ocEntry("subgo", "a", 0) + ocEntry("subgo", "b", 0)
	f.outputs["amp plugins show-agent-options --json"] = `{"models":[{"id":"lab/a"}]}`
	f.outputs["amp config model-providers list --json"] = `[{"type":"model_provider_subgo","active":true,"priority":0,"config":{"modelMapping":"lab/a -> a"}}]`
	f.outputs["opencode auth list"] = "┌  Credentials ~/.local/share/opencode/auth.json\n│\n●  Subgo api\n│\n└  1 credentials\n"
	f.ampConn = map[string]string{"lab/a": "model_provider_subgo"}
	env := f.modelEnv()
	env.Try = func(_ context.Context, tg probe.Target) probe.Attempt {
		if tg.Runner != catalogue.RunnerOpencode {
			return probe.Attempt{}
		}
		return probe.Attempt{Err: probe.Judge(probe.Parse("opencode", []byte(`{"type":"error","error":`+expiredKeyError+`}`+"\n")).Err, nil, false, "")}
	}
	st := LoadTestState("/nonexistent")
	rep := Report{}
	mps := RunModels(context.Background(), env, mustParse(t, modelsCatalogue), &st, &rep)

	want := "This API key has expired. Create a new API key in Sub Console and replace it in your client or secret store. Signing in again will not renew this key"
	var msg string
	for _, e := range rep.Errors {
		if strings.Contains(e, "sign-in failed") {
			msg = e
		}
	}
	if !strings.Contains(msg, "subgo on opencode") || !strings.Contains(msg, want) || strings.Contains(msg, "example.invalid") || strings.Contains(msg, "APICallError") || strings.Contains(msg, "Manage") {
		t.Errorf("sign-in error = %q", msg)
	}
	if s := st.SignIn["subgo opencode"]; !strings.Contains(s.Words, want) || s.At == "" {
		t.Errorf("saved sign-in = %+v", s)
	}
	if retire := modelProposal(mps, "subgo/dropped-1"); retire != nil {
		t.Errorf("proposed a removal after a refused sign-in: %+v", retire)
	}
	g := modelProposal(mps, "models:subgo")
	if g == nil || !strings.Contains(g.Reason, "wait for a test until its sign-in on opencode is fixed") {
		t.Errorf("proposal = %+v", g)
	}
	if m := batchModel(g, "subgo/a"); m == nil || len(m.Runners) != 1 || m.Runners[0].Runner != "amp" {
		t.Errorf("subgo/a = %+v", m)
	}

	// A dry run names it from the state, running nothing.
	dry := DryRun(context.Background(), f.env(), mustParse(t, modelsCatalogue), Report{}, st, nil)
	named := false
	for _, e := range dry.Errors {
		named = named || (strings.Contains(e, "subgo on opencode: sign-in failed at the last search") && strings.Contains(e, want))
	}
	if !named {
		t.Errorf("dry run errors: %v", dry.Errors)
	}

	// A later pass there clears it.
	env.Try = func(context.Context, probe.Target) probe.Attempt { return probe.Attempt{} }
	rep = Report{}
	RunModels(context.Background(), env, mustParse(t, modelsCatalogue), &st, &rep)
	if _, ok := st.SignIn["subgo opencode"]; ok {
		t.Errorf("sign-in still recorded after a pass: %+v", st.SignIn)
	}
}

// A refused sign-in with nothing usable said gets what fixes it for its
// kind of sign-in.
func TestSignInWordsFallBackToTheFix(t *testing.T) {
	bare := &probe.Failure{Kind: catalogue.ErrKindAuth, Words: "not signed in, or the login was refused"}
	for _, c := range []struct{ runner, kind, want string }{
		{catalogue.RunnerOpencode, signInAPIKey, "replace the key"},
		{catalogue.RunnerOpencode, signInOAuth, "sign in again (opencode auth login)"},
		{catalogue.RunnerCodex, "", "codex login"},
	} {
		if got := signInWords(bare, c.runner, c.kind); !strings.Contains(got, c.want) {
			t.Errorf("signInWords(%s, %s) = %q, want %q in it", c.runner, c.kind, got, c.want)
		}
	}
}

// Who pays follows how OpenCode signs in: OAuth is a plan's login, so its
// models are tested before they're offered, and one the sign-in can't use
// is left out; an API key is per use, so nothing is run on it.
func TestRunModelsPayerFromSignIn(t *testing.T) {
	f := newModelFake()
	f.outputs["opencode models --verbose"] = ocEntry("planco", "m-1", 0) + ocEntry("planco", "m-2", 0) + ocEntry("planco", "m-new", 0) + ocEntry("keyco", "k-1", 0)
	f.outputs["opencode auth list"] = "\x1b[90m┌\x1b[0m  Credentials ~/.local/share/opencode/auth.json\n│\n●  Plan Co \x1b[90moauth\x1b[0m\n│\n●  KeyCo api\n│\n└  2 credentials\n"
	f.outputs["amp plugins show-agent-options --json"] = `{"models":[]}`
	f.outputs["amp config model-providers list --json"] = `[]`
	f.fail = map[string]bool{"planco/m-2": true}
	st := LoadTestState("/nonexistent")
	rep := Report{}
	mps := RunModels(context.Background(), f.modelEnv(), mustParse(t, modelsCatalogue), &st, &rep)

	g := modelProposal(mps, "models:planco")
	if g == nil || g.ProviderEntry == nil || g.ProviderEntry.Billing != catalogue.BillingSubscription || !strings.Contains(g.Guessed, "OAuth") {
		t.Fatalf("planco = %+v", g)
	}
	if batchModel(g, "planco/m-1") == nil || batchModel(g, "planco/m-2") != nil {
		t.Errorf("planco models: %+v", g.Models)
	}
	k := modelProposal(mps, "models:keyco")
	if k == nil || k.ProviderEntry.Billing != catalogue.BillingPerUse || !strings.Contains(k.Guessed, "API key") {
		t.Errorf("keyco = %+v", k)
	}
	for _, tr := range f.tries {
		if tr.Provider == "keyco" {
			t.Errorf("a per-use model was run: %+v", tr)
		}
	}
	payers := strings.Join(rep.Payers, "\n")
	if !strings.Contains(payers, "planco: subscription (OpenCode signs in to it with OAuth") || !strings.Contains(payers, "keyco: per-use") {
		t.Errorf("payers: %v", rep.Payers)
	}
}

// An untested model of a plan's provider waits: a dry run would test it
// and offers nothing yet.
func TestRunModelsUntestedPlanModelWaits(t *testing.T) {
	f := newModelFake()
	f.outputs["opencode models --verbose"] = ocEntry("planco", "m-1", 0)
	f.outputs["opencode auth list"] = "●  Planco oauth\n"
	f.outputs["amp plugins show-agent-options --json"] = `{"models":[]}`
	f.outputs["amp config model-providers list --json"] = `[]`
	env := f.modelEnv()
	dry := DryRun(context.Background(), env.Env, mustParse(t, modelsCatalogue), Report{}, LoadTestState("/nonexistent"), nil)
	if modelProposal(dry.ModelProposals, "models:planco") != nil {
		t.Errorf("an untested model was offered: %+v", dry.ModelProposals)
	}
	if !strings.Contains(strings.Join(dry.WouldCheck, "\n"), "opencode: test planco/m-1 (planco)") {
		t.Errorf("would check: %v", dry.WouldCheck)
	}
}

// A detailed list cut short is read again; what's still missing is
// listed by name; with no names to check against, nothing is retired.
func TestOpencodeListCutShort(t *testing.T) {
	full := ocEntry("subgo", "kept-1", 0) + ocEntry("subgo", "a", 0) + ocEntry("subgo", "b", 0)
	cut := full[:strings.Index(full, "subgo/b")+30] // mid-entry
	clean := ocEntry("subgo", "kept-1", 0) + ocEntry("subgo", "a", 0)
	names := "subgo/kept-1\nsubgo/a\nsubgo/b\n"
	run := func(verbose []string, names string, namesOK bool) ([]found, map[string]bool, Report) {
		calls := 0
		env := Env{Output: func(_ context.Context, runner string, args ...string) ([]byte, error) {
			switch strings.Join(args, " ") {
			case "models":
				if !namesOK {
					return nil, errors.New("no")
				}
				return []byte(names), nil
			case "models --verbose":
				v := verbose[min(calls, len(verbose)-1)]
				calls++
				return []byte(v), nil
			}
			return nil, errors.New("no")
		}}
		rep := Report{}
		f, provs := opencodeModels(context.Background(), env, &rep)
		return f, provs, rep
	}
	ids := func(fs []found) string {
		var out []string
		for _, f := range fs {
			out = append(out, f.cfg.ID())
		}
		return strings.Join(out, ",")
	}
	// Cut once, whole the second time.
	if fs, provs, rep := run([]string{cut, full}, names, true); ids(fs) != "subgo/kept-1,subgo/a,subgo/b" || !provs["subgo"] || len(rep.Errors) != 0 {
		t.Errorf("retried: %s %v %v", ids(fs), provs, rep.Errors)
	}
	// Ends cleanly but short of the names, twice: b by name alone.
	if fs, provs, rep := run([]string{clean}, names, true); ids(fs) != "subgo/kept-1,subgo/a,subgo/b" || !provs["subgo"] || !strings.Contains(strings.Join(rep.Errors, " "), "1 model(s) are listed by name only") {
		t.Errorf("by name: %s %v %v", ids(fs), provs, rep.Errors)
	}
	// Cut both times and no names: not judged.
	if _, provs, rep := run([]string{cut}, "", false); provs["subgo"] || !strings.Contains(strings.Join(rep.Errors, " "), "nothing is proposed for retiring") {
		t.Errorf("unjudged: %v %v", provs, rep.Errors)
	}
}

func TestSaidReason(t *testing.T) {
	for in, want := range map[string]string{
		expiredKeyError: "This API key has expired. Create a new API key in Sub Console and replace it in your client or secret store. Signing in again will not renew this key",
		"Error: Model mdl-5.4 is deprecated, use mdl-5.5.":            "Model mdl-5.4 is deprecated, use mdl-5.5",
		"invalid key sk-abcdef1234567890 for someone@example.invalid": "invalid key for",
		"": "",
	} {
		if got := SaidReason(in); got != want {
			t.Errorf("SaidReason(%q) = %q, want %q", in, got, want)
		}
	}
}

// A refused sign-in saved as a route's failure before AMUX-175 is
// forgotten, so the route is tested again instead of kept out.
func TestRunModelsForgetsSavedSignInFailures(t *testing.T) {
	st := LoadTestState("/nonexistent")
	st.Routes["subgo/a opencode"] = catalogue.ModelTest{Reason: "auth"}
	st.Routes["subgo/b opencode"] = catalogue.ModelTest{Reason: "Model b is deprecated"}
	forgetSignInFailures(&st)
	if _, ok := st.Routes["subgo/a opencode"]; ok {
		t.Error("a saved sign-in failure was kept")
	}
	if _, ok := st.Routes["subgo/b opencode"]; !ok {
		t.Error("a model's own failure was dropped")
	}
}
