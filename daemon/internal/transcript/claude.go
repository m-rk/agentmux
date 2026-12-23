package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func init() { register("claude-code", claudeReader{}) }

// claudeReader reads Claude Code's JSONL transcripts under
// <Home>/.claude/projects/<slug>/*.jsonl, one file per Claude session.
type claudeReader struct{}

const (
	// claudeMaxLine caps one JSONL line. Longer lines (huge tool results,
	// pasted files) are skipped rather than failing the read.
	claudeMaxLine = 32 << 20
	// claudeTitleScan bounds how many of the newest threads Threads scans
	// for a title; older ones are listed without one to keep listing cheap.
	claudeTitleScan = 50
)

// claudeProjectSlug mirrors threadwatch's: the working directory with '/'
// and '.' replaced by '-', which is how Claude Code names its project dir.
func claudeProjectSlug(workdir string) string {
	slug := strings.ReplaceAll(workdir, "/", "-")
	return strings.ReplaceAll(slug, ".", "-")
}

func claudeDir(src Source) string {
	return filepath.Join(src.Home, ".claude", "projects", claudeProjectSlug(src.Workdir))
}

// claudeLine is the subset of a JSONL record the reader uses.
type claudeLine struct {
	Type        string `json:"type"`
	Timestamp   string `json:"timestamp"`
	UUID        string `json:"uuid"`
	IsSidechain bool   `json:"isSidechain"`
	IsMeta      bool   `json:"isMeta"`
	// IsCompactSummary marks the synthetic user message holding the summary
	// Claude Code writes when it compacts a conversation.
	IsCompactSummary bool   `json:"isCompactSummary"`
	Summary          string `json:"summary"`
	CustomTitle      string `json:"customTitle"`
	AITitle          string `json:"aiTitle"`
	// PromptSource says where a user-role line came from ("typed",
	// "queued", "system"); "queued" marks a message that waited in Claude
	// Code's input queue and was later delivered as a prompt.
	PromptSource string `json:"promptSource"`
	// Operation, Reason and Content belong to queue-operation records,
	// which log input handling while a turn runs. A remove with reason
	// absorbed_mid_turn carries a message the session took mid-turn.
	Operation string          `json:"operation"`
	Reason    string          `json:"reason"`
	Content   json.RawMessage `json:"content"`
	Message   struct {
		ID      string          `json:"id"`
		Content json.RawMessage `json:"content"`
		Model   string          `json:"model"`
		Usage   *claudeUsage    `json:"usage"`
	} `json:"message"`
}

// claudeUsage is the part of message.usage the reader reports. Every line
// of a split reply repeats the whole reply's usage.
type claudeUsage struct {
	Input      *int64 `json:"input_tokens"`
	Output     *int64 `json:"output_tokens"`
	CacheRead  *int64 `json:"cache_read_input_tokens"`
	CacheWrite *int64 `json:"cache_creation_input_tokens"`
}

// modelUsage is the line's model and token use. A synthetic reply (an error
// or notice the CLI wrote itself) came from no model and has neither.
func (l *claudeLine) modelUsage() (string, *Usage) {
	if l.Message.Model == "<synthetic>" {
		return "", nil
	}
	if l.Message.Usage == nil {
		return l.Message.Model, nil
	}
	return l.Message.Model, Usage(*l.Message.Usage).orNil()
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
}

// eachLine calls fn for every line of r, tolerating lines of any length up
// to max (longer ones are skipped). fn returning false stops the walk.
func eachLine(r io.Reader, max int, fn func([]byte) bool) error {
	return eachLineAt(r, max, func(_ int64, b []byte) bool { return fn(b) })
}

