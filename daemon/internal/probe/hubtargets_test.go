package probe

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
)

func TestValidTarget(t *testing.T) {
	good := []Target{
		{Provider: "claude", Label: "Claude", Runner: catalogue.RunnerClaudeCode, Model: ClaudeModel},
		{Provider: "chatgpt", Label: "ChatGPT", Runner: catalogue.RunnerCodex, Model: "model-a", Effort: "low"},
		{Provider: "amp", Label: "Amp", Runner: catalogue.RunnerAmp, Model: "some-mode"},
		{Provider: "ollama", Label: "ollama", Runner: catalogue.RunnerOpencode, Model: "ollama/model-b:cloud", Instance: "box-opencode"},
	}
	for _, tg := range good {
		if !ValidTarget(tg) {
			t.Errorf("%+v: want valid", tg)
		}
	}
	bad := map[string]Target{
		"unknown runner":    {Provider: "claude", Label: "Claude", Runner: "sh", Model: "x"},
		"provider mismatch": {Provider: "amp", Label: "Amp", Runner: catalogue.RunnerClaudeCode, Model: ClaudeModel},
		"model is a flag":   {Provider: "chatgpt", Label: "ChatGPT", Runner: catalogue.RunnerCodex, Model: "--dangerously-bypass"},
		"effort is a flag":  {Provider: "chatgpt", Label: "ChatGPT", Runner: catalogue.RunnerCodex, Model: "m", Effort: "-x"},
		"instance is path":  {Provider: "ollama", Label: "ollama", Runner: catalogue.RunnerOpencode, Model: "ollama/m", Instance: "../etc"},
		"opencode no slash": {Provider: "ollama", Label: "ollama", Runner: catalogue.RunnerOpencode, Model: "m"},
		"label control":     {Provider: "claude", Label: "a\nb", Runner: catalogue.RunnerClaudeCode, Model: ClaudeModel},
		"empty":             {},
	}
	for name, tg := range bad {
		if ValidTarget(tg) {
			t.Errorf("%s: %+v: want invalid", name, tg)
		}
	}
}

func TestValidTargetsOnePerProviderAndCapped(t *testing.T) {
	c := Target{Provider: "claude", Label: "Claude", Runner: catalogue.RunnerClaudeCode, Model: ClaudeModel}
	if got := ValidTargets([]Target{c, c, {Runner: "sh"}}); len(got) != 1 {
		t.Errorf("got %+v, want one claude", got)
	}
	var many []Target
	for i := 0; i < MaxHubTargets+5; i++ {
		p := "p" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		many = append(many, Target{Provider: p, Label: p, Runner: catalogue.RunnerKilo, Model: p + "/m"})
	}
	if got := ValidTargets(many); len(got) != MaxHubTargets {
		t.Errorf("kept %d, want %d", len(got), MaxHubTargets)
	}
}

func TestSaveHubTargetsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "probe-targets.json")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	targets := []Target{
		{Provider: "claude", Label: "Claude", Runner: catalogue.RunnerClaudeCode, Model: ClaudeModel},
		{Provider: "x", Label: "x", Runner: "sh", Model: "x"},
	}
	if _, err := SaveHubTargets(path, targets, now, false); err == nil {
		t.Fatal("saving without mkdir into a missing directory must fail")
	}
	wrote, err := SaveHubTargets(path, targets, now, true)
	if err != nil || !wrote {
		t.Fatalf("wrote=%v err=%v", wrote, err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("stat %v %v", fi, err)
	}
	h, err := LoadHubTargets(path)
	if err != nil {
		t.Fatal(err)
	}
	if h.UpdatedAt != "2026-01-02T03:04:05Z" || !reflect.DeepEqual(h.Targets, targets[:1]) {
		t.Errorf("loaded %+v", h)
	}
	if wrote, err := SaveHubTargets(path, targets, now.Add(time.Hour), true); err != nil || wrote {
		t.Errorf("unchanged targets: wrote=%v err=%v, want no write", wrote, err)
	}
	if wrote, _ := SaveHubTargets(path, nil, now, true); wrote {
		t.Error("no targets must not clear the saved list")
	}
}

func TestLoadHubTargetsMissingIsNone(t *testing.T) {
	h, err := LoadHubTargets(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil || len(h.Targets) != 0 {
		t.Errorf("%+v %v", h, err)
	}
}

func TestHostTargetsCatalogueFirstThenHub(t *testing.T) {
	cfg := catalogue.Config{Offerings: []catalogue.Offering{
		{ID: "a", Runner: catalogue.RunnerAmp, Mode: "local-mode", Tier: catalogue.TierEasy, Hosts: []string{"local"}},
	}}
	hub := []Target{
		{Provider: "amp", Label: "Amp", Runner: catalogue.RunnerAmp, Model: "hub-mode"},
		{Provider: "claude", Label: "Claude", Runner: catalogue.RunnerClaudeCode, Model: ClaudeModel},
	}
	got := HostTargets(cfg, "box", hub)
	if len(got) != 2 || got[0].Model != "local-mode" || got[1].Provider != "claude" {
		t.Errorf("got %+v", got)
	}
	if got := HostTargets(catalogue.Config{}, "box", hub); !reflect.DeepEqual(got, hub) {
		t.Errorf("no catalogue: got %+v, want the hub's", got)
	}
}
