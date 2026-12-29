package usagehook

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Amp names the model of each reply only in `amp threads export`. This file
// holds what is pure about that: the queue of threads waiting for their
// export, and turning one export into turns. The session package runs the
// export (docs/completed-turn-usage.md, "Amp").

// AmpPendingDir holds one small file per finished run whose thread still has
// to be exported, relative to the run user's home.
const AmpPendingDir = ".agents/local/metrics/amp-pending"

// AmpThreadID is the shape of an Amp thread id.
var AmpThreadID = regexp.MustCompile(`^T-[0-9A-Fa-f-]{1,64}$`)

// AmpPending is one finished run or live turn waiting for its thread's export.
// The launcher fills in Identity, since a task instance may be gone by the
// time a retry runs. The Amp plugin (package ampplugin) knows only Instance.
type AmpPending struct {
	Thread   string    `json:"thread"`
	Instance string    `json:"instance"`
	Identity Identity  `json:"identity,omitzero"`
	Since    time.Time `json:"since"` // replies up to here are not this turn's
	Until    time.Time `json:"until"` // when the run ended
	Tries    int       `json:"tries,omitempty"`
	NotUntil time.Time `json:"not_until,omitzero"` // earliest next try

	path string
}

// QueueAmp adds p to the queue under dir.
func QueueAmp(dir string, p AmpPending) error {
	if !AmpThreadID.MatchString(p.Thread) || p.Instance == "" {
		return fmt.Errorf("an amp turn needs a thread and an instance")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return err
	}
	p.path = filepath.Join(dir, fmt.Sprintf("%d-%s.json", p.Until.UnixNano(), hex.EncodeToString(b[:])))
	return p.save()
}

// save writes p whole or not at all, so a reader never sees half of it.
func (p AmpPending) save() error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p.path)
}

// Tried records that a try is starting, before it does: a try that is killed
// still counts, so a thread that can't be exported is never asked for again
// and again.
func (p *AmpPending) Tried(next time.Time) error {
	p.Tries++
	p.NotUntil = next
	return p.save()
}

// Remove takes p off the queue.
func (p AmpPending) Remove() error { return os.Remove(p.path) }

// DueAmp lists the queue's entries that may be tried at now, grouped by
// thread, oldest first. One export answers for every entry of its thread. An
// unreadable entry is removed: nothing can be recorded from it.
func DueAmp(dir string, now time.Time) [][]AmpPending {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	sort.Strings(paths)
	var out [][]AmpPending
	at := map[string]int{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var p AmpPending
		if json.Unmarshal(data, &p) != nil || !AmpThreadID.MatchString(p.Thread) || p.Instance == "" {
			_ = os.Remove(path)
			continue
		}
		p.path = path
		if p.NotUntil.After(now) {
			continue
		}
		i, seen := at[p.Thread]
		if !seen {
			i = len(out)
			at[p.Thread] = i
			out = append(out, nil)
		}
		out[i] = append(out[i], p)
	}
	return out
}

// AmpReply is one model reply in a thread: its tokens and what answered.
type AmpReply struct {
	ID, Model, Effort string
	At                time.Time
	Ends              bool // the turn ended with this reply
	Tokens            Tokens
}

// AmpThread is the part of an export this package reads. Exports also carry
// the conversation and account and machine details; none of that is kept.
type AmpThread struct {
	Mode    string
	Replies []AmpReply
}

// ParseAmpExport reads `amp threads export` output. Its errors never quote
// the export.
func ParseAmpExport(data []byte) (AmpThread, error) {
	var ex struct {
		AgentMode string `json:"agentMode"`
		Meta      struct {
			AgentSelection struct {
				Mode string `json:"pluginAgentModeKey"`
			} `json:"agentSelection"`
		} `json:"meta"`
		Messages []struct {
			Role       string          `json:"role"`
			ProtocolID string          `json:"protocolMessageID"`
			MessageID  json.RawMessage `json:"messageId"`
			State      struct {
				StopReason string `json:"stopReason"`
				Type       string `json:"type"`
			} `json:"state"`
			Usage *struct {
				Model      string    `json:"model"`
				Effort     string    `json:"reasoningEffort"`
				At         time.Time `json:"timestamp"`
				Input      int64     `json:"inputTokens"`
				Output     int64     `json:"outputTokens"`
				CacheRead  int64     `json:"cacheReadInputTokens"`
				CacheWrite int64     `json:"cacheCreationInputTokens"`
			} `json:"usage"`
		} `json:"messages"`
	}
	if json.Unmarshal(data, &ex) != nil {
		return AmpThread{}, fmt.Errorf("the thread export is not in a known shape")
	}
	th := AmpThread{Mode: ex.AgentMode}
	if m := ex.Meta.AgentSelection.Mode; m != "" {
		th.Mode = m
	}
	for _, m := range ex.Messages {
		if m.Role != "assistant" {
			continue
		}
		ends := m.State.StopReason != "tool_use" && (m.State.Type == "complete" || m.State.Type == "cancelled" || m.State.Type == "error")
		if m.Usage == nil || m.Usage.At.IsZero() {
			// A reply cut off before it was counted still ends its turn.
			if n := len(th.Replies); ends && n > 0 {
				th.Replies[n-1].Ends = true
			}
			continue
		}
		id := m.ProtocolID
		if id == "" {
			id = strings.Trim(string(m.MessageID), `"`)
		}
		if id == "" {
			continue // nothing stable to key a record on
		}
		u := m.Usage
		th.Replies = append(th.Replies, AmpReply{
			ID: id, Model: u.Model, Effort: u.Effort, At: u.At, Ends: ends,
			Tokens: Tokens{Requests: 1, Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite},
		})
	}
	return th, nil
}

