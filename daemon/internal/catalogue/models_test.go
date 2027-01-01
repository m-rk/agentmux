package catalogue

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const modelsConfig = `offerings:
  - {id: big, runner: claude-code, model: claude-alpha-5-5, label: Alpha 5.5, usage: claude, tier: hardest, hosts: [local]}
  - {id: oc-own, runner: opencode, model: own/thing-2, label: Thing 2, usage: provider, tier: easy, hosts: [local]}
  - {id: oc-dupe, runner: opencode, model: subco/mdl-2, label: Mdl 2 by hand, usage: provider, tier: easy, hosts: [local]}
  - {id: oc-own-far, runner: opencode, model: own/thing-2, label: Thing 2, usage: provider, tier: easy, hosts: [far]}
  - {id: amp-mode, runner: amp, mode: some-mode, label: Mode, usage: amp, tier: easy, hosts: [local]}
providers:
  - {id: subco, label: Sub Co, billing: subscription, trains_on_prompts: ["*-free"], hosted_in: somewhere}
  - {id: payg, billing: per-use}
models:
  - provider: subco
    model: mdl-2
    label: Mdl 2
    release_date: "2026-05-01"
    runners:
      - {runner: opencode, model: subco/mdl-2}
      - {runner: amp, model: maker/mdl-2, default: true}
  - provider: subco
    model: mdl-1
    release_date: "2026-01-01"
    runners: [{runner: opencode, model: subco/mdl-1}]
  - provider: subco
    model: mdl-2-free
    runners: [{runner: opencode, model: subco/mdl-2-free}]
  - provider: payg
    model: pricey-1
    runners: [{runner: opencode, model: payg/pricey-1}]
  - provider: payg
    model: pricey-on
    enabled: true
    runners: [{runner: opencode, model: payg/pricey-on}]
  - provider: who
    model: unknown-1
    runners: [{runner: amp, model: maker/unknown-1}]
  - provider: subco
    model: gone-1
    unavailable: the provider dropped it
    runners: [{runner: opencode, model: subco/gone-1}]
`

func buildTestModels(t *testing.T) Catalogue {
	t.Helper()
	c, err := Parse([]byte(modelsConfig))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	return Build(c, map[string]HostReport{"local": {Runners: map[string]bool{"opencode": true, "claude-code": true}, CheckedAt: now}}, "box1",
		map[string]ModelTest{"subco/mdl-2": {OK: true, At: "2026-06-01T00:00:00Z"}, "subco/mdl-1": {OK: false, Reason: "no OK reply", At: "2026-06-01T00:00:00Z"}})
}

func findModel(cat Catalogue, id string) *Model {
	for i := range cat.Models {
		if cat.Models[i].ID == id {
			return &cat.Models[i]
		}
	}
	return nil
}

func TestBuildModelsProviderFirst(t *testing.T) {
	cat := buildTestModels(t)
	m := findModel(cat, "subco/mdl-2")
	if m == nil {
		t.Fatalf("models: %+v", cat.Models)
	}
	// One model, both runners; the hand-written offering joins it.
	if len(m.Runners) != 2 || m.Runners[0].Runner != "opencode" || m.Runners[0].OfferingID != "oc-dupe" || !m.Runners[1].Default || m.Runners[0].Default {
		t.Errorf("runners: %+v", m.Runners)
	}
	if m.Runners[1].Launch != (ModelLaunch{Runner: "amp", Model: "maker/mdl-2"}) {
		t.Errorf("launch: %+v", m.Runners[1].Launch)
	}
	if !m.Runners[0].Hosts[0].Available || m.Runners[1].Hosts[0].Reason != "amp is not installed" || m.Runners[0].Hosts[0].Label != "box1" {
		t.Errorf("hosts: %+v / %+v", m.Runners[0].Hosts, m.Runners[1].Hosts)
	}
	if !m.Enabled || m.Usage != "subco" || m.Billing != BillingSubscription || m.HostedIn != "somewhere" || m.Test != TestOK || m.Older {
		t.Errorf("mdl-2: %+v", m)
	}
	if o := findModel(cat, "subco/mdl-1"); o == nil || !o.Older || o.Test != TestFailed || o.TestReason != "no OK reply" || o.Label != "mdl-1" {
		t.Errorf("mdl-1: %+v", o)
	}
	off := map[string]string{
		"subco/mdl-2-free": "trains on prompts",
		"payg/pricey-1":    "bills per use",
		"who/unknown-1":    "who pays for it is unknown",
	}
	for id, why := range off {
		m := findModel(cat, id)
		if m == nil || m.Enabled || !strings.Contains(m.OffReason, why) {
			t.Errorf("%s: %+v", id, m)
		}
	}
	if m := findModel(cat, "who/unknown-1"); m.Billing != BillingUnknown {
		t.Errorf("unknown billing: %+v", m)
	}
	if m := findModel(cat, "payg/pricey-on"); !m.Enabled {
		t.Errorf("turned on by hand: %+v", m)
	}
	if m := findModel(cat, "subco/gone-1"); m.Runners[0].Hosts[0].Available || m.Runners[0].Hosts[0].Reason != "the provider dropped it" {
		t.Errorf("unavailable: %+v", m.Runners[0].Hosts)
	}
	// Hand-written offerings that name a model are models too, kept on
	// and keeping their offering id; an Amp mode names no model.
	if m := findModel(cat, "claude/claude-alpha-5-5"); m == nil || !m.Enabled || m.Usage != "claude" || m.Billing != BillingSubscription || m.Runners[0].OfferingID != "big" || m.Tier != "hardest" {
		t.Errorf("claude offering: %+v", m)
	}
	if m := findModel(cat, "own/thing-2"); m == nil || !m.Enabled || m.Usage != "own" || m.Runners[0].Launch.Model != "own/thing-2" ||
		len(m.Runners) != 1 || len(m.Runners[0].Hosts) != 2 || m.Runners[0].Hosts[1].Host != "far" || m.Runners[0].OfferingID != "oc-own" {
		t.Errorf("opencode offering: %+v", m)
	}
	for _, m := range cat.Models {
		if strings.Contains(m.ID, "some-mode") {
			t.Errorf("amp mode became a model: %+v", m)
		}
	}
	if len(cat.Offerings) != 5 {
		t.Errorf("offerings changed: %d", len(cat.Offerings))
	}
	var subco *ProviderInfo
	for i := range cat.Providers {
		if cat.Providers[i].ID == "subco" {
			subco = &cat.Providers[i]
		}
	}
	if subco == nil || subco.Label != "Sub Co" || strings.Join(subco.Runners, ",") != "amp,opencode" || subco.TrainsOnPrompts == nil || !*subco.TrainsOnPrompts {
		t.Errorf("providers: %+v", cat.Providers)
	}
}

