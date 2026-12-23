// Package ampproviders reads which providers the user connected to their
// Amp account and which Amp models each serves (AMUX-172). Amp is only a
// runner here: a model is offered on Amp only when a connected provider
// serves it, never on Amp's own credits.
//
// Routing comes from `amp config model-providers list --json`, which runs
// no model: connections are tried in priority order, and the first active
// one whose model mapping includes a model serves it. Only each
// connection's type, active flag, priority and model mapping are read;
// everything else in that output (owners, addresses, account details) is
// never decoded, kept or printed.
package ampproviders

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Connection is one connected provider, as far as routing needs.
type Connection struct {
	Type     string
	Active   bool
	Priority int
	// Models maps each Amp model id the connection serves to the name the
	// provider itself uses. Nil means the connection has no mapping.
	Models map[string]string
}

// Subscriptions with no model mapping serve one maker's models: those
// the runner signed in to the same subscription lists.
var unmappedMakers = map[string]string{
	"model_provider_claude_sub": "anthropic",
	"model_provider_chatgpt":    "openai",
}

// UnmappedMaker is the maker whose models a mapping-less connection
// type serves, or "".
func UnmappedMaker(connType string) string { return unmappedMakers[connType] }

// Parse reads the connection list, sorted by priority.
func Parse(b []byte) ([]Connection, error) {
	var raw []struct {
		Type     string `json:"type"`
		Active   bool   `json:"active"`
		Priority int    `json:"priority"`
		Config   struct {
			ModelMapping *string `json:"modelMapping"`
		} `json:"config"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("amp's connected providers were unreadable")
	}
	out := make([]Connection, 0, len(raw))
	for _, r := range raw {
		c := Connection{Type: r.Type, Active: r.Active, Priority: r.Priority}
		if r.Config.ModelMapping != nil {
			c.Models = ParseMapping(*r.Config.ModelMapping)
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority < out[j].Priority })
	return out, nil
}

// ParseMapping reads a model mapping: one Amp model id per line,
// optionally "-> provider-name". Without an arrow the provider uses the
// id's name part.
func ParseMapping(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		id, name, ok := strings.Cut(line, "->")
		id, name = strings.TrimSpace(id), strings.TrimSpace(name)
		if !ok || name == "" {
			name = id
			if _, n, ok := strings.Cut(id, "/"); ok {
				name = n
			}
		}
		if id != "" {
			out[id] = name
		}
	}
	return out
}

// Verdict says who serves one Amp model.
type Verdict int

const (
	// Served: a connected provider serves it (Connection, Name).
	Served Verdict = iota
	// AmpOnly: no connected provider can serve it, so Amp would bill its
	// own credits. Never offered, never checked.
	AmpOnly
	// Unknown: a connected provider might serve it, but only a run could
	// tell, and that run might be billed to Amp. Skipped, with Reason.
	Unknown
)

// Route is the answer for one Amp model.
type Route struct {
	Verdict    Verdict
	Connection string // connection type, when Served
	Name       string // the provider's own model name, when Served
	Reason     string // why, when Unknown or AmpOnly
}

// Listed says whether the runner signed in to a mapping-less
// subscription lists a model by name (such as Claude Code for the Claude
// subscription). Nil lists nothing.
type Listed func(connType, name string) bool

// RouteOf finds who serves ampModel ("maker/name"), going through active
// connections in priority order as Amp does.
func RouteOf(conns []Connection, ampModel string, listed Listed) Route {
	maker, name, _ := strings.Cut(ampModel, "/")
	for _, c := range conns {
		if !c.Active {
			continue
		}
		if c.Models != nil {
			if n, ok := c.Models[ampModel]; ok {
				return Route{Verdict: Served, Connection: c.Type, Name: n}
			}
			continue
		}
		want, known := unmappedMakers[c.Type]
		if !known {
			// A connection with no mapping whose models nobody can list:
			// it may serve this one or not.
			return Route{Verdict: Unknown, Reason: c.Type + " is connected but lists no models, so only a run that might bill Amp could tell"}
		}
		if maker != want {
			continue
		}
		if listed != nil && listed(c.Type, name) {
			return Route{Verdict: Served, Connection: c.Type, Name: name}
		}
		return Route{Verdict: Unknown, Reason: c.Type + " may serve it, but its own runner does not list it, so only a run that might bill Amp could tell"}
	}
	return Route{Verdict: AmpOnly, Reason: "no connected provider serves it; Amp would bill its own credits"}
}

// IsConnected says whether connType is an active connection: a check
// answered by anything else was served by Amp itself.
func IsConnected(conns []Connection, connType string) bool {
	if connType == "" {
		return false
	}
	for _, c := range conns {
		if c.Active && c.Type == connType {
			return true
		}
	}
	return false
}
