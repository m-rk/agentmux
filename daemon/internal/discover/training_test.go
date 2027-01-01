package discover

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
)

func modelsOf(t *testing.T, src []byte) map[string]catalogue.Model {
	t.Helper()
	cfg, err := catalogue.Parse(src)
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	out := map[string]catalogue.Model{}
	for _, m := range catalogue.Build(cfg, nil, "", nil).Models {
		out[m.ID] = m
	}
	return out
}

func TestAcceptedModelsWithNoTrainingRecordComeInOff(t *testing.T) {
	src := strings.Replace(modelsCatalogue, "amp_connection: model_provider_subgo}",
		"amp_connection: model_provider_subgo, trains_on_prompts: [\"*-free\"], does_not_train: [new-2]}", 1)
	if src == modelsCatalogue {
		t.Fatal("the config was not changed")
	}
	f := newModelFake()
	st := LoadTestState("/nonexistent")
	rep := Report{}
	rep.ModelProposals = RunModels(context.Background(), f.modelEnv(), mustParse(t, src), &st, &rep)

	batch := modelProposal(rep.ModelProposals, "models:subgo")
	if batch == nil || !slices.Contains(batch.TrainingUnknown, "subgo/new-1") || slices.Contains(batch.TrainingUnknown, "subgo/new-2") ||
		slices.Contains(batch.TrainingUnknown, "subgo/new-free") || !strings.Contains(batch.Reason, catalogue.NoTrainingRecord) {
		t.Fatalf("batch = %+v", batch)
	}
	// A caller that remembers a no does so by the model's own JSON.
	b, _ := json.Marshal(batch.Models[0])
	if !strings.Contains(string(b), `"Enabled":null`) || strings.Contains(strings.ToLower(string(b)), "train") {
		t.Errorf("a proposed model's JSON changed: %s", b)
	}

	before := modelsOf(t, []byte(src))
	out, applied, err := Accept([]byte(src), rep, []string{"models:subgo", "payg/pricey"})
	if err != nil {
		t.Fatal(err)
	}
	after := modelsOf(t, out)
	for id, want := range map[string]string{
		"subgo/new-1":    "turned off; " + catalogue.NoTrainingRecord,
		"subgo/new-2":    "", // recorded as not training: on
		"subgo/new-free": "the provider trains on prompts; off until turned on",
		"payg/pricey":    "turned off; " + catalogue.NoTrainingRecord,
	} {
		if m, ok := after[id]; !ok || m.Enabled != (want == "") || m.OffReason != want {
			t.Errorf("%s: %+v", id, m)
		}
	}
	for id, m := range before {
		if after[id].Enabled != m.Enabled || after[id].OffReason != m.OffReason {
			t.Errorf("%s changed from %v to %v", id, m.Enabled, after[id].Enabled)
		}
	}
	for _, p := range applied {
		if !p.TrainingUnknown {
			t.Errorf("%s does not say it came in off", p.ID)
		}
	}
	// Turning it on by hand, or recording it, is all it takes.
	on := strings.Replace(string(out), "enabled: false", "enabled: true", 1)
	if m := modelsOf(t, []byte(on)); !m["subgo/new-1"].Enabled && !m["payg/pricey"].Enabled {
		t.Error("enabled: true did not turn one on")
	}
}

// What is on stays on: a model that only gains a runner, and one known only
// through an offering that now gets an entry of its own.
func TestAcceptLeavesModelsThatAreOnAlone(t *testing.T) {
	src := modelsCatalogue + "  - {provider: claude, model: other, runners: [{runner: claude-code, model: other}]}\n"
	src = strings.Replace(src, "providers:\n", "providers:\n  - {id: claude, billing: subscription}\n", 1)
	offered := mustParse(t, modelsCatalogue).Offerings[0].Model
	amp := func(p, m string) catalogue.ModelConfig {
		return catalogue.ModelConfig{Provider: p, Model: m, Runners: []catalogue.ModelRoute{{Runner: "amp", Model: "lab/" + m}}}
	}
	rep := Report{ModelProposals: []ModelProposal{
		{ID: "models:subgo", Kind: KindModels, Provider: "subgo", Models: []catalogue.ModelConfig{amp("subgo", "kept-1")}},
		{ID: "models:claude", Kind: KindModels, Provider: "claude", Models: []catalogue.ModelConfig{amp("claude", offered)}},
	}}
	out, applied, err := Accept([]byte(src), rep, []string{"all"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "enabled:") {
		t.Errorf("something was turned off:\n%s", out)
	}
	m := modelsOf(t, out)
	for _, id := range []string{"subgo/kept-1", "claude/" + offered, "claude/other"} {
		if !m[id].Enabled {
			t.Errorf("%s is off: %s", id, m[id].OffReason)
		}
	}
	if len(m["subgo/kept-1"].Runners) != 2 {
		t.Errorf("runner not added: %+v", m["subgo/kept-1"].Runners)
	}
	for _, p := range applied {
		if p.TrainingUnknown {
			t.Errorf("%s says it came in off", p.ID)
		}
	}
}

// A new entry in the older offerings list follows the same rule.
func TestAcceptedOfferingWithNoTrainingRecordComesInOff(t *testing.T) {
	const id = "codex-mdl-6-1-sun"
	refused := func(src []byte) error {
		cfg := mustParse(t, string(src))
		tests := map[string]catalogue.ModelTest{"chatgpt/mdl-6.1-sun": {OK: true}}
		return catalogue.Offered(cfg, tests, catalogue.RunnerCodex, "mdl-6.1-sun", func(h string) bool { return h == "local" })
	}
	for _, c := range []struct {
		providers string
		off       bool
	}{
		{"", true},
		{"providers:\n  - {id: chatgpt, billing: subscription, does_not_train: [\"*\"]}\n", false},
	} {
		src := testCatalogue + c.providers
		rep := Run(context.Background(), newFake().env(), mustParse(t, src), Report{})
		p := proposal(rep, KindAdd, id)
		if p == nil || p.TrainingUnknown != c.off || strings.Contains(p.Reason, catalogue.NoTrainingRecord) != c.off {
			t.Fatalf("off %v: proposal = %+v", c.off, p)
		}
		out, applied, err := Accept([]byte(src), rep, []string{id})
		if err != nil {
			t.Fatal(err)
		}
		m := modelsOf(t, out)["chatgpt/mdl-6.1-sun"]
		if m.Enabled == c.off || applied[0].TrainingUnknown != c.off || m.Billing != catalogue.BillingSubscription || m.Runners[0].OfferingID != id {
			t.Errorf("off %v: model = %+v, applied = %+v", c.off, m, applied)
		}
		if err := refused(out); (err != nil) != c.off {
			t.Errorf("off %v: launching it: %v", c.off, err)
		}
	}
}
