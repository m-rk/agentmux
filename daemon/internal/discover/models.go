package discover

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/ampproviders"
	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/probe"
)

// Provider-first discovery (AMUX-171): every model every signed-in
// provider lists, whichever runner reaches it, proposed one batch per
// provider. A provider is whoever bills the use; Amp is only a runner,
// and a model is offered on Amp only when a provider the user connected
// to Amp serves it (AMUX-172). Amp's own models are never offered or
// checked, and finding out spends no Amp credits.

// KindModels is a batch of new models, and the provider entry they need,
// for one provider. Accepting it adds them all.
const (
	KindModels      = "models"
	KindRetireModel = "retire-model"
)

// ModelProposal is one provider's batch, or one model to mark unavailable.
type ModelProposal struct {
	// ID is "models:<provider>" for a batch, or a model id
	// (provider/model) for a retire. Each model in a batch can also be
	// accepted alone by its own id.
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Provider string `json:"provider"`
	// ProviderEntry is the provider entry to add with the batch, when the
	// config has none; Guessed says its billing was inferred.
	ProviderEntry *catalogue.ProviderConfig `json:"provider_entry,omitempty"`
	Guessed       string                    `json:"guessed,omitempty"`
	// Models are new models, or known ones with a runner to add.
	Models []catalogue.ModelConfig `json:"models,omitempty"`
	// TrainingUnknown are the ids in Models whose training nobody has
	// recorded, so accepting them adds them turned off. It is beside the
	// models, not in them: callers tell proposals apart by a model's JSON.
	TrainingUnknown []string `json:"training_unknown,omitempty"`
	Reason          string   `json:"reason"`
}

// found is one model as one runner lists it.
type found struct {
	cfg     catalogue.ModelConfig // provider, model, metadata, one route
	perUse  bool                  // the listing says it costs per use
	tested  bool                  // the listing run itself was its test
	testErr *probe.Failure
}

// Amp connection types (amp config model-providers) and the provider
// each bills. A connection type not here is an outside provider whose
// billing nobody can say.
var ampConnections = map[string]struct{ provider, billing string }{
	"model_provider_claude_sub":   {catalogue.UsageClaude, catalogue.BillingSubscription},
	"model_provider_chatgpt":      {catalogue.UsageChatGPT, catalogue.BillingSubscription},
	"model_provider_opencode_go":  {"opencode-go", catalogue.BillingSubscription},
	"model_provider_ollama_cloud": {"ollama-cloud", ""},
	"model_provider_zai":          {"zai", ""},
}

// AmpRoute is the connection that answered one Amp model's check.
type AmpRoute struct {
	Connection string `json:"connection"`
	At         string `json:"at"`
}

// TestState is what discovery keeps between runs in
// catalogue.ModelTestsPath: each model's last test, each Amp model's
// route, and which providers finished their first full pass.
type TestState struct {
	Models map[string]catalogue.ModelTest `json:"models"`
	// Routes is each route's own last test, by RouteKey (AMUX-175): a
	// model is offered on the runners whose test passed, so one runner's
	// failure never hides it on another. Models is their summary.
	Routes    map[string]catalogue.ModelTest `json:"routes,omitempty"`
	AmpRoutes map[string]AmpRoute            `json:"amp_routes,omitempty"`
	// FirstPass is when each provider's first full pass on one runner
	// finished, by "<provider> <runner>".
	FirstPass map[string]string `json:"first_pass,omitempty"`
	// OutOfUsage is the day (YYYY-MM-DD) a provider last answered out of
	// usage; it is not tested again that day.
	OutOfUsage map[string]string `json:"out_of_usage,omitempty"`
	// SignIn is each refused sign-in the last search found, by
	// "<provider> <runner>", in the runner's own words cleaned of anything
	// private (AMUX-174), so a dry run can name it. A later pass there
	// clears it.
	SignIn map[string]SignInFailure `json:"sign_in,omitempty"`
}

// SignInFailure is one refused sign-in: what the runner said (or, when it
// said nothing usable, what fixes it) and when.
type SignInFailure struct {
	Words string `json:"words"`
	At    string `json:"at"`
}

// LoadTestState reads the state; a missing or unreadable file is empty.
func LoadTestState(path string) TestState {
	var st TestState
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &st)
		if st.OutOfUsage == nil {
			// The name it was saved under before.
			var old struct {
				OutOfFuel map[string]string `json:"out_of_fuel"`
			}
			_ = json.Unmarshal(b, &old)
			st.OutOfUsage = old.OutOfFuel
		}
	}
	if st.Models == nil {
		st.Models = map[string]catalogue.ModelTest{}
	}
	if st.Routes == nil {
		st.Routes = map[string]catalogue.ModelTest{}
	}
	if st.AmpRoutes == nil {
		st.AmpRoutes = map[string]AmpRoute{}
	}
	if st.FirstPass == nil {
		st.FirstPass = map[string]string{}
	}
	if st.OutOfUsage == nil {
		st.OutOfUsage = map[string]string{}
	}
	if st.SignIn == nil {
		st.SignIn = map[string]SignInFailure{}
	}
	return st
}

