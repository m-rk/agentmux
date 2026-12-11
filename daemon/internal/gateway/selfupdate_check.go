package gateway

import (
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/ops"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/selfupdate"
)

// CheckBackend is implemented by a Backend that can dry-run an update to a
// candidate commit (AMUX-91). Optional: a backend without it refuses the op.
type CheckBackend interface {
	SelfUpdateCheck(ctx context.Context, commits map[string]string) (map[string]gatewayapi.SelfUpdateCheckResult, error)
}

// selfUpdateCheckOp serves OpSelfUpdateCheck. Host-wide like the other
// self-update ops; a grant naming either selfupdate-check or ship-publish
// allows it, so a hub that may publish may also check first without a
// policy change.
func (s *Server) selfUpdateCheckOp(w http.ResponseWriter, r *http.Request, a *access, id Identity, body io.Reader) {
	if !s.other.allow(a.principal) {
		s.rateLimited(w, a, s.other.limit)
		return
	}
	a.target = "-"
	if !opAllowed(id.Grants, gatewayapi.OpSelfUpdateCheck) && !opAllowed(id.Grants, gatewayapi.OpShipPublish) {
		s.refuse(w, a, http.StatusForbidden, safesend.ReasonForbidden, gatewayapi.OpSelfUpdateCheck+" is not permitted")
		return
	}
	var req gatewayapi.SelfUpdateCheckRequest
	if !s.decode(w, a, body, &req, false) {
		return
	}
	cb, ok := s.backend.(CheckBackend)
	if !ok {
		s.refuse(w, a, http.StatusNotImplemented, safesend.ReasonUnsupported, "this host cannot check an update")
		return
	}
	out, err := cb.SelfUpdateCheck(r.Context(), req.Commits)
	if err != nil {
		e := ops.AsError(err)
		s.refuse(w, a, gatewayapi.HTTPStatus(e.Reason), e.Reason, e.Detail)
		return
	}
	s.reply(w, a, http.StatusOK, gatewayapi.SelfUpdateCheckResponse{Host: s.backend.Host(), Checks: out})
}

// SelfUpdateCheck reports the check per repo for commits, requesting any
// that has not been asked for (or went stale), and then calls start so the
// updater picks the request up now rather than at its next run. A finished
// check is reported as is: asking again for the same commit only polls it.
func SelfUpdateCheck(home string, commits map[string]string, now time.Time, start func()) (map[string]gatewayapi.SelfUpdateCheckResult, error) {
	if home == "" {
		return nil, ops.Refuse(safesend.ReasonFailed, "cannot locate the updater state dir")
	}
	if len(commits) == 0 {
		return nil, ops.Refuse(safesend.ReasonInvalid, "name at least one repo and commit to check")
	}
	for repo, sha := range commits {
		if !selfupdate.KnownRepo(repo) || !selfupdate.ValidSHA(sha) {
			return nil, ops.Refuse(safesend.ReasonInvalid, "want a known repo and a 40-hex sha, got %q@%q", repo, sha)
		}
	}
	out := map[string]gatewayapi.SelfUpdateCheckResult{}
	waiting := false
	for repo, sha := range commits {
		c, found, err := selfupdate.LoadCheck(home, repo, sha)
		if err != nil {
			return nil, ops.Refuse(safesend.ReasonFailed, "reading the check for %s: %v", repo, err)
		}
		if !found || c.Stale(now) {
			c = selfupdate.Check{Repo: repo, SHA: sha, State: selfupdate.CheckRequested, Requested: now.UTC()}
			if err := selfupdate.SaveCheck(home, c); err != nil {
				return nil, ops.Refuse(safesend.ReasonFailed, "requesting the check for %s: %v", repo, err)
			}
		}
		if c.State == selfupdate.CheckRequested {
			waiting = true
		}
		out[repo] = gatewayapi.SelfUpdateCheckResult{SHA: sha, State: c.State, Detail: c.Detail, Warnings: c.Warnings}
	}
	if waiting && start != nil {
		start()
	}
	return out, nil
}

// SelfUpdateCheck requests or polls checks in this host's updater state.
func (LocalBackend) SelfUpdateCheck(_ context.Context, commits map[string]string) (map[string]gatewayapi.SelfUpdateCheckResult, error) {
	return SelfUpdateCheck(selfUpdateHome(), commits, time.Now(), StartSelfUpdateJob)
}

// StartSelfUpdateJob asks launchd to run the pull updater now. Without -k
// it leaves a run already in progress alone; that run, or the next one,
// picks the request up. Best effort, and macOS only: elsewhere there is no
// updater job.
func StartSelfUpdateJob() {
	if runtime.GOOS != "darwin" {
		return
	}
	target := "gui/" + strconv.Itoa(os.Getuid()) + "/" + selfupdate.JobLabel
	_ = exec.Command("launchctl", "kickstart", target).Run()
}
