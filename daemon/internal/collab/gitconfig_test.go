package collab

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const originConfig = "[core]\n\tbare = false\n[remote \"origin\"]\n\turl = git@example.com:alice/proj.git\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n"

// noRepoAbove stops the search for a repository at the test's own
// folders, as git does, whatever the host has above them.
func noRepoAbove(t *testing.T) {
	t.Setenv("GIT_CEILING_DIRECTORIES", os.TempDir())
}

func TestOriginFromConfig(t *testing.T) {
	noRepoAbove(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	writeFile(t, filepath.Join(repo, ".git", "config"), originConfig)
	// A linked worktree: .git is a file naming its git dir, whose
	// commondir leads back to the main repository's.
	wt := filepath.Join(root, "wt")
	writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(repo, ".git", "worktrees", "wt")+"\n")
	writeFile(t, filepath.Join(repo, ".git", "worktrees", "wt", "commondir"), "../..\n")
	if err := os.MkdirAll(filepath.Join(repo, "sub", "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{repo, filepath.Join(repo, "sub", "dir"), wt} {
		if url, st := originFromConfig(d); st != originFound || url != "git@example.com:alice/proj.git" {
			t.Errorf("%s: %q %v", d, url, st)
		}
	}
	if _, st := originFromConfig(filepath.Join(root, "plain")); st != originNone {
		t.Errorf("not a repository: %v", st)
	}
}

func TestOriginFromConfigLeavesHardCasesToGit(t *testing.T) {
	cases := map[string]struct {
		config string
		want   originState
	}{
		"no origin":     {"[remote \"upstream\"]\n\turl = x\n", originNone},
		"insteadOf":     {originConfig + "[url \"https://example.com/\"]\n\tinsteadOf = git@example.com:\n", originAskGit},
		"include":       {"[include]\n\tpath = other\n" + originConfig, originAskGit},
		"two urls":      {originConfig + "[remote \"origin\"]\n\turl = y\n", originAskGit},
		"quoted":        {"[remote \"origin\"]\n\turl = \"x y\"\n", originAskGit},
		"old form":      {"[remote.origin]\n\turl = x\n", originAskGit},
		"key on header": {"[remote \"origin\"] url = x\n", originAskGit},
		"spaced header": {"[remote  \"origin\"]\n\turl = x\n", originAskGit},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", "")
			repo := t.TempDir()
			writeFile(t, filepath.Join(repo, ".git", "config"), c.config)
			if _, st := originFromConfig(repo); st != c.want {
				t.Errorf("got %v, want %v", st, c.want)
			}
		})
	}
	// A rewrite in the user's own config sends it to git too.
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeFile(t, filepath.Join(home, ".gitconfig"), "[url \"https://x/\"]\n\tinsteadOf = y:\n")
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, ".git", "config"), originConfig)
	if _, st := originFromConfig(repo); st != originAskGit {
		t.Errorf("user insteadOf: %v", st)
	}
	// So does a per-worktree config that could change a remote, and only
	// such a one.
	t.Setenv("HOME", t.TempDir())
	for body, want := range map[string]originState{
		"":                                      originFound,
		"[core]\n\tsparseCheckout = true\n":     originFound,
		"[Remote \"origin\"]\n\turl = z\n":      originAskGit,
		"[include]\n\tpath = other\n":           originAskGit,
		"[url \"https://x/\"]\n\tinsteadOf = y": originAskGit,
	} {
		writeFile(t, filepath.Join(repo, ".git", "config.worktree"), body)
		if _, st := originFromConfig(repo); st != want {
			t.Errorf("config.worktree %q: %v, want %v", body, st, want)
		}
	}
}

// git takes no notice of an empty .git directory and looks further up.
func TestOriginFromConfigSkipsAnEmptyGitDir(t *testing.T) {
	noRepoAbove(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	root := t.TempDir()
	dir := filepath.Join(root, "sub")
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, st := originFromConfig(dir); st != originNone {
		t.Errorf("nothing above it: %v", st)
	}
	writeFile(t, filepath.Join(root, ".git", "config"), originConfig)
	if url, st := originFromConfig(dir); st != originFound || url != "git@example.com:alice/proj.git" {
		t.Errorf("a repository above it: %q %v", url, st)
	}
}

func TestDetectProjectWithoutGit(t *testing.T) {
	noRepoAbove(t)
	t.Setenv("HOME", t.TempDir())
	repo := t.TempDir()
	writeFile(t, filepath.Join(repo, ".git", "config"), originConfig)
	noGit := func(string, ...string) *exec.Cmd { t.Fatal("git was started"); return nil }
	if p, err := DetectProject(repo, "", noGit); err != nil || p == "" {
		t.Errorf("got %q, %v", p, err)
	}
	if _, err := DetectProject(t.TempDir(), "", noGit); err == nil {
		t.Error("a folder with no repository found a project")
	}
}
