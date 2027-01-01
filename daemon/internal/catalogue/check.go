package catalogue

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/runas"
)

// runnerBinaries maps a runner to the executable that launches it.
var runnerBinaries = map[string]string{
	RunnerClaudeCode: "claude",
	RunnerCodex:      "codex",
	RunnerAmp:        "amp",
	RunnerOpencode:   "opencode",
	RunnerKilo:       "kilo",
}

// RunnerBinary is the executable that launches runner, or "".
func RunnerBinary(runner string) string { return runnerBinaries[runner] }

// LocalRunners reports which runners are installed on this machine, by
// looking for their executable the way agentmux starts them: the current
// user's install dirs (~/.local/bin, ~/.npm-global/bin, /opt/homebrew/bin,
// /usr/local/bin and the system dirs) ahead of PATH. A daemon or gateway
// under launchd gets only /usr/bin:/bin:/usr/sbin:/sbin as PATH, so a plain
// PATH lookup reported every runner on a Mac as not installed (AMUX-144).
// It runs nothing.
//
// A runner that was found on the last check is looked for again for up to
// runnerRecheckWindow before it is called missing: a self-update (Claude
// Code's, for one) removes the executable for a few seconds, and one look
// then made every model on that runner unavailable (AMUX-169). A runner
// never seen, or one gone past the window, is reported missing. The last
// result is kept in memory and, for a non-root user, in RunnersSeenPath,
// so a one-shot `agentmux models list` knows what the previous one found.
func LocalRunners() map[string]bool {
	out := map[string]bool{}
	var gone []string
	for r, bin := range runnerBinaries {
		_, err := runnerLookPath(bin)
		out[r] = err == nil
		if !out[r] && runnerSeen(r) {
			gone = append(gone, r)
		}
	}
	if len(gone) > 0 {
		deadline := runnerNow().Add(runnerRecheckWindow)
		for len(gone) > 0 && runnerNow().Before(deadline) {
			runnerSleep(runnerRecheckInterval)
			still := gone[:0]
			for _, r := range gone {
				if _, err := runnerLookPath(runnerBinaries[r]); err == nil {
					out[r] = true
				} else {
					still = append(still, r)
				}
			}
			gone = still
		}
	}
	runnersMu.Lock()
	changed := false
	for r, present := range out {
		if lastRunners[r] != present {
			changed = true
		}
		lastRunners[r] = present
	}
	if changed && os.Geteuid() != 0 {
		saveRunnersSeen(RunnersSeenPath(runas.CurrentUserHome()), lastRunners)
	}
	runnersMu.Unlock()
	return out
}

// How long, and how often, a runner seen last time is looked for again.
// Variables so tests can shorten them.
var (
	runnerRecheckWindow   = 8 * time.Second
	runnerRecheckInterval = 250 * time.Millisecond
	runnerLookPath        = runas.CurrentUserLookPath
	runnerSleep           = time.Sleep
	runnerNow             = time.Now
)

var (
	runnersMu     sync.Mutex
	lastRunners   = map[string]bool{}
	runnersLoaded bool
)

func runnerSeen(r string) bool {
	runnersMu.Lock()
	defer runnersMu.Unlock()
	if !runnersLoaded {
		runnersLoaded = true
		for k, v := range loadRunnersSeen(RunnersSeenPath(runas.CurrentUserHome())) {
			if _, ok := lastRunners[k]; !ok {
				lastRunners[k] = v
			}
		}
	}
	return lastRunners[r]
}

// RunnersSeenPath is where the last runner check is kept.
func RunnersSeenPath(home string) string {
	return filepath.Join(home, ".local", "state", "agentmux", "runners-seen.json")
}

// loadRunnersSeen reads the last check; a missing or unreadable file is
// nothing seen.
func loadRunnersSeen(path string) map[string]bool {
	var m map[string]bool
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

// saveRunnersSeen writes the last check atomically. A failure only loses
// the memory, so it is ignored.
func saveRunnersSeen(path string, m map[string]bool) {
	b, err := json.Marshal(m)
	if err != nil || os.MkdirAll(filepath.Dir(path), 0o755) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".runners-seen-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(b)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
	}
}

// HostReport is what a check of one host found. Err is set when the
// check itself failed (host unreachable, gateway too old, access denied);
// Runners is then empty.
type HostReport struct {
	Runners   map[string]bool
	Err       string
	CheckedAt time.Time
	// Probes are the host's own provider probe rows (Host "local" as the
	// host itself names them). Nil: the host does not report probes.
	Probes []ProviderHealth
}

// Hosts lists every host the config names, sorted.
func (c Config) Hosts() []string {
	set := map[string]bool{}
	for _, o := range c.Offerings {
		for _, h := range o.Hosts {
			set[h] = true
		}
	}
	out := make([]string, 0, len(set))
	for h := range set {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// Build joins the config with the per-host reports into the catalogue a
// caller reads. Every configured host of every offering gets a result: a
// host with no report, or whose check failed, is unavailable with the
// reason, never omitted.
//
// tests are the last tiny run of each model, by model id; nil is none.
func Build(c Config, reports map[string]HostReport, localName string, tests map[string]ModelTest) Catalogue {
	cat := Catalogue{Version: FormatVersion, Usage: c.Usage, Offerings: make([]Offering, 0, len(c.Offerings))}
	cat.Models, cat.Providers = buildModels(c, reports, localName, tests)
	if cat.Models == nil {
		cat.Models = []Model{}
	}
	if cat.Providers == nil {
		cat.Providers = []ProviderInfo{}
	}
	// An entry whose model was turned off by hand, or added turned off, can't
	// be launched, so it isn't offered here either.
	turnedOff := map[string]string{}
	for _, mc := range c.Models {
		if mc.Enabled != nil && !*mc.Enabled {
			for _, m := range cat.Models {
				if m.ID == mc.ID() {
					turnedOff[m.ID] = m.OffReason
				}
			}
		}
	}
	for _, o := range c.Offerings {
		prov, name := offeringModel(o)
		off := turnedOff[prov+"/"+name]
		if o.Icon == "" {
			o.Icon = IconKey(o.Runner)
		}
		o.Availability = nil
		for _, h := range o.Hosts {
			a := HostAvailability{Host: h, Label: h}
			if h == "local" && localName != "" {
				a.Label = localName
			}
			rep, ok := reports[h]
			switch {
			case o.Unavailable != "":
				a.Reason = o.Unavailable
			case off != "":
				a.Reason = "its model is off: " + off
			case !ok:
				a.Reason = "host was not checked"
			case rep.Err != "":
				a.Reason = rep.Err
			case !rep.Runners[o.Runner]:
				a.Reason = o.Runner + " is not installed"
			default:
				a.Available = true
			}
			if ok && !rep.CheckedAt.IsZero() {
				a.CheckedAt = rep.CheckedAt.UTC().Format(time.RFC3339)
			}
			o.Availability = append(o.Availability, a)
		}
		cat.Offerings = append(cat.Offerings, o)
	}
	return cat
}
