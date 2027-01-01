package catalogue

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Models, providers and runners are separate things (AMUX-171). A Model
// belongs to the Provider that bills its use, which decides the usage it
// burns; one or more runners can reach it. Offerings stay as they are, and
// each one that names a model is also shown as that model on its runner.

// Billing kinds.
const (
	BillingSubscription = "subscription"
	BillingPerUse       = "per-use"
	// BillingUnknown: nobody could say who pays; treated as per-use.
	BillingUnknown = "unknown"
)

// Test results of a model's last tiny run.
const (
	TestOK       = "ok"
	TestFailed   = "failed"
	TestUntested = "untested"
)

// ProviderConfig is one provider as the host config describes it.
type ProviderConfig struct {
	ID    string `yaml:"id" json:"id"`
	Label string `yaml:"label,omitempty" json:"label,omitempty"`
	// Usage is the usage pool it burns; empty means the provider's id.
	Usage string `yaml:"usage,omitempty" json:"usage,omitempty"`
	// Billing is subscription or per-use; empty is unknown.
	Billing string `yaml:"billing,omitempty" json:"billing,omitempty"`
	// TrainsOnPrompts lists model-name patterns (path.Match globs, such
	// as "*-free") whose prompts the provider trains on; "*" is all.
	TrainsOnPrompts []string `yaml:"trains_on_prompts,omitempty" json:"trains_on_prompts,omitempty"`
	// DoesNotTrain lists the patterns of models the provider says it does
	// not train on. A model in neither list has no record: unknown, never
	// no. One in both trains.
	DoesNotTrain []string `yaml:"does_not_train,omitempty" json:"does_not_train,omitempty"`
	// HostedIn is where the provider says its models are served.
	HostedIn string `yaml:"hosted_in,omitempty" json:"hosted_in,omitempty"`
	// AmpConnection is the Amp connection type (amp config
	// model-providers) through which this provider serves Amp models,
	// when it is not one discovery already knows.
	AmpConnection string `yaml:"amp_connection,omitempty" json:"-"`
}

// ModelRoute is one runner that can reach a model, as configured.
type ModelRoute struct {
	Runner string `yaml:"runner" json:"runner"`
	// Model is what that runner is given (-m/--model): runners name the
	// same model differently.
	Model string `yaml:"model" json:"model"`
	// Mode is an Amp mode to launch with instead of Model, when a model
	// can only be reached through one.
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty"`
	// Default marks the runner a picker preselects.
	Default bool `yaml:"default,omitempty" json:"default,omitempty"`
	// Efforts are the efforts this runner takes for the model, when they
	// differ from the model's (Amp lists its own per model).
	Efforts []string `yaml:"efforts,omitempty" json:"efforts,omitempty"`
}

// ModelConfig is one accepted model in the host config.
type ModelConfig struct {
	Provider string `yaml:"provider"`
	// Model is the provider's own name for it.
	Model       string   `yaml:"model"`
	Label       string   `yaml:"label,omitempty"`
	Maker       string   `yaml:"maker,omitempty"`
	Family      string   `yaml:"family,omitempty"`
	Version     string   `yaml:"version,omitempty"`
	ReleaseDate string   `yaml:"release_date,omitempty"`
	Efforts     []string `yaml:"efforts,omitempty"`
	Speeds      []string `yaml:"speeds,omitempty"`
	Tier        string   `yaml:"tier,omitempty"`
	// Enabled turns a model on or off by hand. Unset: on, unless it
	// bills per use (or nobody can say) or trains on prompts.
	Enabled *bool `yaml:"enabled,omitempty"`
	// Unavailable, when set, says why the provider no longer offers it.
	Unavailable string       `yaml:"unavailable,omitempty"`
	Runners     []ModelRoute `yaml:"runners"`
	// Hosts are where it may run; empty means local only.
	Hosts []string `yaml:"hosts,omitempty"`
}

// ID is the model's stable key: provider/model.
func (m ModelConfig) ID() string { return m.Provider + "/" + m.Model }

// ProviderInfo is a provider in the catalogue JSON.
type ProviderInfo struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Usage   string `json:"usage"`
	Billing string `json:"billing"`
	// TrainsOnPrompts is true when the provider trains on any of its models'
	// prompts, false when it is recorded as training on none of those listed
	// here, and null when that isn't known.
	TrainsOnPrompts *bool  `json:"trains_on_prompts"`
	HostedIn        string `json:"hosted_in,omitempty"`
	// Runners are the runners through which its models are reached.
	Runners []string `json:"runners"`
}

