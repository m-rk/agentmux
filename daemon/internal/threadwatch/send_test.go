package threadwatch

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func loadSendConfig(t *testing.T, src string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "threadwatch.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

func TestSends_DefaultIsEverything(t *testing.T) {
	for _, src := range []string{"", "alerts:\n  cooldown: 30m\n", "alerts:\n  send:\n"} {
		cfg, err := loadSendConfig(t, src)
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		for _, kind := range sendNames() {
			if !cfg.Sends("any", kind) {
				t.Errorf("%q: %s is off, want on", src, kind)
			}
		}
		if lines := cfg.SendSummary(); len(lines) != 0 {
			t.Errorf("%q: SendSummary = %q, want none", src, lines)
		}
	}
}

func TestSends_InstanceOverHost(t *testing.T) {
	cfg, err := loadSendConfig(t, `
alerts:
  send:
    stalled_turn: false
    resolved: false
    error_loop: true
instances:
  loud:
    alerts:
      send: {stalled_turn: true, resolved: true}
  quiet:
    alerts:
      send: {auth_failed: false, stalled_turn: false}
  plain:
    jev: false
`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		instance, kind string
		want           bool
	}{
		{"other", CodeStalledTurn, false},
		{"other", ResolvedKind, false},
		{"other", CodeAuthFailed, true},
		{"plain", CodeStalledTurn, false},
		{"loud", CodeStalledTurn, true},
		{"loud", ResolvedKind, true},
		{"quiet", CodeAuthFailed, false},
		{"quiet", CodeErrorLoop, true},
	} {
		if got := cfg.Sends(tc.instance, tc.kind); got != tc.want {
			t.Errorf("Sends(%s, %s) = %v, want %v", tc.instance, tc.kind, got, tc.want)
		}
	}
	want := []string{
		"alerts off: stalled_turn, resolved",
		"alerts for loud: stalled_turn on, resolved on",
		"alerts for quiet: auth_failed off",
	}
	if got := cfg.SendSummary(); !reflect.DeepEqual(got, want) {
		t.Errorf("SendSummary = %q, want %q", got, want)
	}
}

func TestLoadConfig_BadSend(t *testing.T) {
	for name, tc := range map[string]struct{ src, want string }{
		"unknown host kind":     {"alerts:\n  send:\n    stalled: false\n", `unknown kind "stalled" in alerts.send`},
		"unknown instance kind": {"instances:\n  a:\n    alerts:\n      send: {nope: true}\n", `unknown kind "nope" in instances.a.alerts.send`},
		"insight code":          {"alerts:\n  send:\n    slow_turn: true\n", `unknown kind "slow_turn"`},
		"no value":              {"alerts:\n  send:\n    stalled_turn:\n", "alerts.send.stalled_turn has no value"},
		"not a bool":            {"alerts:\n  send:\n    stalled_turn: maybe\n", "parsing"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadSendConfig(t, tc.src)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
			if strings.Contains(tc.want, "unknown") {
				for _, kind := range sendNames() {
					if !strings.Contains(err.Error(), kind) {
						t.Errorf("error doesn't name %s: %v", kind, err)
					}
				}
			}
		})
	}
}

func TestHandle_KindOff_UsesNoBudget(t *testing.T) {
	clock := &fakeClock{t: time.Now()}
	sender := &fakeSender{}
	cfg := testConfig() // at most 2 an hour
	cfg.Jev.Mode = "off"
	cfg.Alerts.Send = AlertSend{CodeStalledTurn: false}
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
	cfg.Alerts.Send = AlertSend{ResolvedKind: false}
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
	cfg.Alerts.Send = AlertSend{CodeAwaitingUser: false}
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
	cfg.Alerts.Send = AlertSend{CodeErrorLoop: false}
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