// SaveTestState writes the state atomically.
func SaveTestState(path string, st TestState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, append(b, '\n'), 0o644)
}

// RouteKey is a route's key in TestState.Routes.
func RouteKey(id, runner string) string { return id + " " + runner }

// DailyTests is how many new or failed routes of one provider on one
// runner are tested a day after their first pass.
const DailyTests = 5

// ModelEnv is what provider-first discovery needs beyond Env.
type ModelEnv struct {
	Env
	// AmpCheck runs one tiny check of an Amp model and says which
	// connection served it ("" or an unconnected type: Amp itself). It
	// is only called for a model a connected provider serves.
	AmpCheck func(ctx context.Context, t probe.Target) (connection string, fail *probe.Failure)
	// Pause spaces test runs out; nil is no pause.
	Pause func(ctx context.Context)
	// Health is the hourly probe's rows, to skip a provider out of usage.
	Health []catalogue.ProviderHealth
}

// RunModels lists every model, tests what the rules allow, and returns
// one proposal per provider plus retires. st is updated in place.
func RunModels(ctx context.Context, env ModelEnv, cfg catalogue.Config, st *TestState, rep *Report) []ModelProposal {
	today := env.Now().UTC().Format("2006-01-02")
	now := env.Now().UTC().Format(time.RFC3339)
	var all []found
	judged := map[string]bool{}   // providers whose full list was read
	var signIns map[string]string // provider -> how OpenCode signs in to it
	if env.Installed(catalogue.RunnerClaudeCode) {
		all = append(all, claudeModels(ctx, env.Env, cfg, rep)...)
	}
	if env.Installed(catalogue.RunnerCodex) {
		f, ok := codexModels(ctx, env.Env, rep)
		all = append(all, f...)
		judged[catalogue.UsageChatGPT] = ok
	}
	if env.Installed(catalogue.RunnerOpencode) {
		f, provs := opencodeModels(ctx, env.Env, rep)
		all = append(all, f...)
		for p := range provs {
			judged[p] = true
		}
		signIns = opencodeSignIns(ctx, env.Env, f)
	}
	var conns []ampproviders.Connection
	if env.Installed(catalogue.RunnerAmp) {
		var f []found
		f, conns = ampModels(ctx, env, cfg, all, rep)
		all = append(all, f...)
	}

	merged := mergeFound(all)
	billing := providerBilling(cfg, merged, signIns)
	for _, p := range sortedKeys(billing) {
		if b := billing[p]; b.why != "" && !providerConfigured(cfg, p) {
			who := b.billing
			if who == "" {
				who = "unknown"
			}
			rep.Payers = append(rep.Payers, fmt.Sprintf("%s: %s (%s)", p, who, b.why))
		}
	}
	have := map[string]catalogue.ModelConfig{}
	for _, m := range cfg.Models {
		have[m.ID()] = m
	}
	for _, o := range cfg.Offerings {
		if p, n := offeringModelID(o); p != "" {
			id := p + "/" + n
			if _, ok := have[id]; !ok {
				have[id] = catalogue.ModelConfig{Provider: p, Model: n, Runners: []catalogue.ModelRoute{{Runner: o.Runner, Model: o.Model}}}
			}
		}
	}

	// Tests: listing runs (Claude) already count; then each subscription
	// provider's models, one at a time.
	for _, f := range merged {
		if f.tested {
			st.Routes[RouteKey(f.cfg.ID(), f.cfg.Runners[0].Runner)] = testOf(f.testErr, now)
		}
		migrateTest(st, f)
	}
	forgetSignInFailures(st)
	refused := testModels(ctx, env, merged, billing, signIns, conns, st, today, now, rep)
	for _, f := range merged {
		summarize(st, f)
	}

	byProvider := map[string]*ModelProposal{}
	add := func(p string) *ModelProposal {
		if mp := byProvider[p]; mp != nil {
			return mp
		}
		mp := &ModelProposal{ID: "models:" + p, Kind: KindModels, Provider: p}
		if !providerConfigured(cfg, p) {
			b := billing[p]
			mp.ProviderEntry = &catalogue.ProviderConfig{ID: p, Billing: b.billing}
			mp.Guessed = b.why
		}
		byProvider[p] = mp
		return mp
	}
	for _, f := range merged {
		id := f.cfg.ID()
		cur, known := have[id]
		if billing[f.cfg.Provider].billing == catalogue.BillingSubscription {
			// Only the routes whose own test passed (or that the config
			// already has) are offered.
			var keep []catalogue.ModelRoute
			var failed []string
			for _, r := range f.cfg.Runners {
				t, ok := st.Routes[RouteKey(id, r.Runner)]
				switch {
				case ok && t.OK, known && hasRoute(cur, r.Runner):
					keep = append(keep, r)
				case ok:
					failed = append(failed, r.Runner+": "+t.Reason)
				}
			}
			for _, fl := range failed {
				runner, why, _ := strings.Cut(fl, ": ")
				rep.Seen = append(rep.Seen, Seen{Runner: runner, Model: id, Why: "its test run failed: " + why})
			}
			if len(keep) == 0 {
				continue // failed everywhere, or waits for a test
			}
			f.cfg.Runners = keep
		}
		var extra []catalogue.ModelRoute
		for _, r := range f.cfg.Runners {
			if !known || !hasRoute(cur, r.Runner) {
				extra = append(extra, r)
			}
		}
		switch {
		case len(extra) == 0:
		case !modelConfigured(cfg, id):
			// New, or known only from a hand-written offering: the whole
			// model, with every runner found (the offering joins it).
			add(f.cfg.Provider).Models = append(add(f.cfg.Provider).Models, f.cfg)
		default:
			// A configured model gains the runners it did not have.
			c := catalogue.ModelConfig{Provider: cur.Provider, Model: cur.Model, Runners: extra}
			add(f.cfg.Provider).Models = append(add(f.cfg.Provider).Models, c)
		}
	}
	var out []ModelProposal
	for _, p := range sortedKeys(byProvider) {
		mp := byProvider[p]
		if len(mp.Models) == 0 {
			continue
		}
		mp.Reason = fmt.Sprintf("%d model(s) from %s", len(mp.Models), p)
		for _, m := range mp.Models {
			if comesInOff(cfg, mp.ProviderEntry, m.Provider, m.Model) {
				mp.TrainingUnknown = append(mp.TrainingUnknown, m.ID())
			}
		}
		if n := len(mp.TrainingUnknown); n > 0 {
			mp.Reason += fmt.Sprintf("; %d come(s) in off: %s", n, catalogue.NoTrainingRecord)
		}
		if refused[p] != "" {
			mp.Reason += "; more wait for a test until its sign-in on " + refused[p] + " is fixed"
		}
		out = append(out, *mp)
	}
	// A configured model its provider no longer lists is marked, not
	// deleted; only providers whose whole list was read are judged.
	listed := map[string]bool{}
	for _, f := range merged {
		listed[f.cfg.ID()] = true
	}
	for _, m := range cfg.Models {
		// A refused sign-in can shorten what a runner lists, so it is
		// never grounds for a removal (AMUX-174).
		if judged[m.Provider] && refused[m.Provider] == "" && !listed[m.ID()] && m.Unavailable == "" {
			out = append(out, ModelProposal{ID: m.ID(), Kind: KindRetireModel, Provider: m.Provider,
				Reason: m.Provider + " no longer lists " + m.Model})
		}
	}
	return out
}

