package transcript

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/claudefiles"
)

// A Claude Code transcript only grows, and a long session's file runs to
// hundreds of megabytes, most of it base64 images and tool output. Read
// therefore parses a window at the end of the file, doubling it until the
// window holds the page, so a read costs about the same however big the
// file is. Image data is cut out of each line before it is parsed and
// reported as an ImageRef instead.

// claudeTailWindow is the first window Read parses from the end of a file.
const claudeTailWindow = 1 << 20

// claudeKey places a message in its file: the byte offset of the line it
// starts on, and its index among the messages that line starts. Keys order
// messages the way a whole-file parse does, and a key is the cursor for
// the messages before it.
type claudeKey struct {
	off int64
	idx int
}

func (k claudeKey) less(o claudeKey) bool {
	return k.off < o.off || (k.off == o.off && k.idx < o.idx)
}

func (k claudeKey) cursor() string { return fmt.Sprintf("@%d.%d", k.off, k.idx) }

// parseClaudeCursor reads an "@off.idx" cursor; ok is false for none. A
// legacy index cursor (a plain number) is refused: serving it meant parsing
// the whole transcript, which runs to gigabytes, and every page has
// returned the offset form for a long time. A caller holding one starts
// again from the newest page.
func parseClaudeCursor(c string) (k claudeKey, ok bool, err error) {
	if c == "" {
		return claudeKey{}, false, nil
	}
	rest, isKey := strings.CutPrefix(c, "@")
	if !isKey {
		return claudeKey{}, false, fmt.Errorf("%w: %q is an old-style cursor; read again without one", ErrBadCursor, c)
	}
	o, i, found := strings.Cut(rest, ".")
	off, err1 := strconv.ParseInt(o, 10, 64)
	idx, err2 := strconv.Atoi(i)
	if !found || err1 != nil || err2 != nil || off < 0 || idx < 0 || k.cursorOf(off, idx) != c {
		return claudeKey{}, false, fmt.Errorf("%w: %q", ErrBadCursor, c)
	}
	return claudeKey{off, idx}, true, nil
}

func (claudeKey) cursorOf(off int64, idx int) string { return claudeKey{off, idx}.cursor() }

// claudeLinesParsed counts lines Read parses, so a test can check a read
// of the newest page doesn't walk the whole file.
var claudeLinesParsed atomic.Int64

// claudeMidTurn is a message Claude Code took mid-turn: a queue-operation
// remove marked absorbed_mid_turn rather than a user record. It is resolved
// after the pass so a matching queued user record doesn't produce a
// duplicate and its file position can be merged in order.
type claudeMidTurn struct {
	key claudeKey
	msg Message
}

// claudeParse turns JSONL lines into messages, in file order.
type claudeParse struct {
	thread  string
	all     []Message
	keys    []claudeKey
	turn    []bool            // all[i] is a person's prompt, which starts a turn
	byMsgID map[string]int    // assistant message.id -> index in all
	toolIDs map[string]string // tool_use id -> tool name
	// queued holds the text of user records marked promptSource queued;
	// midTurn holds absorbed mid-turn messages until finish merges them.
	queued  []string
	midTurn []claudeMidTurn
	// update is one past the index in all of the newest message that so far
	// holds only a progress update, 0 for none (see finish).
	update int
}

func newClaudeParse(thread string) *claudeParse {
	return &claudeParse{thread: thread, byMsgID: map[string]int{}, toolIDs: map[string]string{}}
}

func (p *claudeParse) add(k claudeKey, turn bool, m Message) {
	p.all = append(p.all, m)
	p.keys = append(p.keys, k)
	p.turn = append(p.turn, turn)
}

