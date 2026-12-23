package discover

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"

	"github.com/m-rk/agentmux/daemon/internal/catalogue"
	"github.com/m-rk/agentmux/daemon/internal/probe"
)

// AmpChecker finds which connected provider serves an Amp model with
// `amp config model-providers check-access`: one tiny inference, billed
// to that provider (or a few Amp credits when none serves it). The check
// needs a thread to attach to, so one empty private thread is made on the
// first check and archived by Close; an empty thread has no turn, so it
// sends no phone notification. Only the connection type and the ok flag
// are read from the check's output, which also carries account details.
type AmpChecker struct {
	// Output runs amp with args and returns stdout.
	Output func(ctx context.Context, args ...string) ([]byte, error)
	mu     sync.Mutex
	thread string
}

var ampThreadID = regexp.MustCompile(`T-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// Check is ModelEnv.AmpCheck.
func (c *AmpChecker) Check(ctx context.Context, t probe.Target) (string, *probe.Failure) {
	model := t.Model
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.thread == "" {
		out, err := c.Output(ctx, "threads", "new", "--visibility", "private")
		id := ampThreadID.FindString(string(out))
		if err != nil || id == "" {
			return "", &probe.Failure{Kind: catalogue.ErrKindOther, Words: "could not make a thread for the check"}
		}
		c.thread = id
	}
	out, err := c.Output(ctx, "config", "model-providers", "check-access", "--provider-model", model, "--thread", c.thread)
	var r struct {
		OK           bool `json:"ok"`
		ModelRouting struct {
			ConnectionType string `json:"connectionType"`
		} `json:"modelRouting"`
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(out, &r) != nil {
		if err != nil {
			return "", &probe.Failure{Kind: catalogue.ErrKindOther, Words: "the check failed"}
		}
		return "", &probe.Failure{Kind: catalogue.ErrKindOther, Words: "the check's answer was unreadable"}
	}
	conn := r.ModelRouting.ConnectionType
	if !r.OK || err != nil {
		msg := checkErrorMessage(r.Error, r.Message)
		f := probe.Classify(msg)
		if f == nil {
			f = &probe.Failure{Kind: catalogue.ErrKindOther}
		}
		f.Words = "the check did not pass"
		if why := CleanReason(msg); why != "" {
			f.Words = why
		}
		return conn, f
	}
	return conn, nil
}

// checkErrorMessage is the provider's message from a check's error: an
// object with a message (the provider's own words), or a plain string.
// The rest of the object (connection ids, names) is never read.
func checkErrorMessage(raw json.RawMessage, message string) string {
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.Message != "" {
		return obj.Message
	}
	var str string
	if json.Unmarshal(raw, &str) == nil && str != "" {
		return str
	}
	return message
}

var (
	reasonURL    = regexp.MustCompile(`(?i)\bhttps?://\S+`)
	reasonEmail  = regexp.MustCompile(`[\w.+-]+@[\w-]+(\.[\w-]+)+`)
	reasonID     = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b|\b[A-Za-z0-9_-]{32,}\b`)
	reasonSee    = regexp.MustCompile(`(?i)\s*see [^.]*$`)
	reasonStatus = regexp.MustCompile(`^\d{3}\s+`)
	reasonSpace  = regexp.MustCompile(`\s+`)
)

// CleanReason keeps a provider's reason for a failed check (such as "not
// included" or "deprecated, use another") and drops what could identify
// the account: links, email addresses and long ids. It is short enough
// for one line.
func CleanReason(s string) string {
	s = reasonURL.ReplaceAllString(s, "")
	s = reasonEmail.ReplaceAllString(s, "")
	s = reasonID.ReplaceAllString(s, "")
	s = reasonSpace.ReplaceAllString(strings.TrimSpace(s), " ")
	s = reasonSee.ReplaceAllString(s, "")
	s = reasonStatus.ReplaceAllString(s, "")
	s = strings.TrimRight(strings.TrimSpace(s), " .,:;")
	if len(s) > 160 {
		s = strings.TrimSpace(s[:157]) + "..."
	}
	return s
}

// Close archives the check thread, if one was made.
func (c *AmpChecker) Close(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.thread != "" {
		_ = probe.ArchiveAmpThread(ctx, c.thread)
		c.thread = ""
	}
}
