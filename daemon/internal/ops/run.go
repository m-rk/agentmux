package ops

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/ampconfig"
	"github.com/m-rk/agentmux/daemon/internal/ampproviders"
	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/provision"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/session"
	"github.com/m-rk/agentmux/daemon/internal/transcript"
)

// RunRequest starts an amp thread on an instance (Thread "") or continues
// one (Thread set) by running the prompt through the amp CLI in the
// instance's workdir. Title names a new thread ("<task id> <task name>"
// from the dispatcher); a continue ignores it. Labels ride every run as
// `amp -l` (repeatable): they land on the created thread and re-apply to
// a continued one, so `amp threads list --label <x>` finds worker
// threads. The CLI runs detached: Run returns as soon as the stream init
// record arrives, while the agent keeps working.
type RunRequest struct {
	Address string // <instance>@<host>[#<thread>]
	Text    string // the prompt; read from -file by the CLI
	Title   string // thread title for a new thread; "" leaves amp's own
	// Labels ride `amp -l` on every run, new or continued; "" or junk
	// entries are dropped by session.CleanAmpLabels, never a refusal.
	Labels []string
	// Mode is an explicit per-run -m override (sessions run -mode):
	// when set it wins over the instance override and the host file.
	// AMUX-36's Require applies only when this is empty.
	Mode string
	// Template names an existing amp instance on this host whose
	// registry, workdir, mode and thread path a dry run validates
	// against instead of the target's: a dry-run create makes nothing,
	// so a smoke-test target may not exist yet (see AMUX-27). Dry-run
	// only; a real run with Template set is refused.
	Template string
	// DryRun validates everything a real run would — address, text,
	// instance, workdir, host config, mode shape, thread id and title —
	// but starts no amp thread. The result carries DryRun and Plan.
	DryRun bool
	// InterruptStalled lets a send-originated continue preempt a stuck
	// run: when the thread's stream log says the run is still working
	// yet has gone quiet for AmpRunStalledAfter (see
	// session.AmpRunLogStalled), the stuck local run child is stopped
	// before the continue spawns, so the nudge starts a fresh turn
	// instead of queuing behind one that will never end. A pending
	// ask_user_choice question always stops first (nothing can answer
	// it in -x mode); a fresh log never stops. Only sendAmpResume sets
	// this — an explicit `sessions run -thread` continue never
	// interrupts a running turn on its own. Named for what it does
	// (interrupt), never "steer": amp has no per-message steer flag on
	// `threads continue -x`, and this is an abort plus a new turn, not
	// amp's cooperative steer-at-the-next-interruption-point.
	InterruptStalled bool
	// Model, Effort and Sandbox are per-run codex overrides (sessions run
	// -model/-effort/-sandbox); empty falls back to the instance's
	// AGENTMUX_MODEL, codex's own effort default, and workspace-write.
	// For claude-code, Model and Effort are the launch pin the session
	// must run on (see runClaude); Sandbox is refused there. Ignored for
	// amp. danger-full-access needs the instance's explicit
	// AGENTMUX_CODEX_ALLOW_UNSAFE_SANDBOX=1.
	Model   string
	Effort  string
	Sandbox string
	// Speed ("standard" or "fast") is the launch pin of a claude-code run,
	// like Model and Effort; every other agent refuses it.
	Speed string
}

// RunResult is the thread, plus its state when already known.
type RunResult struct {
	OK       bool   `json:"ok"`
	Address  string `json:"address"`
	Agent    string `json:"agent,omitempty"`
	Thread   string `json:"thread,omitempty"`
	ThreadID string `json:"thread_id,omitempty"`
	// ThreadURL is the public amp address of the thread; empty for codex.
	ThreadURL string `json:"thread_url,omitempty"`
	// State is always "running": the agent was just launched (or
	// relaunched for a continue) and the caller polls `sessions status`
	// for what happens next.
	State string `json:"state,omitempty"`
	// DryRun is set when nothing was started; Plan lists what would
	// happen, dry-run only.
	DryRun bool     `json:"dry_run,omitempty"`
	Plan   []string `json:"plan,omitempty"`
	// Warnings are problems that did not stop the run, such as a codex
	// run whose pre-run fetch of origin failed.
	Warnings []string `json:"warnings,omitempty"`
}

