package probe

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
)

// A remote host usually has no catalogue of its own: the catalogue is hub
// config. So the hub sends each host the probe targets its catalogue names
// for that host, in the gateway's runners request, and the host keeps them
// here for its own hourly probe (AMUX-145). Before this, a remote host's
// probe found nothing to probe and its tanks stayed "not probed yet".

// MaxHubTargets bounds how many targets a host keeps from the hub.
const MaxHubTargets = 32

// HubTargets is the saved file.
type HubTargets struct {
	Version int `json:"version"`
	// UpdatedAt is when the target list last changed (RFC 3339).
	UpdatedAt string   `json:"updated_at"`
	Targets   []Target `json:"targets"`
}

// HubTargetsPath is the file next to the probe state.
func HubTargetsPath(home string) string {
	return filepath.Join(filepath.Dir(catalogue.HealthPath(home)), "probe-targets.json")
}

var (
	providerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	modelPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}$`)
	effortPattern   = regexp.MustCompile(`^[a-z]{1,16}$`)
	instancePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	labelPattern    = regexp.MustCompile(`^[^\x00-\x1f\x7f]{1,64}$`)
)

// ValidTarget reports whether a target sent by another host is one this
// host may run: a known runner, the provider that runner and model imply,
// and model, effort and instance names that cannot be read as a flag or a
// path. The probe passes them as runner arguments and an instance name.
func ValidTarget(t Target) bool {
	if _, ok := binaries[t.Runner]; !ok {
		return false
	}
	if !providerPattern.MatchString(t.Provider) || !labelPattern.MatchString(t.Label) || !modelPattern.MatchString(t.Model) {
		return false
	}
	if t.Effort != "" && !effortPattern.MatchString(t.Effort) {
		return false
	}
	if t.Instance != "" && !instancePattern.MatchString(t.Instance) {
		return false
	}
	o := catalogue.Offering{Runner: t.Runner, Model: t.Model}
	if t.Runner == catalogue.RunnerAmp {
		o.Model, o.Mode = "", t.Model
	}
	provider, _ := ProviderOf(o)
	return provider == t.Provider
}

// ValidTargets keeps the valid targets, at most MaxHubTargets, one per
// provider.
func ValidTargets(in []Target) []Target {
	seen := map[string]bool{}
	var out []Target
	for _, t := range in {
		if len(out) == MaxHubTargets {
			break
		}
		if ValidTarget(t) && !seen[t.Provider] {
			seen[t.Provider] = true
			out = append(out, t)
		}
	}
	return out
}

// LoadHubTargets reads the saved targets, valid ones only. A missing file
// is none.
func LoadHubTargets(path string) (HubTargets, error) {
	var h HubTargets
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return h, nil
	}
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(b, &h); err != nil {
		return HubTargets{}, err
	}
	h.Targets = ValidTargets(h.Targets)
	return h, nil
}

// SaveHubTargets keeps targets (the valid ones) when they differ from the
// saved list, and reports whether it wrote. mkdir says whether the state
// directory may be created; a root gateway writing into a user's home must
// not create it owned by root.
func SaveHubTargets(path string, targets []Target, now time.Time, mkdir bool) (bool, error) {
	targets = ValidTargets(targets)
	if len(targets) == 0 {
		return false, nil
	}
	old, _ := LoadHubTargets(path)
	if reflect.DeepEqual(old.Targets, targets) {
		return false, nil
	}
	dir := filepath.Dir(path)
	if mkdir {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return false, err
		}
	}
	b, err := json.MarshalIndent(HubTargets{Version: 1, UpdatedAt: now.UTC().Format(time.RFC3339), Targets: targets}, "", "  ")
	if err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(dir, ".probe-targets-*.json")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	return true, os.Rename(tmp.Name(), path)
}

// HostTargets is what this host's probe runs: its own catalogue's targets
// for "local" and for its own name, then any the hub sent for a provider
// the catalogue does not cover.
func HostTargets(cfg catalogue.Config, localName string, hub []Target) []Target {
	targets := Targets(cfg, "local")
	if localName != "" {
		targets = MergeTargets(targets, Targets(cfg, localName))
	}
	return MergeTargets(targets, hub)
}

// MergeTargets appends b's targets for providers a does not have.
func MergeTargets(a, b []Target) []Target {
	seen := map[string]bool{}
	for _, t := range a {
		seen[t.Provider] = true
	}
	for _, t := range b {
		if !seen[t.Provider] {
			seen[t.Provider] = true
			a = append(a, t)
		}
	}
	return a
}
