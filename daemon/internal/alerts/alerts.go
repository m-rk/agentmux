// Package alerts is the one list of the kinds of message agentmux sends to
// Discord on its own, the switches for them, and a record of when each last
// sent. Everything that alerts goes through it: thread watch, the login and
// workspace-trust checks, the doctor, Paseo updates and the nightly review.
//
// The switches live under alerts.send in threadwatch.yaml.
package alerts

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Names of the kinds. They are what people write in their config, so an
// existing one is never renamed.
const (
	StalledTurn    = "stalled_turn"
	AwaitingUser   = "awaiting_user"
	UsageLimit     = "usage_limit"
	ErrorLoop      = "error_loop"
	AuthFailed     = "auth_failed"
	DiedMidTurn    = "died_mid_turn"
	Resolved       = "resolved"
	WorkspaceTrust = "workspace_trust"
	AmpBroken      = "amp_broken"
	Doctor         = "doctor"
	PaseoFailed    = "paseo_failed"
	PaseoUpdated   = "paseo_updated"
	NightlyReview  = "nightly_review"
)

// Kind describes one switchable kind of message.
type Kind struct {
	Name       string
	About      string
	HostWide   bool // not about one session, so it can't be set per instance
	DefaultOff bool
}

// Kinds is every kind, in display order.
var Kinds = []Kind{
	{Name: StalledTurn, About: "a turn is running but has gone quiet"},
	{Name: AwaitingUser, About: "a session is waiting on you"},
	{Name: UsageLimit, About: "a usage, credit or rate limit stopped a turn"},
	{Name: ErrorLoop, About: "the same error keeps happening"},
	{Name: AuthFailed, About: "a login failed, has expired or soon will"},
	{Name: DiedMidTurn, About: "a session ended mid-turn"},
	{Name: Resolved, About: "follow-up when one of the above clears"},
	{Name: WorkspaceTrust, About: "Claude Code is stuck on its folder trust prompt"},
	{Name: AmpBroken, About: "Amp is missing or can't run", HostWide: true},
	{Name: Doctor, About: "the daily doctor found a new problem, or a fix failed", HostWide: true},
	{Name: PaseoFailed, About: "a Paseo update failed or was rolled back", HostWide: true},
	{Name: PaseoUpdated, About: "a Paseo update worked", HostWide: true, DefaultOff: true},
	{Name: NightlyReview, About: "the nightly digest, when its model worked", HostWide: true},
}

// Find returns the kind called name.
func Find(name string) (Kind, bool) {
	for _, k := range Kinds {
		if k.Name == name {
			return k, true
		}
	}
	return Kind{}, false
}

// Switches turns kinds on or off by name. A kind that isn't in it has no
// setting.
type Switches map[string]bool

// Settings is what alerts.send says for the host and for single instances.
// The zero value is every kind at its default.
type Settings struct {
	Host      Switches
	Instances map[string]Switches
}

// Sends reports whether kind is sent: instance's own setting if it has one,
// else the host's, else the default. instance is "" for a host-wide kind.
func (s Settings) Sends(instance, kind string) bool {
	if on, ok := s.Instances[instance][kind]; ok {
		return on
	}
	if on, ok := s.Host[kind]; ok {
		return on
	}
	k, _ := Find(kind)
	return !k.DefaultOff
}

// Summary describes in plain lines which of kinds are off for the host, then
// each instance whose own setting changes that. It is empty when all of them
// are sent everywhere.
func (s Settings) Summary(kinds ...string) []string {
	var lines, off []string
	for _, kind := range kinds {
		if !s.Sends("", kind) {
			off = append(off, kind)
		}
	}
	if len(off) > 0 {
		lines = append(lines, "alerts off: "+strings.Join(off, ", "))
	}

	names := make([]string, 0, len(s.Instances))
	for name := range s.Instances {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		var diffs []string
		for _, kind := range kinds {
			if on := s.Sends(name, kind); on != s.Sends("", kind) {
				diffs = append(diffs, kind+" "+OnOff(on))
			}
		}
		if len(diffs) > 0 {
			lines = append(lines, "alerts for "+name+": "+strings.Join(diffs, ", "))
		}
	}
	return lines
}

// OnOff is "on" or "off".
func OnOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// ErrSettings marks a mistake in alerts.send itself, as opposed to the rest
// of the file.
var ErrSettings = errors.New("alert settings")

// SettingsPath is the file the switches are in, for a user's home.
func SettingsPath(home string) string {
	return filepath.Join(home, ".config", "agentmux", "threadwatch.yaml")
}

// Load reads the switches from path. A missing file is every kind at its
// default. On any error it also returns the defaults, so a sender that must
// not go quiet over a typo can log the error and carry on.
func Load(path string) (Settings, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Settings{}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	s, err := Parse(data)
	if err != nil {
		return Settings{}, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// Parse reads the switches from threadwatch.yaml's contents, ignoring
// everything else in it. Its errors wrap ErrSettings.
func Parse(data []byte) (Settings, error) {
	type block struct {
		Alerts struct {
			Send map[string]yaml.Node `yaml:"send"`
		} `yaml:"alerts"`
	}
	var file struct {
		block     `yaml:",inline"`
		Instances map[string]block `yaml:"instances"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return Settings{}, fmt.Errorf("%w: %w", ErrSettings, err)
	}

	host, err := check("alerts.send", file.Alerts.Send, false)
	if err != nil {
		return Settings{}, err
	}
	s := Settings{Host: host}
	names := make([]string, 0, len(file.Instances))
	for name := range file.Instances {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		own, err := check("instances."+name+".alerts.send", file.Instances[name].Alerts.Send, true)
		if err != nil {
			return Settings{}, err
		}
		if own != nil {
			if s.Instances == nil {
				s.Instances = map[string]Switches{}
			}
			s.Instances[name] = own
		}
	}
	return s, nil
}

// check validates one send map. A name with no value is an error because
// YAML would otherwise read it as false.
func check(field string, src map[string]yaml.Node, perInstance bool) (Switches, error) {
	if len(src) == 0 {
		return nil, nil
	}
	var valid []string
	for _, k := range Kinds {
		if !perInstance || !k.HostWide {
			valid = append(valid, k.Name)
		}
	}
	names := make([]string, 0, len(src))
	for name := range src {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make(Switches, len(src))
	for _, name := range names {
		kind, ok := Find(name)
		if !ok {
			return nil, fmt.Errorf("%w: unknown kind %q in %s (want %s)", ErrSettings, name, field, strings.Join(valid, ", "))
		}
		if perInstance && kind.HostWide {
			return nil, fmt.Errorf("%w: %s.%s is about the whole host; set it under alerts.send", ErrSettings, field, name)
		}
		node := src[name]
		var on bool
		if node.ShortTag() != "!!bool" || node.Decode(&on) != nil {
			return nil, fmt.Errorf("%w: %s.%s must be true or false", ErrSettings, field, name)
		}
		out[name] = on
	}
	return out, nil
}
