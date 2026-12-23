// Package gatewayclient calls another host's gateway (internal/gateway) over
// the wire contract in internal/gatewayapi. Errors come back as *ops.Error so
// callers treat a remote refusal like a local one. See docs/design/gateway.md
// (phase 4).
package gatewayclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/ops"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

const (
	// QueryTimeout bounds list, status, threads and read; amp reads can be
	// slow.
	QueryTimeout = 60 * time.Second
	// CreateTimeout bounds create: a fetch, a worktree checkout and the
	// instance provisioning.
	CreateTimeout = 3 * time.Minute
	// SendMargin is added to a send's wait+confirm for the round trip and the
	// server's own checks.
	SendMargin = 90 * time.Second
	// MaxResponseBytes caps what is read from a gateway reply.
	MaxResponseBytes = 16 << 20
	// DialTimeout bounds connecting to a gateway. A host that is off the
	// tailnet otherwise holds a caller for the OS's own connect timeout
	// (about 30s) before it fails.
	DialTimeout = 3 * time.Second
)

// DialLimitedHTTP returns an HTTP client whose connects give up after
// DialTimeout. The request itself is still bounded by the caller's context.
func DialLimitedHTTP() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = (&net.Dialer{Timeout: DialTimeout, KeepAlive: 30 * time.Second}).DialContext
	return &http.Client{Transport: t}
}

// Client talks to one host's gateway.
type Client struct {
	BaseURL string       // e.g. http://100.x.y.z:4288
	HTTP    *http.Client // nil means a client with no timeout of its own
	// Host names the gateway's host in error details.
	Host string
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{}
}

func (c *Client) where() string {
	if c.Host != "" {
		return fmt.Sprintf("gateway for host %q (%s)", c.Host, c.BaseURL)
	}
	return fmt.Sprintf("gateway %s", c.BaseURL)
}

// NotRunningError means the host refused the connection: it is up, but
// nothing is listening on its gateway's port. The caller cannot tell why the
// gateway stopped, so the message gives no cause. It unwraps to the
// *ops.Error that callers print.
type NotRunningError struct{ refusal *ops.Error }

func (e *NotRunningError) Error() string { return e.refusal.Error() }
func (e *NotRunningError) Unwrap() error { return e.refusal }

// Detail is the message without the reason. It has no URL when the client
// names its host.
func (e *NotRunningError) Detail() string { return e.refusal.Detail }

func (c *Client) notRunning() error {
	host := fmt.Sprintf("host %q", c.Host)
	if c.Host == "" {
		host = "the host at " + c.BaseURL
	}
	return &NotRunningError{refusal: &ops.Error{Reason: safesend.ReasonFailed,
		Detail: host + " is up, but its gateway isn't running (connection refused)"}}
}

// refused reports whether the gateway's own address refused the connection.
// A refusal from an HTTP proxy or a DNS server says nothing about the host.
func refused(err error) bool {
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" {
		return false
	}
	var dns *net.DNSError
	return !errors.As(op.Err, &dns) && errors.Is(op.Err, syscall.ECONNREFUSED)
}

// List returns the sessions the caller may see on the host.
func (c *Client) List(ctx context.Context) (gatewayapi.ListResponse, error) {
	var out gatewayapi.ListResponse
	err := c.call(ctx, gatewayapi.OpList, QueryTimeout, gatewayapi.ListRequest{}, &out)
	return out, err
}

func (c *Client) Status(ctx context.Context, req gatewayapi.StatusRequest) (gatewayapi.StatusResponse, error) {
	var out gatewayapi.StatusResponse
	err := c.call(ctx, gatewayapi.OpStatus, QueryTimeout, req, &out)
	return out, err
}

func (c *Client) Threads(ctx context.Context, req gatewayapi.ThreadsRequest) (gatewayapi.ThreadsResponse, error) {
	var out gatewayapi.ThreadsResponse
	err := c.call(ctx, gatewayapi.OpThreads, QueryTimeout, req, &out)
	return out, err
}

func (c *Client) Read(ctx context.Context, req gatewayapi.ReadRequest) (gatewayapi.ReadResponse, error) {
	var out gatewayapi.ReadResponse
	err := c.call(ctx, gatewayapi.OpRead, QueryTimeout, req, &out)
	return out, err
}

