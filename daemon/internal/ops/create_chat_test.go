package ops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

const chatCatalogue = `
providers:
  - {id: subco, billing: subscription}
  - {id: payg, billing: per-use}
models:
  - provider: subco
    model: mdl-1
    runners: [{runner: opencode, model: subco/mdl-1}]
  - provider: subco
    model: amp-only
    runners: [{runner: amp, model: maker/amp-only}]
  - provider: payg
    model: pricey-1
    runners: [{runner: opencode, model: payg/pricey-1}]
`

type chatEnv struct {
	env Env
	d   *fakeDaemon
	cat string
}

func newChatEnv(t *testing.T, tmplLines ...string) *chatEnv {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	envDir := filepath.Join(root, "env")
	if err := os.Mkdir(envDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := discovery.EnvDir
	discovery.EnvDir = envDir
	t.Cleanup(func() { discovery.EnvDir = old })
	if len(tmplLines) == 0 {
		tmplLines = []string{"AGENTMUX_AGENT=opencode", "AGENTMUX_WORKDIR=/work/chat", "AGENTMUX_PROVIDER=subco", "AGENTMUX_MODEL=mdl-0", "AGENTMUX_RUN_USER=alice"}
	}
	if err := os.WriteFile(filepath.Join(envDir, "chat-tmpl.env"), []byte(strings.Join(tmplLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cat := filepath.Join(root, "catalogue.yaml")
	if err := os.WriteFile(cat, []byte(chatCatalogue), 0o644); err != nil {
		t.Fatal(err)
	}
	d := &fakeDaemon{}
	return &chatEnv{env: Env{Dial: func() (Daemon, error) { return d, nil }}, d: d, cat: cat}
}

func (c *chatEnv) req(model string) ChatRequest {
	return ChatRequest{Template: "chat-tmpl@" + address.LocalHostName(), Instance: "chat-1", Model: model, Catalogue: c.cat}
}

func TestCreateChat(t *testing.T) {
	c := newChatEnv(t)
	res, err := c.env.CreateChat(context.Background(), c.req("subco/mdl-1"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created || res.Provider != "subco" || res.Model != "mdl-1" {
		t.Errorf("result %+v", res)
	}
	if len(c.d.created) != 1 {
		t.Fatalf("created %d instances", len(c.d.created))
	}
	r := c.d.created[0]
	// No worktree, no base URL or key env: a signed-in provider in the
	// provisioner's own folder for the instance.
	if r.Agent != "opencode" || r.Workdir != "" || r.ProviderBaseUrl != "" || r.ProviderApiKeyEnv != "" || !r.ProviderSignedIn || r.AllowWorktree || r.RunUser != "alice" {
		t.Errorf("create request %+v", r)
	}
	if got := session.CPURoleOf("chat-1"); got != session.CPURoleChat {
		t.Errorf("cpu role %q", got)
	}
	// The same name again is refused, not reused.
	_, err = c.env.CreateChat(context.Background(), c.req("subco/mdl-1"))
	wantReason(t, err, safesend.ReasonInvalid)
}

func TestCreateChatRefusesModels(t *testing.T) {
	for model, want := range map[string]string{
		"subco/unknown-9": "not in the catalogue",
		"subco/amp-only":  "not in the catalogue for opencode",
		"payg/pricey-1":   "off in the catalogue",
		"":                "needs -model",
	} {
		c := newChatEnv(t)
		_, err := c.env.CreateChat(context.Background(), c.req(model))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", model, err, want)
		}
		if len(c.d.created) != 0 {
			t.Errorf("%q: an instance was created", model)
		}
	}
}

func TestCreateChatNeedsAnOpencodeTemplate(t *testing.T) {
	c := newChatEnv(t, "AGENTMUX_AGENT=claude-code", "AGENTMUX_WORKDIR=/work/x")
	_, err := c.env.CreateChat(context.Background(), c.req("subco/mdl-1"))
	wantReason(t, err, safesend.ReasonUnsupported)
}

func TestCreateChatDryRun(t *testing.T) {
	c := newChatEnv(t)
	req := c.req("subco/mdl-1")
	req.DryRun = true
	res, err := c.env.CreateChat(context.Background(), req)
	if err != nil || !res.DryRun || len(res.Plan) != 1 || len(c.d.created) != 0 {
		t.Errorf("dry run: %+v, %v", res, err)
	}
}
