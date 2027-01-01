// Package gatewayapi is the wire contract of the per-host gateway that lets
// an orchestrator on another host list, read, check and message this host's
// sessions over the tailnet. Both the server (internal/gateway) and the client
// (internal/gatewayclient) use these types. See docs/design/gateway.md
// (phase 4).
//
// Transport: HTTP on the host's tailnet address. Every operation is a POST of
// a JSON request body to Path(op), answered with a JSON body. A refusal is
// HTTP 200 with ok-shaped results where the operation has them (SendResponse),
// and otherwise a non-2xx status with an ErrorResponse body.
package gatewayapi

import (
	"net/http"

	"github.com/m-rk/agentmux/daemon/internal/ops"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/transcript"
)

// DefaultPort is the gateway's TCP port; agentmuxd itself uses 4287.
const DefaultPort = 4288

// Operations, as named in the app capability's "ops" lists.
const (
	OpList        = "list"
	OpStatus      = "status"
	OpThreads     = "threads"
	OpRead        = "read"
	OpSend        = "send"
	OpCreate      = "create"
	OpTemplateAdd = "template-add"
	OpRun         = "run"
	OpRetire      = "retire"
	// OpStop cancels an instance's active run. A grant naming "send" also
	// allows it: a stop is no more than a send can already do to a stalled
	// run, and it leaves the instance and its thread intact.
	OpStop   = "stop"
	OpGC     = "gc"
	OpEvents = "events" // reserved for phase 5
)

// Ops lists every operation a capability may name.
var Ops = []string{OpList, OpStatus, OpThreads, OpRead, OpSend, OpCreate, OpTemplateAdd, OpRun, OpStop, OpRetire, OpGC, OpEvents, OpShipPublish, OpVersions, OpSelfUpdateLog, OpSelfUpdateCheck, OpRunners, OpJobNext, OpJobReport, OpPictureNext, OpPictureReport}

// Path is the URL path for op, e.g. /v1/send.
func Path(op string) string { return "/v1/" + op }

// Grant is one entry of the app capability's value array in the tailnet
// policy grant:
//
//	"<domain>/cap/agentmux-gateway": [
//	  {"ops": ["list", "read", "status", "threads"], "sessions": ["*@*"]},
//	  {"ops": ["send"], "sessions": ["web*@*"]}
//	]
//
// A request is allowed when any Grant lists its op and has a session glob
// (path.Match syntax) matching the target address without its #thread. The
// list op has no single target; it is allowed by any Grant naming it, and
// its results are filtered to the sessions that Grant's globs match.
type Grant struct {
	Ops      []string `json:"ops"`
	Sessions []string `json:"sessions"`
}

type ListRequest struct{}

type ListResponse struct {
	Host     string        `json:"host"`
	Sessions []ops.Session `json:"sessions"`
}

type StatusRequest struct {
	Address string `json:"address"`
}

type StatusResponse = ops.StatusResult

type ThreadsRequest struct {
	Address string `json:"address"`
}

type ThreadsResponse struct {
	Threads []transcript.Thread `json:"threads"`
}

