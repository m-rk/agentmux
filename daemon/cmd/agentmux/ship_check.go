package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/collab"
	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/ops"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/selfupdate"
)

// Before `sessions ship` publishes a commit to a host it asks that host to
// dry-run the update (AMUX-91) and waits: it publishes only on a pass. A
// failed or unanswered check publishes nothing, tells the shipper, and opens
// an ask for the operator. -skip-check REASON publishes without it, for
// emergencies and for a host whose gateway predates the check.

// Ship check outcomes, as the reason of a refused ship.
const (
	shipCheckFailed      = "check_failed"
	shipCheckTimeout     = "check_timeout"
	shipCheckUnavailable = "check_unavailable"
)

const (
	defaultShipCheckTimeout = 20 * time.Minute
	defaultShipCheckPoll    = 15 * time.Second
)

// shipCheckFunc requests or polls the check of commits on one host.
type shipCheckFunc func(ctx context.Context, commits map[string]string) (gatewayapi.SelfUpdateCheckResponse, error)

// shipCheckOutcome is how a check ended.
type shipCheckOutcome struct {
	Passed bool                                        `json:"passed"`
	Reason string                                      `json:"reason,omitempty"`
	Detail string                                      `json:"detail,omitempty"`
	Checks map[string]gatewayapi.SelfUpdateCheckResult `json:"checks,omitempty"`
}

// shipOptions are the ship command's check settings.
type shipOptions struct {
	SkipReason string
	Timeout    time.Duration
	Poll       time.Duration
	Progress   func(string) // optional: a line per change of state
}

// shipReport is what a ship did.
type shipReport struct {
	Shipped      map[string]string `json:"shipped"`
	Check        *shipCheckOutcome `json:"check,omitempty"`
	CheckSkipped string            `json:"check_skipped,omitempty"`
}

// shipCheckRefusal is a ship the check stopped; the outcome travels with it.
type shipCheckRefusal struct {
	Outcome shipCheckOutcome
}

func (r *shipCheckRefusal) Error() string {
	return r.Outcome.Reason + ": " + r.Outcome.Detail
}

// postShipCheckAskFn opens the operator's ask for a blocked ship; swapped
// in tests.
var postShipCheckAskFn = postShipCheckAsk

// shipWithCheck checks commits on host, then publishes them. Nothing to
// publish means nothing to check. A skip needs a reason.
func shipWithCheck(ctx context.Context, host string, commits map[string]string, opt shipOptions, check shipCheckFunc, publish func(context.Context) (map[string]string, error)) (shipReport, error) {
	var report shipReport
	switch {
	case len(commits) == 0:
	case opt.SkipReason != "":
		report.CheckSkipped = opt.SkipReason
		if opt.Progress != nil {
			opt.Progress(fmt.Sprintf("check skipped on %s: %s", host, opt.SkipReason))
		}
	default:
		outcome := waitShipCheck(ctx, check, commits, opt)
		report.Check = &outcome
		if !outcome.Passed {
			if outcome.Reason != shipCheckUnavailable {
				if _, err := postShipCheckAskFn(host, commits, outcome); err != nil && opt.Progress != nil {
					opt.Progress(fmt.Sprintf("could not alert the operator: %v", err))
				}
			}
			return report, &shipCheckRefusal{Outcome: outcome}
		}
	}
	gate, err := publish(ctx)
	if err != nil {
		return report, err
	}
	report.Shipped = gate
	return report, nil
}

// waitShipCheck asks for the check and polls it until every repo passed,
// any failed, or opt.Timeout ran out. A host that refuses the first request
// cannot check at all; a later error is retried until the timeout.
func waitShipCheck(ctx context.Context, check shipCheckFunc, commits map[string]string, opt shipOptions) shipCheckOutcome {
	if opt.Timeout <= 0 {
		opt.Timeout = defaultShipCheckTimeout
	}
	if opt.Poll <= 0 {
		opt.Poll = defaultShipCheckPoll
	}
	deadline := time.Now().Add(opt.Timeout)
	var last map[string]gatewayapi.SelfUpdateCheckResult
	var lastErr error
	seen := map[string]string{}
	for first := true; ; first = false {
		res, err := check(ctx, commits)
		if err != nil {
			if first {
				e := ops.AsError(err)
				return shipCheckOutcome{Reason: shipCheckUnavailable, Detail: fmt.Sprintf("the host cannot check an update (%s: %s); publish without it with -skip-check REASON", e.Reason, e.Detail)}
			}
			lastErr = err
		} else {
			lastErr, last = nil, res.Checks
			if opt.Progress != nil {
				for _, repo := range sortedRepos(commits) {
					if r := res.Checks[repo]; seen[repo] != r.State {
						seen[repo] = r.State
						opt.Progress(fmt.Sprintf("check %s@%s: %s", repo, shortSHA(commits[repo]), r.State))
					}
				}
			}
			if out, done := judgeShipCheck(commits, res.Checks); done {
				return out
			}
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			break
		}
		if wait > opt.Poll {
			wait = opt.Poll
		}
		select {
		case <-ctx.Done():
			deadline = time.Now()
		case <-time.After(wait):
		}
	}
	detail := fmt.Sprintf("no result within %s", opt.Timeout)
	if waiting := unfinishedRepos(commits, last); len(waiting) > 0 {
		detail += ": still " + strings.Join(waiting, ", ")
	}
	if lastErr != nil {
		detail += fmt.Sprintf(" (last poll: %v)", lastErr)
	}
	return shipCheckOutcome{Reason: shipCheckTimeout, Detail: detail, Checks: last}
}