// ModelLaunch is what a caller passes to start a model on a runner.
type ModelLaunch struct {
	Runner string `json:"runner"`
	Model  string `json:"model,omitempty"`
	Mode   string `json:"mode,omitempty"`
}

// RunnerRoute is one runner of a model in the catalogue JSON.
type RunnerRoute struct {
	Runner  string      `json:"runner"`
	Icon    string      `json:"icon"`
	Default bool        `json:"default"`
	Launch  ModelLaunch `json:"launch"`
	// Efforts are the efforts to offer on this runner: its own list when
	// it has one, else the model's.
	Efforts []string `json:"efforts,omitempty"`
	// Hosts is the live check per configured host, as for offerings,
	// with the reason the model can't start there.
	Hosts []HostAvailability `json:"hosts"`
	// OfferingID is the hand-written offering this route is, if any:
	// saved choices keep working through it.
	OfferingID string `json:"offering_id,omitempty"`
}

// Model is one model in the catalogue JSON.
type Model struct {
	ID          string   `json:"id"`
	Provider    string   `json:"provider"`
	Model       string   `json:"model"`
	Label       string   `json:"label"`
	Maker       string   `json:"maker,omitempty"`
	Family      string   `json:"family,omitempty"`
	Version     string   `json:"version,omitempty"`
	ReleaseDate string   `json:"release_date,omitempty"`
	Older       bool     `json:"older"`
	Efforts     []string `json:"efforts,omitempty"`
	Speeds      []string `json:"speeds,omitempty"`
	Tier        string   `json:"tier,omitempty"`
	Usage       string   `json:"usage"`
	Billing     string   `json:"billing"`
	// TrainsOnPrompts: the provider trains on what is sent to it. Null when
	// nobody has recorded whether it does.
	TrainsOnPrompts *bool  `json:"trains_on_prompts"`
	HostedIn        string `json:"hosted_in,omitempty"`
	// Enabled is false when the model is off; OffReason says why.
	Enabled   bool   `json:"enabled"`
	OffReason string `json:"off_reason,omitempty"`
	// Test is the last tiny run: ok, failed or untested.
	Test       string        `json:"test"`
	TestReason string        `json:"test_reason,omitempty"`
	TestedAt   string        `json:"tested_at,omitempty"`
	Runners    []RunnerRoute `json:"runners"`
}

// ModelTest is the last tiny run of one model, kept by discovery.
type ModelTest struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
	At     string `json:"at"`
}

// ModelTestsPath is where discovery keeps each model's last tiny run.
func ModelTestsPath(home string) string {
	return filepath.Join(home, ".local", "state", "agentmux", "model-tests.json")
}

// LoadModelTests reads the last tests; a missing or unreadable file is
// none (every model reads untested).
func LoadModelTests(file string) map[string]ModelTest {
	var st struct {
		Models map[string]ModelTest `json:"models"`
	}
	b, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(b, &st) != nil {
		return nil
	}
	return st.Models
}

var modelProviderPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

