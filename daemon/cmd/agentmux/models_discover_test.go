package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/discover"
	"github.com/m-rk/agentmux/daemon/internal/probe"
)

// A failed Amp check exits 1 with the provider's reason in its JSON on
// stdout. That answer must reach the check through runnerOutput, so a
// real search says why (AMUX-174), not only "the check failed".
func TestAmpCheckReadsAFailedCheckThatExitsNonZero(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fake := `#!/bin/sh
case "$1" in
threads) echo "T-11111111-2222-4333-8444-555555555555"; exit 0 ;;
config)
  echo '{"ok":false,"error":{"code":"MODEL_PROVIDER_ERROR","message":"400 Model m isn'"'"'t included in Sub Go. See the models it includes at https://example.invalid/x","status":400,"details":{"kind":"model-provider","connectionID":"12345678-1234-4234-8234-123456789012","connectionName":null,"connectionType":"model_provider_subgo","modelID":"lab/m"}},"modelRouting":{"connectionType":"model_provider_subgo"},"request":{}}'
  echo "check failed" >&2
  exit 1 ;;
esac
exit 2
`
	if err := os.WriteFile(filepath.Join(bin, catalogue.RunnerBinary(catalogue.RunnerAmp)), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &discover.AmpChecker{Output: func(ctx context.Context, args ...string) ([]byte, error) {
		return runnerOutput(ctx, catalogue.RunnerAmp, args...)
	}}
	conn, fail := c.Check(context.Background(), probe.Target{Model: "lab/m"})
	if conn != "model_provider_subgo" || fail == nil || fail.Words != "Model m isn't included in Sub Go" {
		t.Errorf("got %q %+v", conn, fail)
	}
}
