package session

import "fmt"

// An instance's CPU role says how much of the processor it gets when the
// host is busy. It is a registry setting, never guessed from the name:
// `sessions create` records builder for the task sessions it makes, and
// `sessions cpu-role` changes it. An instance with no role (every instance
// made before roles existed, and chats made with `agentmux new`) keeps
// systemd's default weight. See docs/cpu-weight.md.
const CPURoleKey = "AGENTMUX_CPU_ROLE"

const (
	// CPURoleBuilder is a task or builder session: low weight, so on a
	// busy host its test runs yield to chats and the apps that ask about
	// sessions. On a quiet host it runs as fast as before.
	CPURoleBuilder = "builder"
	// CPURoleChat is a session a person talks to: systemd's default weight.
	CPURoleChat = "chat"
)

// BuilderCPUWeight is a builder's systemd CPUWeight; the default is 100.
const BuilderCPUWeight = 20

// ValidCPURole reports whether role is a known role, or "" for none.
func ValidCPURole(role string) error {
	switch role {
	case "", CPURoleBuilder, CPURoleChat:
		return nil
	}
	return fmt.Errorf("cpu role %q is not builder or chat", role)
}

// CPUWeight is the systemd CPUWeight for role, or 0 to leave systemd's
// default in place (chat, none, or an unknown value).
func CPUWeight(role string) int {
	if role == CPURoleBuilder {
		return BuilderCPUWeight
	}
	return 0
}

// CPURoleOf is an instance's recorded role, "" when it has none or its
// registry can't be read.
func CPURoleOf(instance string) string {
	fields, err := ReadRegistry(instance)
	if err != nil {
		return ""
	}
	return fields[CPURoleKey]
}