// Create starts a task session on the host and returns without waiting for
// it to be ready.
func (c *Client) Create(ctx context.Context, req gatewayapi.CreateRequest) (gatewayapi.CreateResponse, error) {
	var out gatewayapi.CreateResponse
	err := c.call(ctx, gatewayapi.OpCreate, CreateTimeout, req, &out)
	return out, err
}

func (c *Client) AddRunner(ctx context.Context, req gatewayapi.TemplateAddRequest) (gatewayapi.TemplateAddResponse, error) {
	var out gatewayapi.TemplateAddResponse
	err := c.call(ctx, gatewayapi.OpTemplateAdd, CreateTimeout, req, &out)
	return out, err
}

// RunTimeout bounds a run: the server's own runTimeout plus the round trip.
const RunTimeout = 4 * time.Minute

// Run starts (or continues) an amp thread on the host.
func (c *Client) Run(ctx context.Context, req gatewayapi.RunRequest) (gatewayapi.RunResponse, error) {
	var out gatewayapi.RunResponse
	err := c.call(ctx, gatewayapi.OpRun, RunTimeout, req, &out)
	return out, err
}

// StopTimeout bounds a stop: the run gets two grace periods to exit.
const StopTimeout = 2 * time.Minute

// Stop cancels the active run of one instance on the host.
func (c *Client) Stop(ctx context.Context, req gatewayapi.StopRequest) (gatewayapi.StopResponse, error) {
	var out gatewayapi.StopResponse
	err := c.call(ctx, gatewayapi.OpStop, StopTimeout, req, &out)
	return out, err
}

// Retire ends one finished task session on the host.
func (c *Client) Retire(ctx context.Context, req gatewayapi.RetireRequest) (gatewayapi.RetireResponse, error) {
	var out gatewayapi.RetireResponse
	err := c.call(ctx, gatewayapi.OpRetire, QueryTimeout, req, &out)
	return out, err
}

// GC deletes the leftovers of retired sessions older than the host retention.
func (c *Client) GC(ctx context.Context, req gatewayapi.GCRequest) (gatewayapi.GCResponse, error) {
	var out gatewayapi.GCResponse
	err := c.call(ctx, gatewayapi.OpGC, QueryTimeout, req, &out)
	return out, err
}

// Send delivers a message. Like ops.Env.Send it never returns an error: a
// refusal, a transport failure or a bad reply all come back as a SendResult
// with OK false.
func (c *Client) Send(ctx context.Context, req gatewayapi.SendRequest) gatewayapi.SendResponse {
	timeout := time.Duration(req.WaitSeconds+req.ConfirmSeconds)*time.Second + SendMargin
	var out gatewayapi.SendResponse
	if err := c.call(ctx, gatewayapi.OpSend, timeout, req, &out); err != nil {
		e := ops.AsError(err)
		return gatewayapi.SendResponse{
			Address: req.Address, Reason: e.Reason, Retryable: e.Reason.Retryable(),
			Detail: e.Detail, StuckSHA256: e.StuckSHA256, Correlation: req.Correlation,
		}
	}
	return out
}

// call POSTs in as JSON to the op's path and decodes a 2xx reply into out.
func (c *Client) call(ctx context.Context, op string, timeout time.Duration, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return ops.Refuse(safesend.ReasonFailed, "encoding %s request: %v", op, err)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	url := strings.TrimRight(c.BaseURL, "/") + gatewayapi.Path(op)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return ops.Refuse(safesend.ReasonFailed, "%s: %v", c.where(), err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.httpClient().Do(httpReq)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return ops.Refuse(safesend.ReasonFailed, "%s: %s timed out after %s", c.where(), op, timeout)
		}
		if refused(err) {
			return c.notRunning()
		}
		return ops.Refuse(safesend.ReasonFailed, "%s unreachable: %v", c.where(), err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return ops.Refuse(safesend.ReasonFailed, "%s: reading %s reply: %v", c.where(), op, err)
	}
	if len(data) > MaxResponseBytes {
		return ops.Refuse(safesend.ReasonFailed, "%s: %s reply is over %d bytes", c.where(), op, MaxResponseBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var er gatewayapi.ErrorResponse
		if json.Unmarshal(data, &er) == nil && er.Error.Reason != "" {
			e := er.Error
			return &e
		}
		return ops.Refuse(safesend.ReasonFailed, "%s: %s returned HTTP %d with no error body", c.where(), op, resp.StatusCode)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return ops.Refuse(safesend.ReasonFailed, "%s: bad %s reply: %v", c.where(), op, err)
	}
	return nil
}