func validateModels(c Config) error {
	provs := map[string]bool{}
	for _, p := range c.Providers {
		if !modelProviderPattern.MatchString(p.ID) {
			return fmt.Errorf("catalogue: provider %q: id must be lowercase letters, digits, '.', '_' or '-'", p.ID)
		}
		if provs[p.ID] {
			return fmt.Errorf("catalogue: provider %q: duplicate", p.ID)
		}
		provs[p.ID] = true
		switch p.Billing {
		case "", BillingSubscription, BillingPerUse:
		default:
			return fmt.Errorf("catalogue: provider %q: billing must be subscription or per-use", p.ID)
		}
		for field, pats := range map[string][]string{"trains_on_prompts": p.TrainsOnPrompts, "does_not_train": p.DoesNotTrain} {
			for _, pat := range pats {
				if _, err := path.Match(pat, ""); err != nil {
					return fmt.Errorf("catalogue: provider %q: bad %s pattern %q", p.ID, field, pat)
				}
			}
		}
	}
	seen := map[string]bool{}
	for i, m := range c.Models {
		who := fmt.Sprintf("model %d", i+1)
		if m.Provider != "" && m.Model != "" {
			who = fmt.Sprintf("model %q", m.ID())
		}
		if !modelProviderPattern.MatchString(m.Provider) {
			return fmt.Errorf("catalogue: %s: provider is required (lowercase letters, digits, '.', '_' or '-')", who)
		}
		if strings.TrimSpace(m.Model) == "" {
			return fmt.Errorf("catalogue: %s: model is required", who)
		}
		if seen[m.ID()] {
			return fmt.Errorf("catalogue: %s: duplicate", who)
		}
		seen[m.ID()] = true
		switch m.Tier {
		case "", TierEasy, TierHard, TierHardest:
		default:
			return fmt.Errorf("catalogue: %s: tier must be easy, hard or hardest", who)
		}
		if len(m.Runners) == 0 {
			return fmt.Errorf("catalogue: %s: runners is required", who)
		}
		runners := map[string]bool{}
		for _, r := range m.Runners {
			if IconKey(r.Runner) == "" {
				return fmt.Errorf("catalogue: %s: unknown runner %q (want one of %s)", who, r.Runner, strings.Join(Runners(), ", "))
			}
			if runners[r.Runner] {
				return fmt.Errorf("catalogue: %s: runner %s listed twice", who, r.Runner)
			}
			runners[r.Runner] = true
			if strings.TrimSpace(r.Model) == "" && strings.TrimSpace(r.Mode) == "" {
				return fmt.Errorf("catalogue: %s: runner %s needs a model or a mode", who, r.Runner)
			}
			if r.Mode != "" && r.Runner != RunnerAmp {
				return fmt.Errorf("catalogue: %s: mode is only for the amp runner", who)
			}
		}
	}
	return nil
}

// buildModels joins the configured models, the offerings that name a
// model, the per-host reports and the last tests into the catalogue's
// models and providers.
func buildModels(c Config, reports map[string]HostReport, localName string, tests map[string]ModelTest) ([]Model, []ProviderInfo) {
	provCfg := map[string]ProviderConfig{}
	for _, p := range c.Providers {
		provCfg[p.ID] = p
	}
	var models []Model
	index := map[string]int{}
	for _, mc := range c.Models {
		m := modelFrom(mc, provCfg[mc.Provider], reports, localName, tests)
		index[m.ID] = len(models)
		models = append(models, m)
	}
	// Hand-written offerings that name a model join the model they are,
	// as a route that keeps their offering id.
	for _, o := range c.Offerings {
		prov, name := offeringModel(o)
		if prov == "" {
			continue
		}
		id := prov + "/" + name
		route := RunnerRoute{Runner: o.Runner, Icon: IconKey(o.Runner), Launch: ModelLaunch{Runner: o.Runner, Model: o.Model}, OfferingID: o.ID,
			Hosts: availability(o.Hosts, o.Runner, o.Unavailable, reports, localName)}
		if i, ok := index[id]; ok {
			m := &models[i]
			replaced := false
			for j := range m.Runners {
				r := &m.Runners[j]
				if r.Runner != o.Runner {
					continue
				}
				if r.OfferingID == "" {
					r.OfferingID = o.ID
				}
				// The same model on the same runner configured again
				// for other hosts: those hosts join this route.
				for _, a := range route.Hosts {
					known := false
					for _, b := range r.Hosts {
						known = known || b.Host == a.Host
					}
					if !known {
						r.Hosts = append(r.Hosts, a)
					}
				}
				replaced = true
			}
			if !replaced {
				m.Runners = append(m.Runners, route)
			}
			continue
		}
		mc := ModelConfig{Provider: prov, Model: name, Label: o.Label, Family: o.Family, Version: o.Version,
			Efforts: o.Efforts, Speeds: o.Speeds, Tier: o.Tier, Unavailable: o.Unavailable, Hosts: o.Hosts}
		pc, ok := provCfg[prov]
		if !ok {
			// An operator's own offering is theirs to run: it keeps the
			// billing its usage implies, and stays on.
			pc = ProviderConfig{ID: prov, Billing: offeringBilling(o.Usage)}
		}
		on := true
		mc.Enabled = &on
		m := modelFrom(mc, pc, reports, localName, tests)
		m.Runners = []RunnerRoute{route}
		m.Runners[0].Default = true
		index[id] = len(models)
		models = append(models, m)
	}
	markOlder(models)
	sort.SliceStable(models, func(i, j int) bool {
		if models[i].Provider != models[j].Provider {
			return models[i].Provider < models[j].Provider
		}
		return models[i].Model < models[j].Model
	})
	return models, providerInfos(models, provCfg)
}