// judgeShipCheck decides a poll: any failure ends it, all passes end it,
// anything else (requested, running, a result for another sha) waits.
func judgeShipCheck(commits map[string]string, checks map[string]gatewayapi.SelfUpdateCheckResult) (shipCheckOutcome, bool) {
	var failed []string
	passed := 0
	for _, repo := range sortedRepos(commits) {
		r, ok := checks[repo]
		if !ok || r.SHA != commits[repo] {
			continue
		}
		switch r.State {
		case selfupdate.CheckFail:
			failed = append(failed, fmt.Sprintf("%s@%s: %s", repo, shortSHA(r.SHA), r.Detail))
		case selfupdate.CheckPass:
			passed++
		}
	}
	if len(failed) > 0 {
		return shipCheckOutcome{Reason: shipCheckFailed, Detail: strings.Join(failed, "; "), Checks: checks}, true
	}
	if passed == len(commits) {
		return shipCheckOutcome{Passed: true, Checks: checks}, true
	}
	return shipCheckOutcome{}, false
}

func unfinishedRepos(commits map[string]string, checks map[string]gatewayapi.SelfUpdateCheckResult) []string {
	var out []string
	for _, repo := range sortedRepos(commits) {
		r, ok := checks[repo]
		state := "unanswered"
		if ok && r.SHA == commits[repo] {
			state = r.State
		}
		if state != selfupdate.CheckPass && state != selfupdate.CheckFail {
			out = append(out, repo+" "+state)
		}
	}
	return out
}

func sortedRepos(commits map[string]string) []string {
	out := make([]string, 0, len(commits))
	for repo := range commits {
		out = append(out, repo)
	}
	sort.Strings(out)
	return out
}

// shipCheckLines renders a check for the shipper, one line per repo.
func shipCheckLines(host string, commits map[string]string, outcome shipCheckOutcome) []string {
	var out []string
	for _, repo := range sortedRepos(commits) {
		r, ok := outcome.Checks[repo]
		switch {
		case !ok || r.SHA != commits[repo]:
			out = append(out, fmt.Sprintf("check on %s: %s@%s unanswered", host, repo, shortSHA(commits[repo])))
		case len(r.Warnings) > 0:
			out = append(out, fmt.Sprintf("check on %s: %s@%s %s, warnings: %s", host, repo, shortSHA(r.SHA), r.State, strings.Join(r.Warnings, "; ")))
		case r.Detail != "":
			out = append(out, fmt.Sprintf("check on %s: %s@%s %s: %s", host, repo, shortSHA(r.SHA), r.State, r.Detail))
		default:
			out = append(out, fmt.Sprintf("check on %s: %s@%s %s", host, repo, shortSHA(r.SHA), r.State))
		}
	}
	return out
}

// postShipCheckAsk tells the operator a ship was blocked, through the same
// asks forum as the repeated self-update failure alert (AMUX-88).
func postShipCheckAsk(host string, commits map[string]string, outcome shipCheckOutcome) (string, error) {
	client, err := asksClient()
	if err != nil {
		return "", err
	}
	what := "failed"
	if outcome.Reason == shipCheckTimeout {
		what = "got no answer"
	}
	var shas []string
	for _, repo := range sortedRepos(commits) {
		shas = append(shas, repo+"@"+commits[repo])
	}
	body := fmt.Sprintf("Host: %s\nCommits: %s\nResult: %s\nDetail: %s\nNothing was published. Ship again once fixed, or with -skip-check REASON.",
		host, strings.Join(shas, " "), outcome.Reason, outcome.Detail)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	thread, _, err := client.PostAsk(ctx, "Ship to "+host+" blocked: update check "+what, body, nil, collab.AskOptions{})
	if thread != "" {
		return thread, nil
	}
	return "", err
}

// asShipError maps a ship failure to the reason and detail it prints.
func asShipError(err error) (string, string) {
	if r, ok := err.(*shipCheckRefusal); ok {
		return r.Outcome.Reason, r.Outcome.Detail
	}
	e := ops.AsError(err)
	if e.Reason == "" {
		return string(safesend.ReasonFailed), err.Error()
	}
	return string(e.Reason), e.Detail
}
