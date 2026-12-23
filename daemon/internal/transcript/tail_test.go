package transcript

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// countingReaderAt counts the bytes read through it.
type countingReaderAt struct {
	r io.ReaderAt
	n atomic.Int64
}

func (c *countingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.r.ReadAt(p, off)
	c.n.Add(int64(n))
	return n, err
}

func claudeReply(model, speed string) string {
	return `{"type":"assistant","message":{"model":"` + model + `","usage":{"speed":"` + speed + `"}}}`
}

// bigTranscript makes a sparse file of size bytes: head at the start, tail
// at the end, and a hole of zero bytes between them.
func bigTranscript(t *testing.T, size int64, head, tail []string) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "t.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if _, err := f.WriteString(strings.Join(head, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
	end := "\n" + strings.Join(tail, "\n") + "\n"
	if _, err := f.WriteAt([]byte(end), size-int64(len(end))); err != nil {
		t.Fatal(err)
	}
	return f
}

const gigabyte = 1 << 30

func TestClaudeModelReadsOnlyTheEndOfABigTranscript(t *testing.T) {
	f := bigTranscript(t, gigabyte,
		[]string{claudeReply("mdl-old", "standard")},
		[]string{claudeReply("mdl-alpha", "standard"), claudeReply("mdl-beta", "fast"), `{"type":"assistant","message":{"model":"<synthetic>"}}`, `{"type":"user"}`})
	c := &countingReaderAt{r: f}
	model, speed, err := claudeModelAndSpeedAt(c, gigabyte)
	if err != nil || model != "mdl-beta" || speed != "fast" {
		t.Fatalf("got %q %q %v, want mdl-beta fast", model, speed, err)
	}
	if n := c.n.Load(); n > tailFirstWindow {
		t.Errorf("read %d bytes, want at most %d", n, tailFirstWindow)
	}
}

func TestClaudeModelWidensThenGivesUp(t *testing.T) {
	// The newest reply sits behind a filler bigger than the first window.
	filler := `{"type":"user","message":{"content":"` + strings.Repeat("y", tailFirstWindow*2) + `"}}`
	f := bigTranscript(t, gigabyte, nil, []string{claudeReply("mdl-alpha", ""), filler})
	c := &countingReaderAt{r: f}
	if model, _, _ := claudeModelAndSpeedAt(c, gigabyte); model != "mdl-alpha" {
		t.Errorf("behind a filler: got %q", model)
	}
	if n := c.n.Load(); n > 2*tailFirstWindow*4 {
		t.Errorf("behind a filler: read %d bytes", n)
	}

	// A reply only at the start of a 1 GB file is past the cap: empty,
	// and the read stops near the cap.
	f = bigTranscript(t, gigabyte, []string{claudeReply("mdl-old", "")}, []string{`{"type":"user"}`})
	c = &countingReaderAt{r: f}
	if model, _, _ := claudeModelAndSpeedAt(c, gigabyte); model != "" {
		t.Errorf("past the cap: got %q, want empty", model)
	}
	if n := c.n.Load(); n > 2*tailMaxWindow {
		t.Errorf("past the cap: read %d bytes, want at most %d", n, 2*tailMaxWindow)
	}
}

func TestClaudeModelSmallFileReadWhole(t *testing.T) {
	// The first line of a file read whole is not skipped.
	r := strings.NewReader(claudeReply("mdl-alpha", "standard") + "\n")
	if model, _, _ := claudeModelAndSpeedAt(r, r.Size()); model != "mdl-alpha" {
		t.Errorf("got %q", model)
	}
}

func claudeUser(text string) string {
	return `{"type":"user","message":{"role":"user","content":"` + text + `"}}`
}

func TestClaudeTitleReadsHeadAndTailOfABigFile(t *testing.T) {
	f := bigTranscript(t, gigabyte,
		[]string{claudeUser("first prompt"), `{"type":"ai-title","aiTitle":"Old title"}`},
		[]string{`{"type":"custom-title","customTitle":"Named later"}`, claudeReply("mdl-alpha", "")})
	c := &countingReaderAt{r: f}
	if got := claudeTitleAt(c, gigabyte); got != "Named later" {
		t.Errorf("title %q", got)
	}
	if n := c.n.Load(); n > claudeTitleHead+claudeTitleTail {
		t.Errorf("read %d bytes, want at most %d", n, claudeTitleHead+claudeTitleTail)
	}
	// No title record: the first prompt, from the head.
	f = bigTranscript(t, gigabyte, []string{claudeUser("first prompt")}, []string{claudeReply("mdl-alpha", "")})
	if got := claudeTitleAt(f, gigabyte); got != "first prompt" {
		t.Errorf("first prompt: %q", got)
	}
	// A small file is read whole, title records in the middle included.
	small := strings.NewReader(claudeUser("hi") + "\n" + `{"type":"summary","summary":"Middle"}` + "\n" + claudeReply("mdl-alpha", "") + "\n")
	if got := claudeTitleAt(small, small.Size()); got != "Middle" {
		t.Errorf("small file: %q", got)
	}
}
