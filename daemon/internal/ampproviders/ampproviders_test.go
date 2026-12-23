package ampproviders

import "testing"

const list = `[
 {"id":"c1","type":"model_provider_claude_sub","active":true,"priority":0,"config":{"owner":"someone"}},
 {"id":"c2","type":"model_provider_subgo","active":true,"priority":2,"config":{"modelMapping":"lab/m-1 -> m-one\nlab/m-2\n\nzz/plain"}},
 {"id":"c3","type":"model_provider_router","active":true,"priority":1,"config":{"modelMapping":"lab/m-2 -> routed-2"}},
 {"id":"c4","type":"model_provider_off","active":false,"priority":3,"config":{"modelMapping":"lab/m-3"}}]`

func TestRouteOf(t *testing.T) {
	conns, err := Parse([]byte(list))
	if err != nil {
		t.Fatal(err)
	}
	if conns[0].Priority != 0 || conns[1].Type != "model_provider_router" {
		t.Fatalf("not sorted by priority: %+v", conns)
	}
	listed := func(ct, name string) bool { return ct == "model_provider_claude_sub" && name == "claude-x" }
	for model, want := range map[string]Route{
		"lab/m-1":            {Verdict: Served, Connection: "model_provider_subgo", Name: "m-one"},
		"lab/m-2":            {Verdict: Served, Connection: "model_provider_router", Name: "routed-2"}, // first by priority
		"zz/plain":           {Verdict: Served, Connection: "model_provider_subgo", Name: "plain"},
		"anthropic/claude-x": {Verdict: Served, Connection: "model_provider_claude_sub", Name: "claude-x"},
		"lab/m-3":            {Verdict: AmpOnly}, // only an inactive connection maps it
		"other/own":          {Verdict: AmpOnly},
	} {
		got := RouteOf(conns, model, listed)
		got.Reason = ""
		if got != want {
			t.Errorf("%s: got %+v want %+v", model, got, want)
		}
	}
	if r := RouteOf(conns, "anthropic/claude-y", listed); r.Verdict != Unknown || r.Reason == "" {
		t.Errorf("unlisted claude model: %+v", r)
	}
	// A connected type with no mapping that nobody can list makes every
	// model it might serve unknown.
	odd, _ := Parse([]byte(`[{"type":"model_provider_mystery","active":true,"priority":0,"config":{}}]`))
	if r := RouteOf(odd, "lab/m-1", nil); r.Verdict != Unknown {
		t.Errorf("mystery: %+v", r)
	}
	if !IsConnected(conns, "model_provider_subgo") || IsConnected(conns, "model_provider_off") || IsConnected(conns, "") {
		t.Error("IsConnected")
	}
	if _, err := Parse([]byte("not json")); err == nil {
		t.Error("bad json accepted")
	}
}