func testOf(f *probe.Failure, now string) catalogue.ModelTest {
	if f == nil {
		return catalogue.ModelTest{OK: true, At: now}
	}
	// The provider's own reason when there is one (AMUX-175): what the
	// runner said (AMUX-174), else the check's words, cleaned of anything
	// that could identify the account.
	why := SaidReason(f.Said)
	if why == "" {
		why = CleanReason(f.Words)
	}
	if why == "" {
		why = failWords(f)
	}
	return catalogue.ModelTest{OK: false, Reason: why, At: now}
}

// testModels runs the tiny tests the rules allow, one per route
// (AMUX-175). Only subscription providers are tested: a per-use or
// unknown one would be billed. A provider's first pass on a runner tests
// every route there in one go; afterwards only new and failed ones,
// DailyTests a day. A provider that answers out of usage, or whose hourly
// probe last did, is left for the day. A runner whose sign-in fails is
// left for that provider until the next search, so one expired key costs
// one test, not one per model. It returns, for each provider whose
// sign-in was refused, the runners that refused it.
func testModels(ctx context.Context, env ModelEnv, merged []found, billing map[string]billingGuess, signIns map[string]string, conns []ampproviders.Connection, st *TestState, today, now string, rep *Report) map[string]string {
	refused := map[string]string{}
	ampStopped := false
	quotaDown := map[string]bool{}
	for _, h := range env.Health {
		if h.Status == catalogue.HealthDown && h.ErrorKind == catalogue.ErrKindQuota {
			quotaDown[h.Provider] = true
		}
	}
	byProv := map[string][]found{}
	for _, f := range merged {
		byProv[f.cfg.Provider] = append(byProv[f.cfg.Provider], f)
	}
	for _, p := range sortedKeys(byProv) {
		if billing[p].billing != catalogue.BillingSubscription {
			continue
		}
		if quotaDown[p] || st.OutOfUsage[p] == today {
			rep.Errors = append(rep.Errors, p+": out of usage; its models are tested another day")
			continue
		}
		budget := map[string]int{}
		unfinished := map[string]bool{}
		signInFailed := map[string]bool{}
	provider:
		for _, f := range byProv[p] {
			id := f.cfg.ID()
			for _, r := range f.cfg.Runners {
				t, ok := testTarget(f, r)
				if !ok {
					continue
				}
				key := RouteKey(id, r.Runner)
				if prev, ok := st.Routes[key]; ok && prev.OK {
					continue
				}
				first := st.FirstPass[p+" "+r.Runner] == ""
				if signInFailed[r.Runner] || (r.Runner == catalogue.RunnerAmp && (ampStopped || env.AmpCheck == nil)) ||
					(!first && budget[r.Runner] >= DailyTests) {
					unfinished[r.Runner] = true
					continue
				}
				if env.Pause != nil {
					env.Pause(ctx)
				}
				var a probe.Attempt
				if r.Runner == catalogue.RunnerAmp {
					conn, fail := env.AmpCheck(ctx, t)
					a.Err = fail
					// A check answered by Amp itself, against what its
					// connections say, stops Amp checks for this run.
					if (fail == nil || conn != "") && !ampproviders.IsConnected(conns, conn) {
						ampStopped = true
						unfinished[r.Runner] = true
						rep.Errors = append(rep.Errors, "amp: a check of "+t.Model+" was served by Amp itself, not a connected provider; Amp checks stopped for this run")
						continue
					}
					if fail == nil {
						st.AmpRoutes[t.Model] = AmpRoute{Connection: conn, At: now}
					}
				} else {
					a = env.Try(ctx, t)
				}
				budget[r.Runner]++
				if a.Err != nil && a.Err.Kind == catalogue.ErrKindQuota {
					st.OutOfUsage[p] = today
					rep.Errors = append(rep.Errors, p+": out of usage during tests; the rest wait for another day")
					for _, rr := range f.cfg.Runners {
						unfinished[rr.Runner] = true
					}
					for _, ff := range byProv[p] {
						for _, rr := range ff.cfg.Runners {
							unfinished[rr.Runner] = true
						}
					}
					break provider
				}
				if a.Err != nil && a.Err.Kind == catalogue.ErrKindAuth && r.Runner != catalogue.RunnerAmp {
					signInFailed[r.Runner] = true
					words := signInWords(a.Err, r.Runner, signIns[p])
					st.SignIn[p+" "+r.Runner] = SignInFailure{Words: words, At: now}
					refused[p] = joinRunner(refused[p], r.Runner)
					rep.Errors = append(rep.Errors, fmt.Sprintf("%s on %s: sign-in failed: %s. Its tests there wait for the next search.", p, r.Runner, words))
					unfinished[r.Runner] = true
					continue // a sign-in failure says nothing about the model
				}
				if a.Err == nil {
					delete(st.SignIn, p+" "+r.Runner)
				}
				st.Routes[key] = testOf(a.Err, now)
			}
		}
		runners := map[string]bool{}
		for _, f := range byProv[p] {
			for _, r := range f.cfg.Runners {
				if _, ok := testTarget(f, r); ok {
					runners[r.Runner] = true
				}
			}
		}
		for r := range runners {
			if !unfinished[r] && st.FirstPass[p+" "+r] == "" {
				st.FirstPass[p+" "+r] = now
			}
		}
	}
	return refused
}