type ReadRequest struct {
	Address string `json:"address"`
	Cursor  string `json:"cursor,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

type ReadResponse = transcript.Page

// SendRequest has no principal: the gateway sets ops.SendRequest.By from the
// caller's tailnet identity.
type SendRequest struct {
	Address        string `json:"address"`
	Text           string `json:"text"`
	Via            string `json:"via"`
	From           string `json:"from,omitempty"`
	Correlation    string `json:"correlation,omitempty"`
	WaitSeconds    int    `json:"wait_seconds,omitempty"`
	ConfirmSeconds int    `json:"confirm_seconds,omitempty"`
	// Midturn is ops.SendRequest.Midturn. A gateway that predates it
	// refuses the request as having an unknown field.
	Midturn bool `json:"midturn,omitempty"`
	// Resend is ops.SendRequest.Resend. An older gateway refuses it the same
	// way, so it never falls back to pasting.
	Resend bool `json:"resend,omitempty"`
}

type SendResponse = ops.SendResult

// CreateRequest starts a task session on the host: a Git worktree on Branch
// plus an instance in it, configured like Template. Instance is the new
// session, and the grant is checked against <instance>@<host>. See
// ops.CreateRequest. DryRun checks everything a real create would —
// including fetching origin/Base — but creates nothing; the reply carries
// DryRun and Plan instead of a session.
type CreateRequest struct {
	Template   string   `json:"template"`
	Instance   string   `json:"instance"`
	Branch     string   `json:"branch"`
	Base       string   `json:"base,omitempty"`
	Worktree   string   `json:"worktree,omitempty"`
	AllowFiles []string `json:"allow_files,omitempty"`
	DryRun     bool     `json:"dry_run,omitempty"`
	// Model and Effort pin a claude-code instance's model and effort; empty
	// keeps the template's.
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Speed pins a claude-code instance's speed, standard or fast.
	Speed string `json:"speed,omitempty"`
	// Env is the new instance's launch environment (KEY=VALUE; OTEL_* and
	// CLAUDE_CODE_ENABLE_TELEMETRY only). Never logged.
	Env []string `json:"env,omitempty"`
	// Task is the task key (KEY-N) recorded on the instance as task_id.
	Task string `json:"task,omitempty"`
	// CPURole is builder (the default) or chat; see session.CPURoleKey.
	CPURole string `json:"cpu_role,omitempty"`
}

// CreateResponse is the session plus branch and created; a refusal is a
// non-2xx ErrorResponse.
type CreateResponse = ops.CreateResult

type TemplateAddRequest struct {
	From   string `json:"from"`
	Agent  string `json:"agent,omitempty"`
	Name   string `json:"name,omitempty"`
	DryRun bool   `json:"dry_run,omitempty"`
}
type TemplateAddResponse = ops.RunnerAddResult

// RunRequest starts an amp thread on the host (Thread "" in Address) or
// continues one. Text is the prompt; Title names the thread and is
// re-applied after every run, since amp's auto-title overwrites it.
// Labels ride `amp -l` on every run, new or continued. DryRun validates
// the run without starting any amp thread; the reply carries DryRun and
// Plan. Template names an existing amp instance the dry run validates
// against instead of the target: a dry-run create makes nothing, so the
// smoke-test target may not exist yet (see AMUX-27). Dry-run only.
type RunRequest struct {
	Address string   `json:"address"`
	Text    string   `json:"text"`
	Title   string   `json:"title,omitempty"`
	Labels  []string `json:"labels,omitempty"`
	// Mode is an explicit per-run -m override (sessions run -mode):
	// when set it wins over the instance override and the host file.
	Mode   string `json:"mode,omitempty"`
	DryRun bool   `json:"dry_run,omitempty"`
	// Template is dry-run only: the instance the run readiness is
	// validated against when the target need not exist yet.
	Template string `json:"template,omitempty"`
	// Model, Effort and Sandbox are per-run codex overrides, and the
	// model/effort pin of a claude-code run; see ops.RunRequest.
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Sandbox string `json:"sandbox,omitempty"`
	// Speed is the launch pin of a claude-code run, standard or fast.
	Speed string `json:"speed,omitempty"`
}

// RunResponse is the thread plus its state; a refusal is a non-2xx
// ErrorResponse.
type RunResponse = ops.RunResult

// StopRequest cancels the active run of one instance (sessions stop). The
// principal is the caller's tailnet identity, never a request field.
type StopRequest struct {
	Address     string `json:"address"`
	Via         string `json:"via,omitempty"`
	From        string `json:"from,omitempty"`
	Correlation string `json:"correlation,omitempty"`
	DryRun      bool   `json:"dry_run,omitempty"`
}

// StopResponse is the stop outcome; a refusal is a non-2xx ErrorResponse.
type StopResponse = ops.StopResult

// RetireRequest ends one finished task session on the host. Only task-*
// instances are touched; anything else is refused.
type RetireRequest struct {
	Address string `json:"address"`
	DryRun  bool   `json:"dry_run,omitempty"`
	// RequireMerged refuses the retire when a branch isn't provably
	// merged, instead of retiring with the branch kept.
	RequireMerged bool `json:"require_merged,omitempty"`
}

// RetireResponse is the retire outcome; a refusal is a non-2xx
// ErrorResponse.
type RetireResponse = ops.RetireResult

// GCRequest deletes the leftovers of retired sessions older than the
// host retention.
type GCRequest struct {
	DryRun bool `json:"dry_run,omitempty"`
}

// GCResponse is the gc outcome; a refusal is a non-2xx ErrorResponse.
type GCResponse = ops.GCResult

// ErrorResponse is the body of every non-2xx reply.
type ErrorResponse struct {
	Error ops.Error `json:"error"`
}

// HTTPStatus maps a refusal reason to the status the server replies with.
func HTTPStatus(r safesend.Reason) int {
	switch r {
	case safesend.ReasonInvalid:
		return http.StatusBadRequest
	case safesend.ReasonForbidden:
		return http.StatusForbidden
	case safesend.ReasonNotFound:
		return http.StatusNotFound
	case safesend.ReasonRateLimited:
		return http.StatusTooManyRequests
	case safesend.ReasonNotLocal:
		return http.StatusMisdirectedRequest
	case safesend.ReasonUnavailable:
		return http.StatusServiceUnavailable
	case safesend.ReasonUnsupported:
		return http.StatusNotImplemented
	default:
		return http.StatusInternalServerError
	}
}