func TestCatalogueJSONKeepsOfferingsAndAddsModels(t *testing.T) {
	b, err := json.Marshal(buildTestModels(t))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal(b, &raw)
	for _, k := range []string{"version", "offerings", "providers", "models"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("no %q in %s", k, b)
		}
	}
	empty, _ := json.Marshal(Build(Config{}, nil, "", nil))
	if !strings.Contains(string(empty), `"providers":[]`) || !strings.Contains(string(empty), `"models":[]`) {
		t.Errorf("empty catalogue: %s", empty)
	}
}

func TestValidateModels(t *testing.T) {
	for name, cfg := range map[string]string{
		"no runners":     "models: [{provider: p, model: m, runners: []}]",
		"bad runner":     "models: [{provider: p, model: m, runners: [{runner: nope, model: x}]}]",
		"no model":       "models: [{provider: p, runners: [{runner: codex, model: x}]}]",
		"mode not amp":   "models: [{provider: p, model: m, runners: [{runner: codex, mode: x}]}]",
		"runner twice":   "models: [{provider: p, model: m, runners: [{runner: codex, model: x}, {runner: codex, model: y}]}]",
		"duplicate":      "models: [{provider: p, model: m, runners: [{runner: codex, model: x}]}, {provider: p, model: m, runners: [{runner: codex, model: x}]}]",
		"bad billing":    "providers: [{id: p, billing: free}]",
		"bad pattern":    "providers: [{id: p, trains_on_prompts: ['[']}]",
		"bad tier":       "models: [{provider: p, model: m, tier: max, runners: [{runner: codex, model: x}]}]",
		"route no model": "models: [{provider: p, model: m, runners: [{runner: codex}]}]",
	} {
		if _, err := Parse([]byte(cfg)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLineKeyAndVersions(t *testing.T) {
	if LineKey("mdl-6.1-sun") != "mdl-sun" || LineKey("mdl-6-sun") != "mdl-sun" {
		t.Error("line key")
	}
	if !NewerVersion("mdl-6.1-sun", "mdl-6-sun") || NewerVersion("mdl-5.9", "mdl-6") || ModelVersion("p/claude-alpha-5-6") != "5.6" {
		t.Error("versions")
	}
}

func TestRouteEfforts(t *testing.T) {
	cfg, err := Parse([]byte(`providers:
  - {id: subgo, billing: subscription}
models:
  - provider: subgo
    model: mdl-1
    efforts: [low, high]
    runners:
      - {runner: opencode, model: subgo/mdl-1}
      - {runner: amp, model: lab/mdl-1, efforts: [high, max]}
`))
	if err != nil {
		t.Fatal(err)
	}
	m := Build(cfg, nil, "", nil).Models[0]
	if strings.Join(m.Runners[0].Efforts, ",") != "low,high" || strings.Join(m.Runners[1].Efforts, ",") != "high,max" {
		t.Errorf("runners: %+v", m.Runners)
	}
}