// eachLineAt is eachLine that also passes each line's byte offset in r.
func eachLineAt(r io.Reader, max int, fn func(int64, []byte) bool) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var buf []byte
	skipping := false
	var off, start int64
	for {
		chunk, err := br.ReadSlice('\n')
		off += int64(len(chunk))
		if !skipping {
			buf = append(buf, chunk...)
			if len(buf) > max {
				buf, skipping = nil, true
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(buf) > 0 && !skipping {
			if !fn(start, bytes.TrimRight(buf, "\r\n")) {
				return nil
			}
		}
		buf, skipping = buf[:0], false
		start = off
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// claudeFiles lists the session's transcript files, newest first.
func claudeFiles(src Source) (paths []string, mod map[string]time.Time, err error) {
	entries, err := os.ReadDir(claudeDir(src))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	mod = map[string]time.Time{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		paths = append(paths, id)
		mod[id] = info.ModTime()
	}
	sort.Slice(paths, func(i, j int) bool {
		if !mod[paths[i]].Equal(mod[paths[j]]) {
			return mod[paths[i]].After(mod[paths[j]])
		}
		return paths[i] < paths[j]
	})
	return paths, mod, nil
}

// Threads lists one thread per file. Messages is always 0: counting would
// mean a full scan of every file. Titles come from custom-title, ai-title or
// summary records, else the first real user message, for the newest
// claudeTitleScan threads only.
func (claudeReader) Threads(ctx context.Context, src Source) ([]Thread, error) {
	ids, mod, err := claudeFiles(src)
	if err != nil {
		return nil, err
	}
	out := make([]Thread, 0, len(ids))
	for i, id := range ids {
		t := Thread{ID: id, Updated: mod[id]}
		if i < claudeTitleScan {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			t.Title = claudeTitle(filepath.Join(claudeDir(src), id+".jsonl"))
		}
		out = append(out, t)
	}
	return out, nil
}

// Titles: a transcript up to claudeTitleWhole is read whole; a bigger one
// only its first claudeTitleHead bytes (where the first prompt is) and its
// last claudeTitleTail (where newer title records are). A title record only
// in the middle of a big file is missed, and the next record found wins.
const (
	claudeTitleWhole = 8 << 20
	claudeTitleHead  = 1 << 20
	claudeTitleTail  = 4 << 20
)

func claudeTitle(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	return claudeTitleAt(f, info.Size())
}

// claudeTitleAt is claudeTitle for a transcript of size bytes in r.
func claudeTitleAt(r io.ReaderAt, size int64) string {
	var t claudeTitles
	if size <= claudeTitleWhole {
		t.scan(io.NewSectionReader(r, 0, size), false)
	} else {
		t.scan(io.NewSectionReader(r, 0, claudeTitleHead), false)
		t.scan(io.NewSectionReader(r, size-claudeTitleTail, claudeTitleTail), true)
	}
	for _, s := range []string{t.custom, t.ai, t.summary, t.first} {
		if s = CleanSummary(s); s != "" {
			return s
		}
	}
	return ""
}

// claudeTitles collects a transcript's title records and first prompt.
type claudeTitles struct{ custom, ai, summary, first string }

// scan reads one stretch of a transcript; cut means it starts mid-file, so
// its first line is skipped. A line cut short at the stretch's end fails
// to parse and is skipped too.
func (t *claudeTitles) scan(r io.Reader, cut bool) {
	_ = eachTailLine(r, cut, claudeMaxLine, func(b []byte) bool {
		// Cheap prefilter before parsing: only title records and (until
		// found) user lines matter.
		isTitle := bytes.Contains(b, []byte(`"customTitle"`)) || bytes.Contains(b, []byte(`"aiTitle"`)) || bytes.Contains(b, []byte(`"type":"summary"`))
		if !isTitle && (t.first != "" || !bytes.Contains(b, []byte(`"type":"user"`))) {
			return true
		}
		var l claudeLine
		if json.Unmarshal(b, &l) != nil {
			return true
		}
		switch {
		case l.CustomTitle != "":
			t.custom = l.CustomTitle
		case l.AITitle != "":
			t.ai = l.AITitle
		case l.Type == "summary" && l.Summary != "":
			t.summary = l.Summary
		case l.Type == "user" && t.first == "" && !l.IsMeta && !l.IsSidechain && !l.IsCompactSummary:
			if text, _, _ := claudeUserParts(l.Message.Content); text != "" && !claudeCommandRecord(text) && !claudeHarnessNote(text) {
				t.first = text
			}
		}
		return true
	})
}

// validThreadID rejects ids that could escape the session directory.
func validThreadID(id string) bool {
	return id != "" && id != "." && !strings.Contains(id, "..") && !strings.ContainsAny(id, `/\`) && !strings.ContainsRune(id, 0)
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// claudeContentString returns content when it is a plain JSON string.
func claudeContentString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

// claudeAssistantParts extracts a line's text and tool uses, dropping
// thinking blocks, and records tool names by id for later results. Text is
// already cleaned.
func claudeAssistantParts(raw json.RawMessage, toolIDs map[string]string) (string, []ToolCall) {
	var blocks []claudeBlock
	if json.Unmarshal(raw, &blocks) != nil {
		if s := claudeContentString(raw); s != "" {
			return CleanText(s), nil
		}
		return "", nil
	}
	var texts []string
	var tools []ToolCall
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if t := CleanText(b.Text); t != "" {
				texts = append(texts, t)
			}
		case "tool_use":
			toolIDs[b.ID] = b.Name
			tools = append(tools, newToolCall(b.Name, toolInputSummary(b.Input), b.Input))
		}
	}
	return strings.Join(texts, "\n"), tools
}

// claudeUserParts splits user content into plain text (uncleaned) and
// tool_result blocks.
func claudeUserParts(raw json.RawMessage) (text string, results []claudeBlock, hasResult bool) {
	if s := claudeContentString(raw); s != "" {
		return s, nil, false
	}
	var blocks []claudeBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return "", nil, false
	}
	var texts []string
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				texts = append(texts, b.Text)
			}
		case "tool_result":
			results = append(results, b)
		}
	}
	return strings.Join(texts, "\n"), results, len(results) > 0
}

// toolSummaryKeys are the input fields that best describe a tool call, in
// priority order. Both Claude Code (file_path) and opencode (filePath)
// spellings are listed.
var toolSummaryKeys = []string{"command", "file_path", "filePath", "path", "pattern", "description", "query", "url", "prompt", "subagent_type", "name"}

// toolInputSummary picks the most telling string field of a tool input.
// Never the whole input.
func toolInputSummary(raw json.RawMessage) string {
	var in map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &in) != nil {
		return ""
	}
	for _, k := range toolSummaryKeys {
		if s, ok := in[k].(string); ok && strings.TrimSpace(s) != "" {
			return CleanSummary(s)
		}
	}
	return ""
}

// claudeCommandRecord reports a user-role line that records a local slash
// command (its name, its output, or the caveat Claude Code writes around
// them) rather than anything a person or agent said.
func claudeCommandRecord(text string) bool {
	for _, p := range []string{"<command-name>", "<command-message>", "<local-command-"} {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}

// claudeHarnessNote reports a user-role line the harness injected, such as a
// background task notification; it is kept, as a system message.
func claudeHarnessNote(text string) bool {
	return strings.HasPrefix(text, "<task-notification>")
}

// claudeOtherSessionMessage reports a message sent by another Claude session
// (a cross-session relay or a subagent hand-back). It is never the person at
// this session, so read leaves it out instead of showing it as their input.
func claudeOtherSessionMessage(text string) bool {
	for _, p := range []string{"<cross-session-message", "<agent-message", "[Cross-session "} {
		if strings.HasPrefix(text, p) {
			return true
		}
	}
	return false
}

// ClaudeModel is the model the newest Claude session of src's workdir last
// answered with, read from the newest transcript's assistant records
// (synthetic CLI replies are skipped). "" means no assistant reply yet.
func ClaudeModel(src Source) (string, error) {
	model, _, err := ClaudeModelAndSpeed(src)
	return model, err
}

// ClaudeModelAndSpeed is ClaudeModel plus the speed ("standard" or "fast")
// recorded on that same newest assistant reply (message.usage.speed), empty
// when the transcript predates the field. Only the end of the transcript is
// read (see tailScan): both are empty when no assistant reply is near
// enough to the end.
func ClaudeModelAndSpeed(src Source) (string, string, error) {
	ids, _, err := claudeFiles(src)
	if err != nil || len(ids) == 0 {
		return "", "", err
	}
	f, err := os.Open(filepath.Join(claudeDir(src), ids[0]+".jsonl"))
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", "", err
	}
	return claudeModelAndSpeedAt(f, info.Size())
}

// claudeModelAndSpeedAt reads the newest assistant reply's model and speed
// from the end of a transcript of size bytes.
func claudeModelAndSpeedAt(r io.ReaderAt, size int64) (model, speed string, err error) {
	tailScan(r, size, func(w io.Reader, cut bool) bool {
		found := false
		err = eachTailLine(w, cut, claudeMaxLine, func(line []byte) bool {
			if !bytes.Contains(line, []byte(`"assistant"`)) {
				return true
			}
			var rec struct {
				Type    string `json:"type"`
				Message struct {
					Model string `json:"model"`
					Usage struct {
						Speed string `json:"speed"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &rec) == nil && rec.Type == "assistant" && rec.Message.Model != "" && rec.Message.Model != "<synthetic>" {
				model, speed, found = rec.Message.Model, rec.Message.Usage.Speed, true
			}
			return true
		})
		return found || err != nil
	})
	return model, speed, err
}