func modelFrom(mc ModelConfig, pc ProviderConfig, reports map[string]HostReport, localName string, tests map[string]ModelTest) Model {
	m := Model{
		ID: mc.ID(), Provider: mc.Provider, Model: mc.Model, Label: mc.Label, Maker: mc.Maker,
		Family: mc.Family, Version: mc.Version, ReleaseDate: mc.ReleaseDate,
		Efforts: mc.Efforts, Speeds: mc.Speeds, Tier: mc.Tier,
		Usage: pc.Usage, Billing: pc.Billing, HostedIn: pc.HostedIn,
		TrainsOnPrompts: pc.Trains(mc.Model), Test: TestUntested,
	}
	if m.Label == "" {
		m.Label = mc.Model
	}
	if m.Usage == "" {
		m.Usage = mc.Provider
	}
	if m.Billing == "" {
		m.Billing = BillingUnknown
	}
	if t, ok := tests[m.ID]; ok {
		m.TestedAt = t.At
		if t.OK {
			m.Test = TestOK
		} else {
			m.Test, m.TestReason = TestFailed, t.Reason
		}
	}
	m.Enabled, m.OffReason = enabled(mc, m)
	hasDefault := false
	for _, r := range mc.Runners {
		hasDefault = hasDefault || r.Default
	}
	for i, r := range mc.Runners {
		m.Runners = append(m.Runners, RunnerRoute{
			Runner: r.Runner, Icon: IconKey(r.Runner), Default: r.Default || (!hasDefault && i == 0),
			Launch:  ModelLaunch{Runner: r.Runner, Model: r.Model, Mode: r.Mode},
			Efforts: orStrings(r.Efforts, mc.Efforts),
			Hosts:   availability(mc.Hosts, r.Runner, mc.Unavailable, reports, localName),
		})
	}
	return m
}

// enabled decides whether a model is on: an explicit setting wins;
// otherwise a model that bills per use (or whose payer nobody can say) or
// whose provider trains on prompts stays off until turned on. One with no
// record of training is on here, as it was before records told no from
// unknown; `models accept` is what adds such a model turned off.
func enabled(mc ModelConfig, m Model) (bool, string) {
	if mc.Enabled != nil {
		if *mc.Enabled {
			return true, ""
		}
		if m.TrainsOnPrompts == nil {
			return false, "turned off; " + NoTrainingRecord
		}
		return false, "turned off"
	}
	switch {
	case m.Billing == BillingPerUse:
		return false, "bills per use; off until turned on"
	case m.Billing == BillingUnknown:
		return false, "who pays for it is unknown, so it counts as per use; off until turned on"
	case m.TrainsOnPrompts != nil && *m.TrainsOnPrompts:
		return false, "the provider trains on prompts; off until turned on"
	}
	return true, ""
}

// NoTrainingRecord says in words what a nil Trains means.
const NoTrainingRecord = "nobody has recorded whether the provider trains on prompts"

// Trains says whether the provider trains on model's prompts, or nil when
// that isn't recorded.
func (pc ProviderConfig) Trains(model string) *bool {
	yes, no := true, false
	switch {
	case matchesAny(pc.TrainsOnPrompts, model):
		return &yes
	case matchesAny(pc.DoesNotTrain, model):
		return &no
	}
	return nil
}

// matchesAny: "*" is every model, those with a slash in their name too,
// which path.Match leaves out.
func matchesAny(pats []string, model string) bool {
	for _, pat := range pats {
		if ok, _ := path.Match(pat, model); ok || pat == "*" {
			return true
		}
	}
	return false
}

// availability is the per-host result for one runner of a model.
func availability(hosts []string, runner, unavailable string, reports map[string]HostReport, localName string) []HostAvailability {
	if len(hosts) == 0 {
		hosts = []string{"local"}
	}
	out := make([]HostAvailability, 0, len(hosts))
	for _, h := range hosts {
		a := HostAvailability{Host: h, Label: h}
		if h == "local" && localName != "" {
			a.Label = localName
		}
		rep, ok := reports[h]
		switch {
		case unavailable != "":
			a.Reason = unavailable
		case !ok:
			a.Reason = "host was not checked"
		case rep.Err != "":
			a.Reason = rep.Err
		case !rep.Runners[runner]:
			a.Reason = runner + " is not installed"
		default:
			a.Available = true
		}
		if ok && !rep.CheckedAt.IsZero() {
			a.CheckedAt = rep.CheckedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, a)
	}
	return out
}

