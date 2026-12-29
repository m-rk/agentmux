package discover

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
)

func TestSavedStateWithTheOldNameIsRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model-tests.json")
	if err := os.WriteFile(path, []byte(`{"out_of_fuel":{"subco":"2026-06-02"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	st := LoadTestState(path)
	if st.OutOfUsage["subco"] != "2026-06-02" {
		t.Fatalf("old name not read: %+v", st)
	}
	if err := SaveTestState(path, st); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), `"out_of_usage"`) || strings.Contains(string(b), "out_of_fuel") {
		t.Errorf("saved as: %s", b)
	}
	if LoadTestState(path).OutOfUsage["subco"] != "2026-06-02" {
		t.Error("new name not read back")
	}
}

// A proposal saved before the new name can still be accepted into a file
// that uses the old one; entries already there are not touched.
func TestAcceptAnOldProposalIntoAnOldFile(t *testing.T) {
	var rep Report
	if err := json.Unmarshal([]byte(`{"proposals":[{"id":"b","kind":"add","runner":"codex","model":"mdl-b",
		"offering":{"id":"b","runner":"codex","model":"mdl-b","label":"B","fuel":"chatgpt","tier":"easy"},"hosts":["local"]}]}`), &rep); err != nil {
		t.Fatal(err)
	}
	old := "offerings:\n  - {id: a, runner: codex, model: mdl-a, label: A, fuel: chatgpt, tier: easy, hosts: [local]}\n"
	out, _, err := Accept([]byte(old), rep, []string{"b"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "fuel: chatgpt, tier") || !strings.Contains(string(out), "usage: chatgpt\n") {
		t.Errorf("file: %s", out)
	}
	cfg, err := catalogue.Parse(out)
	if err != nil || len(cfg.Offerings) != 2 || cfg.Offerings[0].Usage != "chatgpt" || cfg.Offerings[1].Usage != "chatgpt" {
		t.Errorf("reload: %v %+v", err, cfg.Offerings)
	}
}
