package transcript

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func decodeInput(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("input %s: %v", raw, err)
	}
	return m
}

func TestCleanInputRedactsAndKeepsShape(t *testing.T) {
	raw := json.RawMessage(`{"files":["/s/a<b>.png"],"caption":"see sk-ant-FAKEFAKEFAKE here","n":12345678901234567890,` +
		`"opts":{"api_key":"plainvalue","github_token":"x1","max_tokens":5,"headers":["Authorization: Bearer abcdefghijkl"]}}`)
	in, cut := CleanInput(raw)
	if cut {
		t.Fatal("small input marked truncated")
	}
	s := string(in)
	for _, leak := range []string{"FAKEFAKE", "plainvalue", "x1", "abcdefghijkl"} {
		if strings.Contains(s, leak) {
			t.Errorf("leaked %q: %s", leak, s)
		}
	}
	for _, keep := range []string{`"/s/a<b>.png"`, `12345678901234567890`, `"max_tokens":5`, `"caption":"see [redacted] here"`} {
		if !strings.Contains(s, keep) {
			t.Errorf("missing %s: %s", keep, s)
		}
	}
}

func TestCleanInputCaps(t *testing.T) {
	long := strings.Repeat("x", 3*MaxInputStringBytes)
	in, cut := CleanInput(json.RawMessage(`{"content":"` + long + `"}`))
	if cut || len(in) > MaxInputStringBytes+64 || !strings.Contains(string(in), "[truncated]") {
		t.Fatalf("string cap: cut=%v len=%d", cut, len(in))
	}

	// Many capped strings overflow MaxInputBytes: the biggest go first and
	// the small fields a reader wants (paths, caption) stay.
	fields := []string{`"files":["/s/a.png"]`, `"caption":"hi"`}
	for i := 0; i < 8; i++ {
		fields = append(fields, `"blob`+string(rune('a'+i))+`":"`+long+`"`)
	}
	in, cut = CleanInput(json.RawMessage("{" + strings.Join(fields, ",") + "}"))
	if !cut || len(in) > MaxInputBytes {
		t.Fatalf("total cap: cut=%v len=%d", cut, len(in))
	}
	m := decodeInput(t, in)
	if m["caption"] != "hi" || m["files"] == nil {
		t.Fatalf("small fields dropped: %s", in)
	}
}

func TestCleanInputRejectsNonObjects(t *testing.T) {
	for _, raw := range []string{``, `  `, `null`, `"str"`, `[1,2]`, `{bad`} {
		if in, cut := CleanInput(json.RawMessage(raw)); in != nil || cut {
			t.Errorf("%q: got %s %v", raw, in, cut)
		}
	}
}

// A Claude transcript's SendUserFile call keeps its paths and caption, and
// records written before inputs were kept (no input, odd input) still read.
func TestClaudeToolInputs(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".claude", "projects", "-work-proj-x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"send me the chart"}}`,
		`{"type":"assistant","uuid":"a1","message":{"role":"assistant","content":[{"type":"text","text":"Here."},` +
			`{"type":"tool_use","id":"t1","name":"SendUserFile","input":{"files":["/scratch/chart.png"],"status":"normal","caption":"Weekly chart"}},` +
			`{"type":"tool_use","id":"t2","name":"Bash"},` +
			`{"type":"tool_use","id":"t3","name":"Odd","input":"not an object"}]}}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "sess-files.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := Source{Instance: "i", Agent: "claude-code", Workdir: testWorkdir, Home: home}
	p, err := claudeReader{}.Read(context.Background(), src, "sess-files", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	var tools []ToolCall
	for _, m := range p.Messages {
		tools = append(tools, m.Tools...)
	}
	if len(tools) != 3 {
		t.Fatalf("tools: %+v", tools)
	}
	m := decodeInput(t, tools[0].Input)
	if files, _ := m["files"].([]any); len(files) != 1 || files[0] != "/scratch/chart.png" || m["caption"] != "Weekly chart" {
		t.Fatalf("SendUserFile input: %s", tools[0].Input)
	}
	if tools[1].Input != nil || tools[2].Input != nil {
		t.Fatalf("missing/odd input should be absent: %+v", tools[1:])
	}

	// The wire form omits input when there is none, and a consumer's old
	// ToolCall JSON (name and summary only) still decodes.
	b, _ := json.Marshal(tools[1])
	if strings.Contains(string(b), "input") {
		t.Fatalf("empty input serialized: %s", b)
	}
	var old ToolCall
	if err := json.Unmarshal([]byte(`{"name":"Read","summary":"/a"}`), &old); err != nil || old.Name != "Read" || old.Input != nil {
		t.Fatalf("old form: %+v %v", old, err)
	}
}
