package transcript

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/m-rk/agentmux/daemon/internal/session"
)

// codex runs are headless `codex exec --json` processes whose JSONL stream
// agentmux logs per thread (session.CodexRunLogPath), so this reader works
// from those logs rather than codex's own rollout files, which it consults
// only for the model. Only the agent's messages are recovered; tool output
// is not reproduced.

func init() { register("codex", codexReader{}) }

type codexReader struct{}

func codexLogs(src Source) []string {
	matches, _ := filepath.Glob(filepath.Join(session.CodexRunStateDir(src.Home, src.Instance), "codex-run-*.jsonl"))
	return matches
}

func codexLogThread(path string) string {
	return strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "codex-run-"), ".jsonl")
}

func (codexReader) Threads(_ context.Context, src Source) ([]Thread, error) {
	var out []Thread
	for _, p := range codexLogs(src) {
		id := codexLogThread(p)
		info, err := os.Stat(p)
		if err != nil || !session.ValidCodexThreadID(id) {
			continue
		}
		out = append(out, Thread{ID: id, Updated: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out, nil
}

func (r codexReader) Read(ctx context.Context, src Source, thread, cursor string, limit int) (Page, error) {
	if thread == "" {
		threads, _ := r.Threads(ctx, src)
		if len(threads) == 0 {
			return Page{}, ErrNoThread
		}
		thread = threads[0].ID
	}
	if !session.ValidCodexThreadID(thread) {
		return Page{}, ErrNoThread
	}
	if cursor != "" {
		return Page{}, ErrBadCursor
	}
	f, err := os.Open(session.CodexRunLogPath(src.Home, src.Instance, thread))
	if err != nil {
		return Page{}, ErrNoThread
	}
	defer f.Close()
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	msgs, err := codexMessages(f, thread)
	if err != nil {
		return Page{}, err
	}
	if len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	page := Page{Thread: thread}
	models := codexModels(src.Home, thread, msgs)
	for _, m := range msgs {
		if m.total != nil {
			m.Model = models[m.total.key()]
		}
		page.Messages = append(page.Messages, m.Message)
	}
	return page, nil
}

// codexMaxLine caps one log or rollout line; a longer one (a command's
// output) is skipped.
const codexMaxLine = 1 << 20

// codexTotal is a thread's cumulative token use, as turn.completed and the
// rollout's token_count records carry it. Input includes the cached part.
type codexTotal struct {
	Input      *int64 `json:"input_tokens"`
	Cached     *int64 `json:"cached_input_tokens"`
	CacheWrite *int64 `json:"cache_write_input_tokens"`
	Output     *int64 `json:"output_tokens"`
}

// codexTotalKey identifies a point in a thread by its total so far.
type codexTotalKey struct{ input, output int64 }

func (t codexTotal) key() codexTotalKey {
	var k codexTotalKey
	if t.Input != nil {
		k.input = *t.Input
	}
	if t.Output != nil {
		k.output = *t.Output
	}
	return k
}

// since is what was used between base (nil at the thread's start) and t.
func (t codexTotal) since(base *codexTotal) *Usage {
	if base == nil {
		zero := new(int64)
		base = &codexTotal{Input: zero, Cached: zero, CacheWrite: zero, Output: zero}
	}
	d := func(now, before *int64) *int64 {
		if now == nil || before == nil {
			return nil
		}
		n := *now - *before
		if n < 0 {
			n = *now // a total that went backwards is a new count
		}
		return &n
	}
	u := Usage{Output: d(t.Output, base.Output), CacheRead: d(t.Cached, base.Cached), CacheWrite: d(t.CacheWrite, base.CacheWrite)}
	// Without the cached part, how much of the input was uncached is
	// unknown.
	if in := d(t.Input, base.Input); in != nil && u.CacheRead != nil {
		if *u.CacheRead > *in {
			*u.CacheRead = *in
		}
		*in -= *u.CacheRead
		u.Input = in
	}
	return u.orNil()
}

// codexMessage is a message plus the thread total its run ended on, nil for
// a run that reported none (still going, failed or stopped).
type codexMessage struct {
	Message
	total *codexTotal
}

// codexMessages reads the agent's messages from a run log. A run's token
// use goes on its last message. Codex reports none for a failed or stopped
// run, so what that used is counted with the next run that completes.
func codexMessages(r io.Reader, thread string) ([]codexMessage, error) {
	var msgs []codexMessage
	var last *codexTotal
	runStart := 0 // index of the current run's first message
	err := eachLine(r, codexMaxLine, func(b []byte) bool {
		var ev struct {
			Type string `json:"type"`
			Item *struct {
				ID   string `json:"id"`
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"item"`
			Usage *codexTotal `json:"usage"`
		}
		if json.Unmarshal(b, &ev) != nil {
			return true
		}
		switch ev.Type {
		case "agentmux.start", "thread.started":
			runStart = len(msgs)
		case "item.completed":
			if ev.Item != nil && ev.Item.Type == "agent_message" {
				msgs = append(msgs, codexMessage{Message: Message{
					ID: ev.Item.ID, Thread: thread, Role: RoleAssistant,
					Text: CleanText(ev.Item.Text), Untrusted: true,
				}})
			}
		case "turn.completed":
			if ev.Usage == nil {
				break
			}
			if n := len(msgs); n > runStart {
				msgs[n-1].Usage = ev.Usage.since(last)
				for i := runStart; i < n; i++ {
					msgs[i].total = ev.Usage
				}
			}
			last = ev.Usage
			runStart = len(msgs)
		}
		return true
	})
	return msgs, err
}

// codexRollout is the newest of thread's rollout files, or "" when it has
// none. They are <home>/.codex/sessions/YYYY/MM/DD/rollout-<time>-<thread>.jsonl.
// A host keeps thousands of them and every session list looks one up per
// codex session, so this compares names directly, which costs far less than
// a glob, and goes from the newest day back, stopping at the first match.
func codexRollout(home, thread string) string {
	return newestRollout(filepath.Join(home, ".codex", "sessions"), 3, "-"+thread+".jsonl")
}

// newestRollout looks for a rollout ending in suffix, depth folders below
// dir. A folder that can't be read counts as empty.
func newestRollout(dir string, depth int, suffix string) string {
	d, err := os.Open(dir)
	if err != nil {
		return ""
	}
	names, _ := d.Readdirnames(-1)
	d.Close()
	if depth == 0 {
		const prefix = "rollout-"
		newest := ""
		for _, n := range names {
			if n > newest && len(n) >= len(prefix)+len(suffix) && strings.HasSuffix(n, suffix) && strings.HasPrefix(n, prefix) {
				newest = n
			}
		}
		if newest == "" {
			return ""
		}
		return filepath.Join(dir, newest)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	for _, n := range names {
		if p := newestRollout(filepath.Join(dir, n), depth-1, suffix); p != "" {
			return p
		}
	}
	return ""
}

// codexRolloutWindow is the first window codexModels reads from the end of
// a rollout file, and codexRolloutMax the largest: a rollout runs to
// hundreds of megabytes, and the newest page's runs are at its end.
const (
	codexRolloutWindow = 1 << 20
	codexRolloutMax    = 256 << 20
)

// codexModels finds the model behind each of msgs' run totals. The run log
// doesn't name it, so it comes from codex's own rollout file for the
// thread, where a turn_context record names the model and the token_count
// records after it carry the same totals the run log has. A total that
// isn't found has no entry.
func codexModels(home, thread string, msgs []codexMessage) map[codexTotalKey]string {
	want := map[codexTotalKey]bool{}
	for _, m := range msgs {
		if m.total != nil {
			want[m.total.key()] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	path := codexRollout(home, thread)
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	for window := int64(codexRolloutWindow); ; window *= 4 {
		start := max(info.Size()-window, 0)
		found := codexRolloutModels(io.NewSectionReader(f, start, info.Size()-start), start == 0, want)
		if len(found) == len(want) || start == 0 || window >= codexRolloutMax {
			return found
		}
	}
}

// codexRolloutModels maps the wanted totals in r to the model in use when
// each was first recorded. A resumed turn can repeat the last total under
// its own model, so a total equal to the one before it doesn't count, nor
// does the first one in r unless r is the whole file. A total before r's
// first turn_context is left out, as is a line cut short by r's start.
func codexRolloutModels(r io.Reader, whole bool, want map[codexTotalKey]bool) map[codexTotalKey]string {
	found := map[codexTotalKey]string{}
	model := ""
	var prev codexTotalKey
	known := whole // prev is the total before this one
	_ = eachLine(r, codexMaxLine, func(b []byte) bool {
		if !bytes.Contains(b, []byte(`"turn_context"`)) && !bytes.Contains(b, []byte(`"token_count"`)) {
			return true
		}
		var rec struct {
			Type    string `json:"type"`
			Payload struct {
				Type  string `json:"type"`
				Model string `json:"model"`
				Info  *struct {
					Total *codexTotal `json:"total_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal(b, &rec) != nil {
			return true
		}
		switch {
		case rec.Type == "turn_context":
			model = rec.Payload.Model
		case rec.Payload.Type == "token_count" && rec.Payload.Info != nil && rec.Payload.Info.Total != nil:
			k := rec.Payload.Info.Total.key()
			if _, seen := found[k]; known && k != prev && model != "" && want[k] && !seen {
				found[k] = model
			}
			prev, known = k, true
		}
		return true
	})
	return found
}

// CodexRunning is the model and reasoning effort a codex session is
// running: those of the last turn_context record in the rollout file of
// its newest run thread. The thread id ties the rollout to this instance,
// so another session in the same folder never answers for it. Only the end
// of the file is read, and only those two fields are kept. Either is empty
// when it can't be told: no run yet, no rollout, or no turn_context near
// enough to the end. It is never filled from codex's configured default.
func CodexRunning(ctx context.Context, src Source) (model, effort string) {
	threads, _ := codexReader{}.Threads(ctx, src)
	if len(threads) == 0 {
		return "", ""
	}
	path := codexRollout(src.Home, threads[0].ID)
	if path == "" {
		return "", ""
	}
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", ""
	}
	tailScan(f, info.Size(), func(w io.Reader, cut bool) bool {
		var found bool
		model, effort, found = codexLastTurnContext(w, cut)
		return found
	})
	return model, effort
}

// codexLastTurnContext returns the model and effort of r's last
// turn_context record. When cut is true r starts mid-file, so its first
// line, which may be cut short, is skipped.
func codexLastTurnContext(r io.Reader, cut bool) (model, effort string, found bool) {
	_ = eachTailLine(r, cut, codexMaxLine, func(b []byte) bool {
		if !bytes.Contains(b, []byte(`"turn_context"`)) {
			return true
		}
		var rec struct {
			Type    string `json:"type"`
			Payload struct {
				Model  string `json:"model"`
				Effort string `json:"effort"`
			} `json:"payload"`
		}
		if json.Unmarshal(b, &rec) != nil || rec.Type != "turn_context" || rec.Payload.Model == "" {
			return true
		}
		model, effort, found = rec.Payload.Model, rec.Payload.Effort, true
		return true
	})
	return model, effort, found
}
