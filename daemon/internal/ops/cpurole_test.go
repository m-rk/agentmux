package ops

import (
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/address"

	"github.com/m-rk/agentmux/daemon/internal/session"
)

func TestSetCPURole(t *testing.T) {
	newCodexEnv(t)
	addr := codexAddr("")
	if got := session.CPURoleOf("cx"); got != "" {
		t.Fatalf("before: %q", got)
	}
	for _, c := range []struct{ role, want string }{{"builder", "builder"}, {"chat", "chat"}, {"none", ""}} {
		if err := SetCPURole(addr, c.role); err != nil {
			t.Fatalf("%s: %v", c.role, err)
		}
		if got := session.CPURoleOf("cx"); got != c.want {
			t.Errorf("%s: recorded %q", c.role, got)
		}
	}
	for _, bad := range []string{"", "turbo"} {
		if err := SetCPURole(addr, bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if err := SetCPURole(address.Address{Instance: "nope", Host: address.LocalHostName()}.String(), "builder"); err == nil {
		t.Error("an unknown instance accepted")
	}
}
