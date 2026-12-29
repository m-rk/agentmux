package session

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/claudefiles"
	"github.com/m-rk/agentmux/daemon/internal/provision"
)

// Transcript lines, in the shapes Claude Code writes.
func chatLine(t *testing.T, kind, at, model string, content any) string {
	t.Helper()
	msg := map[string]any{"role": kind, "content": content}
	if model != "" {
		msg["model"] = model
	}
	b, err := json.Marshal(map[string]any{"type": kind, "timestamp": at, "message": msg})
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func replyLine(t *testing.T, at, model string) string {
	return chatLine(t, "assistant", at, model, []map[string]string{{"type": "text", "text": "ok"}})
}

func modelLines(t *testing.T, at, arg, result string) string {
	return chatLine(t, "user", at, "", "<command-name>/model</command-name>\n            <command-message>model</command-message>\n            <command-args>"+arg+"</command-args>") +
		chatLine(t, "user", at, "", "<local-command-stdout>"+result+"</local-command-stdout>")
}

const (
	savedAsDefault = " and saved as your default for new sessions"
	t1             = "2026-01-02T01:00:00.000Z"
	t2             = "2026-01-02T02:00:00.000Z"
	t3             = "2026-01-02T03:00:00.000Z"
)

// nightlyLines is what a nightly /compact and the resume after it add.
func nightlyLines(t *testing.T) string {
	return `{"type":"user","timestamp":"` + t3 + `","isCompactSummary":true,"message":{"role":"user","content":"summary"}}` + "\n" +
		chatLine(t, "user", t3, "", "<command-name>/compact</command-name>\n<command-message>compact</command-message>\n<command-args></command-args>") +
		chatLine(t, "user", t3, "", "<local-command-stdout>Compacted</local-command-stdout>") +
		replyLine(t, t3, "<synthetic>")
}

// TestRunClaudeCodeKeepsChatModel starts an instance the way every restart
// does (rename, control, nightly update, periodic tick) and checks the model
// claude is launched with and the pin left behind.
func TestRunClaudeCodeKeepsChatModel(t *testing.T) {
	old := replyLine(t, t1, "claude-mdl-1")
	picked := modelLines(t, t2, "claude-mdl-2", "Set model to `Mdl 2`"+savedAsDefault)
	for _, tc := range []struct {
		name       string
		chat       string
		pin, pinAt string
		want       string // --model value, "" for no flag
		wantPin    string
	}{
		{name: "switched while idle", chat: old + picked, want: "claude-mdl-2"},
		{name: "switched while idle, then the nightly update", chat: old + picked + nightlyLines(t), want: "claude-mdl-2"},
		{name: "answered since", chat: old + picked + replyLine(t, t3, "claude-mdl-2") + nightlyLines(t), want: "claude-mdl-2"},
		{name: "another model has answered since", chat: old + picked + replyLine(t, t3, "claude-mdl-7")},
		{name: "never switched", chat: old},
		{name: "back to the default", chat: old + modelLines(t, t2, "default", "Set model to `Mdl 3 (default)`"+savedAsDefault), want: "default"},
		{name: "last switch wins", chat: old + picked + modelLines(t, t3, "claude-mdl-4", "Set model to `Mdl 4`"+savedAsDefault), want: "claude-mdl-4"},
		{name: "a refused switch changes nothing", chat: old + picked + modelLines(t, t3, "claude-mdl-5", "Model not found"), want: "claude-mdl-2"},
		{name: "a subagent's reply doesn't count", chat: old + picked + `{"type":"assistant","isSidechain":true,"message":{"model":"claude-mdl-1"}}` + "\n", want: "claude-mdl-2"},
		{name: "a half-written last line", chat: old + picked + `{"type":"assistant","message":{"mod`, want: "claude-mdl-2"},
		{name: "pin, never switched", chat: old, pin: "claude-mdl-9", pinAt: t1, want: "claude-mdl-9", wantPin: "claude-mdl-9"},
		{name: "switched after the pin", chat: old + picked, pin: "claude-mdl-9", pinAt: t1, want: "claude-mdl-2", wantPin: "claude-mdl-2"},
		{name: "switched after the pin and answered", chat: old + picked + replyLine(t, t3, "claude-mdl-2"), pin: "claude-mdl-9", pinAt: t1, want: "claude-mdl-2", wantPin: "claude-mdl-2"},
		{name: "pin with no time recorded", chat: old + picked, pin: "claude-mdl-9", want: "claude-mdl-2", wantPin: "claude-mdl-2"},
		{name: "pinned after the switch", chat: old + picked, pin: "claude-mdl-9", pinAt: t3, want: "claude-mdl-9", wantPin: "claude-mdl-9"},
		{name: "default after the pin", chat: old + modelLines(t, t2, "default", "Set model to `Mdl 3 (default)`"), pin: "claude-mdl-9", pinAt: t1, want: "default"},
		{name: "no chat file", pin: "claude-mdl-9", want: "claude-mdl-9", wantPin: "claude-mdl-9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, home, workdir := withEnvDir(t), t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			const id = "11111111-2222-3333-4444-555555555555"
			registryFile := "AGENTMUX_INSTANCE_NAME=probe\nAGENTMUX_TMUX_SESSION_NAME=probe\nAGENTMUX_WORKDIR=" + workdir + "\nAGENTMUX_RESUME=" + id + "\n" +
				provision.ClaudeModelKey + "=" + tc.pin + "\n" + provision.ClaudeModelAtKey + "=" + tc.pinAt + "\n"
			if err := os.WriteFile(filepath.Join(dir, "probe.env"), []byte(registryFile), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.chat != "" {
				path := claudefiles.Path(home, workdir, id)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tc.chat), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// The second start checks that nothing slips a restart later.
			for _, start := range []string{"first", "second"} {
				if got := launchedModel(t); got != tc.want {
					t.Errorf("%s start: --model %q, want %q", start, got, tc.want)
				}
				fields, err := ReadRegistry("probe")
				if err != nil {
					t.Fatal(err)
				}
				if got := fields[provision.ClaudeModelKey]; got != tc.wantPin {
					t.Errorf("%s start: pin = %q, want %q", start, got, tc.wantPin)
				}
			}
		})
	}
}

// launchedModel runs RunClaudeCode for "probe" with a fake tmux and returns
// the --model value claude was given.
func launchedModel(t *testing.T) string {
	t.Helper()
	var launch []string
	prev := withPath
	defer func() { withPath = prev }()
	withPath = func(_ string, args ...string) *exec.Cmd {
		if slices.Contains(args, "has-session") {
			return exec.Command("false")
		}
		if slices.Contains(args, "new-session") {
			launch = args
		}
		return exec.Command("true")
	}
	if err := RunClaudeCode("probe"); err != nil {
		t.Fatalf("RunClaudeCode: %v", err)
	}
	if !slices.Contains(launch, "--resume") {
		t.Fatalf("launch doesn't resume the chat: %q", launch)
	}
	if i := slices.Index(launch, "--model"); i >= 0 {
		return launch[i+1]
	}
	return ""
}

func TestPickedClaudeModel(t *testing.T) {
	for _, tc := range []struct{ arg, result, want string }{
		{"claude-mdl-2", "Set model to `Mdl 2`" + savedAsDefault, "claude-mdl-2"},
		{"opus", "Set model to `Mdl 2`", "opus"},
		{"default", "Set model to `Mdl 2 (default)`", "default"},
		// Chosen from the menu: only the shown name is recorded.
		{"", "Set model to `Mdl 2.1`" + savedAsDefault, "claude-mdl-2-1"},
		{"", "Set model to `Mdl 2.1` for this session", "claude-mdl-2-1"},
		{"", "Set model to \x1b[1mMdl 2.1\x1b[22m", "claude-mdl-2-1"},
		{"", "Set model to `Mdl 2.1 (1M context)`", "claude-mdl-2-1[1m]"},
		{"", "Set model to `Mdl 2.1 (1M context) (default)`", "default"},
		{"", "Set model to `Something`", ""},
		{"", "Kept model as `Mdl 2.1`", ""},
		{"claude-mdl-2", "Model not found", ""},
		{"x; rm", "Set model to `Something`", ""},
	} {
		if got := pickedClaudeModel(tc.arg, "<local-command-stdout>"+tc.result+"</local-command-stdout>"); got != tc.want {
			t.Errorf("pickedClaudeModel(%q, %q) = %q, want %q", tc.arg, tc.result, got, tc.want)
		}
	}
}

// Text that only looks like a /model result, with no /model before it, is
// not a switch.
func TestReadClaudePickNeedsTheCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	chat := chatLine(t, "user", t1, "", "what does /model do?") +
		chatLine(t, "user", t2, "", "<local-command-stdout>Set model to `Mdl 2`</local-command-stdout>") +
		replyLine(t, t3, "claude-mdl-1")
	if err := os.WriteFile(path, []byte(chat), 0o600); err != nil {
		t.Fatal(err)
	}
	if pick, err := readClaudePick(path); err != nil || pick.model != "" {
		t.Errorf("pick = %+v, %v; want none", pick, err)
	}
}
