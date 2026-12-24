package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/ops"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

type fakeRemote struct{ calls []gatewayapi.RunRequest }

func (f *fakeRemote) Run(_ context.Context, req gatewayapi.RunRequest) (gatewayapi.RunResponse, error) {
	f.calls = append(f.calls, req)
	return gatewayapi.RunResponse{OK: true, Agent: "codex", DryRun: req.DryRun}, nil
}

// A run on another host is judged by this machine's catalogue before
// anything starts there.
func TestRunRemoteChecksModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for p, body := range map[string]string{
		".config/agentmux/catalogue.yaml": `
providers: [{id: chatgpt, billing: subscription}]
models:
  - {provider: chatgpt, model: mdl-ok, runners: [{runner: codex, model: mdl-ok}], hosts: [Box-B]}
  - {provider: chatgpt, model: mdl-here, runners: [{runner: codex, model: mdl-here}]}
`,
		".local/state/agentmux/model-tests.json": `{"models":{"chatgpt/mdl-ok":{"ok":true},"chatgpt/mdl-here":{"ok":true}}}`,
	} {
		p = filepath.Join(home, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, model string
		dry         bool
		wantDry     []bool // DryRun of each call made
		refused     bool
	}{
		{name: "no model", wantDry: []bool{false}},
		{name: "offered there", model: "mdl-ok", wantDry: []bool{true, false}},
		{name: "offered, dry run", model: "mdl-ok", dry: true, wantDry: []bool{true}},
		{name: "offered only here", model: "mdl-here", wantDry: []bool{true}, refused: true},
		{name: "unlisted", model: "mdl-none", wantDry: []bool{true}, refused: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRemote{}
			_, err := runRemote(context.Background(), f, gatewayapi.RunRequest{Address: "inst@box-b", Text: "hi", Model: tc.model, DryRun: tc.dry})
			if tc.refused != (err != nil) || (err != nil && ops.AsError(err).Reason != safesend.ReasonUnsupported) {
				t.Fatalf("err = %v, refused should be %v", err, tc.refused)
			}
			if len(f.calls) != len(tc.wantDry) {
				t.Fatalf("calls = %+v", f.calls)
			}
			for i, dry := range tc.wantDry {
				if f.calls[i].DryRun != dry {
					t.Errorf("call %d dry = %v, want %v", i, f.calls[i].DryRun, dry)
				}
			}
		})
	}
}