// line parses one JSONL line found at byte offset off.
func (p *claudeParse) line(off int64, b []byte) {
	claudeLinesParsed.Add(1)
	b, sizes := stripClaudeImages(b)
	var l claudeLine
	if json.Unmarshal(b, &l) != nil || l.IsSidechain || l.IsMeta {
		return
	}
	ts, _ := time.Parse(time.RFC3339Nano, l.Timestamp)
	top, nested := claudeImages(l.Message.Content, sizes)
	k := claudeKey{off: off}
	switch l.Type {
	case "assistant":
		text, tools := claudeAssistantParts(l.Message.Content, l.ThinkingDisplay, p.toolIDs)
		images := append(top, nested...)
		model, usage := l.modelUsage()
		if text == "" && len(tools) == 0 && len(images) == 0 {
			return
		}
		update := l.ThinkingDisplay == claudeUpdates && text != "" && len(tools) == 0
		if i, ok := p.byMsgID[l.Message.ID]; ok && l.Message.ID != "" {
			if p.update == i+1 && !update {
				p.update = 0
			}
			m := &p.all[i]
			if text != "" {
				if m.Text != "" {
					text = m.Text + "\n" + text
				}
				m.Text = text
			}
			m.Tools = append(m.Tools, tools...)
			m.Images = append(m.Images, images...)
			// The lines of one reply each carry its whole usage: replace,
			// never add.
			if model != "" {
				m.Model = model
			}
			if usage != nil {
				m.Usage = usage
			}
			return
		}
		if l.Message.ID != "" {
			p.byMsgID[l.Message.ID] = len(p.all)
		}
		p.add(k, false, Message{ID: firstNonEmpty(l.Message.ID, l.UUID), Thread: p.thread, Role: RoleAssistant, Time: ts, Text: text, Tools: tools, Images: images, Model: model, Usage: usage, Untrusted: true})
		if update {
			p.update = len(p.all)
		}
	case "user":
		text, results, hasResult := claudeUserParts(l.Message.Content)
		if hasResult {
			var tools []ToolCall
			for _, r := range results {
				tc := ToolCall{Name: p.toolIDs[r.ToolUseID], Error: r.IsError}
				if tc.Name == "" {
					tc.Name = "tool"
				}
				tools = append(tools, tc)
			}
			p.add(k, false, Message{ID: l.UUID, Thread: p.thread, Role: RoleTool, Time: ts, Tools: tools, Images: nested, Untrusted: true})
			k.idx++
		}
		if (text != "" && !claudeCommandRecord(text)) || (text == "" && len(top) > 0) {
			role := RoleUser
			if l.IsCompactSummary || claudeHarnessNote(text) {
				role = RoleSystem
			}
			clean := CleanText(text)
			p.add(k, role == RoleUser && !hasResult, Message{ID: l.UUID, Thread: p.thread, Role: role, Time: ts, Text: clean, Images: top, Untrusted: true})
			if l.PromptSource == "queued" && clean != "" {
				p.queued = append(p.queued, clean)
			}
		}
	case "system":
		if text := claudeContentString(l.Message.Content); text != "" {
			p.add(k, false, Message{ID: l.UUID, Thread: p.thread, Role: RoleSystem, Time: ts, Text: CleanText(text), Untrusted: true})
		}
	case "queue-operation":
		if l.Operation != "remove" || (l.Reason != "absorbed_mid_turn" && l.Reason != "") {
			return
		}
		text := claudeContentString(l.Content)
		if text == "" || claudeOtherSessionMessage(text) || claudeCommandRecord(text) {
			return
		}
		role := RoleUser
		if claudeHarnessNote(text) {
			role = RoleSystem
		}
		p.midTurn = append(p.midTurn, claudeMidTurn{
			key: k,
			msg: Message{Thread: p.thread, Role: role, Time: ts, Text: CleanText(text), Untrusted: true},
		})
	}
}

