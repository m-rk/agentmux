package provision

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Registry keys holding a claude-code instance's pinned model and effort.
// They ride `claude --model/--effort` on every launch (including restarts),
// so a pin survives a restart instead of falling back to the template's or
// the account's default.
const (
	ClaudeModelKey  = "AGENTMUX_CLAUDE_MODEL"
	ClaudeEffortKey = "AGENTMUX_CLAUDE_EFFORT"
	// ClaudeModelAtKey is when the model pin was set (RFC 3339), so a restart
	// can tell whether a /model in the chat came before or after it.
	ClaudeModelAtKey = "AGENTMUX_CLAUDE_MODEL_AT"
	// ClaudeSpeedKey pins the session's speed: "fast" or "standard".
	ClaudeSpeedKey = "AGENTMUX_CLAUDE_SPEED"
)

var (
	// A claude model is an alias (opus, sonnet, haiku, with an optional
	// [1m] suffix) or a full id (claude-<family>-<version>...). Anything
	// else is refused up front rather than left for claude to reject
	// inside a detached tmux pane, or to fall back silently.
	claudeAliasRE = regexp.MustCompile(`^(fable|opus|sonnet|haiku|best|opusplan)(\[1m\])?$`)
	claudeIDRE    = regexp.MustCompile(`^claude-[a-z0-9][a-z0-9.-]{0,63}(\[1m\])?$`)
)

// claudeEfforts are the levels `claude --effort` accepts.
var claudeEfforts = []string{"low", "medium", "high", "xhigh", "max"}

// CleanClaudeModel validates a pinned claude model; empty means no pin.
func CleanClaudeModel(model string) (string, error) {
	model = strings.TrimSpace(model)
	if model == "" || claudeAliasRE.MatchString(model) || claudeIDRE.MatchString(model) {
		return model, nil
	}
	return "", fmt.Errorf("unsupported claude model %q: want an alias such as opus or sonnet, or a full id such as claude-<family>-<version>", model)
}

// ClaudePinTime is the ClaudeModelAtKey value for a model pinned now, or ""
// when there is no pin.
func ClaudePinTime(model string) string {
	if model == "" {
		return ""
	}
	return time.Now().UTC().Format(time.RFC3339Nano)
}

// CleanClaudeEffort validates a pinned claude effort; empty means no pin.
func CleanClaudeEffort(effort string) (string, error) {
	effort = strings.TrimSpace(effort)
	if effort == "" {
		return "", nil
	}
	for _, e := range claudeEfforts {
		if effort == e {
			return effort, nil
		}
	}
	return "", fmt.Errorf("unsupported claude effort %q: want one of %s", effort, strings.Join(claudeEfforts, ", "))
}

// Claude speeds. Claude Code has no flag for fast mode, only a `fastMode`
// setting, so a pinned speed is written into the instance's generated
// settings file (see session.claudeSettingsWithSpeed).
const (
	ClaudeSpeedStandard = "standard"
	ClaudeSpeedFast     = "fast"
)

// CleanClaudeSpeed validates a pinned claude speed; empty means no pin.
func CleanClaudeSpeed(speed string) (string, error) {
	speed = strings.TrimSpace(speed)
	switch speed {
	case "", ClaudeSpeedStandard, ClaudeSpeedFast:
		return speed, nil
	}
	return "", fmt.Errorf("unsupported claude speed %q: want standard or fast", speed)
}

// ClaudeModelMatches reports whether the model a session actually ran
// satisfies a pin: an exact id, an alias naming the id's family, or the
// pinned id as a prefix of a dated id.
func ClaudeModelMatches(pin, actual string) bool {
	pin, actual = strings.TrimSuffix(pin, "[1m]"), strings.TrimSpace(actual)
	switch {
	case pin == "" || actual == "":
		return true
	case pin == actual, strings.HasPrefix(actual, pin+"-"):
		return true
	case claudeAliasRE.MatchString(pin):
		return strings.Contains(actual, "-"+pin+"-") || strings.HasPrefix(actual, "claude-"+pin)
	}
	return false
}
