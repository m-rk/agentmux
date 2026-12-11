package repocheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// script is the repo's check command, run against throwaway repos.
func script(t *testing.T) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "check"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("scripts/check: %v", err)
	}
	return p
}

type repo struct {
	t   *testing.T
	dir string
	env []string
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	r := &repo{t: t, dir: t.TempDir()}
	home := t.TempDir()
	r.env = append(os.Environ(),
		"HOME="+home,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=alice", "GIT_AUTHOR_EMAIL=alice@example.com",
		"GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@example.com",
		"AGENTMUX_PRIVATE_DENYLIST=",
		"LEAK_CHECK_BASE=",
	)
	r.git("init", "-q", "-b", "main")
	r.commit("README.md", "A generic tool for example-host.\n", "initial commit")
	r.git("branch", "base")
	return r
}

func (r *repo) git(args ...string) {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = r.dir, r.env
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func (r *repo) commit(file, body, msg string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, file), []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
	r.git("add", file)
	r.git("commit", "-q", "-m", msg)
}

// check runs scripts/check in the repo with the denylist (none when
// denylist is ""), returning its output and whether it passed.
func (r *repo) check(denylist string) (string, bool) {
	r.t.Helper()
	env := append([]string{}, r.env...)
	if denylist != "" {
		path := filepath.Join(r.t.TempDir(), "denylist")
		if err := os.WriteFile(path, []byte(denylist), 0o600); err != nil {
			r.t.Fatal(err)
		}
		env = append(env, "AGENTMUX_PRIVATE_DENYLIST="+path)
	} else {
		env = append(env, "AGENTMUX_PRIVATE_DENYLIST="+filepath.Join(r.t.TempDir(), "absent"))
	}
	env = append(env, "LEAK_CHECK_BASE=base")
	cmd := exec.Command(script(r.t))
	cmd.Dir, cmd.Env = r.dir, env
	out, err := cmd.CombinedOutput()
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			r.t.Fatalf("running scripts/check: %v", err)
		}
	}
	return string(out), err == nil
}

// The synthetic stand-ins for an operator's private values.
const denylist = "# private values, one per line\n\nsecret-box-7\n  Zed Quux  \nzq@private.test\n"

func TestLeakCheckSkipsWithoutADenylist(t *testing.T) {
	r := newRepo(t)
	r.commit("notes.txt", "runs on secret-box-7\n", "add notes")
	out, ok := r.check("")
	if !ok || !strings.Contains(out, "no denylist") || !strings.Contains(out, "skipping") {
		t.Fatalf("passed %v:\n%s", ok, out)
	}
}

func TestLeakCheckPassesACleanRepo(t *testing.T) {
	r := newRepo(t)
	r.commit("notes.txt", "runs on example-host as alice in /home/user\n", "add notes for example-host")
	out, ok := r.check(denylist)
	if !ok || !strings.Contains(out, "clean (3 denylist entries, 1 commit message(s))") {
		t.Fatalf("passed %v:\n%s", ok, out)
	}
}

// A commit that adds a denylisted string fails the check, matched without
// regard to case, and the report never repeats the string.
func TestLeakCheckFailsACommitThatAddsOne(t *testing.T) {
	r := newRepo(t)
	r.commit("docs.md", "intro\nask ZED QUUX about it\n", "add docs")
	out, ok := r.check(denylist)
	if ok {
		t.Fatalf("passed:\n%s", out)
	}
	if !strings.Contains(out, "docs.md:2 matches denylist line 4") {
		t.Errorf("hit not located:\n%s", out)
	}
	if strings.Contains(strings.ToLower(out), "zed quux") {
		t.Errorf("report repeats the denylisted string:\n%s", out)
	}
}

func TestLeakCheckReadsCommitMessages(t *testing.T) {
	r := newRepo(t)
	r.commit("notes.txt", "generic text\n", "deploy to secret-box-7")
	out, ok := r.check(denylist)
	if ok || !strings.Contains(out, "message of commit") || !strings.Contains(out, "denylist line 3") {
		t.Fatalf("passed %v:\n%s", ok, out)
	}
	// Commits already on the base are history, not checked.
	r.git("branch", "-f", "base", "HEAD")
	if out, ok := r.check(denylist); !ok {
		t.Fatalf("commit on the base failed:\n%s", out)
	}
}

// Comment lines are not entries: their text may appear anywhere.
func TestLeakCheckIgnoresCommentLines(t *testing.T) {
	r := newRepo(t)
	r.commit("notes.txt", "these are private values, one per line\n", "add notes")
	if out, ok := r.check(denylist); !ok {
		t.Fatalf("comment matched:\n%s", out)
	}
}
