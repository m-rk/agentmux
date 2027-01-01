package transcript

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/claudefiles"
)

// claudeThinkingLine is an assistant line holding one thinking block. mark is
// the line's raw thinkingDisplay value, or "" for a line without the field.
func claudeThinkingLine(uuid, msgID, mark, words string) string {
	display := ""
	if mark != "" {
		display = `"thinkingDisplay":` + mark + `,`
	}
	return fmt.Sprintf(`{"type":"assistant","uuid":%q,%s"message":{"id":%q,"role":"assistant","content":[{"type":"thinking","thinking":%q,"signature":"x"}]}}`, uuid, display, msgID, words)
}

func claudeToolLine(uuid, msgID, toolID string) string {
	return fmt.Sprintf(`{"type":"assistant","uuid":%q,"message":{"id":%q,"role":"assistant","content":[{"type":"tool_use","id":%q,"name":"Bash","input":{"command":"ls"}}]}}`, uuid, msgID, toolID)
}

func claudeResultLine(uuid, toolID string) string {
	return fmt.Sprintf(`{"type":"user","uuid":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"ok"}]}}`, uuid, toolID)
}

func TestClaudeUpdatesShowAndOtherThinkingNever(t *testing.T) {
	lines := []string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":"go"}}`,
		claudeToolLine("a1", "m1", "t1"),
		claudeResultLine("r1", "t1"),
		claudeThinkingLine("a2", "m2", `"updates"`, "First part works, key sk-ant-FAKEKEY123456. Checking the second."),
		claudeToolLine("a3", "m2", "t2"),
		claudeResultLine("r2", "t2"),
		// An empty update is no message.
		claudeThinkingLine("a4", "m3", `"updates"`, "  "),
		// An update with no reply id keeps its line's id.
		claudeThinkingLine("a5", "", `"updates"`, "Nearly there."),
		// A marked line's redacted block has no words to show.
		`{"type":"assistant","uuid":"a6","thinkingDisplay":"updates","message":{"id":"m4","content":[{"type":"redacted_thinking","data":"PRIVATE"}]}}`,
		// A subagent's update stays out with the rest of its lines.
		strings.Replace(claudeThinkingLine("a7", "m5", `"updates"`, "PRIVATE"), `{"type"`, `{"isSidechain":true,"type"`, 1),
	}
	// Every other mark, and none, alone and next to text and a tool call.
	for i, mark := range []string{"", `"omitted"`, `"summarized"`, `"full"`, `"Updates"`, `"updates "`, `""`, `null`, `true`, `["updates"]`} {
		id := fmt.Sprintf("x%d", i)
		lines = append(lines, claudeThinkingLine(id, id, mark, "PRIVATE"))
		lines = append(lines, claudeThinkingLine(id+"b", id+"b", mark, "PRIVATE"), claudeToolLine(id+"c", id+"b", id))
	}
	// A mark anywhere but on the line itself counts for nothing.
	lines = append(lines,
		`{"type":"assistant","uuid":"y1","message":{"id":"y1","thinkingDisplay":"updates","content":[{"type":"thinking","thinking":"PRIVATE","thinkingDisplay":"updates"}]}}`,
		`{"type":"assistant","uuid":"y2","message":{"id":"y2","content":[{"type":"thinking","thinking":"PRIVATE"},{"type":"text","text":"Done."}]}}`)
	src := writeClaudeLines(t, "sess-updates", lines)

	p, err := claudeReader{}.Read(context.Background(), src, "sess-updates", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(p)
	if strings.Contains(string(out), "PRIVATE") {
		t.Fatalf("thinking leaked: %s", out)
	}
	if strings.Contains(string(out), "FAKEKEY") {
		t.Fatal("update not redacted")
	}
	var order []string
	texts := map[string]string{}
	for _, m := range p.Messages {
		order = append(order, m.ID)
		if m.Text != "" {
			texts[m.ID] = m.Text
		}
		if m.ID == "m2" && (m.Role != RoleAssistant || len(m.Tools) != 1 || !m.Untrusted) {
			t.Errorf("update message: %+v", m)
		}
	}
	if got := strings.Join(order[:6], " "); got != "u1 m1 r1 m2 r2 a5" {
		t.Errorf("order: %s", got)
	}
	if !strings.HasPrefix(texts["m2"], "First part works") || texts["a5"] != "Nearly there." || texts["y2"] != "Done." || len(texts) != 4 {
		t.Errorf("texts: %v", texts)
	}
}

// Reading a session as it grows, again, or page by page gives each update
// once, under one id.
func TestClaudeUpdateIsOneMessageHoweverRead(t *testing.T) {
	const turns = 120
	pad := strings.Repeat("p", 20000) // over two tail windows
	var lines []string
	for i := 0; i < turns; i++ {
		msg, tool := fmt.Sprintf("m%d", i), fmt.Sprintf("t%d", i)
		lines = append(lines,
			fmt.Sprintf(`{"type":"user","uuid":"u%d","message":{"role":"user","content":"prompt"}}`, i),
			claudeThinkingLine("h"+msg, msg, `"updates"`, "update "+msg),
			claudeToolLine("c"+msg, msg, tool),
			strings.Replace(claudeResultLine("r"+msg, tool), `"ok"`, `"`+pad+`"`, 1))
	}
	src := writeClaudeLines(t, "sess-grow", lines[:2])
	path := filepath.Join(claudefiles.Dirs(src.Home, src.Workdir)[0], "sess-grow.jsonl")
	read := func(cursor string, limit int) Page {
		t.Helper()
		p, err := claudeReader{}.Read(context.Background(), src, "sess-grow", cursor, limit)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Live: the update waits for its tool call, so it never reads as a
	// finished reply.
	before := read("", 10).Messages
	if err := os.WriteFile(path, []byte(strings.Join(lines[:3], "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	after := read("", 10).Messages
	if len(before) != 1 || len(after) != 2 || after[1].ID != "m0" || after[1].Text != "update m0" || len(after[1].Tools) != 1 {
		t.Fatalf("live read: %+v then %+v", before, after)
	}
	// Stopped before its tool call: the next prompt lets it through.
	stopped := lines[0] + "\n" + lines[1] + "\n" + lines[4] + "\n"
	if err := os.WriteFile(path, []byte(stopped), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := read("", 10).Messages; len(got) != 3 || got[1].ID != "m0" || got[1].Text != "update m0" {
		t.Fatalf("stopped turn: %+v", got)
	}

	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// An odd page size starts pages on updates as well as between them.
	for _, limit := range []int{1, 37, 200} {
		want := turns
		if limit == 1 {
			want = 5 // the newest few are enough one at a time
		}
		seen := map[string]int{}
		cursor := ""
		for len(seen) < want {
			p := read(cursor, limit)
			for _, m := range p.Messages {
				if m.Role != RoleAssistant {
					continue
				}
				seen[m.ID]++
				if m.Text != "update "+m.ID || len(m.Tools) != 1 {
					t.Fatalf("limit %d: %+v", limit, m)
				}
			}
			if cursor = p.Older; cursor == "" {
				break
			}
		}
		if len(seen) != want {
			t.Errorf("limit %d: %d updates, want %d", limit, len(seen), want)
		}
		for id, n := range seen {
			if n != 1 {
				t.Errorf("limit %d: %s read %d times", limit, id, n)
			}
		}
	}
}