func joinRunner(have, runner string) string {
	if have == "" {
		return runner
	}
	return have + ", " + runner
}

// forgetSignInFailures drops route failures saved as a refused sign-in
// before AMUX-175 stopped saving them: a sign-in says nothing about a
// model, so those routes are tested again rather than kept out.
func forgetSignInFailures(st *TestState) {
	for k, t := range st.Routes {
		if !t.OK && (t.Reason == catalogue.ErrKindAuth || t.Reason == authWords) {
			delete(st.Routes, k)
		}
	}
}

// authWords is probe.Classify's phrase for a refused sign-in.
var authWords = func() string {
	if f := probe.Classify("401"); f != nil && f.Kind == catalogue.ErrKindAuth {
		return f.Words
	}
	return ""
}()

// signInWords says why a runner's sign-in was refused and what fixes it,
// in the runner's own words when it gave any (OpenCode's say whether to
// replace a key or sign in again), cleaned of anything private; else
// what fixes it for that kind of sign-in.
func signInWords(f *probe.Failure, runner, kind string) string {
	if s := SaidReason(f.Said); s != "" {
		return s
	}
	switch {
	case runner == catalogue.RunnerOpencode && kind == signInAPIKey:
		return "its API key was refused; replace the key (opencode auth login)"
	case runner == catalogue.RunnerOpencode:
		return "the sign-in was refused; sign in again (opencode auth login)"
	case runner == catalogue.RunnerCodex:
		return "the sign-in was refused; sign in again (codex login)"
	case runner == catalogue.RunnerClaudeCode:
		return "the sign-in was refused; sign in again (agentmux auth login)"
	}
	return failWords(f)
}

// migrateTest carries a pass saved before routes were tested on their
// own: it was the model's first runner other than Amp (the only one that
// was tested then). A failure is not carried, so it is tested again.
func migrateTest(st *TestState, f found) {
	id := f.cfg.ID()
	old, ok := st.Models[id]
	if !ok || !old.OK {
		return
	}
	for _, r := range f.cfg.Runners {
		if _, ok := st.Routes[RouteKey(id, r.Runner)]; ok {
			return
		}
	}
	for _, r := range f.cfg.Runners {
		if r.Runner != catalogue.RunnerAmp {
			st.Routes[RouteKey(id, r.Runner)] = old
			return
		}
	}
}

