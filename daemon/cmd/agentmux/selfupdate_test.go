package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/ops"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/selfupdate"
)

func TestSelfUpdateFailureThresholdBacksOffOnlyThatSHA(t *testing.T) {
	state := selfupdate.Failure{SHA: strings.Repeat("a", 40), Count: 3}
	if !selfUpdateBackedOff(state, state.SHA, 3) {
		t.Fatal("threshold failure should back off")
	}
	if selfUpdateBackedOff(state, strings.Repeat("b", 40), 3) {
		t.Fatal("new SHA should be attempted")
	}
	state.Count = 2
	if selfUpdateBackedOff(state, state.SHA, 3) {
		t.Fatal("failure below threshold should still retry")
	}
}

func TestRepeatedSelfUpdateFailureAlertsOnceBacksOffAndClears(t *testing.T) {
	home := t.TempDir()
	sha := strings.Repeat("a", 40)
	t.Setenv("AGENTMUX_SELF_UPDATE_FAILURE_THRESHOLD", "3")
	posts := 0
	oldPost := postSelfUpdateFailureAskFn
	postSelfUpdateFailureAskFn = func(repo, gotSHA, line string, count int) (string, error) {
		posts++
		if repo != "agentmux" || gotSHA != sha || line != "smoke failure" || count != 3 {
			t.Fatalf("alert args = %q %q %q %d", repo, gotSHA, line, count)
		}
		return "thread-1", nil
	}
	t.Cleanup(func() { postSelfUpdateFailureAskFn = oldPost })
	for i := 0; i < 3; i++ {
		recordFail(home, "agentmux", sha, "smoke failure\nsecond detail")
	}
	if posts != 1 {
		t.Fatalf("alert posts = %d, want 1", posts)
	}
	states, err := selfupdate.LoadFailures(selfupdate.FailuresPath(home))
	if err != nil {
		t.Fatal(err)
	}
	if !selfUpdateBackedOff(states["agentmux@"+sha], sha, 3) {
		t.Fatal("same failed SHA should be backed off")
	}
	clearSelfUpdateFailure(home, "agentmux")
	states, err = selfupdate.LoadFailures(selfupdate.FailuresPath(home))
	if err != nil {
		t.Fatal(err)
	}
	if states["agentmux@"+sha].ThreadID != "" {
		t.Fatal("success should clear the open alert")
	}
}

func TestRenderSelfUpdatePlist(t *testing.T) {
	cfg := selfUpdateHostConfig{
		AgentmuxURL:  "https://example.com/agentmux.git",
		MergenticURL: "https://example.com/mergentic.git",
		AgentmuxDir:  "/home/me/src/agentmux",
		MergenticDir: "/home/me/src/mergentic",
		AgentmuxBin:  "/home/me/.agentmux/bin/agentmux",
		MergenticBin: "/home/me/.local/bin/mergentic",
		AgentsBinDir: "/home/me/.local/bin",
	}
	_ = cfg
	plist := renderSelfUpdatePlistForTest(cfg)
	for _, want := range []string{
		"com.m-rk.agentmux.self-update",
		"<string>/home/me/.agentmux/bin/agentmux</string>",
		"<string>self-update</string>",
		"<string>run</string>",
		"<integer>600</integer>",
		"AGENTMUX_SELF_UPDATE_AGENTMUX_URL",
		"https://example.com/agentmux.git",
		"AGENTMUX_SELF_UPDATE_MERGENTIC_URL",
		"https://example.com/mergentic.git",
		"AGENTMUX_SELF_UPDATE_AGENTMUX_DIR",
		"/home/me/src/agentmux",
		"AGENTMUX_SELF_UPDATE_MERGENTIC_DIR",
		"/home/me/src/mergentic",
		"AGENTMUX_SELF_UPDATE_AGENTMUX_BIN",
		"AGENTMUX_SELF_UPDATE_MERGENTIC_BIN",
		"AGENTMUX_SELF_UPDATE_AGENTS_BIN_DIR",
		"/home/me/.local/bin",
		"AGENTMUX_SELF_UPDATE_SOCKET",
		"AGENTMUX_SELF_UPDATE_GO_BIN",
		"self-update.err.log",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist missing %q:\n%s", want, plist)
		}
	}
	// No host-specific values leak from the template itself: everything
	// host-specific arrives through cfg, so an empty config renders no
	// URL, home path or checkout.
	empty := renderSelfUpdatePlist("/opt/agentmux/agentmux", selfUpdateHostConfig{}, "/opt/agentmux/log")
	for _, leak := range []string{"https://", "/Users/", "/home/"} {
		if strings.Contains(empty, leak) {
			t.Errorf("template with an empty config contains %q", leak)
		}
	}
}