// finish merges the absorbed mid-turn messages into the file-ordered
// messages. A message Claude Code also recorded as a queued user prompt is
// already there as that user record, so its mid-turn copy is dropped rather
// than returned twice. Messages from other sessions never get this far (see
// claudeOtherSessionMessage).
//
// It also holds back a progress update that is the newest thing in the
// transcript. Claude Code writes the update's line seconds before the line of
// the tool call it goes with, and until then it would read as a finished
// reply. The next line of any message lets it through.
func (p *claudeParse) finish() {
	if n := len(p.all); n > 0 && p.update == n {
		p.all, p.keys, p.turn = p.all[:n-1], p.keys[:n-1], p.turn[:n-1]
	}
	if len(p.midTurn) == 0 {
		return
	}
	used := make([]bool, len(p.queued))
	kept := make([]claudeMidTurn, 0, len(p.midTurn))
	for _, m := range p.midTurn {
		duplicate := false
		for i, q := range p.queued {
			if !used[i] && q == m.msg.Text {
				used[i], duplicate = true, true
				break
			}
		}
		if !duplicate {
			kept = append(kept, m)
		}
	}
	if len(kept) == 0 {
		return
	}
	type entry struct {
		key  claudeKey
		turn bool
		msg  Message
	}
	entries := make([]entry, 0, len(p.all)+len(kept))
	for i, m := range p.all {
		entries = append(entries, entry{key: p.keys[i], turn: p.turn[i], msg: m})
	}
	for _, m := range kept {
		entries = append(entries, entry{key: m.key, turn: false, msg: m.msg})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].key.less(entries[j].key) })
	p.all = p.all[:0]
	p.keys = p.keys[:0]
	p.turn = p.turn[:0]
	for _, e := range entries {
		p.all = append(p.all, e.msg)
		p.keys = append(p.keys, e.key)
		p.turn = append(p.turn, e.turn)
	}
}

// Read returns a page of the thread's messages. Tool results become their
// own RoleTool messages carrying a ToolCall named after the originating
// tool use (Summary holds a short error excerpt only when Error is set).
// Cursors are "@off.idx" keys; a legacy index cursor is still accepted.
func (claudeReader) Read(ctx context.Context, src Source, thread, cursor string, limit int) (Page, error) {
	if thread == "" {
		files, err := claudefiles.List(src.Home, src.Workdir)
		if err != nil {
			return Page{}, err
		}
		if len(files) == 0 {
			return Page{}, ErrNoThread
		}
		thread = files[0].ID
	}
	if !validThreadID(thread) {
		return Page{}, fmt.Errorf("%w: %q", ErrNoThread, thread)
	}
	key, keyed, err := parseClaudeCursor(cursor)
	if err != nil {
		return Page{}, err
	}
	f, err := os.Open(claudefiles.Path(src.Home, src.Workdir, thread))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Page{}, fmt.Errorf("%w: %q", ErrNoThread, thread)
		}
		return Page{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Page{}, err
	}
	size := info.Size()
	if !keyed {
		key = claudeKey{off: size}
	} else if key.off > size {
		return Page{}, fmt.Errorf("%w: %q", ErrBadCursor, cursor)
	}
	limit = ClampLimit(limit)
	for window := int64(claudeTailWindow); ; window *= 2 {
		start := key.off - window
		if start < 0 {
			start = 0
		}
		p, err := claudeParseFrom(ctx, f, start, size, thread)
		if err != nil {
			return Page{}, err
		}
		// Messages before the window's first prompt may lack lines that
		// lie before the window (an assistant reply's earlier parts, the
		// tool use a result answers), so they don't count unless the
		// window reaches the start of the file.
		first := 0
		if start > 0 {
			first = len(p.all)
			for i, t := range p.turn {
				if t {
					first = i
					break
				}
			}
		}
		var page []Message
		var pageKeys []claudeKey
		for i := first; i < len(p.all); i++ {
			if p.keys[i].less(key) {
				page = append(page, p.all[i])
				pageKeys = append(pageKeys, p.keys[i])
			}
		}
		if len(page) <= limit && start > 0 {
			continue
		}
		out := Page{Thread: thread}
		if len(page) > limit {
			page, pageKeys = page[len(page)-limit:], pageKeys[len(pageKeys)-limit:]
			out.Older = pageKeys[0].cursor()
		}
		out.Messages = append([]Message{}, page...)
		cleanPageInputs(out.Messages)
		return out, nil
	}
}