// ampClockSlack allows for this host's clock running behind Amp's, which
// stamps the replies: a turn's last reply may seem to come after its end.
const ampClockSlack = 30 * time.Second

// AmpEvents turns the replies of the pending runs (all of one thread, oldest
// first) into events: one per turn and model. Replies at or before last, the
// newest one already recorded, are skipped, as are replies outside every run.
// It returns the newest reply recorded, for the next call's last.
func AmpEvents(th AmpThread, runs []AmpPending, last time.Time) ([]Event, time.Time) {
	var events []Event
	for _, run := range runs {
		var turn []AmpReply
		done := false // a whole turn has been seen, recorded before or now
		flush := func() {
			events = append(events, ampTurnEvents(th.Mode, run, turn)...)
			turn = nil
		}
		for _, r := range th.Replies {
			if !r.At.After(run.Since) {
				continue
			}
			if !r.At.After(last) {
				done = done || r.Ends
				continue
			}
			// Past the end, only the rest of a turn still open can be this
			// run's; anything else belongs to a turn that started since.
			if r.At.After(run.Until) && (done && len(turn) == 0 || r.At.After(run.Until.Add(ampClockSlack))) {
				break
			}
			turn, last = append(turn, r), r.At
			if r.Ends {
				flush()
				done = true
			}
		}
		flush() // what is left is a turn that was cut short
	}
	return events, last
}

func ampTurnEvents(mode string, run AmpPending, turn []AmpReply) []Event {
	if len(turn) == 0 {
		return nil
	}
	type part struct {
		tokens Tokens
		effort string
		at     time.Time
	}
	var order []string
	parts := map[string]*part{}
	for _, r := range turn {
		p := parts[r.Model]
		if p == nil {
			p = &part{}
			parts[r.Model] = p
			order = append(order, r.Model)
		}
		p.tokens.Requests += r.Tokens.Requests
		p.tokens.Input += r.Tokens.Input
		p.tokens.Output += r.Tokens.Output
		p.tokens.CacheRead += r.Tokens.CacheRead
		p.tokens.CacheWrite += r.Tokens.CacheWrite
		p.effort, p.at = r.Effort, r.At
	}
	id := "amp:" + run.Thread + ":" + turn[len(turn)-1].ID
	var out []Event
	for _, model := range order {
		p := parts[model]
		if p.tokens.Zero() {
			continue
		}
		who := run.Identity
		who.Model, who.Effort = model, p.effort
		turnID := id
		if len(order) > 1 {
			turnID += ":" + model
		}
		e := who.Event("amp", turnID, run.Thread, p.tokens)
		e.At = p.at.UTC()
		if model == "" {
			e.Mode = mode
		}
		out = append(out, e)
	}
	return out
}

// ampCursor is the newest reply recorded for a thread.
type ampCursor struct {
	Last time.Time `json:"last"`
}

func ampCursorPath(dir, thread string) string { return filepath.Join(dir, "amp-"+thread+".json") }

// AmpLast is the newest reply already recorded for thread, zero if none.
func AmpLast(cursorDir, thread string) time.Time {
	var c ampCursor
	if data, err := os.ReadFile(ampCursorPath(cursorDir, thread)); err == nil {
		_ = json.Unmarshal(data, &c)
	}
	return c.Last
}

// SetAmpLast records it.
func SetAmpLast(cursorDir, thread string, last time.Time) error {
	if err := os.MkdirAll(cursorDir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(ampCursor{last})
	if err != nil {
		return err
	}
	path := ampCursorPath(cursorDir, thread)
	if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