// AmpModeInfo is the effective amp mode for `sessions status -json`.
type AmpModeInfo struct {
	// Mode is the `-m` value runs use; empty when none is configured.
	Mode string `json:"mode,omitempty"`
	// Source is "instance", "host", or "" (no mode configured anywhere).
	Source string `json:"source,omitempty"`
	// Label is the host's display name for the mode; empty when unconfigured.
	Label string `json:"label,omitempty"`
	// Short is the host's short button text; empty when unconfigured.
	Short string `json:"short,omitempty"`
	// Emoji are the host's display emoji names (first provider, last
	// model); absent when unconfigured.
	Emoji []string `json:"emoji,omitempty"`
}

// ampThreadURLPrefix is the public address of one amp thread.
const ampThreadURLPrefix = "https://ampcode.com/threads/"

// runTimeout bounds a run: mode check plus spawn plus init record. A bogus
// -m fails in seconds (confirmed live ~8s); the bound is for a hung
// launch, not the mode-rejection path.
const runTimeout = 3 * time.Minute

// AmpModeOf resolves the effective amp mode for an instance: the
// instance's AGENTMUX_AMP_MODE registry value, else the host's
// ~/.config/agentmux/amp.yaml. Exported so Status reports it. The display
// keys (label/short/emoji) always come from the host file — an instance
// override changes only the -m value — and stay empty when unconfigured.
func AmpModeOf(instance string) AmpModeInfo {
	var instanceMode string
	if fields, err := session.ReadRegistry(instance); err == nil {
		instanceMode = fields[ampconfig.EnvOverride]
	}
	host, err := ampconfig.Load(ampconfig.DefaultPath())
	if err != nil {
		host = ampconfig.Config{}
	}
	mode, source := ampconfig.Resolve(host, instanceMode)
	label, short, emoji := ampconfig.DisplayOf(host)
	return AmpModeInfo{Mode: mode, Source: source, Label: label, Short: short, Emoji: emoji}
}

// runTarget resolves which instance's registry entry a run validates
// against. A plain run (or a templated run whose template is the target
// itself) reads the target's own existing entry — missing is refused as
// not_found. A dry run with Template naming another instance validates
// the target's run readiness against the template: a dry-run create makes
// nothing, so the smoke-test target may not exist yet, and reporting
// not_found for the name the create just named would fail every smoke
// test (AMUX-27). Template is dry-run only: a real run with one set is
// refused as invalid, and a templated dry run with a thread suffix is
// too — a continue needs the thread's own instance to exist.
func runTarget(addr address.Address, req RunRequest) (name string, allowMissing bool, err error) {
	if req.Template == "" {
		return addr.Instance, false, nil
	}
	if !req.DryRun {
		return "", false, Refuse(safesend.ReasonInvalid, "template %q is dry-run only", req.Template)
	}
	if t := strings.TrimSpace(addr.Thread); t != "" {
		return "", false, Refuse(safesend.ReasonInvalid, "template %q cannot continue thread %q: the thread's own instance must exist", req.Template, t)
	}
	tmpl, terr := parseLocal(req.Template + "@" + addr.Host)
	if terr != nil {
		return "", false, terr
	}
	if tmpl.Thread != "" {
		return "", false, Refuse(safesend.ReasonInvalid, "template %q must name an instance, not a thread", req.Template)
	}
	if tmpl.Instance == addr.Instance {
		return addr.Instance, false, nil
	}
	return tmpl.Instance, true, nil
}

// runInstanceFields reads one instance's registry entry for a run: the
// fields to validate plus the source behind label, the reported
// address (the target's, not the template's). Missing entries are
// refused as not_found; non-amp instances, and amp ones with no runner
// id, as unsupported.
func runInstanceFields(name, label string) (map[string]string, transcript.Source, error) {
	src, _, err := Source(address.Address{Instance: name})
	if err != nil {
		return nil, transcript.Source{}, err
	}
	if src.Agent == "codex" || src.Agent == "opencode" || src.Agent == "claude-code" {
		fields, err := session.ReadRegistry(name)
		if err != nil {
			return nil, transcript.Source{}, Refuse(safesend.ReasonNotFound, "no instance %q on this host", name)
		}
		return fields, src, nil
	}
	if src.Agent != "amp" {
		return nil, transcript.Source{}, Refuse(safesend.ReasonUnsupported, "sessions run is only for amp, codex and claude-code instances; %s is %q", label, src.Agent)
	}
	if src.AmpRunnerID == "" {
		return nil, transcript.Source{}, Refuse(safesend.ReasonUnsupported, "%s has no amp runner id", label)
	}
	fields, err := session.ReadRegistry(name)
	if err != nil {
		return nil, transcript.Source{}, Refuse(safesend.ReasonNotFound, "no instance %q on this host", name)
	}
	return fields, src, nil
}