func TestParseShipCommits(t *testing.T) {
	sha := "2fe1a235a6f68f54bafcdcf2479e85c97b47a32e"
	got, err := parseShipCommits([]string{"agentmux@" + sha})
	if err != nil || got["agentmux"] != sha {
		t.Fatalf("parse = %+v, %v", got, err)
	}
	for _, bad := range [][]string{
		{"agentmux@short"},
		{"bogus@" + sha},
		{"agentmux"},
		{"agentmux@" + sha + "@extra"},
	} {
		if _, err := parseShipCommits(bad); err == nil {
			t.Errorf("parseShipCommits(%q) succeeded", bad)
		}
	}
}

func TestInstallFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	src := dir + "/new"
	dst := dir + "/bin/tool"
	if err := writeTestFile(src, "v2"); err != nil {
		t.Fatal(err)
	}
	if err := installFile(src, dst); err != nil {
		t.Fatal(err)
	}
	if err := writeTestFile(src, "v3"); err != nil {
		t.Fatal(err)
	}
	if err := installFile(src, dst); err != nil {
		t.Fatal(err)
	}
	// The second install kept v2 as the rollback binary.
	rollback, err := readTestFile(dst + ".prev")
	if err != nil || rollback != "v2" {
		t.Fatalf("rollback = %q, %v; want v2", rollback, err)
	}
	if err := rollbackFile(dst); err != nil {
		t.Fatal(err)
	}
	cur, err := readTestFile(dst)
	if err != nil || cur != "v2" {
		t.Fatalf("after rollback = %q, %v; want v2", cur, err)
	}
	if err := rollbackFile(dir + "/missing"); err == nil {
		t.Errorf("rollback without a .prev succeeded")
	}
}

