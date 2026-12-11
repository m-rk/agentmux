package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
	"github.com/m-rk/agentmux/daemon/internal/ops"
	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/selfupdate"
)

const shipSHA = "2fe1a235a6f68f54bafcdcf2479e85c97b47a32e"

// shipFixture records what a ship did: every check poll, the publish, and
// the operator alert.
type shipFixture struct {
	polls     int
	published bool
	alerts    []shipCheckOutcome
	events    []string
}

func (f *shipFixture) publish(context.Context) (map[string]string, error) {
	f.published = true
	f.events = append(f.events, "publish")
	return map[string]string{"agentmux": shipSHA}, nil
}

// checker answers polls in turn, repeating the last answer.
func (f *shipFixture) checker(answers ...func() (gatewayapi.SelfUpdateCheckResponse, error)) shipCheckFunc {
	return func(_ context.Context, commits map[string]string) (gatewayapi.SelfUpdateCheckResponse, error) {
		i := f.polls
		if i >= len(answers) {
			i = len(answers) - 1
		}
		f.polls++
		f.events = append(f.events, "check")
		return answers[i]()
	}
}

func state(s, detail string) func() (gatewayapi.SelfUpdateCheckResponse, error) {
	return func() (gatewayapi.SelfUpdateCheckResponse, error) {
		return gatewayapi.SelfUpdateCheckResponse{Host: "mac", Checks: map[string]gatewayapi.SelfUpdateCheckResult{
			"agentmux": {SHA: shipSHA, State: s, Detail: detail},
		}}, nil
	}
}

func newShipFixture(t *testing.T) *shipFixture {
	f := &shipFixture{}
	prev := postShipCheckAskFn
	postShipCheckAskFn = func(host string, commits map[string]string, outcome shipCheckOutcome) (string, error) {
		f.alerts = append(f.alerts, outcome)
		return "thread", nil
	}
	t.Cleanup(func() { postShipCheckAskFn = prev })
	return f
}

var shipCommits = map[string]string{"agentmux": shipSHA}

func fastShip() shipOptions { return shipOptions{Timeout: time.Second, Poll: time.Millisecond} }

func TestShipPublishesOnlyAfterTheCheckPasses(t *testing.T) {
	f := newShipFixture(t)
	check := f.checker(state(selfupdate.CheckRequested, ""), state(selfupdate.CheckRunning, ""), state(selfupdate.CheckPass, ""))
	report, err := shipWithCheck(context.Background(), "mac", shipCommits, fastShip(), check, f.publish)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.events, " "); got != "check check check publish" {
		t.Errorf("events = %s", got)
	}
	if report.Check == nil || !report.Check.Passed || report.Shipped["agentmux"] != shipSHA || len(f.alerts) != 0 {
		t.Errorf("report = %+v, alerts %d", report, len(f.alerts))
	}
	lines := shipCheckLines("mac", shipCommits, *report.Check)
	if len(lines) != 1 || lines[0] != "check on mac: agentmux@2fe1a235a6f6 pass" {
		t.Errorf("lines = %q", lines)
	}
}

func TestShipFailedCheckPublishesNothingAndAlerts(t *testing.T) {
	f := newShipFixture(t)
	check := f.checker(state(selfupdate.CheckRunning, ""), state(selfupdate.CheckFail, "smoke: all 2 templates failed smoke checks"))
	_, err := shipWithCheck(context.Background(), "mac", shipCommits, fastShip(), check, f.publish)
	reason, detail := asShipError(err)
	if reason != shipCheckFailed || !strings.Contains(detail, "templates failed") {
		t.Fatalf("error = %v (%s: %s)", err, reason, detail)
	}
	if f.published {
		t.Error("published after a failed check")
	}
	if len(f.alerts) != 1 || f.alerts[0].Reason != shipCheckFailed {
		t.Errorf("alerts = %+v", f.alerts)
	}
}

