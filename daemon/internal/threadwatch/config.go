package threadwatch

import (
	"regexp"
	"sort"
	"strings"
	"time"
)

// Config is the shape of ~/.config/agentmux/threadwatch.yaml. Zero values
// mean "use the default" (see DefaultConfig). Loading lives in store.go.
type Config struct {
	Thresholds Thresholds              `yaml:"thresholds"`
	Alerts     AlertConfig             `yaml:"alerts"`
	Jev        JevConfig               `yaml:"jev"`
	Review     ReviewConfig            `yaml:"review"`
	Instances  map[string]InstanceConf `yaml:"instances,omitempty"`
}

type Thresholds struct {
	AwaitingUserAfter  time.Duration `yaml:"awaiting_user_after"`  // default 10m
	StalledTurnAfter   time.Duration `yaml:"stalled_turn_after"`   // default 15m
	APIErrorLoop       int           `yaml:"api_error_loop"`       // default 3 consecutive
	ToolErrorLoop      int           `yaml:"tool_error_loop"`      // default 4 same tool error in one turn
	SlowTurnMin        time.Duration `yaml:"slow_turn_min"`        // default 5m (and > instance p90)
	CompactionsPerDay  int           `yaml:"compactions_per_day"`  // default 2 per thread
	LongWaitAfter      time.Duration `yaml:"long_wait_after"`      // default 2h
	RetryThrashRepeats int           `yaml:"retry_thrash_repeats"` // default 3
}

type AlertConfig struct {
	Cooldown      time.Duration `yaml:"cooldown"`        // default 1h per (instance, thread, code)
	MaxPerHour    int           `yaml:"max_per_hour"`    // default 6 per host
	ResolvedAfter time.Duration `yaml:"resolved_window"` // default 1h: send "resolved" only within this
	Send          AlertSend     `yaml:"send,omitempty"`  // which kinds are sent; default all
}

// AlertSend switches kinds of message on or off by name: one of AlertKinds,
// or ResolvedKind. A name that isn't in the map has no setting here. The
// names are one flat list so that agentmux's other Discord senders can add
// theirs later without renaming these.
type AlertSend map[string]bool

// ResolvedKind is the AlertSend name for "resolved" messages of every kind.
const ResolvedKind = "resolved"

// AlertKinds are the signal codes that can be sent, in display order.
var AlertKinds = []string{
	CodeStalledTurn, CodeAwaitingUser, CodeUsageLimit,
	CodeErrorLoop, CodeAuthFailed, CodeDiedMidTurn,
}

// sendNames is every name AlertSend accepts.
func sendNames() []string {
	return append(append([]string(nil), AlertKinds...), ResolvedKind)
}

type JevConfig struct {
	Mode            string  `yaml:"mode"`              // off | shadow | live (default shadow when a key is present)
	Model           string  `yaml:"model"`             // default jev-latest
	PageUrgency     float64 `yaml:"page_urgency"`      // default 4 (Score 1..5)
	PageConfidence  float64 `yaml:"page_confidence"`   // default 0.6
	AwaitingMinProb float64 `yaml:"awaiting_min_prob"` // default 0.5

	// The TypeSafe API key is optional; without one thread watch runs
	// deterministic-only. Give at most one: the key itself (the config file
	// must then be private, mode 600), or a 1Password secret reference,
	// op://<vault-id>/<item-id>/<field>, resolved at startup with the host's
	// service account token. TYPESAFE_API_KEY in the environment overrides
	// both.
	APIKey    string `yaml:"api_key"`
	APIKeyRef string `yaml:"api_key_ref"`
	// KeyProblem explains why a configured key was dropped at load time.
	KeyProblem string `yaml:"-"`
}

// ReviewConfig controls the bounded model escalation both the nightly
// review (`agentmux threadwatch review`) and, for its Amp field only, the
// daily doctor (`agentmux doctor -checker amp`) use. See
// docs/thread-watch.md and docs/doctor.md.
type ReviewConfig struct {
	Agent string    `yaml:"agent"` // claude | amp (default claude)
	Model string    `yaml:"model"` // optional Claude model override; unused for agent: amp
	Amp   AmpConfig `yaml:"amp"`
}

// AmpConfig configures the amp CLI backend used when review.agent is "amp",
// and read as-is by `agentmux doctor -checker amp` (see -amp-executor/
// -amp-workdir there for the doctor's own flag overrides).
type AmpConfig struct {
	Executor  string `yaml:"executor"`   // local (default) | runner:<id> — see ampexec.Run
	Workdir   string `yaml:"workdir"`    // local executor's cwd; default the run user's home
	RunnerDir string `yaml:"runner_dir"` // runner executor's --runner-dir; optional
	Mode      string `yaml:"mode"`       // optional amp -m/--mode override
	Label     string `yaml:"label"`      // amp -l/--label; default "agentmux-review"

	// The amp access token is optional; without one amp falls back to its
	// own stored `amp login` session. Give at most one: the key itself
	// (the config file must then be private, mode 600), or a 1Password
	// secret reference, op://<vault-id>/<item-id>/<field>, resolved at
	// startup with the host's service account token. AMP_API_KEY in the
	// environment overrides both — same contract as jev's APIKey/APIKeyRef.
	APIKey    string `yaml:"api_key"`
	APIKeyRef string `yaml:"api_key_ref"`
	// KeyProblem explains why a configured key was dropped at load time.
	KeyProblem string `yaml:"-"`
}

