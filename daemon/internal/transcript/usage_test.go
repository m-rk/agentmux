package transcript

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/session"
)

// usageJSON renders a page as "id model usage" lines, the way a caller
// sees the fields.
func usageJSON(t *testing.T, p Page) string {
	t.Helper()
	var out []string
	for _, m := range p.Messages {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		var f struct {
			ID    string          `json:"id"`
			Model *string         `json:"model"`
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal(b, &f); err != nil {
			t.Fatal(err)
		}
		model := "-"
		if f.Model != nil {
			model = *f.Model
		}
		usage := "-"
		if f.Usage != nil {
			usage = string(f.Usage)
		}
		out = append(out, f.ID+" "+model+" "+usage)
	}
	return strings.Join(out, "\n")
}

func TestClaudeUsage(t *testing.T) {
	const full = `"usage":{"input_tokens":2,"output_tokens":616,"cache_read_input_tokens":47238,"cache_creation_input_tokens":9002,"service_tier":"standard"}`
	src := writeClaudeLines(t, "sess-usage", []string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"go"}}`,
		// One reply over three lines, each repeating its usage.
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","model":"model-a","content":[{"type":"thinking","thinking":"x"}],` + full + `}}`,
		`{"type":"assistant","uuid":"a2","message":{"id":"m1","model":"model-a","content":[{"type":"text","text":"on it"}],` + full + `}}`,
		`{"type":"assistant","uuid":"a3","message":{"id":"m1","model":"model-a","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}],` + full + `}}`,
		// A later line without usage doesn't clear it.
		`{"type":"assistant","uuid":"a4","message":{"id":"m1","content":[{"type":"text","text":"more"}]}}`,
		// Partly recorded: zero stays zero, missing stays missing.
		`{"type":"assistant","uuid":"a5","message":{"id":"m2","model":"model-b","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":0,"output_tokens":5}}}`,
		`{"type":"assistant","uuid":"a6","message":{"id":"m3","model":"model-b","content":[{"type":"text","text":"no usage"}]}}`,
		`{"type":"assistant","uuid":"a7","message":{"id":"m4","model":"model-b","content":[{"type":"text","text":"empty usage"}],"usage":{}}}`,
		`{"type":"assistant","uuid":"a8","message":{"id":"m5","model":"<synthetic>","content":[{"type":"text","text":"API error"}],"usage":{"input_tokens":0,"output_tokens":0}}}`,
	})
	p, err := claudeReader{}.Read(context.Background(), src, "", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	want := `u1 - -
m1 model-a {"input_tokens":2,"output_tokens":616,"cache_read_tokens":47238,"cache_write_tokens":9002}
m2 model-b {"input_tokens":0,"output_tokens":5}
m3 model-b -
m4 model-b -
m5 - -`
	if got := usageJSON(t, p); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

const codexUsageThread = "00000000-0000-7000-8000-000000000001"

func codexUsageSource(t *testing.T, log, rollout []string) Source {
	t.Helper()
	home := t.TempDir()
	write := func(path string, lines []string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(session.CodexRunLogPath(home, "i", codexUsageThread), log)
	if rollout != nil {
		write(filepath.Join(home, ".codex", "sessions", "2026", "01", "02", "rollout-2026-01-02T03-04-05-"+codexUsageThread+".jsonl"), rollout)
	}
	return Source{Instance: "i", Agent: "codex", Home: home}
}

func codexMsg(id string) string {
	return fmt.Sprintf(`{"type":"item.completed","item":{"id":%q,"type":"agent_message","text":"hi"}}`, id)
}

func codexDone(in, cached, out int) string {
	return fmt.Sprintf(`{"type":"turn.completed","usage":{"input_tokens":%d,"cached_input_tokens":%d,"cache_write_input_tokens":0,"output_tokens":%d,"reasoning_output_tokens":1}}`, in, cached, out)
}

func codexCount(in, out int) string {
	return fmt.Sprintf(`{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"output_tokens":%d}}}}`, in, out)
}

func codexContext(model string) string {
	return fmt.Sprintf(`{"type":"turn_context","payload":{"model":%q}}`, model)
}

func TestCodexUsage(t *testing.T) {
	const start, thread = `{"type":"agentmux.start"}`, `{"type":"thread.started"}`
	log := []string{
		start, thread, codexMsg("a1"), codexMsg("a2"), codexDone(1000, 600, 50),
		// An overlong line is skipped, not the end of the read.
		`{"type":"item.completed","item":{"type":"command_execution","text":"` + strings.Repeat("x", codexMaxLine) + `"}}`,
		// A failed run reports nothing; the next total includes it.
		start, thread, codexMsg("b1"), `{"type":"turn.failed","error":{"message":"x"}}`,
		start, thread, codexMsg("c1"), codexDone(1500, 900, 80),
		// A field codex didn't record is left out.
		start, thread, codexMsg("d1"), `{"type":"turn.completed","usage":{"input_tokens":1700,"cached_input_tokens":1000,"output_tokens":90}}`,
		start, thread, codexMsg("e1"), `{"type":"turn.completed"}`,
		start, thread, codexMsg("f1"),
	}
	rollout := []string{
		codexContext("model-a"), codexCount(400, 20), codexCount(1000, 50),
		// The filler puts the first run outside the first window.
		`{"type":"response_item","payload":{"text":"` + strings.Repeat("y", codexMaxLine/2) + `"}}`,
		`{"type":"response_item","payload":{"text":"` + strings.Repeat("y", codexMaxLine/2) + `"}}`,
		// A resumed turn may repeat the last total under its own model.
		codexContext("model-b"), codexCount(1000, 50), codexCount(1500, 80),
		codexContext("model-c"), codexCount(1700, 90),
	}
	want := `a1 model-a -
a2 model-a {"input_tokens":400,"output_tokens":50,"cache_read_tokens":600,"cache_write_tokens":0}
b1 - -
c1 model-b {"input_tokens":200,"output_tokens":30,"cache_read_tokens":300,"cache_write_tokens":0}
d1 model-c {"input_tokens":100,"output_tokens":10,"cache_read_tokens":100}
e1 - -
f1 - -`
	read := func(src Source, limit int) string {
		t.Helper()
		p, err := codexReader{}.Read(context.Background(), src, codexUsageThread, "", limit)
		if err != nil {
			t.Fatal(err)
		}
		return usageJSON(t, p)
	}
	src := codexUsageSource(t, log, rollout)
	if got := read(src, 20); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	// A short page has the same numbers: the total before it still counts.
	lines := strings.Split(want, "\n")
	if got := read(src, 4); got != strings.Join(lines[3:], "\n") {
		t.Errorf("short page:\n%s", got)
	}
	// No rollout file: usage without a model.
	noModel := strings.NewReplacer("model-a", "-", "model-b", "-", "model-c", "-").Replace(want)
	if got := read(codexUsageSource(t, log, nil), 20); got != noModel {
		t.Errorf("without a rollout:\n%s", got)
	}
}