// No response: a host that never finishes the check is a timeout, which
// publishes nothing and is reported, to the shipper and the operator.
func TestShipCheckWithNoResultTimesOut(t *testing.T) {
	f := newShipFixture(t)
	check := f.checker(state(selfupdate.CheckRequested, ""))
	opt := shipOptions{Timeout: 30 * time.Millisecond, Poll: 5 * time.Millisecond}
	_, err := shipWithCheck(context.Background(), "mac", shipCommits, opt, check, f.publish)
	reason, detail := asShipError(err)
	if reason != shipCheckTimeout || !strings.Contains(detail, "agentmux requested") {
		t.Fatalf("error = %v (%s: %s)", err, reason, detail)
	}
	if f.published || f.polls < 2 {
		t.Errorf("published %v after %d polls", f.published, f.polls)
	}
	if len(f.alerts) != 1 || f.alerts[0].Reason != shipCheckTimeout {
		t.Errorf("alerts = %+v", f.alerts)
	}
}

// A gateway that stops answering mid-check is also a timeout, with the
// last error in the detail.
func TestShipCheckThatStopsAnsweringTimesOut(t *testing.T) {
	f := newShipFixture(t)
	check := f.checker(state(selfupdate.CheckRunning, ""), func() (gatewayapi.SelfUpdateCheckResponse, error) {
		return gatewayapi.SelfUpdateCheckResponse{}, errors.New("connection refused")
	})
	opt := shipOptions{Timeout: 30 * time.Millisecond, Poll: 5 * time.Millisecond}
	_, err := shipWithCheck(context.Background(), "mac", shipCommits, opt, check, f.publish)
	reason, detail := asShipError(err)
	if reason != shipCheckTimeout || !strings.Contains(detail, "connection refused") || f.published {
		t.Fatalf("error = %v (%s: %s), published %v", err, reason, detail, f.published)
	}
}

// A host whose gateway predates the check refuses the op: nothing is
// published, and the shipper is told how to ship anyway. There is no
// alert: nothing on the host failed.
func TestShipToAHostThatCannotCheck(t *testing.T) {
	f := newShipFixture(t)
	check := f.checker(func() (gatewayapi.SelfUpdateCheckResponse, error) {
		return gatewayapi.SelfUpdateCheckResponse{}, ops.Refuse(safesend.ReasonNotFound, "no such route")
	})
	_, err := shipWithCheck(context.Background(), "mac", shipCommits, fastShip(), check, f.publish)
	reason, detail := asShipError(err)
	if reason != shipCheckUnavailable || !strings.Contains(detail, "-skip-check") || !strings.Contains(detail, "no such route") {
		t.Fatalf("error = %v (%s: %s)", err, reason, detail)
	}
	if f.published || f.polls != 1 || len(f.alerts) != 0 {
		t.Errorf("published %v, polls %d, alerts %d", f.published, f.polls, len(f.alerts))
	}
}

func TestShipSkipCheckPublishesWithTheReason(t *testing.T) {
	f := newShipFixture(t)
	check := f.checker(state(selfupdate.CheckFail, "never asked"))
	opt := fastShip()
	opt.SkipReason = "host gateway predates the check"
	report, err := shipWithCheck(context.Background(), "mac", shipCommits, opt, check, f.publish)
	if err != nil {
		t.Fatal(err)
	}
	if f.polls != 0 || !f.published || report.CheckSkipped != opt.SkipReason || report.Check != nil {
		t.Errorf("polls %d, published %v, report %+v", f.polls, f.published, report)
	}
}

// A result for another commit (an older check of the same repo) is not
// this check's result.
func TestShipCheckIgnoresAResultForAnotherCommit(t *testing.T) {
	f := newShipFixture(t)
	other := func() (gatewayapi.SelfUpdateCheckResponse, error) {
		return gatewayapi.SelfUpdateCheckResponse{Checks: map[string]gatewayapi.SelfUpdateCheckResult{
			"agentmux": {SHA: strings.Repeat("b", 40), State: selfupdate.CheckPass},
		}}, nil
	}
	check := f.checker(other, state(selfupdate.CheckPass, ""))
	if _, err := shipWithCheck(context.Background(), "mac", shipCommits, fastShip(), check, f.publish); err != nil {
		t.Fatal(err)
	}
	if f.polls != 2 {
		t.Errorf("polls = %d, want the other commit's pass ignored", f.polls)
	}
}

func TestShipWithNoCommitsNeedsNoCheck(t *testing.T) {
	f := newShipFixture(t)
	if _, err := shipWithCheck(context.Background(), "mac", map[string]string{}, fastShip(), f.checker(state(selfupdate.CheckFail, "")), f.publish); err != nil {
		t.Fatal(err)
	}
	if f.polls != 0 || !f.published {
		t.Errorf("polls %d, published %v", f.polls, f.published)
	}
}
