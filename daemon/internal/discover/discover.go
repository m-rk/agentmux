// Package discover finds the models each signed-in runner offers, tests
// each new one with one tiny run, and writes what it found as proposals
// for the catalogue. It never changes the catalogue itself: an operator
// accepts proposals with `agentmux models accept` (see Accept). See
// docs/models-discover.md.
package discover

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/probe"
)

// Proposal kinds.
const (
	KindAdd     = "add"     // a new model, tested, as a ready entry
	KindRetire  = "retire"  // the provider no longer lists an entry's model
	KindRestore = "restore" // an entry marked unavailable is listed again
)

// Proposal is one change for the operator to accept.
type Proposal struct {
	// ID is the catalogue entry it adds or changes; what accept takes.
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Runner string `json:"runner"`
	Model  string `json:"model"`
	// Offering is the entry to add (KindAdd only).
	Offering *catalogue.Offering `json:"offering,omitempty"`
	// Hosts are the offering's configured hosts, which Offering's JSON
	// leaves out (its "hosts" is the live check).
	Hosts []string `json:"hosts,omitempty"`
	// Reason is what an accepted retire writes into the entry's
	// unavailable field, or why the change is proposed.
	Reason string `json:"reason"`
	// Guessed names fields set without a sibling entry to copy them
	// from, so worth a look before accepting.
	Guessed []string `json:"guessed,omitempty"`
	// TrainingUnknown: nobody has recorded whether the provider trains on
	// this new model's prompts, so accepting it adds it turned off.
	TrainingUnknown bool `json:"training_unknown,omitempty"`
}

// Seen is a model found but not proposed, and why.
type Seen struct {
	Runner string `json:"runner"`
	Model  string `json:"model"`
	Why    string `json:"why"`
}

// RunnerVersion is a runner's installed version against the newest
// published one. Outdated runners can hide new models (an old Codex
// lists an old set).
type RunnerVersion struct {
	Runner    string `json:"runner"`
	Installed string `json:"installed,omitempty"`
	Latest    string `json:"latest,omitempty"`
	Outdated  bool   `json:"outdated"`
	Err       string `json:"error,omitempty"`
}

// Report is one discovery run, kept in ReportPath.
type Report struct {
	Version   int             `json:"v"`
	CheckedAt string          `json:"checked_at"`
	Proposals []Proposal      `json:"proposals"`
	Seen      []Seen          `json:"seen,omitempty"`
	Runners   []RunnerVersion `json:"runners,omitempty"`
	// AmpModels are the models Amp lets a mode use. Amp entries are
	// modes, which an operator writes, so new ones are only reported.
	AmpModels []string `json:"amp_models,omitempty"`
	// AmpServed is how many Amp models a connected provider serves;
	// AmpLeftOut how many only Amp itself serves, left out unchecked.
	AmpServed  int `json:"amp_served,omitempty"`
	AmpLeftOut int `json:"amp_left_out,omitempty"`
	// WouldCheck is what a dry run would have run, one line each.
	WouldCheck []string `json:"would_check,omitempty"`
	// ModelProposals are the provider-first batches and retires
	// (AMUX-171).
	ModelProposals []ModelProposal `json:"model_proposals,omitempty"`
	// Payers say who pays for each provider the config gives no billing
	// for, and why discovery thinks so (AMUX-174), one line each.
	Payers []string `json:"payers,omitempty"`
	// Errors are listings that failed, in plain words.
	Errors []string `json:"errors,omitempty"`
}

// ReportPath is where the last report is kept.
func ReportPath(home string) string {
	return filepath.Join(home, ".local", "state", "agentmux", "catalogue-proposals.json")
}

// LoadReport reads the last report; a missing file is an empty report.
func LoadReport(path string) (Report, error) {
	var r Report
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return r, nil
	}
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r)
}

// SaveReport writes the report atomically.
func SaveReport(path string, r Report) error {
	r.Version = 1
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, append(b, '\n'), 0o644)
}