// offeringModel is the provider and model an offering names, or "" for
// one that names no model (an Amp mode).
func offeringModel(o Offering) (provider, model string) {
	switch o.Runner {
	case RunnerClaudeCode:
		return UsageClaude, o.Model
	case RunnerCodex:
		return UsageChatGPT, o.Model
	case RunnerOpencode, RunnerKilo:
		if p, m, ok := strings.Cut(o.Model, "/"); ok && p != "" && m != "" {
			return p, m
		}
	}
	return "", ""
}

func offeringBilling(usage string) string {
	switch usage {
	case UsageClaude, UsageChatGPT:
		return BillingSubscription
	}
	return BillingUnknown
}

// markOlder sets Older on every model with a newer one of the same line
// from the same provider: release date first, else version.
func markOlder(models []Model) {
	for i := range models {
		for j := range models {
			if i == j || models[i].Provider != models[j].Provider || LineKey(models[i].Model) != LineKey(models[j].Model) {
				continue
			}
			if newerModel(models[j], models[i]) {
				models[i].Older = true
				break
			}
		}
	}
}

func newerModel(a, b Model) bool {
	if a.ReleaseDate != "" && b.ReleaseDate != "" && a.ReleaseDate != b.ReleaseDate {
		return a.ReleaseDate > b.ReleaseDate
	}
	return NewerVersion(a.Model, b.Model)
}

func providerInfos(models []Model, provCfg map[string]ProviderConfig) []ProviderInfo {
	byID := map[string]*ProviderInfo{}
	var order []string
	for _, m := range models {
		p, ok := byID[m.Provider]
		if !ok {
			pc := provCfg[m.Provider]
			no := false
			p = &ProviderInfo{ID: m.Provider, Label: pc.Label, Usage: m.Usage, Billing: m.Billing, HostedIn: pc.HostedIn, TrainsOnPrompts: &no}
			if len(pc.TrainsOnPrompts) > 0 {
				yes := true
				p.TrainsOnPrompts = &yes
			}
			if p.Label == "" {
				p.Label = m.Provider
			}
			byID[m.Provider] = p
			order = append(order, m.Provider)
		}
		if m.TrainsOnPrompts == nil && p.TrainsOnPrompts != nil && !*p.TrainsOnPrompts {
			p.TrainsOnPrompts = nil
		}
		for _, r := range m.Runners {
			if !containsString(p.Runners, r.Runner) {
				p.Runners = append(p.Runners, r.Runner)
			}
		}
	}
	sort.Strings(order)
	out := make([]ProviderInfo, 0, len(order))
	for _, id := range order {
		sort.Strings(byID[id].Runners)
		out = append(out, *byID[id])
	}
	return out
}

func orStrings(a, b []string) []string {
	if len(a) > 0 {
		return a
	}
	return b
}

func containsString(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

var (
	versionRun = regexp.MustCompile(`\d+(?:[.-]\d+)*`)
	dashes     = regexp.MustCompile(`-+`)
)

// LineKey is a model name without its version, so models of one line
// share it: mdl-6.1-sun and mdl-6-sun are both mdl-sun.
func LineKey(model string) string {
	return strings.Trim(dashes.ReplaceAllString(versionRun.ReplaceAllString(model, ""), "-"), "-")
}

// ModelVersion is the first number run of a model name, dotted: 5-6 is
// 5.6.
func ModelVersion(model string) string {
	if i := strings.LastIndex(model, "/"); i >= 0 {
		model = model[i+1:]
	}
	return strings.ReplaceAll(versionRun.FindString(model), "-", ".")
}

// NewerVersion compares the version numbers of two model names.
func NewerVersion(a, b string) bool {
	pa, pb := strings.Split(ModelVersion(a), "."), strings.Split(ModelVersion(b), ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		var x, y int
		fmt.Sscan(pa[i], &x)
		fmt.Sscan(pb[i], &y)
		if x != y {
			return x > y
		}
	}
	return len(pa) > len(pb)
}
