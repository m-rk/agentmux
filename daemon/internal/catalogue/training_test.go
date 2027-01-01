package catalogue

import (
	"encoding/json"
	"strings"
	"testing"
)

const trainingConfig = `offerings:
  - {id: oc-off, runner: opencode, model: subco/off-1, label: Off 1, usage: provider, tier: easy, hosts: [local]}
  - {id: oc-own, runner: opencode, model: own/thing-2, label: Thing 2, usage: provider, tier: easy, hosts: [local]}
providers:
  - {id: subco, billing: subscription, trains_on_prompts: ["*-free", both-1], does_not_train: ["safe-*", both-1]}
  - {id: clean, billing: subscription, does_not_train: ["*"]}
  - {id: partly, billing: subscription, does_not_train: [a-1]}
models:
  - {provider: subco, model: x-free, runners: [{runner: opencode, model: subco/x-free}]}
  - {provider: subco, model: both-1, runners: [{runner: opencode, model: subco/both-1}]}
  - {provider: subco, model: safe-1, runners: [{runner: opencode, model: subco/safe-1}]}
  - {provider: subco, model: plain-1, runners: [{runner: opencode, model: subco/plain-1}]}
  - {provider: subco, model: off-1, enabled: false, runners: [{runner: opencode, model: subco/off-1}]}
  - {provider: clean, model: lab/a-1, runners: [{runner: opencode, model: clean/lab/a-1}]}
  - {provider: clean, model: off-2, enabled: false, runners: [{runner: opencode, model: clean/off-2}]}
  - {provider: partly, model: a-1, runners: [{runner: opencode, model: partly/a-1}]}
  - {provider: partly, model: b-1, runners: [{runner: opencode, model: partly/b-1}]}
`

func TestTrainingIsYesNoOrNotKnown(t *testing.T) {
	c, err := Parse([]byte(trainingConfig))
	if err != nil {
		t.Fatal(err)
	}
	cat := Build(c, map[string]HostReport{"local": {Runners: map[string]bool{"opencode": true}}}, "", nil)
	b, err := json.Marshal(cat)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Providers []map[string]any
		Models    []map[string]any
		Offerings []Offering
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	type row struct {
		trains any
		on     bool
		why    string
	}
	want := map[string]row{
		"subco/x-free":  {true, false, "the provider trains on prompts; off until turned on"},
		"subco/both-1":  {true, false, "the provider trains on prompts; off until turned on"},
		"subco/safe-1":  {false, true, ""},
		"subco/plain-1": {nil, true, ""}, // in the config before: stays on
		"subco/off-1":   {nil, false, "turned off; " + NoTrainingRecord},
		"clean/lab/a-1": {false, true, ""},
		"clean/off-2":   {false, false, "turned off"},
		"partly/a-1":    {false, true, ""},
		"partly/b-1":    {nil, true, ""},
		"own/thing-2":   {nil, true, ""},
	}
	if len(got.Models) != len(want) {
		t.Errorf("%d models, want %d", len(got.Models), len(want))
	}
	for _, m := range got.Models {
		id := m["id"].(string)
		trains, there := m["trains_on_prompts"]
		why, _ := m["off_reason"].(string)
		if r := (row{trains, m["enabled"].(bool), why}); !there || r != want[id] {
			t.Errorf("%s = %+v, want %+v", id, r, want[id])
		}
	}
	for _, p := range got.Providers {
		want := map[string]any{"subco": true, "clean": false, "partly": nil, "own": nil}
		if trains, there := p["trains_on_prompts"]; !there || trains != want[p["id"].(string)] {
			t.Errorf("provider %s trains = %v", p["id"], trains)
		}
	}
	// An offering can't be launched while its model is turned off.
	for _, o := range got.Offerings {
		a := o.Availability[0]
		if o.ID == "oc-off" && (a.Available || !strings.Contains(a.Reason, NoTrainingRecord)) || o.ID == "oc-own" && !a.Available {
			t.Errorf("%s: %+v", o.ID, a)
		}
	}
	if _, err := Parse([]byte("offerings: []\nproviders: [{id: p, does_not_train: ['[']}]\n")); err == nil || !strings.Contains(err.Error(), "does_not_train") {
		t.Errorf("bad pattern: %v", err)
	}
}
