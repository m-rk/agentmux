package claudefiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, dir, id string, at time.Time) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, id+".jsonl")
	if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
	return p
}

// The names are those Claude Code itself gave such folders (AMUX-196), with
// the hashes worked out for these paths the way that matched its own.
func TestSlug(t *testing.T) {
	long := "/work/" + strings.Repeat("long", 60)
	for workdir, want := range map[string]string{
		"/work/my.app":                 "-work-my-app",
		"/work/under_score":            "-work-under-score",
		"/work/sp ace":                 "-work-sp-ace",
		"/work/plus+at@tilde~":         "-work-plus-at-tilde-",
		"/work/dot.dash-":              "-work-dot-dash-",
		"/work/UPPER9":                 "-work-UPPER9",
		"/work/caf\u00e9":              "-work-caf-",
		"/work/e\u0301x":               "-work-e-x",
		"/work/\u65e5\u672c":           "-work---",
		"/work/a\U0001F600b":           "-work-a--b",
		"/" + strings.Repeat("a", 199): "-" + strings.Repeat("a", 199),
		"/" + strings.Repeat("a", 200): "-" + strings.Repeat("a", 199) + "-b6ymvl",
		long + "_a":                    "-work-" + strings.Repeat("long", 60)[:194] + "-pwxig1",
		long + "_b":                    "-work-" + strings.Repeat("long", 60)[:194] + "-pwxig2",
	} {
		if got := Slug(workdir); got != want {
			t.Errorf("Slug(%q) = %q, want %q", workdir, got, want)
		}
	}
}

// A chat begun before a clear is under the link's name, the one after it
// under the real folder's.
func TestLinkedWorkdir(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, real, link := filepath.Join(root, "home"), filepath.Join(root, "real"), filepath.Join(root, "link")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", link); err != nil {
		t.Fatal(err)
	}
	if files, err := List(home, link); err != nil || len(files) != 0 {
		t.Fatalf("no transcripts: %v, %v", files, err)
	}
	projects := filepath.Join(home, ".claude", "projects")
	linkDir, realDir := filepath.Join(projects, Slug(link)), filepath.Join(projects, Slug(real))
	at := time.Unix(1_700_000_000, 0)
	if got := Path(home, link, "none"); got != filepath.Join(linkDir, "none.jsonl") {
		t.Errorf("Path with no file = %s", got)
	}
	before := write(t, linkDir, "before", at)
	after := write(t, realDir, "after", at.Add(time.Minute))
	write(t, linkDir, "both", at.Add(-2*time.Minute))
	both := write(t, realDir, "both", at.Add(-time.Minute))

	files, err := List(home, link)
	if err != nil || len(files) != 3 {
		t.Fatalf("List = %v, %v", files, err)
	}
	for i, want := range []string{after, before, both} {
		if files[i].Path != want {
			t.Errorf("file %d = %s, want %s", i, files[i].Path, want)
		}
		if got := Path(home, link, files[i].ID); got != want {
			t.Errorf("Path(%s) = %s, want %s", files[i].ID, got, want)
		}
	}
	// The real folder given by its own name doesn't know of the link.
	if files, err := List(home, real); err != nil || len(files) != 2 {
		t.Errorf("List of the real folder = %v, %v", files, err)
	}
	if got := Dirs(home, real); len(got) != 1 {
		t.Errorf("Dirs of the real folder = %v", got)
	}
}
