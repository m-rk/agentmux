package ops

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/session"
)

// gitT runs git in dir with a synthetic identity and no global config.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=alice", "GIT_AUTHOR_EMAIL=alice@example.com",
		"GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// codexGitCheckout makes the instance workdir a clone of a fresh origin,
// then moves origin on, so the clone's origin/main is behind.
func codexGitCheckout(t *testing.T, workdir string) (originHead string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	gitT(t, root, "init", "-q", "--bare", "-b", "main", origin)
	seed := filepath.Join(root, "seed")
	gitT(t, root, "clone", "-q", origin, seed)
	gitT(t, seed, "commit", "-q", "--allow-empty", "-m", "first")
	gitT(t, seed, "push", "-q", "origin", "HEAD:main")
	gitT(t, root, "clone", "-q", origin, workdir)
	gitT(t, seed, "commit", "-q", "--allow-empty", "-m", "second")
	gitT(t, seed, "push", "-q", "origin", "HEAD:main")
	return gitT(t, seed, "rev-parse", "HEAD")
}

// addDirs reads the --add-dir values from the fake codex's argv log.
func addDirs(t *testing.T, argvLog string) []string {
	t.Helper()
	data, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	var out []string
	for i, l := range lines {
		if l == "--add-dir" && i+1 < len(lines) {
			out = append(out, lines[i+1])
		}
	}
	return out
}

// AMUX-155: a workspace-write codex thread on a checkout can make its own
// worktree under ~/<repo>-worktrees and commit there. The run grants the
// repo's worktrees, objects, refs and logs dirs plus the worktrees root,
// and fetches origin for the thread, which has no network.
func TestRunCodexThreadCanMakeAWorktreeAndCommit(t *testing.T) {
	home, workdir := newCodexEnv(t)
	originHead := codexGitCheckout(t, workdir)
	argvLog := filepath.Join(t.TempDir(), "argv")
	t.Setenv("FAKE_CODEX_ARGV_LOG", argvLog)
	t.Setenv("FAKE_CODEX_SCENARIO", "success")

	res, err := Env{}.Run(context.Background(), RunRequest{Address: codexAddr(""), Text: "make a worktree and commit"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("warnings = %v", res.Warnings)
	}
	if got := gitT(t, workdir, "rev-parse", "origin/main"); got != originHead {
		t.Errorf("origin/main = %s, want it fetched to %s", got, originHead)
	}
	gitDir := filepath.Join(workdir, ".git")
	root := filepath.Join(home, "work-worktrees")
	want := []string{filepath.Join(gitDir, "worktrees"), filepath.Join(gitDir, "objects"), filepath.Join(gitDir, "refs"), filepath.Join(gitDir, "logs"), root}
	got := addDirs(t, argvLog)
	for _, w := range want {
		found := false
		for _, g := range got {
			found = found || g == w
		}
		if !found {
			t.Errorf("add-dirs %v missing %s", got, w)
		}
		if info, err := os.Stat(w); err != nil || !info.IsDir() {
			t.Errorf("%s not created: %v", w, err)
		}
	}
	for _, g := range got {
		if g == gitDir || strings.HasPrefix(g, filepath.Join(gitDir, "hooks")) || g == filepath.Join(gitDir, "config") {
			t.Errorf("granted %s", g)
		}
	}

	// With a working codex sandbox, prove the grants are enough: inside it,
	// a plain `git worktree add` from origin/main and a commit there succeed,
	// and without them the same steps fail.
	bin, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex not installed: the sandbox half is not checked")
	}
	if out, err := exec.Command(bin, "sandbox", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("codex sandbox unavailable here: %v: %s", err, out)
	}
	roots, _ := json.Marshal(got)
	work := func(name string, grants []byte) error {
		script := "git worktree add -q -b " + name + " " + filepath.Join(root, name) + " origin/main && cd " + filepath.Join(root, name) +
			" && echo change > file && git add file && git commit -q -m 'sandboxed commit'"
		// The test repos sit under the temp dir, which workspace-write
		// would otherwise make writable; exclude it so only the grants count.
		cmd := exec.Command(bin, "sandbox", "-c", `sandbox_mode="workspace-write"`,
			"-c", "sandbox_workspace_write.exclude_slash_tmp=true", "-c", "sandbox_workspace_write.exclude_tmpdir_env_var=true",
			"-c", "sandbox_workspace_write.writable_roots="+string(grants), "--", "sh", "-c", script)
		cmd.Dir = workdir
		cmd.Env = append(os.Environ(), session.CodexGitEnv...)
		cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=alice", "GIT_AUTHOR_EMAIL=alice@example.com",
			"GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s: %s", name, out)
		}
		return err
	}
	if err := work("without-grants", []byte("[]")); err == nil {
		t.Error("the sandbox let a thread make a worktree with no grants: the check proves nothing")
	}
	if err := work("task-branch", roots); err != nil {
		t.Fatalf("worktree and commit in the sandbox failed: %v", err)
	}
	if msg := gitT(t, workdir, "log", "-1", "--format=%s", "task-branch"); msg != "sandboxed commit" {
		t.Errorf("task-branch head = %q", msg)
	}
	if parent := gitT(t, workdir, "rev-parse", "task-branch~1"); parent != originHead {
		t.Errorf("worktree started from %s, want the fetched origin/main %s", parent, originHead)
	}
}

// Per-worktree config would let a thread with a writable worktrees dir set
// another worktree's hooks path, so that repo gets no worktree grants.
func TestRunCodexNoWorktreeGrantsWithPerWorktreeConfig(t *testing.T) {
	_, workdir := newCodexEnv(t)
	codexGitCheckout(t, workdir)
	gitT(t, workdir, "config", "extensions.worktreeConfig", "true")
	argvLog := filepath.Join(t.TempDir(), "argv")
	t.Setenv("FAKE_CODEX_ARGV_LOG", argvLog)
	t.Setenv("FAKE_CODEX_SCENARIO", "success")
	res, err := Env{}.Run(context.Background(), RunRequest{Address: codexAddr(""), Text: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "per-worktree config") {
		t.Errorf("warnings = %v", res.Warnings)
	}
	if got := addDirs(t, argvLog); len(got) != 0 {
		t.Errorf("granted %v", got)
	}
}

// A read-only run writes nothing, so it gets no grants and no fetch.
func TestRunCodexReadOnlyGetsNoWorktreeGrants(t *testing.T) {
	_, workdir := newCodexEnv(t)
	originHead := codexGitCheckout(t, workdir)
	argvLog := filepath.Join(t.TempDir(), "argv")
	t.Setenv("FAKE_CODEX_ARGV_LOG", argvLog)
	t.Setenv("FAKE_CODEX_SCENARIO", "success")
	if _, err := (Env{}).Run(context.Background(), RunRequest{Address: codexAddr(""), Text: "x", Sandbox: "read-only"}); err != nil {
		t.Fatal(err)
	}
	if got := addDirs(t, argvLog); len(got) != 0 {
		t.Errorf("granted %v", got)
	}
	if got := gitT(t, workdir, "rev-parse", "origin/main"); got == originHead {
		t.Error("a read-only run fetched origin")
	}
}
