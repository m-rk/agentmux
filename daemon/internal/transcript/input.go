package transcript

import (
	"bytes"
	"encoding/json"
	"regexp"
	"sort"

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
)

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
		return capMiddle(threadwatch.Redact(t), MaxInputStringBytes)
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

// newToolCall builds a ToolCall for a tool use with its cleaned input.
func newToolCall(name, summary string, input json.RawMessage) ToolCall {
	in, cut := CleanInput(input)
	return ToolCall{Name: name, Summary: summary, Input: in, InputTruncated: cut}
}
