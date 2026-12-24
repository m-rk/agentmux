package catalogue

import (
	"fmt"
	"strings"
)

// claudeAliases are the names Claude Code resolves to the newest model of
// one line, so an alias is judged as that model.
var claudeAliases = map[string]bool{"fable": true, "opus": true, "sonnet": true, "haiku": true}

// Offered says whether model, as runner is given it (-model), may be run
// on a host: nil when `models list` shows it on, tested ok and available
// for that runner there, else the plain reason it isn't. onHost says which
// configured host names are that host.
//
// The runner itself is taken as installed: the caller has an instance of
// it, and a self-update can hide the executable for a few seconds.
//
// A claude alias is judged as the newest model of its line in the
// catalogue on any host, since that is the one Claude Code picks.
func Offered(c Config, tests map[string]ModelTest, runner, model string, onHost func(string) bool) error {
	reports := map[string]HostReport{}
	note := func(hosts []string) {
		for _, h := range hosts {
			if onHost(h) {
				reports[h] = HostReport{Runners: map[string]bool{runner: true}}
			}
		}
	}
	note([]string{"local"})
	for _, o := range c.Offerings {
		note(o.Hosts)
	}
	for _, m := range c.Models {
		note(m.Hosts)
	}
	cat := Build(c, reports, "", tests)

	want := model
	if runner == RunnerClaudeCode {
		want = strings.TrimSuffix(want, "[1m]")
		if claudeAliases[want] {
			newest := ""
			for _, m := range cat.Models {
				for _, r := range m.Runners {
					if r.Runner == runner && LineKey(r.Launch.Model) == "claude-"+want && (newest == "" || NewerVersion(r.Launch.Model, newest)) {
						newest = r.Launch.Model
					}
				}
			}
			if newest == "" {
				return fmt.Errorf("model %s is not in the catalogue for %s", model, runner)
			}
			want = newest
		}
	}
	name := model
	if want != strings.TrimSuffix(model, "[1m]") {
		name = model + " (" + want + ")"
	}

	// Two providers can reach the same runner by one name; any that is
	// offered will do, else the first one's reason is given.
	var why error
	for _, m := range cat.Models {
		for _, r := range m.Runners {
			if r.Runner != runner || r.Launch.Model == "" || r.Launch.Model != want {
				continue
			}
			err := notOffered(m, r, name, onHost)
			if err == nil {
				return nil
			}
			if why == nil {
				why = err
			}
		}
	}
	if why == nil {
		why = fmt.Errorf("model %s is not in the catalogue for %s", name, runner)
	}
	return why
}

func notOffered(m Model, r RunnerRoute, name string, onHost func(string) bool) error {
	if !m.Enabled {
		return fmt.Errorf("model %s is off in the catalogue: %s", name, m.OffReason)
	}
	reason, listed := "", false
	for _, a := range r.Hosts {
		if !onHost(a.Host) {
			continue
		}
		if a.Available {
			reason, listed = "", true
			break
		}
		reason, listed = a.Reason, true
	}
	switch {
	case !listed:
		return fmt.Errorf("model %s is not in the catalogue for %s on this host", name, r.Runner)
	case reason != "":
		return fmt.Errorf("model %s is unavailable in the catalogue: %s", name, reason)
	case m.Test == TestFailed:
		return fmt.Errorf("model %s failed its last check: %s", name, orReason(m.TestReason))
	case m.Test != TestOK:
		return fmt.Errorf("model %s has not been checked yet", name)
	}
	return nil
}

func orReason(s string) string {
	if s == "" {
		return "no reason given"
	}
	return s
}
