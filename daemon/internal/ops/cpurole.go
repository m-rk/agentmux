package ops

import (
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

// SetCPURole records a local instance's CPU role: builder, chat, or "none"
// to clear it. The daemon applies it to the instance's units within a
// minute, without restarting it, and the instance's next headless run
// starts with it. See docs/cpu-weight.md.
func SetCPURole(addrText, role string) error {
	addr, err := parseLocal(addrText)
	if err != nil {
		return err
	}
	if role == "none" {
		role = ""
	} else if role == "" {
		return Refuse(safesend.ReasonInvalid, "give a cpu role: builder, chat or none")
	}
	if err := session.ValidCPURole(role); err != nil {
		return Refuse(safesend.ReasonInvalid, "%v", err)
	}
	if _, err := session.ReadRegistry(addr.Instance); err != nil {
		return Refuse(safesend.ReasonNotFound, "no instance %q on this host", addr.Instance)
	}
	if err := session.SetRegistryField(addr.Instance, session.CPURoleKey, role); err != nil {
		return Refuse(safesend.ReasonFailed, "recording cpu role for %s: %v", addr.Instance, err)
	}
	return nil
}
