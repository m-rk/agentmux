package transcript

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sort"
	"sync/atomic"

	"github.com/m-rk/agentmux/daemon/internal/threadwatch"
)

const (
	// MaxInputStringBytes caps each string inside a tool call's input; longer
	// strings keep their head and tail around a marker, as message text does.
	MaxInputStringBytes = 1024
	// MaxInputBytes caps a tool call's whole input once encoded. Past it the
	// largest top-level fields are dropped until it fits, and the call is
	// marked InputTruncated.
	MaxInputBytes = 4 * 1024
	// maxRawInputBytes bounds an input held uncleaned until its page is
	// built. A bigger one (a file's whole content, say) is cleaned at once,
	// so a long transcript doesn't keep every big input in memory.
	maxRawInputBytes = 16 * 1024
)

// cleanInputCalls counts CleanInput runs, so a test can check a read only
// cleans the inputs of the page it returns.
var cleanInputCalls atomic.Int64

// secretInputKey matches input field names whose string values are dropped
// whole, on top of the pattern redaction every string gets: a password
// field's value need not look like any known token to be one.
var secretInputKey = regexp.MustCompile(`(?i)(api[_-]?key|secret|passw(or)?d|bearer|authorization|credential|cookie|private[_-]?key|(^|[_-])token$|^token[_-])`)

// CleanInput returns a tool call's input (a JSON object) redacted and capped,
// and whether anything was dropped to fit MaxInputBytes. Every string passes
// through threadwatch.Redact, strings under a secret-looking key become
// "[redacted]", and each string is capped at MaxInputStringBytes. Input that
// is empty, not JSON, or not an object returns nil.
func CleanInput(raw json.RawMessage) (json.RawMessage, bool) {
	cleanInputCalls.Add(1)
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var in map[string]any
	if dec.Decode(&in) != nil || in == nil {
		return nil, false
	}
	for k, v := range in {
		in[k] = cleanInputValue(k, v)
	}
	out := encodeInput(in)
	if len(out) <= MaxInputBytes {
		return out, false
	}
	// Drop the largest fields first: small ones (paths, captions, flags)
	// are the ones a reader most likely wants.
	sizes := map[string]int{}
	keys := make([]string, 0, len(in))
	for k, v := range in {
		sizes[k] = len(encodeInput(v))
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if sizes[keys[i]] != sizes[keys[j]] {
			return sizes[keys[i]] > sizes[keys[j]]
		}
		return keys[i] < keys[j]
	})
	for _, k := range keys {
		delete(in, k)
		if out = encodeInput(in); len(out) <= MaxInputBytes {
			break
		}
	}
	if len(in) == 0 {
		return nil, true
	}
	return out, true
}

func cleanInputValue(key string, v any) any {
	switch t := v.(type) {
	case string:
		if key != "" && secretInputKey.MatchString(key) && t != "" {
			return "[redacted]"
		}
		// Cap before redacting so a huge string costs no more than a
		// short one. The margin keeps the cut, where a secret might be
		// split, out of what the final cap keeps.
		return capMiddle(threadwatch.Redact(capMiddle(t, 2*MaxInputStringBytes)), MaxInputStringBytes)
	case map[string]any:
		for k, sub := range t {
			t[k] = cleanInputValue(k, sub)
		}
		return t
	case []any:
		for i, sub := range t {
			// Array elements inherit the field's name, so a "tokens" list
			// of secrets is treated like a "token" field.
			t[i] = cleanInputValue(key, sub)
		}
		return t
	default:
		return v
	}
}

// encodeInput marshals v without HTML escaping, so paths and captions read as
// written. Values come from a decoded document, so encoding cannot fail.
func encodeInput(v any) json.RawMessage {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return nil
	}
	return json.RawMessage(bytes.TrimRight(buf.Bytes(), "\n"))
}

// newToolCall builds a ToolCall for a tool use. Readers parse a whole
// thread but return one page, so the input is kept raw and cleaned by
// PageFrom only for the page's messages; big inputs are cleaned now.
func newToolCall(name, summary string, input json.RawMessage) ToolCall {
	if len(input) > maxRawInputBytes {
		in, cut := CleanInput(input)
		return ToolCall{Name: name, Summary: summary, Input: in, InputTruncated: cut}
	}
	tc := ToolCall{Name: name, Summary: summary}
	if len(bytes.TrimSpace(input)) > 0 {
		tc.rawInput = input
	}
	return tc
}

// cleanPageInputs cleans the raw inputs of msgs' tool calls, giving each
// message its own Tools slice so the thread's full list is left alone.
func cleanPageInputs(msgs []Message) {
	for i := range msgs {
		if len(msgs[i].Tools) == 0 {
			continue
		}
		tools := append([]ToolCall(nil), msgs[i].Tools...)
		for j := range tools {
			if tools[j].rawInput != nil {
				tools[j].Input, tools[j].InputTruncated = CleanInput(tools[j].rawInput)
				tools[j].rawInput = nil
			}
		}
		msgs[i].Tools = tools
	}
}
