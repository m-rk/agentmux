package catalogue

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const usageNamed = `usage:
  - {name: chatgpt, cap_percent: 50, cap_source: manual}
offerings:
  - {id: a, runner: codex, model: m, label: A, efforts: [low, high], usage: chatgpt, tier: easy, hosts: [local]}
  - {id: b, runner: amp, mode: x, label: B, usage: amp, tier: hard, hosts: [local, far]}
providers:
  - {id: subco, usage: pool-1, billing: subscription}
models:
  - {provider: subco, model: mdl-a, runners: [{runner: opencode, model: subco/mdl-a}]}
`

func TestAnOldFileLoadsTheSame(t *testing.T) {
	now, err := Parse([]byte(usageNamed))
	if err != nil {
		t.Fatal(err)
	}
	if now.Usage[0].CapPercent != 50 || now.Offerings[0].Usage != "chatgpt" || now.Providers[0].Usage != "pool-1" {
		t.Fatalf("new names: %+v", now)
	}
	old, err := Parse([]byte(strings.ReplaceAll(usageNamed, "usage:", "fuel:")))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(old, now) {
		t.Errorf("old names read differently:\n%+v\n%+v", old, now)
	}
	// One entry at a time can move to the new name.
	mixed, err := Parse([]byte(strings.Replace(usageNamed, "usage: chatgpt", "fuel: chatgpt", 1)))
	if err != nil || !reflect.DeepEqual(mixed, now) {
		t.Errorf("mixed names: %v\n%+v", err, mixed)
	}
}

func TestTwoNamesThatDisagreeAreRefused(t *testing.T) {
	for want, src := range map[string]string{
		`offering "a"`:     strings.Replace(usageNamed, "usage: chatgpt", "usage: chatgpt, fuel: claude", 1),
		`provider "subco"`: strings.Replace(usageNamed, "usage: pool-1", "usage: pool-1, fuel: pool-2", 1),
		"keep one":         usageNamed + "fuel:\n  - {name: claude}\n",
	} {
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error naming %s, got %v", want, err)
		}
	}
	same := strings.Replace(usageNamed, "usage: chatgpt", "usage: chatgpt, fuel: chatgpt", 1)
	if _, err := Parse([]byte(same)); err != nil {
		t.Errorf("both names with one value: %v", err)
	}
	if _, err := Parse([]byte(strings.Replace(usageNamed, "usage: chatgpt, ", "", 1))); err == nil || !strings.Contains(err.Error(), "unknown usage") {
		t.Errorf("neither name: %v", err)
	}
}

// A program that knows only the old name, or only the new one, reads the
// same thing.
func TestTheJSONCarriesBothNames(t *testing.T) {
	c, err := Parse([]byte(usageNamed))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(Build(c, nil, "", nil))
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	check := func(where string, m map[string]any) {
		t.Helper()
		if m["usage"] == nil || m["usage"] == "" || !reflect.DeepEqual(m["usage"], m["fuel"]) {
			t.Errorf("%s: usage %v, fuel %v", where, m["usage"], m["fuel"])
		}
	}
	check("catalogue", raw)
	for _, list := range []string{"offerings", "providers", "models"} {
		entries := raw[list].([]any)
		if len(entries) == 0 {
			t.Errorf("no %s", list)
		}
		for _, e := range entries {
			check(list, e.(map[string]any))
		}
	}
	// The other fields are still there beside them.
	o := raw["offerings"].([]any)[1].(map[string]any)
	if o["id"] != "b" || o["mode"] != "x" || len(o["hosts"].([]any)) != 2 {
		t.Errorf("offering lost fields: %v", o)
	}
}

func TestSavedEntriesReadEitherName(t *testing.T) {
	for _, b := range []string{`{"id":"a","fuel":"amp"}`, `{"id":"a","usage":"amp"}`, `{"id":"a","usage":"amp","fuel":"amp"}`} {
		var o Offering
		if err := json.Unmarshal([]byte(b), &o); err != nil || o.ID != "a" || o.Usage != "amp" {
			t.Errorf("offering %s: %+v %v", b, o, err)
		}
		var p ProviderConfig
		if err := json.Unmarshal([]byte(b), &p); err != nil || p.ID != "a" || p.Usage != "amp" {
			t.Errorf("provider %s: %+v %v", b, p, err)
		}
	}
	// What goes in the config file is the new name alone.
	y, err := yaml.Marshal(Offering{ID: "a", Usage: "amp"})
	if err != nil || !strings.Contains(string(y), "usage: amp") || strings.Contains(string(y), "fuel") {
		t.Errorf("config entry: %s %v", y, err)
	}
}
