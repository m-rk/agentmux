package ops

import (
	"fmt"
	"os"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/address"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
)

// auditAttempt describes one send or run attempt for the audit log. The
// text itself is never kept: only its size and SHA-256.
type auditAttempt struct {
	path              string // "" means the caller's own log
	principal, via    string
	from, correlation string
	address, thread   string
	bytes             int
	sha256            string
}

// auditLog maps a home to its send audit log; tests point it at a
// temporary directory so they never write to the real one.
var auditLog = safesend.AuditPath

// auditPathFor is the log an attempt on addr belongs in: the instance's run
// user's, or "" (the caller's own) when the instance can't be found.
func auditPathFor(addr address.Address) string {
	src, _, err := Source(addr)
	if err != nil {
		return ""
	}
	return auditLog(src.Home)
}

// write appends the attempt's outcome. A log that can't be written only
// warns: the attempt has already happened.
func (a auditAttempt) write(outcome, detail string) {
	path := a.path
	if path == "" {
		path = auditLog(runas.CurrentUserHome())
	}
	if err := safesend.Append(path, safesend.AuditEntry{
		Time: time.Now().UTC(), Principal: clip(a.principal), Via: clip(a.via), From: clip(a.from),
		Address: clip(a.address), Thread: clip(a.thread), Correlation: clip(a.correlation),
		Bytes: a.bytes, SHA256: a.sha256, Outcome: outcome, Detail: detail,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "warning: writing audit log: %v\n", err)
	}
}

// refusalOutcome is the outcome and detail logged for a failed attempt.
func refusalOutcome(err error) (string, string) {
	r := AsError(err)
	return string(r.Reason), r.Detail
}

// clip bounds a caller-given field: a refused attempt is logged with what
// the caller sent, which hasn't been validated.
func clip(s string) string {
	const max = 256
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