// Due says whether a daily run is due: no report yet, or one older than
// a day.
func Due(path string, now time.Time) bool {
	r, err := LoadReport(path)
	if err != nil {
		return true
	}
	t, err := time.Parse(time.RFC3339, r.CheckedAt)
	return err != nil || now.Sub(t) >= 23*time.Hour
}

// CodexModel is one entry of `codex debug models`.
type CodexModel struct {
	Slug       string   `json:"slug"`
	Display    string   `json:"display_name"`
	Visibility string   `json:"visibility"`
	Speeds     []string `json:"additional_speed_tiers"`
	Efforts    []struct {
		Effort string `json:"effort"`
	} `json:"supported_reasoning_levels"`
}

// ParseCodexModels reads `codex debug models` output.
func ParseCodexModels(b []byte) ([]CodexModel, error) {
	var r struct {
		Models []CodexModel `json:"models"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("codex model list unreadable")
	}
	return r.Models, nil
}

// ParseOpencodeModels reads `opencode models` output: provider/model
// per line.
func ParseOpencodeModels(b []byte) []string {
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.Count(l, "/") >= 1 && !strings.ContainsAny(l, " \t") {
			out = append(out, l)
		}
	}
	return out
}

// AmpModelInfo is one model `amp plugins show-agent-options --json` lists.
type AmpModelInfo struct {
	ID      string
	Efforts []string
}

// ParseAmpModelInfo reads each model's id and the efforts Amp takes for it.
func ParseAmpModelInfo(b []byte) ([]AmpModelInfo, error) {
	var r struct {
		Models []struct {
			ID           string `json:"id"`
			Capabilities struct {
				Efforts []string `json:"efforts"`
			} `json:"capabilities"`
		} `json:"models"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("amp model list unreadable")
	}
	var out []AmpModelInfo
	for _, m := range r.Models {
		if m.ID != "" {
			out = append(out, AmpModelInfo{ID: m.ID, Efforts: m.Capabilities.Efforts})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ParseAmpModels reads `amp plugins show-agent-options --json`.
func ParseAmpModels(b []byte) ([]string, error) {
	var r struct {
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("amp model list unreadable")
	}
	out := make([]string, 0, len(r.Models))
	for _, m := range r.Models {
		if m.ID != "" {
			out = append(out, m.ID)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Env is how discovery reaches the runners; fakes in tests.
type Env struct {
	// Installed says whether a runner is installed.
	Installed func(runner string) bool
	// Output runs a runner's listing command and returns its stdout.
	Output func(ctx context.Context, runner string, args ...string) ([]byte, error)
	// Try is one tiny run (probe.Exec): the only thing that uses a
	// model, once per new model and once per Claude family.
	Try probe.TryFunc
	// Versions reports installed and newest versions; nil skips it.
	Versions func(ctx context.Context, runner string) RunnerVersion
	Now      func() time.Time
}

// Run does one discovery against cfg. prev is the last report, for
// Amp's list of models already reported.
func Run(ctx context.Context, env Env, cfg catalogue.Config, prev Report) Report {
	rep := Report{CheckedAt: env.Now().UTC().Format(time.RFC3339), Proposals: []Proposal{}}
	ids := map[string]bool{}
	for _, o := range cfg.Offerings {
		ids[o.ID] = true
	}
	add := func(p Proposal) {
		if p.Kind == KindAdd {
			p.ID = uniqueID(p.ID, ids)
			p.Offering.ID = p.ID
			p.Hosts = p.Offering.Hosts
			ids[p.ID] = true
			if prov, name := offeringModelID(*p.Offering); comesInOff(cfg, nil, prov, name) {
				p.TrainingUnknown = true
				p.Reason += "; comes in off: " + catalogue.NoTrainingRecord
			}
		}
		rep.Proposals = append(rep.Proposals, p)
	}
	for _, r := range []string{catalogue.RunnerClaudeCode, catalogue.RunnerCodex, catalogue.RunnerOpencode, catalogue.RunnerAmp} {
		if !env.Installed(r) {
			continue
		}
		if env.Versions != nil {
			rep.Runners = append(rep.Runners, env.Versions(ctx, r))
		}
		switch r {
		case catalogue.RunnerClaudeCode:
			discoverClaude(ctx, env, cfg, &rep, add)
		case catalogue.RunnerCodex:
			discoverCodex(ctx, env, cfg, &rep, add)
		case catalogue.RunnerOpencode:
			discoverOpencode(ctx, env, cfg, &rep, add)
		case catalogue.RunnerAmp:
			discoverAmp(ctx, env, &rep, prev)
		}
	}
	return rep
}

// claudeModelPattern reads a Claude family's alias from a model id
// shaped claude-<family>-<major>-<minor>.
var claudeModelPattern = regexp.MustCompile(`^claude-([a-z]+)-\d`)

func discoverClaude(ctx context.Context, env Env, cfg catalogue.Config, rep *Report, add func(Proposal)) {
	newest := map[string]string{} // family alias -> newest model offered
	have := map[string]bool{}
	for _, o := range cfg.Offerings {
		if o.Runner != catalogue.RunnerClaudeCode {
			continue
		}
		have[o.Model] = true
		if m := claudeModelPattern.FindStringSubmatch(o.Model); m != nil {
			if cur := newest[m[1]]; cur == "" || newer(o.Model, cur) {
				newest[m[1]] = o.Model
			}
		}
	}
	for _, alias := range sortedKeys(newest) {
		found := map[string]bool{}
		// The alias names the newest model this Claude Code knows; the
		// run that resolves it is also its test.
		a := env.Try(ctx, probe.Target{Provider: catalogue.UsageClaude, Runner: catalogue.RunnerClaudeCode, Model: alias})
		model := ""
		for _, m := range a.Models {
			if strings.HasPrefix(m, "claude-"+alias+"-") && claudeModelPattern.MatchString(m) {
				model = m
			}
		}
		switch {
		case model == "" && a.Err != nil:
			rep.Errors = append(rep.Errors, "claude-code: the "+alias+" run failed: "+failWords(a.Err))
		case model == "":
			rep.Errors = append(rep.Errors, "claude-code: the "+alias+" run did not say its model")
		case a.Err == nil:
			found[model] = true
		}
		// A model can work before the alias moves to it, so the next
		// versions are tried by name: one tiny run each, which a model
		// that doesn't exist refuses without using anything.
		base := newest[alias]
		if model != "" && newer(model, base) {
			base = model
		}
		for i := 0; i < maxClaudeSteps; i++ {
			next := ""
			for _, c := range nextClaudeModels(base) {
				if found[c] || have[c] {
					next = c
					break
				}
				t := env.Try(ctx, probe.Target{Provider: catalogue.UsageClaude, Runner: catalogue.RunnerClaudeCode, Model: c})
				if t.Err == nil && contains(t.Models, c) {
					found[c], next = true, c
					break
				}
			}
			if next == "" {
				break
			}
			base = next
		}
		for _, m := range sortedKeys(found) {
			if have[m] {
				continue
			}
			if !newer(m, newest[alias]) {
				rep.Seen = append(rep.Seen, Seen{Runner: catalogue.RunnerClaudeCode, Model: m, Why: "older than " + newest[alias] + " in the catalogue"})
				continue
			}
			tpl, guessed := template(cfg, catalogue.RunnerClaudeCode, m, "")
			o := newOffering(tpl, catalogue.RunnerClaudeCode, m, m)
			o.Label = claudeLabel(alias, o.Version)
			o.Family = "claude-" + alias
			add(Proposal{ID: o.ID, Kind: KindAdd, Runner: o.Runner, Model: m, Offering: &o, Reason: "a test run of " + m + " answered", Guessed: guessed})
		}
	}
}

// maxClaudeSteps bounds how many versions past the newest entry one run
// looks for.
const maxClaudeSteps = 3

// nextClaudeModels are the ids a family's next version would have, after
// claude-<family>-<major>-<minor>: the next minor, then the next major.
func nextClaudeModels(model string) []string {
	m := regexp.MustCompile(`^(claude-[a-z]+)-(\d+)(?:-(\d+))?$`).FindStringSubmatch(model)
	if m == nil {
		return nil
	}
	var major, minor int
	fmt.Sscan(m[2], &major)
	if m[3] != "" {
		fmt.Sscan(m[3], &minor)
	}
	return []string{fmt.Sprintf("%s-%d-%d", m[1], major, minor+1), fmt.Sprintf("%s-%d", m[1], major+1)}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func discoverCodex(ctx context.Context, env Env, cfg catalogue.Config, rep *Report, add func(Proposal)) {
	out, err := env.Output(ctx, catalogue.RunnerCodex, "debug", "models")
	if err != nil {
		rep.Errors = append(rep.Errors, "codex: listing models failed")
		return
	}
	models, err := ParseCodexModels(out)
	if err != nil || len(models) == 0 {
		rep.Errors = append(rep.Errors, "codex: the model list was empty or unreadable")
		return
	}
	listed := map[string]bool{}
	for _, m := range models {
		listed[m.Slug] = true
	}
	have := map[string]bool{}
	for _, o := range cfg.Offerings {
		if o.Runner == catalogue.RunnerCodex {
			have[o.Model] = true
		}
	}
	retireOrRestore(cfg, catalogue.RunnerCodex, func(model string) (bool, bool) { return listed[model], true }, add)
	for _, m := range models {
		if m.Visibility != "list" || have[m.Slug] {
			continue
		}
		tpl, guessed := template(cfg, catalogue.RunnerCodex, m.Slug, "")
		if baseKey(tpl.Model) == baseKey(m.Slug) && !newer(m.Slug, tpl.Model) {
			rep.Seen = append(rep.Seen, Seen{Runner: catalogue.RunnerCodex, Model: m.Slug, Why: "older than " + tpl.Model + " in the catalogue"})
			continue
		}
		o := newOffering(tpl, catalogue.RunnerCodex, m.Slug, "codex-"+m.Slug)
		if m.Display != "" {
			o.Label = m.Display
		}
		var efforts []string
		for _, e := range m.Efforts {
			efforts = append(efforts, e.Effort)
		}
		o.Efforts = narrow(tpl.Efforts, efforts)
		o.Speeds = narrow(tpl.Speeds, append([]string{"standard"}, m.Speeds...))
		if len(o.Speeds) == 1 {
			o.Speeds = nil
		}
		t := probe.Target{Provider: catalogue.UsageChatGPT, Runner: catalogue.RunnerCodex, Model: m.Slug}
		if len(o.Efforts) > 0 {
			t.Effort = o.Efforts[0]
		}
		if a := env.Try(ctx, t); a.Err != nil {
			rep.Seen = append(rep.Seen, Seen{Runner: catalogue.RunnerCodex, Model: m.Slug, Why: "its test run failed: " + failWords(a.Err)})
			continue
		}
		add(Proposal{ID: o.ID, Kind: KindAdd, Runner: o.Runner, Model: m.Slug, Offering: &o, Reason: "codex lists it", Guessed: guessed})
	}
}

func discoverOpencode(ctx context.Context, env Env, cfg catalogue.Config, rep *Report, add func(Proposal)) {
	out, err := env.Output(ctx, catalogue.RunnerOpencode, "models")
	if err != nil {
		rep.Errors = append(rep.Errors, "opencode: listing models failed")
		return
	}
	models := ParseOpencodeModels(out)
	listed := map[string]bool{}
	providers := map[string]bool{}
	for _, m := range models {
		listed[m] = true
		providers[provider(m)] = true
	}
	have := map[string]bool{}
	for _, o := range cfg.Offerings {
		if o.Runner == catalogue.RunnerOpencode {
			have[o.Model] = true
		}
	}
	// Only providers this user's opencode lists are judged: a provider
	// defined in an instance's own config is not in the list at all.
	retireOrRestore(cfg, catalogue.RunnerOpencode, func(model string) (bool, bool) {
		return listed[model], providers[provider(model)]
	}, add)
	for _, m := range models {
		if have[m] {
			continue
		}
		tpl, guessed := template(cfg, catalogue.RunnerOpencode, m, provider(m))
		if tpl.ID == "" {
			// An opencode entry needs an instance that carries the
			// provider; with none in the catalogue it can't be offered.
			continue
		}
		if baseKey(tpl.Model) == baseKey(m) && !newer(m, tpl.Model) {
			rep.Seen = append(rep.Seen, Seen{Runner: catalogue.RunnerOpencode, Model: m, Why: "older than " + tpl.Model + " in the catalogue"})
			continue
		}
		o := newOffering(tpl, catalogue.RunnerOpencode, m, "opencode-"+m)
		o.Label = m[strings.Index(m, "/")+1:] + " (" + provider(m) + ")"
		o.Instances = tpl.Instances
		var inst string
		if len(o.Instances) > 0 {
			inst = o.Instances[0]
		}
		if a := env.Try(ctx, probe.Target{Provider: provider(m), Runner: catalogue.RunnerOpencode, Model: m, Instance: inst}); a.Err != nil {
			rep.Seen = append(rep.Seen, Seen{Runner: catalogue.RunnerOpencode, Model: m, Why: "its test run failed: " + failWords(a.Err)})
			continue
		}
		add(Proposal{ID: o.ID, Kind: KindAdd, Runner: o.Runner, Model: m, Offering: &o, Reason: "opencode lists it", Guessed: guessed})
	}
	unoffered := map[string]int{}
	for _, m := range models {
		if !have[m] {
			if tpl, _ := template(cfg, catalogue.RunnerOpencode, m, provider(m)); tpl.ID == "" {
				unoffered[provider(m)]++
			}
		}
	}
	for _, p := range sortedKeys(unoffered) {
		rep.Seen = append(rep.Seen, Seen{Runner: catalogue.RunnerOpencode, Model: p + "/*", Why: fmt.Sprintf("%d models; no catalogue entry has an instance for this provider", unoffered[p])})
	}
}

func discoverAmp(ctx context.Context, env Env, rep *Report, prev Report) {
	out, err := env.Output(ctx, catalogue.RunnerAmp, "plugins", "show-agent-options", "--json")
	if err != nil {
		rep.Errors = append(rep.Errors, "amp: listing models failed")
		return
	}
	models, err := ParseAmpModels(out)
	if err != nil {
		rep.Errors = append(rep.Errors, err.Error())
		return
	}
	rep.AmpModels = models
	if prev.AmpModels == nil {
		return // the first run sets the baseline
	}
	known := map[string]bool{}
	for _, m := range prev.AmpModels {
		known[m] = true
	}
	for _, m := range models {
		if !known[m] {
			rep.Seen = append(rep.Seen, Seen{Runner: catalogue.RunnerAmp, Model: m, Why: "new for Amp modes; an Amp entry is a mode, so write one to offer it"})
		}
	}
}

// retireOrRestore proposes marking entries whose model the provider no
// longer lists, and clearing the mark when it lists one again. judged
// false means the listing can't speak for that model.
func retireOrRestore(cfg catalogue.Config, runner string, listed func(model string) (in, judged bool), add func(Proposal)) {
	for _, o := range cfg.Offerings {
		if o.Runner != runner {
			continue
		}
		in, judged := listed(o.Model)
		switch {
		case !judged:
		case !in && o.Unavailable == "":
			add(Proposal{ID: o.ID, Kind: KindRetire, Runner: runner, Model: o.Model, Reason: runner + " no longer lists " + o.Model})
		case in && o.Unavailable != "":
			add(Proposal{ID: o.ID, Kind: KindRestore, Runner: runner, Model: o.Model, Reason: runner + " lists " + o.Model + " again"})
		}
	}
}

func baseKey(model string) string { return catalogue.LineKey(model) }

func version(model string) string { return catalogue.ModelVersion(model) }

func provider(model string) string {
	p, _, _ := strings.Cut(model, "/")
	return p
}

// template is the existing entry a new model copies its settings from:
// the same runner (and opencode provider) and the same model line, else
// the same runner. guessed names what had no same-line entry to copy.
func template(cfg catalogue.Config, runner, model, prov string) (catalogue.Offering, []string) {
	var line, any catalogue.Offering
	for _, o := range cfg.Offerings {
		if o.Runner != runner || (prov != "" && provider(o.Model) != prov) {
			continue
		}
		if any.ID == "" {
			any = o
		}
		if baseKey(o.Model) == baseKey(model) && (line.ID == "" || newer(o.Model, line.Model)) {
			line = o
		}
	}
	if line.ID != "" {
		return line, nil
	}
	if any.ID == "" {
		return any, []string{"tier", "hosts", "efforts"}
	}
	return any, []string{"tier"}
}

func newer(a, b string) bool { return catalogue.NewerVersion(a, b) }

func newOffering(tpl catalogue.Offering, runner, model, id string) catalogue.Offering {
	o := catalogue.Offering{
		ID:      sanitizeID(id),
		Runner:  runner,
		Model:   model,
		Label:   model,
		Version: version(model),
		Family:  tpl.Family,
		Efforts: tpl.Efforts,
		Speeds:  tpl.Speeds,
		Usage:   tpl.Usage,
		Tier:    tpl.Tier,
		Hosts:   tpl.Hosts,
	}
	if baseKey(tpl.Model) != baseKey(model) {
		o.Family = ""
	}
	if o.Usage == "" {
		o.Usage = defaultUsage[runner]
	}
	if o.Tier == "" {
		o.Tier = catalogue.TierHard
	}
	if len(o.Hosts) == 0 {
		o.Hosts = []string{"local"}
	}
	return o
}

var defaultUsage = map[string]string{
	catalogue.RunnerClaudeCode: catalogue.UsageClaude,
	catalogue.RunnerCodex:      catalogue.UsageChatGPT,
	catalogue.RunnerOpencode:   catalogue.UsageProvider,
}

func claudeLabel(alias, ver string) string {
	l := strings.ToUpper(alias[:1]) + alias[1:]
	if ver != "" {
		l += " " + ver
	}
	return l
}

// narrow keeps the provider's values the template also uses, so a new
// entry offers what its siblings do; with no template values, all the
// provider's.
func narrow(tpl, provider []string) []string {
	if len(tpl) == 0 {
		return provider
	}
	ok := map[string]bool{}
	for _, v := range provider {
		ok[v] = true
	}
	var out []string
	for _, v := range tpl {
		if ok[v] {
			out = append(out, v)
		}
	}
	return out
}

var idBad = regexp.MustCompile(`[^a-z0-9._-]+`)

func sanitizeID(s string) string {
	s = idBad.ReplaceAllString(strings.ToLower(strings.ReplaceAll(s, "/", "-")), "-")
	s = strings.ReplaceAll(s, ".", "-")
	return strings.Trim(s, "-._")
}

func uniqueID(id string, taken map[string]bool) string {
	if !taken[id] {
		return id
	}
	for i := 2; ; i++ {
		if c := fmt.Sprintf("%s-%d", id, i); !taken[c] {
			return c
		}
	}
}

func failWords(f *probe.Failure) string {
	if f.Kind != "" && f.Kind != catalogue.ErrKindOther {
		return f.Kind
	}
	return "no OK reply"
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func writeAtomic(path string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
