package discover

import (
	"context"
	"encoding/json"
	"regexp"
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
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(out, &r) != nil {
		if err != nil {
			return "", &probe.Failure{Kind: catalogue.ErrKindOther, Words: "the check failed"}
		}
		return "", &probe.Failure{Kind: catalogue.ErrKindOther, Words: "the check's answer was unreadable"}
	}
	if !r.OK || err != nil {
		f := probe.Classify(r.Error + " " + r.Message)
		if f == nil {
			f = &probe.Failure{Kind: catalogue.ErrKindOther}
		}
		f.Words = "the check did not pass"
		return "", f
	}
	return r.ModelRouting.ConnectionType, nil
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