// summarize sets a model's summary test from its routes: ok when any
// route passed, else failed with each runner's reason.
func summarize(st *TestState, f found) {
	id := f.cfg.ID()
	var reasons []string
	at := ""
	for _, r := range f.cfg.Runners {
		t, ok := st.Routes[RouteKey(id, r.Runner)]
		if !ok {
			continue
		}
		if t.OK {
			st.Models[id] = t
			return
		}
		reasons = append(reasons, r.Runner+": "+t.Reason)
		at = t.At
	}
	if len(reasons) > 0 {
		st.Models[id] = catalogue.ModelTest{OK: false, Reason: strings.Join(reasons, "; "), At: at}
	}
}

// testTarget is how one route is tested: a tiny run on its runner, or on
// Amp a check-access run billed to the connected provider that serves it.
func testTarget(f found, r catalogue.ModelRoute) (probe.Target, bool) {
	t := probe.Target{Provider: f.cfg.Provider, Runner: r.Runner, Model: r.Model}
	switch r.Runner {
	case catalogue.RunnerCodex, catalogue.RunnerClaudeCode, catalogue.RunnerAmp:
		return t, true
	case catalogue.RunnerOpencode:
		t.SignedIn = true
		return t, true
	}
	return probe.Target{}, false
}

type billingGuess struct{ billing, why string }

// providerBilling is each provider's billing: the config's, else a guess
// from what the listings show.
func providerBilling(cfg catalogue.Config, merged []found, signIns map[string]string) map[string]billingGuess {
	out := map[string]billingGuess{}
	for _, p := range cfg.Providers {
		if p.Billing != "" {
			out[p.ID] = billingGuess{billing: p.Billing}
		}
	}
	perUse := map[string]bool{}
	seen := map[string]bool{}
	ampBilled := map[string]string{}
	for _, f := range merged {
		seen[f.cfg.Provider] = true
		perUse[f.cfg.Provider] = perUse[f.cfg.Provider] || f.perUse
	}
	for _, c := range ampConnections {
		ampBilled[c.provider] = c.billing
	}
	for p := range seen {
		if _, ok := out[p]; ok {
			continue
		}
		switch {
		case p == catalogue.UsageClaude || p == catalogue.UsageChatGPT:
			out[p] = billingGuess{catalogue.BillingSubscription, "the runner's own subscription sign-in"}
		case ampBilled[p] != "":
			out[p] = billingGuess{ampBilled[p], "Amp connects it as a subscription"}
		case signIns[p] == signInOAuth:
			// OpenCode's docs say of a plan's sign-in that "usage counts
			// against your plan, so these models show no cost".
			out[p] = billingGuess{catalogue.BillingSubscription, "OpenCode signs in to it with OAuth, a plan's login, so use counts against the plan"}
		case signIns[p] == signInAPIKey:
			out[p] = billingGuess{catalogue.BillingPerUse, "OpenCode signs in to it with an API key, billed per use"}
		case perUse[p]:
			out[p] = billingGuess{catalogue.BillingPerUse, "its models list a price per use"}
		default:
			out[p] = billingGuess{"", "nobody could say who pays; check before turning it on"}
		}
	}
	return out
}

func providerConfigured(cfg catalogue.Config, p string) bool {
	for _, c := range cfg.Providers {
		if c.ID == p {
			return true
		}
	}
	return false
}

func modelConfigured(cfg catalogue.Config, id string) bool {
	for _, m := range cfg.Models {
		if m.ID() == id {
			return true
		}
	}
	return false
}

func hasRoute(m catalogue.ModelConfig, runner string) bool {
	for _, r := range m.Runners {
		if r.Runner == runner {
			return true
		}
	}
	return false
}

// mergeFound joins the same provider/model from several runners into one
// model with each runner as a route; the first listing's metadata wins,
// filled in from later ones.
func mergeFound(all []found) []found {
	index := map[string]int{}
	var out []found
	for _, f := range all {
		id := f.cfg.ID()
		i, ok := index[id]
		if !ok {
			index[id] = len(out)
			out = append(out, f)
			continue
		}
		m := &out[i]
		if !hasRoute(m.cfg, f.cfg.Runners[0].Runner) {
			m.cfg.Runners = append(m.cfg.Runners, f.cfg.Runners...)
		}
		fill(&m.cfg.Label, f.cfg.Label)
		fill(&m.cfg.Maker, f.cfg.Maker)
		fill(&m.cfg.Family, f.cfg.Family)
		fill(&m.cfg.ReleaseDate, f.cfg.ReleaseDate)
		if len(m.cfg.Efforts) == 0 {
			m.cfg.Efforts = f.cfg.Efforts
		}
		m.perUse = m.perUse || f.perUse
		if !m.tested && f.tested {
			m.tested, m.testErr = true, f.testErr
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].cfg.ID() < out[j].cfg.ID() })
	return out
}

func fill(dst *string, v string) {
	if *dst == "" {
		*dst = v
	}
}

func newModel(provider, model, runner, launch string) catalogue.ModelConfig {
	return catalogue.ModelConfig{Provider: provider, Model: model, Version: catalogue.ModelVersion(model),
		Runners: []catalogue.ModelRoute{{Runner: runner, Model: launch}}}
}

