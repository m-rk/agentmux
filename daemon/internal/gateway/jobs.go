package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

const (
	maxJobNextBody   = 4 << 10
	maxJobReportBody = 128 << 10
	maxJobReply      = 64 << 10
	maxJobDetail     = 500
	jobTimeout       = 10 * time.Second
	// maxJobCommands bounds how many job commands run at once.
	maxJobCommands = 2
)

// DefaultJobLimit is the job operations' own limit, so a machine asking for
// jobs never uses up another operation's allowance.
var DefaultJobLimit = Limit{PerMinute: 60, Burst: 10}

// JobSettings turn the job operations on, for one machine.
type JobSettings struct {
	Machine struct {
		Name   string `yaml:"name"`    // its tailnet machine name, lower case
		NodeID string `yaml:"node_id"` // its stable node ID, which a rename keeps
	} `yaml:"machine"`
	// Command is run as is, without a shell. The first word is an absolute path.
	Command []string `yaml:"command"`
}

var jobMachineName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// DefaultJobSettingsPath is ~/.config/agentmux/gateway-jobs.yaml.
func DefaultJobSettingsPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "agentmux", "gateway-jobs.yaml")
}

// LoadJobSettings reads the settings at path. No path or no file is nil
// settings: the job operations are off. Settings that are incomplete, have an
// unknown field, or could be changed by another user are an error.
func LoadJobSettings(path string) (*JobSettings, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%s names a command to run, so only its owner may be able to write it (chmod 600)", path)
	}
	var js JobSettings
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&js); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	switch {
	case !jobMachineName.MatchString(js.Machine.Name):
		return nil, fmt.Errorf("%s: machine.name must be a lower-case machine name", path)
	case js.Machine.NodeID == "":
		return nil, fmt.Errorf("%s: machine.node_id is missing", path)
	case len(js.Command) == 0 || !filepath.IsAbs(js.Command[0]):
		return nil, fmt.Errorf("%s: command must be a list that starts with an absolute path", path)
	}
	return &js, nil
}

// commandOps is a pair of operations handed to one command: what they are
// called, where their settings are, and limits no other operation shares.
type commandOps struct {
	one, many string // "job", "jobs"
	settings  string
	limiter   *limiter
	slots     chan struct{}
	timeout   time.Duration
	contract  int
	maxBody   int64
	maxReply  int
}

func (s *Server) jobOps(op string) commandOps {
	c := commandOps{
		one: "job", many: "jobs", settings: s.jobSettings, limiter: s.jobs, slots: s.jobSlots,
		timeout: s.jobTimeout, contract: gatewayapi.JobContract, maxBody: maxJobNextBody, maxReply: maxJobReply,
	}
	if op == gatewayapi.OpJobReport {
		c.maxBody = maxJobReportBody
	}
	return c
}