// InstanceConf overrides per instance.
type InstanceConf struct {
	Disabled   bool        `yaml:"disabled,omitempty"`
	Jev        *bool       `yaml:"jev,omitempty"`    // false: never send excerpts to TypeSafe
	Review     *bool       `yaml:"review,omitempty"` // false: exclude from nightly Claude review
	Thresholds *Thresholds `yaml:"thresholds,omitempty"`
	Send       AlertSend   `yaml:"-"` // alerts.send: overrides the host's, name by name
}

func DefaultConfig() Config {
	return Config{
		Thresholds: Thresholds{
			AwaitingUserAfter:  10 * time.Minute,
			StalledTurnAfter:   15 * time.Minute,
			APIErrorLoop:       3,
			ToolErrorLoop:      4,
			SlowTurnMin:        5 * time.Minute,
			CompactionsPerDay:  2,
			LongWaitAfter:      2 * time.Hour,
			RetryThrashRepeats: 3,
		},
		Alerts: AlertConfig{Cooldown: time.Hour, MaxPerHour: 6, ResolvedAfter: time.Hour},
		Jev:    JevConfig{Mode: "shadow", Model: "jev-latest", PageUrgency: 4, PageConfidence: 0.6, AwaitingMinProb: 0.5},
		Review: ReviewConfig{
			Agent: "claude",
			Amp:   AmpConfig{Executor: "local", Label: "agentmux-review"},
		},
	}
}

// ThresholdsFor returns the effective thresholds for an instance.
func (c Config) ThresholdsFor(instance string) Thresholds {
	t := c.Thresholds
	if ic, ok := c.Instances[instance]; ok && ic.Thresholds != nil {
		o := *ic.Thresholds
		if o.AwaitingUserAfter > 0 {
			t.AwaitingUserAfter = o.AwaitingUserAfter
		}
		if o.StalledTurnAfter > 0 {
			t.StalledTurnAfter = o.StalledTurnAfter
		}
		if o.APIErrorLoop > 0 {
			t.APIErrorLoop = o.APIErrorLoop
		}
		if o.ToolErrorLoop > 0 {
			t.ToolErrorLoop = o.ToolErrorLoop
		}
		if o.SlowTurnMin > 0 {
			t.SlowTurnMin = o.SlowTurnMin
		}
		if o.CompactionsPerDay > 0 {
			t.CompactionsPerDay = o.CompactionsPerDay
		}
		if o.LongWaitAfter > 0 {
			t.LongWaitAfter = o.LongWaitAfter
		}
		if o.RetryThrashRepeats > 0 {
			t.RetryThrashRepeats = o.RetryThrashRepeats
		}
	}
	return t
}

// Sends reports whether messages of kind (one of AlertKinds, or
// ResolvedKind) are sent for instance: its own setting if it has one, else
// the host's, else yes.
func (c Config) Sends(instance, kind string) bool {
	if on, ok := c.Instances[instance].Send[kind]; ok {
		return on
	}
	if on, ok := c.Alerts.Send[kind]; ok {
		return on
	}
	return true
}

// SendSummary describes in plain lines which kinds are off, host-wide and
// then for each instance whose own setting changes that. It is empty when
// everything is sent.
func (c Config) SendSummary() []string {
	var lines, off []string
	for _, kind := range sendNames() {
		if on, ok := c.Alerts.Send[kind]; ok && !on {
			off = append(off, kind)
		}
	}
	if len(off) > 0 {
		lines = append(lines, "alerts off: "+strings.Join(off, ", "))
	}

	names := make([]string, 0, len(c.Instances))
	for name := range c.Instances {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		var diffs []string
		for _, kind := range sendNames() {
			host, set := c.Alerts.Send[kind]
			if on := c.Sends(name, kind); on != (host || !set) {
				state := "off"
				if on {
					state = "on"
				}
				diffs = append(diffs, kind+" "+state)
			}
		}
		if len(diffs) > 0 {
			lines = append(lines, "alerts for "+name+": "+strings.Join(diffs, ", "))
		}
	}
	return lines
}

// JevAllowed reports whether excerpts from instance may be sent to TypeSafe.
func (c Config) JevAllowed(instance string) bool {
	if c.Jev.Mode == "off" {
		return false
	}
	if ic, ok := c.Instances[instance]; ok && ic.Jev != nil {
		return *ic.Jev
	}
	return true
}

var secretPatterns = regexp.MustCompile(`(?i)(sk-ant-[a-z0-9_-]+|sgamp_[a-z0-9_]+|ops_[a-z0-9_-]{20,}|gh[pousr]_[a-z0-9]{20,}|xox[abpr]-[a-z0-9-]+|AKIA[0-9A-Z]{16}|eyJ[a-z0-9_-]{10,}\.[a-z0-9_-]{10,}\.[a-z0-9_-]+|(api[_-]?key|token|secret|password|bearer)(["'\s:=]+)[^\s"']{8,})`)

// Redact masks likely secrets in s.
func Redact(s string) string {
	return secretPatterns.ReplaceAllStringFunc(s, func(m string) string {
		if sub := secretPatterns.FindStringSubmatch(m); len(sub) > 3 && sub[2] != "" {
			return sub[2] + sub[3] + "[redacted]"
		}
		return "[redacted]"
	})
}

// Excerpt redacts s and keeps its last MaxExcerptBytes bytes (tails matter
// most for "what is the agent waiting on"), on a UTF-8 boundary.
func Excerpt(s string) string {
	s = Redact(strings.TrimSpace(s))
	if len(s) <= MaxExcerptBytes {
		return s
	}
	cut := len(s) - MaxExcerptBytes
	for cut < len(s) && (s[cut]&0xC0) == 0x80 {
		cut++
	}
	return "…" + s[cut:]
}