// claudeModels reuses the Claude search (alias, then the next ids by
// name): each model it found answered, so the search was its test.
func claudeModels(ctx context.Context, env Env, cfg catalogue.Config, rep *Report) []found {
	var out []found
	sub := Report{}
	discoverClaude(ctx, env, catalogue.Config{Offerings: cfg.Offerings}, &sub, func(p Proposal) {
		if p.Kind != KindAdd || p.Offering == nil {
			return
		}
		m := newModel(catalogue.UsageClaude, p.Model, catalogue.RunnerClaudeCode, p.Model)
		m.Label, m.Family, m.Efforts, m.Speeds, m.Tier = p.Offering.Label, p.Offering.Family, p.Offering.Efforts, p.Offering.Speeds, p.Offering.Tier
		out = append(out, found{cfg: m, tested: true})
	})
	rep.Errors = append(rep.Errors, sub.Errors...)
	// The models the catalogue already offers are listed too, so they
	// count as listed and gain any other runner.
	for _, o := range cfg.Offerings {
		if o.Runner == catalogue.RunnerClaudeCode && o.Unavailable == "" {
			m := newModel(catalogue.UsageClaude, o.Model, o.Runner, o.Model)
			m.Label = o.Label
			out = append(out, found{cfg: m})
		}
	}
	return out
}

func codexModels(ctx context.Context, env Env, rep *Report) ([]found, bool) {
	b, err := env.Output(ctx, catalogue.RunnerCodex, "debug", "models")
	if err != nil {
		rep.Errors = append(rep.Errors, "codex: listing models failed")
		return nil, false
	}
	models, err := ParseCodexModels(b)
	if err != nil || len(models) == 0 {
		rep.Errors = append(rep.Errors, "codex: the model list was empty or unreadable")
		return nil, false
	}
	var out []found
	for _, cm := range models {
		if cm.Visibility != "list" {
			continue
		}
		m := newModel(catalogue.UsageChatGPT, cm.Slug, catalogue.RunnerCodex, cm.Slug)
		m.Label = cm.Display
		for _, e := range cm.Efforts {
			m.Efforts = append(m.Efforts, e.Effort)
		}
		if len(cm.Speeds) > 0 {
			m.Speeds = append([]string{"standard"}, cm.Speeds...)
		}
		out = append(out, found{cfg: m})
	}
	return out, true
}

// OpencodeModel is one entry of `opencode models --verbose`.
type OpencodeModel struct {
	ID          string `json:"id"`
	ProviderID  string `json:"providerID"`
	Name        string `json:"name"`
	Family      string `json:"family"`
	Status      string `json:"status"`
	ReleaseDate string `json:"release_date"`
	Cost        struct {
		Input  float64 `json:"input"`
		Output float64 `json:"output"`
	} `json:"cost"`
	Variants map[string]json.RawMessage `json:"variants"`
}

// ParseOpencodeVerbose reads `opencode models --verbose`: a provider/model
// line followed by that model's JSON object, for each model.
func ParseOpencodeVerbose(b []byte) []OpencodeModel {
	out, _ := parseOpencodeVerbose(b)
	return out
}

// parseOpencodeVerbose is ParseOpencodeVerbose, also saying whether the
// output ended where a model's entry ends: one cut off mid-entry (or
// after a name with no entry) is a listing that came back short.
func parseOpencodeVerbose(b []byte) ([]OpencodeModel, bool) {
	var out []OpencodeModel
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	var obj strings.Builder
	depth := 0
	named := false // a provider/model line waits for its entry
	for sc.Scan() {
		line := sc.Text()
		if depth == 0 && !strings.HasPrefix(strings.TrimSpace(line), "{") {
			if strings.TrimSpace(line) != "" {
				named = true
			}
			continue
		}
		obj.WriteString(line)
		obj.WriteByte('\n')
		depth += strings.Count(line, "{") - strings.Count(line, "}")
		if depth <= 0 {
			var m OpencodeModel
			if json.Unmarshal([]byte(obj.String()), &m) == nil && m.ID != "" && m.ProviderID != "" {
				out = append(out, m)
			}
			obj.Reset()
			depth = 0
			named = false
		}
	}
	return out, depth == 0 && !named
}

var effortOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// opencodeList reads OpenCode's models for opencodeModels: the models,
// whether the list is known to be whole, and whether anything was read.
func opencodeList(ctx context.Context, env Env, rep *Report) ([]OpencodeModel, bool, bool) {
	var names []string
	if b, err := env.Output(ctx, catalogue.RunnerOpencode, "models"); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(l); strings.Contains(l, "/") && !strings.ContainsAny(l, " {}") {
				names = append(names, l)
			}
		}
	}
	got := map[string]OpencodeModel{}
	var order []string
	read := func() (bool, bool) {
		b, err := env.Output(ctx, catalogue.RunnerOpencode, "models", "--verbose")
		if err != nil {
			return false, false
		}
		ms, whole := parseOpencodeVerbose(b)
		for _, m := range ms {
			k := m.ProviderID + "/" + m.ID
			if _, ok := got[k]; !ok {
				order = append(order, k)
			}
			got[k] = m
		}
		return whole, true
	}
	missing := func() []string {
		var out []string
		for _, n := range names {
			if _, ok := got[n]; !ok {
				out = append(out, n)
			}
		}
		return out
	}
	whole, ok := read()
	if !ok && len(names) == 0 {
		return nil, false, false
	}
	if !whole || len(missing()) > 0 {
		w2, ok2 := read()
		whole = whole || w2
		ok = ok || ok2
	}
	short := missing()
	for _, n := range short {
		p, id, _ := strings.Cut(n, "/")
		got[n] = OpencodeModel{ID: id, ProviderID: p}
		order = append(order, n)
	}
	if len(short) > 0 {
		rep.Errors = append(rep.Errors, fmt.Sprintf("opencode: its detailed model list came back cut short twice; %d model(s) are listed by name only", len(short)))
	}
	out := make([]OpencodeModel, 0, len(order))
	for _, k := range order {
		out = append(out, got[k])
	}
	// The names make the list whole whatever the details did; without
	// them, only a detailed list that ended cleanly is.
	complete := len(names) > 0 || whole
	if !complete {
		rep.Errors = append(rep.Errors, "opencode: its model list came back cut short; nothing is proposed for retiring from it")
	}
	return out, complete, true
}

// How OpenCode signs in to a provider, from `opencode auth list`.
const (
	signInOAuth  = "oauth"
	signInAPIKey = "api"
)

// opencodeSignIns reads how OpenCode signs in to each provider it lists,
// from `opencode auth list`: one "<provider name> <kind>" line each. Only
// those two words are read; the list never shows a key, and anything else
// on a line is dropped. Names are matched to the provider ids found by
// letters and digits alone ("Sub Go" is sub-go).
func opencodeSignIns(ctx context.Context, env Env, models []found) map[string]string {
	b, err := env.Output(ctx, catalogue.RunnerOpencode, "auth", "list")
	if err != nil {
		return nil
	}
	ids := map[string]string{}
	for _, f := range models {
		ids[alnum(f.cfg.Provider)] = f.cfg.Provider
	}
	out := map[string]string{}
	for _, l := range strings.Split(ansiCodes.ReplaceAllString(string(b), ""), "\n") {
		_, rest, ok := strings.Cut(l, "●")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 2 {
			continue
		}
		kind := strings.ToLower(fields[len(fields)-1])
		if kind != signInOAuth && kind != signInAPIKey {
			continue
		}
		if id := ids[alnum(strings.Join(fields[:len(fields)-1], ""))]; id != "" {
			out[id] = kind
		}
	}
	return out
}

var ansiCodes = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)