// runOpencode submits through the guarded interactive pane and identifies
// the resulting session from OpenCode's transcript store.
func (e Env) runOpencode(ctx context.Context, req RunRequest, addr address.Address, text string, src transcript.Source) (RunResult, error) {
	if addr.Thread != "" && !strings.HasPrefix(addr.Thread, "ses_") {
		return RunResult{}, Refuse(safesend.ReasonInvalid, "%q is not an opencode session id", addr.Thread)
	}
	before := map[string]bool{}
	if threads, err := transcriptThreads(ctx, src); err == nil {
		for _, th := range threads {
			before[th.ID] = true
		}
	}
	var send SendResult
	if err := e.sendTmux(ctx, addr.Instance, "opencode", text, SendRequest{}, &send); err != nil {
		return RunResult{}, err
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		threads, err := transcriptThreads(ctx, src)
		if err == nil {
			for _, th := range threads {
				if addr.Thread != "" && th.ID == addr.Thread || addr.Thread == "" && !before[th.ID] {
					full := address.Address{Instance: addr.Instance, Host: addr.Host, Thread: th.ID}
					return RunResult{OK: true, Address: full.String(), Agent: "opencode", Thread: th.ID, ThreadID: th.ID, State: "running"}, nil
				}
			}
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return RunResult{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return RunResult{}, Refuse(safesend.ReasonFailed, "opencode prompt was submitted but its session is not visible yet; poll `sessions status` and `sessions read`")
}

func transcriptThreads(ctx context.Context, src transcript.Source) ([]transcript.Thread, error) {
	r, err := transcript.For(src.Agent)
	if err != nil {
		return nil, err
	}
	return r.Threads(ctx, src)
}

// runDryTarget checks the smoke-test target side of a templated dry run:
// the target name must be a valid instance name a real create could make
// (a clash with an existing instance is the create's own refusal). The
// template's workdir, mode and thread path are validated by the shared
// path below, exactly as for a plain run — the target inherits them from
// the create — so there is no target-side path to probe beyond the name.
func runDryTarget(addr address.Address) error {
	if err := provision.ValidateInstanceName(addr.Instance); err != nil || strings.HasPrefix(addr.Instance, ".") {
		return Refuse(safesend.ReasonInvalid, "instance %q: want letters, numbers, dots, underscores and hyphens, not starting with a dot", addr.Instance)
	}
	return nil
}

// Run starts or continues a run on this host and audits it: each real run,
// refused or not, writes one entry to the send audit log (AMUX-154), with
// via "run". A dry run sends nothing and isn't logged.
func (e Env) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	res, err := e.run(ctx, req)
	if req.DryRun {
		return res, err
	}
	audit := auditAttempt{via: "run", address: req.Address, thread: res.Thread}
	audit.bytes, audit.sha256 = safesend.Digest(req.Text)
	if text, cerr := CleanText(req.Text); cerr == nil {
		audit.bytes, audit.sha256 = safesend.Digest(text)
	}
	if addr, perr := address.Parse(req.Address); perr == nil {
		audit.address = addr.Session().String()
		audit.path = auditPathFor(addr)
		if audit.thread == "" {
			audit.thread = addr.Thread
		}
	}
	if err != nil {
		audit.write(refusalOutcome(err))
		return res, err
	}
	outcome := "delivered"
	switch {
	case res.Agent == "claude-code" || res.Agent == "opencode":
	case strings.Contains(req.Address, "#"):
		outcome = "resumed"
	default:
		outcome = "started"
	}
	audit.write(outcome, "")
	return res, nil
}

// run is Run without the audit entry, for callers that audit the attempt
// themselves (a send that resumes a thread). Only amp, codex, claude-code
// and opencode instances have a run path.
func (e Env) run(ctx context.Context, req RunRequest) (RunResult, error) {
	addr, err := parseLocal(req.Address)
	if err != nil {
		return RunResult{}, err
	}
	text, err := CleanText(req.Text)
	if err != nil {
		return RunResult{}, Refuse(safesend.ReasonInvalid, "%v", err)
	}
	if reqThread := strings.TrimSpace(addr.Thread); reqThread != "" {
		if !transcript.ValidAmpThreadID(reqThread) && !session.ValidCodexThreadID(reqThread) && !strings.HasPrefix(reqThread, "ses_") {
			return RunResult{}, Refuse(safesend.ReasonInvalid, "%q is not a supported thread id", reqThread)
		}
	}
	target, allowMissing, err := runTarget(addr, req)
	if err != nil {
		return RunResult{}, err
	}
	var fields map[string]string
	var src transcript.Source
	if allowMissing {
		// The smoke-test target may not exist yet: validate its run
		// readiness against the template instead, and never report the
		// target as not_found (see runTarget). The template lookup
		// refuses first when the template itself is missing, so a bad
		// template can never pass as a missing target.
		var terr error
		fields, src, terr = runInstanceFields(target, addr.Instance)
		if terr != nil {
			return RunResult{}, terr
		}
		if err := runDryTarget(addr); err != nil {
			return RunResult{}, err
		}
	} else {
		var rerr error
		fields, src, rerr = runInstanceFields(target, addr.Instance)
		if rerr != nil {
			return RunResult{}, rerr
		}
	}
	workdir := fields["AGENTMUX_WORKDIR"]
	if workdir == "" {
		return RunResult{}, Refuse(safesend.ReasonUnsupported, "%s has no workdir", addr.Instance)
	}
	if info, err := os.Stat(workdir); err != nil || !info.IsDir() {
		return RunResult{}, Refuse(safesend.ReasonFailed, "workdir %s is not a directory", workdir)
	}
	if strings.TrimSpace(req.Speed) != "" && src.Agent != "claude-code" {
		return RunResult{}, Refuse(safesend.ReasonUnsupported, "-speed is for claude-code instances only; %s runs %s", addr.Instance, src.Agent)
	}
	if err := CheckRunModel(src.Agent, addr.Host, req.Model); err != nil {
		return RunResult{}, err
	}
	if src.Agent == "codex" {
		return e.runCodex(ctx, req, addr, text, fields, workdir)
	}
	if src.Agent == "claude-code" {
		return e.runClaude(ctx, req, addr, text, fields)
	}
	if src.Agent == "opencode" {
		if req.DryRun {
			step := "send prompt to opencode session on " + addr.Session().String()
			if addr.Thread != "" {
				step = "continue opencode session " + addr.String()
			}
			return RunResult{OK: true, Address: req.Address, Agent: "opencode", DryRun: true, Plan: []string{step}}, nil
		}
		return e.runOpencode(ctx, req, addr, text, src)
	}
	if t := strings.TrimSpace(addr.Thread); t != "" && !transcript.ValidAmpThreadID(t) {
		return RunResult{}, Refuse(safesend.ReasonInvalid, "%q is not an amp thread id", t)
	}
	host, herr := ampconfig.Load(ampconfig.DefaultPath())
	if herr != nil {
		// A broken host file is caller-visible only when it would matter:
		// with an instance override the host file is never consulted.
		if strings.TrimSpace(fields[ampconfig.EnvOverride]) == "" {
			return RunResult{}, Refuse(safesend.ReasonFailed, "reading amp host config: %v", herr)
		}
		host = ampconfig.Config{}
	}
	// No amp thread starts without -m (AMUX-36): a missing mode
	// everywhere is a refusal, never a silent run on amp's default
	// model. The -mode flag overrides both, per run.
	mode := strings.TrimSpace(req.Mode)
	// -model runs a model nobody wrote a mode for (AMUX-171): amp's -m
	// takes a provider/name model, which runs on whichever connected
	// provider serves it. -effort goes with it, on a new thread.
	ampModel, ampEffort, merr := ampModelPin(req.Model, req.Effort, mode)
	if merr != nil {
		return RunResult{}, merr
	}
	if ampModel != "" {
		if rerr := ampModelServed(ctx, src.AmpEnvFile, ampModel); rerr != nil {
			return RunResult{}, rerr
		}
		mode = ampModel
	}
	if mode == "" {
		var rerr error
		mode, _, rerr = ampconfig.Require(host, fields[ampconfig.EnvOverride])
		if rerr != nil {
			return RunResult{}, Refuse(safesend.ReasonFailed, "%v", rerr)
		}
	}

	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	if err := session.CheckAmpMode(ctx, src.AmpEnvFile, mode); err != nil {
		return RunResult{}, Refuse(safesend.ReasonInvalid, "%v", err)
	}
	thread := strings.TrimSpace(addr.Thread)
	title, err := session.CleanAmpTitle(req.Title)
	if err != nil {
		return RunResult{}, Refuse(safesend.ReasonInvalid, "%v", err)
	}
	labels := session.CleanAmpLabels(req.Labels)
	if req.DryRun {
		// A dry run validated everything a real run would — address,
		// text, amp instance and runner, workdir, host config, mode
		// shape, thread id and title — and stops before spawning
		// anything: no unarchive, no stop, no amp thread, no log. With
		// a template the plan says what the validation stood in for:
		// the template exists and is amp, its workdir/mode/thread
		// path check out, and the target name is one a real create
		// could make — the checks a real run of the smoke name would
		// need, without the smoke instance existing yet.
		step := "start amp thread on " + addr.Session().String()
		if thread != "" {
			step = "continue amp thread " + addr.String()
		}
		if mode != "" {
			step += " with mode " + mode
		}
		if ampEffort != "" && thread == "" {
			step += " at effort " + ampEffort
		}
		if len(labels) > 0 {
			step += " with labels " + strings.Join(labels, ",")
		}
		if req.Template != "" && target != addr.Instance {
			step += " (validated against template " + target + ")"
		}
		return RunResult{
			OK: true, Address: req.Address, Agent: "amp",
			DryRun: true, Plan: []string{step},
		}, nil
	}
	if thread == "" && title != "" {
		// The kickoff notification shows the first message, not the
		// sidebar title, so the prompt opens with a one-line
		// "<title>" header naming the task before anything else. A
		// title is at most 256 bytes against a 64 KiB prompt, and
		// CleanAmpTitle already rejected line breaks, so the header is
		// always exactly one line.
		text = title + "\n\n" + text
	}
	logPath := session.AmpRunLogPath(src.Home, addr.Instance, thread)
	if thread != "" {
		// Stops the stuck process behind a pending `ask_user_choice`
		// question: in `-x` mode nothing can answer that dialog, so the
		// run just waits, and the old process would otherwise keep
		// holding the thread. A send-originated continue
		// (InterruptStalled) additionally stops a run the log says is
		// still working yet has gone quiet past AmpRunStalledAfter —
		// the stuck-turn case whose nudge would otherwise queue behind
		// a turn that never ends under a queue-default setting. An
		// explicit `sessions run -thread` continue never takes that
		// branch: only a send may preempt a running turn. Stopping is
		// best-effort either way — the continue proceeds regardless.
		// StartAmpRun itself unarchives and checks for a live holder
		// under the thread lock, after this preempt.
		st := session.AmpRunStateOf(logPath)
		if st.State == "waiting" || (req.InterruptStalled && st.State == "running" && session.AmpRunLogStalled(logPath)) {
			session.StopAmpRun(ctx, thread, workdir)
		}
	}
	argv := session.AmpRunArgs(text, mode, thread, title, labels)
	if ampEffort != "" && thread == "" {
		argv = session.WithAmpEffort(argv, ampEffort)
	}
	id, err := session.StartAmpRun(ctx, addr.Instance, src.AmpEnvFile, argv, workdir, logPath)
	if err != nil {
		// The real run is also the mode check now: a name amp rejects
		// dies here before printing its init record, quoting amp's own
		// error (confirmed live: a bogus -m fails fast with no thread
		// created server-side — the log tail carries amp's "Unexpected
		// error inside Amp CLI"). Invalid, not failed — retrying the same
		// mode cannot succeed.
		if mode != "" && strings.Contains(err.Error(), "Unexpected error inside Amp CLI") {
			what := "mode"
			if ampModel != "" {
				what = "model"
			}
			return RunResult{}, Refuse(safesend.ReasonInvalid, "amp rejected %s %q: %v", what, mode, err)
		}
		// Amp refuses a continue while another Amp process holds the
		// thread open. That is a busy thread, not a resumed one.
		if strings.Contains(err.Error(), "already open and active in another Amp") {
			return RunResult{}, Refuse(safesend.ReasonBusy, "amp thread %s is already open and active in another Amp", thread)
		}
		return RunResult{}, Refuse(safesend.ReasonFailed, "amp: %v", err)
	}
	// The thread keeps the task's title against amp's auto-title, which
	// replaces `--title` with its own summary while the agent works:
	// rename once now (best-effort, never a refusal), and once more in
	// the background after the agent's first assistant record lands —
	// the point where the overwrite happens. A continue re-applies a
	// given title too, since the worker's own turns overwrite it in
	// between. The finished thread stays unarchived (see AmpRunArgs),
	// so it can still be found and renamed.
	threadLog := logPath
	if thread == "" {
		// The log was kept under a pending name until the thread id was
		// known; move it under the thread's own name so status and read
		// find it — and so the background re-title watches the same
		// file the agent appends to.
		threadLog = session.AmpRunLogPath(src.Home, addr.Instance, id)
		_ = session.RenameAmpRunLog(logPath, threadLog)
	}
	if title != "" {
		session.RenameAmpThread(ctx, src.AmpEnvFile, id, title)
		session.RetitleSpawn(context.WithoutCancel(ctx), src.AmpEnvFile, id, title, threadLog)
	}
	full := address.Address{Instance: addr.Instance, Host: addr.Host, Thread: id}
	res := RunResult{
		OK: true, Address: full.String(), Agent: "amp",
		Thread: id, ThreadID: id, ThreadURL: ampThreadURLPrefix + id,
		State: "running",
	}
	return res, nil
}

// ampEfforts are the reasoning efforts amp takes with --effort.
var ampEfforts = map[string]bool{"low": true, "medium": true, "high": true, "xhigh": true, "max": true}

// ampModelServed refuses an Amp -model that no provider connected to
// the instance's Amp account serves (AMUX-172): Amp would bill its own
// credits, and Amp is only ever the runner. Routing is read from amp's
// connection list, which runs no model. A model a mapping-less
// subscription may serve passes only once discovery's check confirmed
// that subscription served it.
func ampModelServed(ctx context.Context, envFile, model string) error {
	b, err := session.AmpConnections(ctx, envFile)
	if err != nil {
		return Refuse(safesend.ReasonFailed, "could not read the providers connected to amp, to check who serves %s", model)
	}
	conns, err := ampproviders.Parse(b)
	if err != nil {
		return Refuse(safesend.ReasonFailed, "%v", err)
	}
	confirmed := confirmedAmpRoutes()
	route := ampproviders.RouteOf(conns, model, func(connType, name string) bool {
		return confirmed[model] == connType
	})
	switch route.Verdict {
	case ampproviders.AmpOnly:
		return Refuse(safesend.ReasonUnsupported, "amp model %s: %s, so it is not run", model, route.Reason)
	case ampproviders.Unknown:
		return Refuse(safesend.ReasonUnsupported, "amp model %s: %s; `agentmux models discover` confirms it", model, route.Reason)
	}
	return nil
}

// confirmedAmpRoutes is the connection each Amp model's discovery check
// was served by, from the model tests file.
func confirmedAmpRoutes() map[string]string {
	var st struct {
		AmpRoutes map[string]struct {
			Connection string `json:"connection"`
		} `json:"amp_routes"`
	}
	out := map[string]string{}
	if b, err := os.ReadFile(catalogue.ModelTestsPath(runas.CurrentUserHome())); err == nil && json.Unmarshal(b, &st) == nil {
		for id, r := range st.AmpRoutes {
			out[id] = r.Connection
		}
	}
	return out
}

// ampModelPin checks an amp run's -model and -effort (AMUX-171). The
// model is provider/name, passed as amp's -m; -mode and -model are one or
// the other. -effort only goes with -model, since a mode carries its own.
func ampModelPin(model, effort, mode string) (string, string, error) {
	model, effort = strings.TrimSpace(model), strings.TrimSpace(effort)
	if model == "" {
		if effort != "" {
			return "", "", Refuse(safesend.ReasonUnsupported, "-effort for amp goes with -model provider/name; a mode sets its own")
		}
		return "", "", nil
	}
	if mode != "" {
		return "", "", Refuse(safesend.ReasonInvalid, "pass -model or -mode for amp, not both")
	}
	p, n, ok := strings.Cut(model, "/")
	if !ok || p == "" || n == "" || strings.ContainsAny(model, " \t\r\n\x00") {
		return "", "", Refuse(safesend.ReasonInvalid, "an amp -model is provider/name, not %q", model)
	}
	if effort != "" && !ampEfforts[effort] {
		return "", "", Refuse(safesend.ReasonInvalid, "amp effort %q is not one of low, medium, high, xhigh, max", effort)
	}
	return model, effort, nil
}
