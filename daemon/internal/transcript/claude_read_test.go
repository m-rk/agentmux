package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStripClaudeImages(t *testing.T) {
	b64 := strings.Repeat("QUJD", 500) // 2000 bytes
	line := `{"type":"user","message":{"content":[{"type":"text","text":"look"},` +
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + b64 + `"}}]},` +
		`"toolUseResult":{"type":"image","file":{"base64":"` + b64 + `"}},` +
		`"other":{"type":"base64","x":{"data":"keep-me"}}}`
	out, sizes := stripClaudeImages([]byte(line))
	if strings.Contains(string(out), "QUJD") || !strings.Contains(string(out), "keep-me") {
		t.Fatalf("strip: %s", out)
	}
	if len(sizes) != 1 || sizes[0] != len(b64) {
		t.Fatalf("sizes: %v", sizes)
	}
	if !json.Valid(out) {
		t.Fatalf("invalid json: %s", out)
	}
	esc := `{"source":{"type":"base64","data":"a\"b"}}`
	if out, sizes := stripClaudeImages([]byte(esc)); string(out) != esc || sizes != nil {
		t.Fatalf("escaped data changed: %s %v", out, sizes)
	}
}

// writeClaudeLines writes lines as the transcript for thread and returns its
// Source.
func writeClaudeLines(t *testing.T, thread string, lines []string) Source {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".claude", "projects", "-work-proj-x")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, thread+".jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return Source{Instance: "i", Agent: "claude-code", Workdir: testWorkdir, Home: home}
}

func TestClaudeImageRefs(t *testing.T) {
	png := strings.Repeat("iVBO", 1000) // 4000 base64 bytes, 3000 decoded
	src := writeClaudeLines(t, "sess-img", []string{
		`{"type":"user","uuid":"u1","message":{"role":"user","content":[{"type":"text","text":"see this"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}]}}`,
		`{"type":"assistant","uuid":"a1","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/s/x.png"}}]}}`,
		`{"type":"user","uuid":"u2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"` + png + `"}}]}]},"toolUseResult":{"type":"image","file":{"base64":"` + png + `"}}}`,
		`{"type":"user","uuid":"u3","message":{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/webp","data":"` + png + `"}}]}}`,
	})
	p, err := claudeReader{}.Read(context.Background(), src, "sess-img", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range p.Messages {
		for _, im := range m.Images {
			got[m.ID+"/"+m.Role] += fmt.Sprintf("%s %s %d;", im.Part, im.MediaType, im.Bytes)
		}
	}
	want := map[string]string{
		"u1/user": "content[1] image/png 3000;",
		"u2/tool": "content[0].content[0] image/jpeg 3000;",
		"u3/user": "content[0] image/webp 3000;",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("images: %v", got)
	}
	b, _ := json.Marshal(p)
	if strings.Contains(string(b), "iVBO") {
		t.Fatal("image data in output")
	}
}

// claudeLongFixture writes n turns, each a prompt, a reply split over two
// lines, a tool use and its result, padded so the file spans many tail
// windows.
func claudeLongFixture(t *testing.T, n int) Source {
	pad := strings.Repeat("p", 2000)
	var lines []string
	for i := 0; i < n; i++ {
		lines = append(lines,
			fmt.Sprintf(`{"type":"user","uuid":"u%d","message":{"role":"user","content":"prompt %d %s"}}`, i, i, pad),
			fmt.Sprintf(`{"type":"assistant","uuid":"a%d","message":{"id":"m%d","role":"assistant","content":[{"type":"text","text":"reply %d"}]}}`, i, i, i),
			fmt.Sprintf(`{"type":"assistant","uuid":"b%d","message":{"id":"m%d","role":"assistant","content":[{"type":"tool_use","id":"t%d","name":"Bash","input":{"command":"echo %d"}}]}}`, i, i, i, i),
			fmt.Sprintf(`{"type":"user","uuid":"r%d","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t%d","content":"%s"}]}}`, i, i, pad),
		)
	}
	return writeClaudeLines(t, "sess-long", lines)
}

// Paging from the end returns exactly what a whole-file parse does, page
// after page, and the newest page doesn't parse the whole file.
func TestClaudeTailPagesMatchWholeFile(t *testing.T) {
	const turns = 1000 // about 4 MB, four tail windows
	src := claudeLongFixture(t, turns)
	f, err := os.Open(filepath.Join(claudeDir(src), "sess-long.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	info, _ := f.Stat()
	whole, err := claudeParseFrom(context.Background(), f, 0, info.Size(), "sess-long")
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(whole.all) != 3*turns {
		t.Fatalf("whole parse: %d messages", len(whole.all))
	}

	before := claudeLinesParsed.Load()
	cursor, end, pages := "", len(whole.all), 0
	for {
		p, err := claudeReader{}.Read(context.Background(), src, "sess-long", cursor, 37)
		if err != nil {
			t.Fatal(err)
		}
		if pages == 0 {
			if n := claudeLinesParsed.Load() - before; n > 4*turns/4 {
				t.Fatalf("newest page parsed %d of %d lines", n, 4*turns)
			}
		}
		start := end - len(p.Messages)
		want := append([]Message{}, whole.all[start:end]...)
		cleanPageInputs(want)
		a, _ := json.Marshal(p.Messages)
		b, _ := json.Marshal(want)
		if string(a) != string(b) {
			t.Fatalf("page %d (messages %d-%d) differs", pages, start, end)
		}
		pages++
		if p.Older == "" {
			if start != 0 {
				t.Fatalf("no older cursor at %d", start)
			}
			break
		}
		if pages == 4 {
			// Jump close to the start to check the window reaching it.
			cursor, end = whole.keys[40].cursor(), 40
			continue
		}
		cursor, end = p.Older, start
	}

	// A legacy index cursor still pages the old way.
	p, err := claudeReader{}.Read(context.Background(), src, "sess-long", fmt.Sprint(len(whole.all)-10), 5)
	if err != nil || len(p.Messages) != 5 || p.Messages[4].ID != whole.all[len(whole.all)-11].ID {
		t.Fatalf("legacy cursor: %+v %v", p.Messages, err)
	}
	for _, bad := range []string{"@x.1", "@1", "@-1.0", "@01.0", fmt.Sprintf("@%d.0", info.Size()+1)} {
		if _, err := (claudeReader{}).Read(context.Background(), src, "sess-long", bad, 5); !errors.Is(err, ErrBadCursor) {
			t.Errorf("cursor %q: %v", bad, err)
		}
	}
}