// commandOp serves the operations in c. The caller needs a grant naming the op
// and must be the machine in the settings, by name and by node ID. Its body is
// handed to the command unread. The settings are read on every request, so
// turning this on or off needs no restart.
//
// A caller drops a report on some refusals, so anything that may come right by
// itself is "unavailable" (503): keep it and try again.
func (s *Server) commandOp(w http.ResponseWriter, r *http.Request, a *access, id Identity, op string, c commandOps) {
	unavailable := func(detail string) {
		s.refuse(w, a, http.StatusServiceUnavailable, safesend.ReasonUnavailable, detail)
	}
	if !c.limiter.allow(a.principal) {
		s.rateLimited(w, a, c.limiter.limit)
		return
	}
	if !opAllowed(id.Grants, op) {
		s.refuse(w, a, http.StatusForbidden, safesend.ReasonForbidden, op+" is not permitted")
		return
	}
	js, err := LoadJobSettings(c.settings)
	if err != nil {
		s.logger.Printf("gateway: %s settings: %v", c.one, err)
		unavailable("the " + c.one + " settings on this host can't be used")
		return
	}
	if js == nil {
		unavailable(c.many + " are not turned on")
		return
	}
	if a.principal != js.Machine.Name || id.NodeID != js.Machine.NodeID {
		s.refuse(w, a, http.StatusForbidden, safesend.ReasonForbidden, "caller is not the machine "+c.many+" are set up for")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, c.maxBody))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		s.refuse(w, a, http.StatusRequestEntityTooLarge, safesend.ReasonInvalid, fmt.Sprintf("request body is over %d bytes", c.maxBody))
		return
	}
	if err != nil {
		unavailable("the request body did not arrive whole")
		return
	}
	if !isJSONObject(body) {
		s.refuse(w, a, http.StatusBadRequest, safesend.ReasonInvalid, "request body must be one JSON object")
		return
	}

	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	default:
		unavailable("too many " + c.one + " requests at once")
		return
	}
	// A caller that hangs up doesn't cut the command off halfway.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), c.timeout)
	defer cancel()
	res, err := runJobCommand(ctx, js, op, body, c.contract, c.maxReply)
	if err != nil {
		s.logger.Printf("gateway: %s command: %v", op, err)
		unavailable("the " + c.one + " command gave no usable answer")
		return
	}
	if res.Status == "refused" {
		reason := safesend.Reason(res.Reason)
		detail := res.Detail
		if len(detail) > maxJobDetail {
			detail = strings.ToValidUTF8(detail[:maxJobDetail], "")
		}
		s.refuse(w, a, gatewayapi.HTTPStatus(reason), reason, detail)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(append(res.Reply, '\n')); err != nil {
		s.logger.Printf("gateway: writing reply: %v", err)
	}
}

func isJSONObject(b []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(b, " \t\r\n"), []byte("{")) && json.Valid(b)
}

type jobCommandRequest struct {
	Contract int                   `json:"contract"`
	Request  string                `json:"request"`
	Machine  gatewayapi.JobMachine `json:"machine"`
	Body     json.RawMessage       `json:"body"`
}

type jobCommandResponse struct {
	Status string          `json:"status"` // ok or refused
	Reply  json.RawMessage `json:"reply"`
	Reason string          `json:"reason"` // invalid or forbidden
	Detail string          `json:"detail"`
}

// runJobCommand runs the settings' command with the request on stdin. Nothing
// from the request is in its arguments. An error is any answer but a well
// formed ok or refused, and never quotes what the command printed.
func runJobCommand(ctx context.Context, js *JobSettings, op string, body []byte, contract, maxReply int) (jobCommandResponse, error) {
	var none jobCommandResponse
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(jobCommandRequest{
		Contract: contract, Request: op,
		Machine: gatewayapi.JobMachine{Name: js.Machine.Name, NodeID: js.Machine.NodeID},
		Body:    body,
	}); err != nil {
		return none, err
	}
	out := &cappedBuffer{limit: maxReply}
	cmd := exec.CommandContext(ctx, js.Command[0], js.Command[1:]...)
	cmd.Stdin, cmd.Stdout = &in, out
	// Its own process group, so a timeout also stops what it started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	switch {
	case out.over:
		return none, fmt.Errorf("answer is over %d bytes", maxReply)
	case ctx.Err() != nil:
		return none, errors.New("no answer in time")
	case err != nil:
		return none, err
	}
	var res jobCommandResponse
	if json.Unmarshal(out.buf.Bytes(), &res) != nil {
		return none, errors.New("answer is not one JSON object")
	}
	switch {
	case res.Status == "ok" && isJSONObject(res.Reply):
	case res.Status == "refused" && (res.Reason == string(safesend.ReasonInvalid) || res.Reason == string(safesend.ReasonForbidden)):
	default:
		return none, errors.New("answer has no known status, reply or reason")
	}
	return res, nil
}

// cappedBuffer fails the write that would take it over limit.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.buf.Len()+len(p) > c.limit {
		c.over = true
		return 0, errors.New("over the limit")
	}
	return c.buf.Write(p)
}