func alnum(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// opencodeModels lists every model OpenCode can reach. Its detailed list
// is large and has come back cut short (AMUX-174: one search saw 35 of a
// provider's 57 models, the ones listed last missing), so it is checked
// against the short list of names, which is small: when they disagree,
// or an entry is cut off, the detailed list is read once more, and any
// model still missing is listed by name alone. A provider is only judged
// (its missing models proposed for retiring) when the whole list was read.
func opencodeModels(ctx context.Context, env Env, rep *Report) ([]found, map[string]bool) {
	models, complete, ok := opencodeList(ctx, env, rep)
	if !ok {
		rep.Errors = append(rep.Errors, "opencode: listing models failed")
		return nil, nil
	}
	provs := map[string]bool{}
	var out []found
	for _, om := range models {
		if complete {
			provs[om.ProviderID] = true
		}
		if om.Status == "deprecated" {
			continue
		}
		m := newModel(om.ProviderID, om.ID, catalogue.RunnerOpencode, om.ProviderID+"/"+om.ID)
		m.Label, m.Family, m.ReleaseDate = om.Name, om.Family, om.ReleaseDate
		for _, e := range effortOrder {
			if _, ok := om.Variants[e]; ok {
				m.Efforts = append(m.Efforts, e)
			}
		}
		out = append(out, found{cfg: m, perUse: om.Cost.Input > 0 || om.Cost.Output > 0})
	}
	return out, provs
}

// ampModels offers the Amp models a provider the user connected to Amp
// serves. Who serves each comes from Amp's connection list, which runs no
// model. A mapping-less subscription (Claude, ChatGPT) serves the models
// its own runner lists, from others. Amp's own models are left out
// without a check; one that only a possibly Amp-billed run could place
// is skipped and reported.
func ampModels(ctx context.Context, env ModelEnv, cfg catalogue.Config, others []found, rep *Report) ([]found, []ampproviders.Connection) {
	configured := map[string]string{}
	for _, p := range cfg.Providers {
		if p.AmpConnection != "" {
			configured[p.AmpConnection] = p.ID
		}
	}
	cb, err := env.Output(ctx, catalogue.RunnerAmp, "config", "model-providers", "list", "--json")
	if err != nil {
		rep.Errors = append(rep.Errors, "amp: reading the connected providers failed; no Amp models offered")
		return nil, nil
	}
	conns, err := ampproviders.Parse(cb)
	if err != nil {
		rep.Errors = append(rep.Errors, "amp: "+err.Error()+"; no Amp models offered")
		return nil, nil
	}
	b, err := env.Output(ctx, catalogue.RunnerAmp, "plugins", "show-agent-options", "--json")
	if err != nil {
		rep.Errors = append(rep.Errors, "amp: listing models failed")
		return nil, conns
	}
	infos, err := ParseAmpModelInfo(b)
	if err != nil {
		rep.Errors = append(rep.Errors, err.Error())
		return nil, conns
	}
	runnerOf := map[string]string{"model_provider_claude_sub": catalogue.RunnerClaudeCode, "model_provider_chatgpt": catalogue.RunnerCodex}
	listed := func(connType, name string) bool {
		for _, f := range others {
			for _, r := range f.cfg.Runners {
				if r.Runner == runnerOf[connType] && f.cfg.Model == name {
					return true
				}
			}
		}
		return false
	}
	served := map[string]bool{}
	var out []found
	for _, in := range infos {
		maker, _, ok := strings.Cut(in.ID, "/")
		if !ok {
			continue
		}
		route := ampproviders.RouteOf(conns, in.ID, listed)
		switch route.Verdict {
		case ampproviders.AmpOnly:
			rep.AmpLeftOut++
			continue
		case ampproviders.Unknown:
			rep.Seen = append(rep.Seen, Seen{Runner: catalogue.RunnerAmp, Model: in.ID, Why: "skipped: " + route.Reason})
			continue
		}
		served[in.ID] = true
		provider := configured[route.Connection]
		if provider == "" {
			if c, ok := ampConnections[route.Connection]; ok {
				provider = c.provider
			} else {
				provider = strings.ReplaceAll(strings.TrimPrefix(route.Connection, "model_provider_"), "_", "-")
			}
		}
		m := newModel(provider, route.Name, catalogue.RunnerAmp, in.ID)
		m.Maker = maker
		// Amp takes only the efforts it lists for the model (a lower
		// one is refused when the thread is made).
		m.Runners[0].Efforts = in.Efforts
		out = append(out, found{cfg: m})
	}
	rep.AmpServed = len(out)
	// The offering discovery's Amp list (for writing modes) keeps only
	// models a connected provider serves, too.
	var keep []string
	for _, id := range rep.AmpModels {
		if served[id] {
			keep = append(keep, id)
		}
	}
	rep.AmpModels = keep
	seen := rep.Seen[:0]
	for _, sn := range rep.Seen {
		if sn.Runner == catalogue.RunnerAmp && strings.HasPrefix(sn.Why, "new for Amp modes") && !served[sn.Model] {
			continue
		}
		seen = append(seen, sn)
	}
	rep.Seen = seen
	return out, conns
}

// offeringModelID is the provider and model an offering names.
func offeringModelID(o catalogue.Offering) (string, string) {
	switch o.Runner {
	case catalogue.RunnerClaudeCode:
		return catalogue.UsageClaude, o.Model
	case catalogue.RunnerCodex:
		return catalogue.UsageChatGPT, o.Model
	case catalogue.RunnerOpencode, catalogue.RunnerKilo:
		if p, m, ok := strings.Cut(o.Model, "/"); ok {
			return p, m
		}
	}
	return "", ""
}

// DryRun is discovery with every model run replaced by a line in
// WouldCheck (AMUX-172): only listing commands run (model lists and Amp's
// connection list, none of which uses a model). st is a copy and nothing
// is saved; the caller keeps neither the report nor the state.
func DryRun(ctx context.Context, env Env, cfg catalogue.Config, prev Report, st TestState, health []catalogue.ProviderHealth) Report {
	env.Versions = nil
	var would []string
	notRun := &probe.Failure{Kind: catalogue.ErrKindOther, Words: "dry run: not run"}
	env.Try = func(_ context.Context, t probe.Target) probe.Attempt {
		would = append(would, fmt.Sprintf("%s: test %s (%s)", t.Runner, t.Model, t.Provider))
		return probe.Attempt{Err: notRun}
	}
	rep := Run(ctx, env, cfg, prev)
	rep.ModelProposals = RunModels(ctx, ModelEnv{
		Env: env, Health: health,
		AmpCheck: func(_ context.Context, t probe.Target) (string, *probe.Failure) {
			would = append(would, fmt.Sprintf("amp: check-access %s (%s, which serves it, pays)", t.Model, t.Provider))
			return "", notRun
		},
	}, cfg, &st, &rep)
	// A dry run tests nothing, so a refused sign-in is the last search's.
	for _, k := range sortedKeys(st.SignIn) {
		s := st.SignIn[k]
		p, runner, _ := strings.Cut(k, " ")
		rep.Errors = append(rep.Errors, fmt.Sprintf("%s on %s: sign-in failed at the last search (%s): %s", p, runner, s.At, s.Words))
	}
	seen := map[string]bool{}
	for _, c := range would {
		if !seen[c] {
			seen[c] = true
			rep.WouldCheck = append(rep.WouldCheck, c)
		}
	}
	return rep
}
