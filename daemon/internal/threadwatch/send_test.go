package threadwatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/alerts"
)

func loadSendConfig(t *testing.T, src string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "threadwatch.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

func TestLoadConfig_SendMistakeKeepsTheRest(t *testing.T) {
	cfg, err := loadSendConfig(t, "review:\n  agent: amp\nalerts:\n  send: {stalled: false, doctor: false}\n")
	if !errors.Is(err, alerts.ErrSettings) {
		t.Fatalf("err = %v, want ErrSettings", err)
	}
	if cfg.Review.Agent != "amp" || !cfg.Send.Sends("", alerts.Doctor) {
		t.Errorf("got %+v, want the rest of the file and default switches", cfg)
	}
	if _, err := loadSendConfig(t, "jev:\n  mode: nope\n"); err == nil || errors.Is(err, alerts.ErrSettings) {
		t.Errorf("err = %v, want one that isn't ErrSettings", err)
	}
}

// Thread watch's summary doesn't mention other senders' kinds.
func TestSendSummary_OwnKindsOnly(t *testing.T) {
	cfg, err := loadSendConfig(t, "alerts:\n  send: {stalled_turn: false, doctor: false}\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.SendSummary(); !reflect.DeepEqual(got, []string{"alerts off: stalled_turn"}) {
		t.Errorf("SendSummary = %q", got)
	}
}

func TestHandle_LoginReportedOnce(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	sender := &fakeSender{}
	cfg := testConfig()
	cfg.Jev.Mode = "off"
	a := NewAlerter(cfg, "myhost", sender.send, clock.now)
	a.Log = alerts.LogFor(t.TempDir())

	if _, err := a.Log.ClaimLogin("myinst", alerts.LoginExpired); err != nil {
		t.Fatal(err)
	}
	if d := a.Handle(baseSignal(CodeAuthFailed)); d.Page {
		t.Fatalf("got %+v, want nothing: the expiry check already said so", d)
	}

	// A send that fails isn't a report.
	other := baseSignal(CodeAuthFailed)
	other.Instance = "other"
	sender.failNext = true
	a.Handle(other)
	if news, _ := a.Log.ClaimLogin("other", alerts.LoginExpired); !news {
		t.Error("a failed send still counted as reporting the login")
	}
	_ = a.Log.ReleaseLogin("other", alerts.LoginExpired)

	if d := a.Handle(other); !d.Page {
		t.Fatalf("got %+v, want sent", d)
	}
	if last, _ := a.Log.LastSent(); last[alerts.AuthFailed].IsZero() {
		t.Error("the send wasn't recorded")
	}
}

func TestHandle_KindOff_UsesNoBudget(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	sender := &fakeSender{}
	cfg := testConfig() // at most 2 an hour
	cfg.Jev.Mode = "off"
	cfg.Send.Host = alerts.Switches{CodeStalledTurn: false}
	a := NewAlerter(cfg, "myhost", sender.send, clock.now)

	for _, thread := range []string{"one", "two", "three", "four"} {
		sig := baseSignal(CodeStalledTurn)
		sig.Thread = thread
		if d := a.Handle(sig); d.Page || !d.Off || !strings.HasPrefix(d.Reason, "off:") {
			t.Fatalf("%s: got %+v, want off", thread, d)
		}
		sig.Resolved = true
		if d := a.Handle(sig); d.Page {
			t.Fatalf("%s: resolved notice sent for a kind that's off", thread)
		}
	}
	if err := a.Flush(); err != nil || sender.count() != 0 {
		t.Fatalf("Flush: err %v, %d messages, want nothing held", err, sender.count())
	}
	for _, code := range []string{CodeAuthFailed, CodeDiedMidTurn} {
		if d := a.Handle(baseSignal(code)); !d.Page || d.Off {
			t.Errorf("%s: got %+v, want sent", code, d)
		}
	}
	if strings.Contains(sender.last(), "more alert") {
		t.Errorf("a kind that's off was counted as held: %q", sender.last())
	}
}

func TestHandle_ResolvedOff(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	sender := &fakeSender{}
	cfg := testConfig()
	cfg.Jev.Mode = "off"
	cfg.Send.Host = alerts.Switches{alerts.Resolved: false}
	a := NewAlerter(cfg, "myhost", sender.send, clock.now)

	sig := baseSignal(CodeStalledTurn)
	resolved := sig
	resolved.Resolved = true
	a.Handle(sig)
	clock.advance(time.Minute)
	if d := a.Handle(resolved); d.Page {
		t.Fatalf("got %+v, want no resolved notice", d)
	}
	// It did clear, so the next one isn't a duplicate.
	if d := a.Handle(sig); !d.Page {
		t.Fatalf("got %+v, want a fresh alert sent", d)
	}
	if sender.count() != 2 {
		t.Errorf("sent %d messages, want 2", sender.count())
	}
}

// A waiting signal the rule rejects must still become an insight when the
// kind is off: what's recorded doesn't depend on the switch.
func TestHandle_AwaitingUserOff_KeepsRuleVerdict(t *testing.T) {
	cfg := testConfig()
	cfg.Send.Host = alerts.Switches{CodeAwaitingUser: false}
	a := NewAlerter(cfg, "myhost", (&fakeSender{}).send, nil)

	if d := a.Handle(awaitingSignalWithEvidence("All done.")); d.Off || !strings.HasPrefix(d.Reason, "rule:") {
		t.Errorf("finished summary: got %+v, want the rule's verdict", d)
	}
	if d := a.Handle(awaitingSignalWithEvidence("Should I go on?")); !d.Off {
		t.Errorf("question: got %+v, want off", d)
	}
}

func TestRunnerCycle_KindOff_StillRecorded(t *testing.T) {
	runner, _, projDir, sender := newTestRunner(t, "/repo/app", &fakeJudge{judgment: Judgment{Urgency: 5, UrgencyConf: 0.9}})
	cfg := runner.Config
	cfg.Send.Host = alerts.Switches{CodeErrorLoop: false}
	runner.Alerter = NewAlerter(cfg, "myhost", sender.send, nil)

	transcript := filepath.Join(projDir, "session.jsonl")
	if err := os.WriteFile(transcript, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runner.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeClaudeLines(t, transcript,
		apiErrorLine("2030-01-01T00:00:00Z", "boom 1"),
		apiErrorLine("2030-01-01T00:00:01Z", "boom 2"),
		apiErrorLine("2030-01-01T00:00:02Z", "boom 3"),
	)
	if err := runner.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}

	signals, err := runner.Store.ReadSignals(testReadSince, testReadUntil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range signals {
		if s.Code == CodeErrorLoop {
			found = true
			if s.Tier != TierIntervene || !s.AlertOff {
				t.Errorf("stored %+v, want intervene tier with AlertOff", s)
			}
		}
	}
	if !found {
		t.Errorf("error_loop wasn't recorded: %+v", signals)
	}
	if sender.count() != 0 {
		t.Errorf("sent %v, want nothing", sender.messages)
	}
}

func TestBuildReview_AlertOffIsNotSent(t *testing.T) {
	in := BuildReview(nil, []Signal{
		{Time: reviewDay(2), Instance: "a", Code: CodeStalledTurn, Tier: TierIntervene, AlertOff: true},
		{Time: reviewDay(3), Instance: "a", Code: CodeAuthFailed, Tier: TierIntervene},
	}, DefaultConfig(), reviewDay(0), reviewDay(24))
	if s := in.Stats["a"]; s.AlertsPaged != 1 || s.AlertsOff != 1 {
		t.Errorf("stats = %+v, want 1 paged and 1 off", s)
	}
	if h := headline(in); !strings.Contains(h, "1 alert(s) sent") || !strings.Contains(h, "1 not sent (kind switched off)") {
		t.Errorf("headline = %q", h)
	}
}
