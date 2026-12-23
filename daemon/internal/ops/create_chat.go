package ops

import (
	"context"
	"strings"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/pb"
	"github.com/m-rk/agentmux/daemon/internal/provision"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

// ChatRequest starts an opencode chat session on this host: a new instance
// on a model from a provider the run user's opencode is signed in to, in a
// plain folder of its own. Unlike Create there is no branch, worktree or
// repository (AMUX-176).
type ChatRequest struct {
	// Template is an opencode instance on this host whose run user the
	// chat runs as.
	Template string
	Instance string
	// Model is provider/model, as the catalogue names it or as opencode
	// launches it.
	Model  string
	DryRun bool
	// Catalogue is the catalogue config's path; empty is the default.
	Catalogue string
}

// CreateChat makes an opencode chat instance. The model must be in the
// catalogue, switched on, and offered on opencode; provisioning then checks
// the run user's opencode lists it. The chat's workdir is the provisioner's
// default folder for the instance, and its CPU role is chat.
func (e Env) CreateChat(ctx context.Context, req ChatRequest) (CreateResult, error) {
	tmpl, err := parseLocal(req.Template)
	if err != nil {
		return CreateResult{}, err
	}
	if err := provision.ValidateInstanceName(req.Instance); err != nil || strings.HasPrefix(req.Instance, ".") {
		return CreateResult{}, Refuse(safesend.ReasonInvalid, "instance %q: want letters, numbers, dots, underscores and hyphens, not starting with a dot", req.Instance)
	}
	fields, err := session.ReadRegistry(tmpl.Instance)
	if err != nil {
		return CreateResult{}, Refuse(safesend.ReasonNotFound, "no instance %q on this host", tmpl.Instance)
	}
	if agent := fields["AGENTMUX_AGENT"]; agent != "opencode" {
		return CreateResult{}, Refuse(safesend.ReasonUnsupported, "a chat is made from an opencode template; %s runs %s", tmpl.Instance, orDefault(agent))
	}
	launch, err := chatModel(req.Catalogue, req.Model)
	if err != nil {
		return CreateResult{}, err
	}
	prov, err := opencodeModelPin(providerFields{}, launch)
	if err != nil {
		return CreateResult{}, Refuse(safesend.ReasonInvalid, "%v", err)
	}

	d, err := e.daemon()
	if err != nil {
		return CreateResult{}, err
	}
	defer d.Close()
	instances, err := d.ListInstances(ctx)
	if err != nil {
		return CreateResult{}, err
	}
	for _, inst := range instances {
		if inst.Name == req.Instance {
			return CreateResult{}, Refuse(safesend.ReasonInvalid, "instance %q already exists", req.Instance)
		}
	}
	sess := Session{
		Address: address.Address{Instance: req.Instance, Host: tmpl.Host}.String(),
		Name:    req.Instance, Agent: "opencode", Provider: prov.Provider, Model: prov.Model, Status: "unknown",
	}
	if req.DryRun {
		return CreateResult{Session: sess, DryRun: true, Plan: []string{
			"create chat instance " + req.Instance + " (opencode, " + prov.Provider + "/" + prov.Model + ") in its own folder, as " + orDefault(fields["AGENTMUX_RUN_USER"]),
		}}, nil
	}
	resp, err := d.CreateInstance(ctx, &pb.CreateInstanceRequest{
		InstanceName:     req.Instance,
		Agent:            "opencode",
		Provider:         prov.Provider,
		Model:            prov.Model,
		RunUser:          fields["AGENTMUX_RUN_USER"],
		ProviderSignedIn: true,
	})
	if err != nil {
		return CreateResult{}, err
	}
	if !resp.Ok {
		return CreateResult{}, Refuse(safesend.ReasonFailed, "creating instance %s: %s", req.Instance, resp.Message)
	}
	if err := session.SetRegistryField(req.Instance, session.CPURoleKey, session.CPURoleChat); err != nil {
		return CreateResult{}, Refuse(safesend.ReasonFailed, "recording cpu role for %s: %v", req.Instance, err)
	}
	if instances, err = d.ListInstances(ctx); err == nil {
		for _, inst := range instances {
			if inst.Name == req.Instance {
				sess = SessionFrom(tmpl.Host, inst)
			}
		}
	}
	return CreateResult{Session: sess, Created: true}, nil
}

// chatModel checks model against the catalogue: it must be listed, on,
// and offered on opencode. It returns the provider/model opencode launches.
func chatModel(path, model string) (string, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", Refuse(safesend.ReasonInvalid, "a chat needs -model provider/model")
	}
	if path == "" {
		path = catalogue.DefaultPath()
	}
	cfg, err := catalogue.Load(path)
	if err != nil {
		return "", Refuse(safesend.ReasonFailed, "reading the model catalogue: %v", err)
	}
	tests := catalogue.LoadModelTests(catalogue.ModelTestsPath(runas.CurrentUserHome()))
	cat := catalogue.Build(cfg, nil, address.LocalHostName(), tests)
	for _, m := range cat.Models {
		for _, r := range m.Runners {
			if r.Runner != catalogue.RunnerOpencode {
				continue
			}
			launch := r.Launch.Model
			if launch == "" {
				launch = m.ID
			}
			if model != m.ID && model != launch {
				continue
			}
			if !m.Enabled {
				return "", Refuse(safesend.ReasonUnsupported, "model %s is off in the catalogue: %s", model, orDefault(m.OffReason))
			}
			return launch, nil
		}
	}
	return "", Refuse(safesend.ReasonUnsupported, "model %s is not in the catalogue for opencode", model)
}