// claudeParseFrom parses f from the first line starting at or after start
// up to size (a line still being written past size is left out).
func claudeParseFrom(ctx context.Context, f *os.File, start, size int64, thread string) (*claudeParse, error) {
	p := newClaudeParse(thread)
	r := io.NewSectionReader(f, 0, size)
	base := start
	if start > 0 {
		// Back up one byte: if start is a line's first byte, the line
		// before ends there and the skip below lands on start itself.
		base = start - 1
	}
	if _, err := r.Seek(base, io.SeekStart); err != nil {
		return nil, err
	}
	skip := start > 0
	err := eachLineAt(r, claudeMaxLine, func(off int64, b []byte) bool {
		if ctx.Err() != nil {
			return false
		}
		if skip {
			skip = false
			return true
		}
		p.line(base+off, b)
		return true
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.finish()
	return p, nil
}

// stripClaudeImages cuts base64 image data out of a JSONL line without
// decoding it, so parsing doesn't scan megabytes of it, and returns the
// length of each data string it cut from message content, in order. It
// cuts the "data" of {"type":"base64", ...} sources and the copy Claude
// Code keeps in toolUseResult's "file":{"base64": ...}; the reader never
// reads the latter, so only the former are returned.
func stripClaudeImages(b []byte) ([]byte, []int) {
	srcMark, fileMark := []byte(`"type":"base64"`), []byte(`"file":{"base64":"`)
	if !bytes.Contains(b, srcMark) && !bytes.Contains(b, fileMark) {
		return b, nil
	}
	var out []byte
	var sizes []int
	rest := b
	for {
		si, fi := bytes.Index(rest, srcMark), bytes.Index(rest, fileMark)
		if si < 0 && fi < 0 {
			break
		}
		var valStart int
		isSource := si >= 0 && (fi < 0 || si < fi)
		if isSource {
			// The data key must be in the same object: no brace between.
			after := rest[si+len(srcMark):]
			di := bytes.Index(after, []byte(`"data":"`))
			if di < 0 || bytes.ContainsAny(after[:di], "{}") {
				out = append(out, rest[:si+len(srcMark)]...)
				rest = after
				continue
			}
			valStart = si + len(srcMark) + di + len(`"data":"`)
		} else {
			valStart = fi + len(fileMark)
		}
		end := bytes.IndexByte(rest[valStart:], '"')
		if end < 0 || bytes.IndexByte(rest[valStart:valStart+end], '\\') >= 0 {
			// Not plain base64: leave it for the JSON parser.
			out = append(out, rest[:valStart]...)
			rest = rest[valStart:]
			continue
		}
		out = append(out, rest[:valStart]...)
		if isSource {
			sizes = append(sizes, end)
		}
		rest = rest[valStart+end:]
	}
	return append(out, rest...), sizes
}

// ImageRef points at an image in a message without carrying its data.
// Part is the image's path in the record's content, such as "content[1]"
// or "content[0].content[2]" (an image inside a tool result); MediaType is
// as recorded; Bytes is the decoded size.
type ImageRef struct {
	Part      string `json:"part"`
	MediaType string `json:"media_type,omitempty"`
	Bytes     int    `json:"bytes"`
}

// claudeImages lists a content array's images: top-level ones and those
// inside tool results. sizes are the lengths stripClaudeImages cut, in
// the order the images appear.
func claudeImages(raw json.RawMessage, sizes []int) (top, nested []ImageRef) {
	if !bytes.Contains(raw, []byte(`"image"`)) {
		return nil, nil
	}
	type block struct {
		Type   string `json:"type"`
		Source *struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
		} `json:"source"`
		Content json.RawMessage `json:"content"`
	}
	var blocks []block
	if json.Unmarshal(raw, &blocks) != nil {
		return nil, nil
	}
	ref := func(path string, b block) (ImageRef, bool) {
		if b.Type != "image" || b.Source == nil || b.Source.Type != "base64" {
			return ImageRef{}, false
		}
		n := len(b.Source.Data)
		if n == 0 && len(sizes) > 0 {
			n, sizes = sizes[0], sizes[1:]
		}
		return ImageRef{Part: path, MediaType: b.Source.MediaType, Bytes: base64Decoded(n)}, true
	}
	for i, b := range blocks {
		path := fmt.Sprintf("content[%d]", i)
		if r, ok := ref(path, b); ok {
			top = append(top, r)
			continue
		}
		if b.Type != "tool_result" || len(b.Content) == 0 || b.Content[0] != '[' {
			continue
		}
		var inner []block
		if json.Unmarshal(b.Content, &inner) != nil {
			continue
		}
		for j, ib := range inner {
			if r, ok := ref(fmt.Sprintf("%s.content[%d]", path, j), ib); ok {
				nested = append(nested, r)
			}
		}
	}
	return top, nested
}

// base64Decoded estimates the decoded size of n bytes of padded base64.
func base64Decoded(n int) int { return n / 4 * 3 }