func TestSelfUpdateHandoffRunsCandidateAndRestoresAfterCrash(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old-agentmux")
	installed := filepath.Join(dir, "agentmux")
	candidate := filepath.Join(dir, "candidate")
	marker := filepath.Join(dir, "candidate-ran")
	oldSmoke := "#!/bin/sh\nprintf installed-smoke-fail > \"$MARKER\"\nexit 1\n"
	if err := os.WriteFile(old, []byte(oldSmoke), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, []byte(oldSmoke), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte("#!/bin/sh\nprintf candidate-smoke-pass > \"$MARKER\"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MARKER", marker)
	cfg := selfUpdateHostConfig{AgentmuxBin: installed}
	if err := selfUpdateHandoff(candidate, old, cfg, func() error { t.Fatal("unexpected recovery"); return nil }); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "candidate-smoke-pass" {
		t.Fatalf("candidate smoke result = %q, %v", got, err)
	}
	if got, err := os.ReadFile(installed); err != nil || string(got) != oldSmoke {
		t.Fatalf("installed smoke logic changed on successful handoff = %q, %v", got, err)
	}

	if err := os.WriteFile(installed, []byte("candidate installed"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte("#!/bin/sh\nexit 23\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	recovered := false
	err := selfUpdateHandoff(candidate, old, cfg, func() error { recovered = true; return nil })
	if err == nil || !recovered {
		t.Fatalf("handoff error = %v; recovered = %v", err, recovered)
	}
	if got, readErr := os.ReadFile(installed); readErr != nil || string(got) != oldSmoke {
		t.Fatalf("installed after crash = %q, %v", got, readErr)
	}
}

func TestSelfUpdateHandoffTimesOutAndRestores(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old-agentmux")
	installed := filepath.Join(dir, "agentmux")
	candidate := filepath.Join(dir, "candidate")
	for path, body := range map[string]string{
		old:       "old build",
		installed: "candidate build",
		candidate: "#!/bin/sh\nexec sleep 5\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	previousTimeout := selfUpdateStage2Timeout
	selfUpdateStage2Timeout = 50 * time.Millisecond
	t.Cleanup(func() { selfUpdateStage2Timeout = previousTimeout })
	recovered := false
	err := selfUpdateHandoff(candidate, old, selfUpdateHostConfig{AgentmuxBin: installed}, func() error {
		recovered = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") || !recovered {
		t.Fatalf("handoff error = %v; recovered = %v", err, recovered)
	}
	if got, readErr := os.ReadFile(installed); readErr != nil || string(got) != "old build" {
		t.Fatalf("installed after timeout = %q, %v", got, readErr)
	}
}

func writeTestFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func readTestFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func TestHomeOfFindsHome(t *testing.T) {
	if got := homeOf("/home/me/.agentmux/bin/agentmux"); got != "/home/me" {
		t.Errorf("homeOf pinned bin = %q, want /home/me", got)
	}
	if got := homeOf("/tmp/tool"); got == "" {
		t.Errorf("homeOf fallback is empty")
	}
}

func TestResolveSelfUpdateGoWithEmptyPath(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf go-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := resolveSelfUpdateGo(bin, "")
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(got) {
		t.Fatalf("resolved Go path %q is not absolute", got)
	}
	cmd := exec.Command(got, "version")
	cmd.Env = []string{"PATH="}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "go-ok" {
		t.Fatalf("Go with empty PATH = %q, %v", out, err)
	}
}

func TestResolveSelfUpdateGoKeepsStableSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "go-versioned")
	link := filepath.Join(dir, "go")
	if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	got, err := resolveSelfUpdateGo(link, "")
	if err != nil || got != link {
		t.Fatalf("configured symlink = %q, %v; want %q", got, err, link)
	}
	if _, err := resolveSelfUpdateGo(filepath.Join(dir, "missing"), "/usr/local/go/bin"); err == nil {
		t.Fatal("invalid configured Go path must not silently use a fallback")
	}
}

func TestSelfUpdateModuleDir(t *testing.T) {
	for _, tc := range []struct {
		name   string
		module string
	}{
		{name: "root", module: "."},
		{name: "daemon", module: "daemon"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workdir := t.TempDir()
			moduleDir := filepath.Join(workdir, tc.module)
			if err := os.MkdirAll(moduleDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(moduleDir, "go.mod"), []byte("module example.com/test\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := selfUpdateModuleDir(workdir)
			if err != nil || got != moduleDir {
				t.Fatalf("module directory = %q, %v; want %q", got, err, moduleDir)
			}
		})
	}
	if _, err := selfUpdateModuleDir(t.TempDir()); err == nil {
		t.Fatal("missing Go module was accepted")
	}
}

func TestSelfUpdateBuildUsesModuleDir(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("Go executable unavailable")
	}
	for _, tc := range []struct {
		repo   string
		module string
		pkg    string
	}{
		{repo: "agentmux", module: "daemon", pkg: "./cmd/agentmux"},
		{repo: "mergentic", module: ".", pkg: "./cmd/mergentic"},
	} {
		t.Run(tc.repo, func(t *testing.T) {
			workdir := t.TempDir()
			moduleDir := filepath.Join(workdir, tc.module)
			if err := os.MkdirAll(moduleDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(moduleDir, "go.mod"), []byte("module example.com/test\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			found, err := selfUpdateModuleDir(workdir)
			if err != nil {
				t.Fatal(err)
			}
			called := false
			run := func(dir, name string, args ...string) (string, error) {
				called = true
				if dir != moduleDir || name != goBin || len(args) != 4 || args[0] != "build" || args[1] != "-o" || args[3] != tc.pkg {
					t.Fatalf("build command: dir=%q name=%q args=%q", dir, name, args)
				}
				if _, err := os.Stat(filepath.Dir(args[2])); err != nil {
					t.Fatalf("build output directory: %v", err)
				}
				return "", nil
			}
			out, err := selfUpdateBuild(tc.repo, selfUpdateHostConfig{GoBin: goBin}, workdir, found, run)
			if err != nil || !called || out != filepath.Join(workdir, "self-update-build", tc.repo) {
				t.Fatalf("build = %q, %v; called=%t", out, err, called)
			}
		})
	}
}

func TestSelfUpdateSmokeRequestsUseFullAddresses(t *testing.T) {
	create, run, err := selfUpdateSmokeRequests("worker", "laptop", "smoke/self-update-test")
	if err != nil {
		t.Fatal(err)
	}
	if create.Template != "worker@laptop" || create.Instance != defaultSmokeName || create.Branch != "smoke/self-update-test" || create.Base != "main" || !create.DryRun {
		t.Fatalf("create request = %+v", create)
	}
	if run.Address != defaultSmokeName+"@laptop" || run.Template != "worker" || !run.DryRun {
		t.Fatalf("run request = %+v", run)
	}
	if _, _, err := selfUpdateSmokeRequests("worker", "bad host", "smoke/test"); err == nil {
		t.Fatal("invalid host address was accepted")
	}
}

func TestSelfUpdateSmokeSkipsOnlyNonGitCreateTemplate(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		skip bool
	}{
		{name: "no grant", err: ops.Refuse(safesend.ReasonForbidden, "no create grant"), skip: true},
		{name: "non Git template", err: ops.Refuse(safesend.ReasonUnsupported, "template worker workdir /workspace is not in a Git checkout"), skip: true},
		{name: "other unsupported", err: ops.Refuse(safesend.ReasonUnsupported, "template worker has no repository"), skip: false},
		{name: "invalid address", err: ops.Refuse(safesend.ReasonInvalid, "bad address"), skip: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := selfUpdateSmokeCreateSkippable(tc.err); got != tc.skip {
				t.Fatalf("skip = %t, want %t", got, tc.skip)
			}
		})
	}
}

func TestRecordSmokeWarningEachOncePerSHA(t *testing.T) {
	home := t.TempDir()
	sha := "2fe1a235a6f68f54bafcdcf2479e85c97b47a32e"
	for _, w := range []string{"template worker: bad config", "template another: bad address", "template worker: bad config"} {
		if err := recordSmokeWarning(home, sha, w); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(selfupdate.LogPath(home))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "warning agentmux@"+sha); got != 2 {
		t.Fatalf("warning count = %d, want each distinct warning once: %s", got, data)
	}
}

func TestInstalledDoctorTime(t *testing.T) {
	dir := t.TempDir()
	home := dir + "/home"
	plistDir := home + "/Library/LaunchAgents"
	if err := os.MkdirAll(plistDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := selfUpdateInstalledDoctorTime(home); got != "" {
		t.Errorf("missing plist = %q, want empty", got)
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0">
<dict>
    <key>StartCalendarInterval</key>
    <dict>
        <key>Hour</key>
        <integer>4</integer>
        <key>Minute</key>
        <integer>5</integer>
    </dict>
</dict>
</plist>
`
	if err := os.WriteFile(plistDir+"/com.m-rk.agentmux.doctor.plist", []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := selfUpdateInstalledDoctorTime(home); got != "04:05" {
		t.Errorf("doctor time = %q, want 04:05", got)
	}
}

// selfUpdateFlagEnvCases covers every host-config field: flag value,
// environment value, and the empty case each parse path must resolve.
func selfUpdateFlagEnvCases() []struct {
	name  string
	flag  string
	value string
	env   string
	envV  string
	get   func(selfUpdateHostConfig) string
} {
	return []struct {
		name  string
		flag  string
		value string
		env   string
		envV  string
		get   func(selfUpdateHostConfig) string
	}{
		{"agentmux-url", "-agentmux-url", "https://example.com/a-flag.git", "AGENTMUX_SELF_UPDATE_AGENTMUX_URL", "https://example.com/a-env.git", func(c selfUpdateHostConfig) string { return c.AgentmuxURL }},
		{"mergentic-url", "-mergentic-url", "https://example.com/m-flag.git", "AGENTMUX_SELF_UPDATE_MERGENTIC_URL", "https://example.com/m-env.git", func(c selfUpdateHostConfig) string { return c.MergenticURL }},
		{"agentmux-dir", "-agentmux-dir", "/flag/agentmux", "AGENTMUX_SELF_UPDATE_AGENTMUX_DIR", "/env/agentmux", func(c selfUpdateHostConfig) string { return c.AgentmuxDir }},
		{"mergentic-dir", "-mergentic-dir", "/flag/mergentic", "AGENTMUX_SELF_UPDATE_MERGENTIC_DIR", "/env/mergentic", func(c selfUpdateHostConfig) string { return c.MergenticDir }},
		{"agentmux-bin", "-agentmux-bin", "/flag/agentmux-bin", "AGENTMUX_SELF_UPDATE_AGENTMUX_BIN", "/env/agentmux-bin", func(c selfUpdateHostConfig) string { return c.AgentmuxBin }},
		{"mergentic-bin", "-mergentic-bin", "/flag/mergentic-bin", "AGENTMUX_SELF_UPDATE_MERGENTIC_BIN", "/env/mergentic-bin", func(c selfUpdateHostConfig) string { return c.MergenticBin }},
		{"agents-bin-dir", "-agents-bin-dir", "/flag/agents-bin", "AGENTMUX_SELF_UPDATE_AGENTS_BIN_DIR", "/env/agents-bin", func(c selfUpdateHostConfig) string { return c.AgentsBinDir }},
		{"socket", "-socket", "/flag/agentmuxd.sock", "AGENTMUX_SELF_UPDATE_SOCKET", "/env/agentmuxd.sock", func(c selfUpdateHostConfig) string { return c.GatewaySocket }},
	}
}

func withSelfUpdateEnv(t *testing.T, k, v string) {
	t.Helper()
	if v == "" {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Setenv(k, v)
}

func clearSelfUpdateEnv(t *testing.T) {
	t.Helper()
	for _, c := range selfUpdateFlagEnvCases() {
		withSelfUpdateEnv(t, c.env, "")
	}
}

// TestSelfUpdateInstallFlagEnvDefault checks flag > env > default for
// `self-update install` on every field: a passed flag wins over the
// environment, the environment wins when no flag is passed, and the
// fields with home-based defaults fall back to them.
func TestSelfUpdateInstallFlagEnvDefault(t *testing.T) {
	for _, c := range selfUpdateFlagEnvCases() {
		// Flag beats env.
		clearSelfUpdateEnv(t)
		withSelfUpdateEnv(t, c.env, c.envV)
		_, _, cfg, err := parseSelfUpdateInstallArgs([]string{c.flag, c.value})
		if err != nil {
			t.Fatalf("%s: flag parse: %v", c.name, err)
		}
		if got := c.get(cfg); got != c.value {
			t.Errorf("%s: flag over env = %q, want %q", c.name, got, c.value)
		}
		// Env fills in when no flag is passed.
		clearSelfUpdateEnv(t)
		withSelfUpdateEnv(t, c.env, c.envV)
		_, _, cfg, err = parseSelfUpdateInstallArgs(nil)
		if err != nil {
			t.Fatalf("%s: env parse: %v", c.name, err)
		}
		if got := c.get(cfg); got != c.envV {
			t.Errorf("%s: env = %q, want %q", c.name, got, c.envV)
		}
	}
	// Empty env and no flags: dirs and bins fall back to home-based
	// defaults, URLs and the agents bin dir stay empty.
	clearSelfUpdateEnv(t)
	_, _, cfg, err := parseSelfUpdateInstallArgs(nil)
	if err != nil {
		t.Fatalf("defaults parse: %v", err)
	}
	home, _ := os.UserHomeDir()
	want := selfUpdateHostConfig{
		AgentmuxDir:  filepath.Join(home, "src", "agentmux"),
		MergenticDir: filepath.Join(home, "src", "mergentic"),
		AgentmuxBin:  filepath.Join(home, ".agentmux", "bin", "agentmux"),
		MergenticBin: filepath.Join(home, ".local", "bin", "mergentic"),
	}
	got := selfUpdateHostConfig{
		AgentmuxDir:  cfg.AgentmuxDir,
		MergenticDir: cfg.MergenticDir,
		AgentmuxBin:  cfg.AgentmuxBin,
		MergenticBin: cfg.MergenticBin,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("defaults = %+v, want %+v", got, want)
	}
	if cfg.AgentmuxURL != "" || cfg.MergenticURL != "" || cfg.AgentsBinDir != "" {
		t.Errorf("URL/agents-bin defaults = %+v, want empty", cfg)
	}
	if cfg.GatewaySocket == "" {
		t.Errorf("socket default is empty")
	}
}

// TestSelfUpdateRunFlagEnvDefault checks flag > env on every field for
// `self-update run`, the same precedence `install` bakes into the plist.
func TestSelfUpdateRunFlagEnvDefault(t *testing.T) {
	for _, c := range selfUpdateFlagEnvCases() {
		clearSelfUpdateEnv(t)
		withSelfUpdateEnv(t, c.env, c.envV)
		cfg, err := parseSelfUpdateRunArgs([]string{c.flag, c.value})
		if err != nil {
			t.Fatalf("%s: flag parse: %v", c.name, err)
		}
		if got := c.get(cfg); got != c.value {
			t.Errorf("%s: flag over env = %q, want %q", c.name, got, c.value)
		}
		clearSelfUpdateEnv(t)
		withSelfUpdateEnv(t, c.env, c.envV)
		cfg, err = parseSelfUpdateRunArgs(nil)
		if err != nil {
			t.Fatalf("%s: env parse: %v", c.name, err)
		}
		if got := c.get(cfg); got != c.envV {
			t.Errorf("%s: env = %q, want %q", c.name, got, c.envV)
		}
	}
}

// TestSelfUpdateInstallFlagsReachPlist replays the reported repro: the
// docs command's flags must land in the printed plist, including the
// agents bin dir run uses for the extra mergentic copy.
func TestSelfUpdateInstallFlagsReachPlist(t *testing.T) {
	clearSelfUpdateEnv(t)
	_, print, cfg, err := parseSelfUpdateInstallArgs([]string{
		"-print",
		"-agentmux-url", "https://example.com/agentmux.git",
		"-mergentic-url", "https://example.com/mergentic.git",
		"-agentmux-dir", "/home/me/src/agentmux",
		"-mergentic-dir", "/home/me/src/mergentic",
		"-agents-bin-dir", "/home/me/.local/bin",
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !print {
		t.Errorf("-print did not parse")
	}
	if cfg.AgentmuxURL == "" || cfg.MergenticURL == "" {
		t.Fatalf("URLs did not survive parsing: %+v", cfg)
	}
	plist := renderSelfUpdatePlistForTest(cfg)
	for _, want := range []string{
		"https://example.com/agentmux.git",
		"https://example.com/mergentic.git",
		"/home/me/src/agentmux",
		"/home/me/src/mergentic",
		"AGENTMUX_SELF_UPDATE_AGENTS_BIN_DIR",
		"/home/me/.local/bin",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist missing %q:\n%s", want, plist)
		}
	}
}
