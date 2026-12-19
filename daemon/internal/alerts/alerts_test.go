package alerts

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/discordnotify"
)

func allNames() []string {
	var names []string
	for _, k := range Kinds {
		names = append(names, k.Name)
	}
	return names
}

func TestDefaults(t *testing.T) {
	for _, src := range []string{"", "alerts:\n  cooldown: 30m\n", "alerts:\n  send:\n", "instances:\n  a:\n    jev: false\n"} {
		s, err := Parse([]byte(src))
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		for _, name := range allNames() {
			if got, want := s.Sends("a", name), name != PaseoUpdated; got != want {
				t.Errorf("%q: %s = %v, want %v", src, name, got, want)
			}
		}
	}
}

func TestInstanceOverHost(t *testing.T) {
	s, err := Parse([]byte(`
alerts:
  send: {stalled_turn: false, resolved: false, error_loop: true, paseo_updated: true}
instances:
  loud:
    alerts:
      send: {stalled_turn: true, resolved: true}
  quiet:
    alerts:
      send: {auth_failed: false, stalled_turn: false}
  plain:
    jev: false
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		instance, kind string
		want           bool
	}{
		{"", PaseoUpdated, true},
		{"other", StalledTurn, false},
		{"other", Resolved, false},
		{"other", AuthFailed, true},
		{"plain", StalledTurn, false},
		{"loud", StalledTurn, true},
		{"loud", Resolved, true},
		{"quiet", AuthFailed, false},
		{"quiet", ErrorLoop, true},
	} {
		if got := s.Sends(tc.instance, tc.kind); got != tc.want {
			t.Errorf("Sends(%q, %s) = %v, want %v", tc.instance, tc.kind, got, tc.want)
		}
	}
	want := []string{
		"alerts off: stalled_turn, resolved",
		"alerts for loud: stalled_turn on, resolved on",
		"alerts for quiet: auth_failed off",
	}
	if got := s.Summary(allNames()...); !reflect.DeepEqual(got, want) {
		t.Errorf("Summary = %q, want %q", got, want)
	}
}

func TestMistakes(t *testing.T) {
	for name, tc := range map[string]struct{ src, want string }{
		"unknown host kind":      {"alerts:\n  send:\n    stalled: false\n", `unknown kind "stalled" in alerts.send`},
		"unknown instance kind":  {"instances:\n  a:\n    alerts:\n      send: {nope: true}\n", `unknown kind "nope" in instances.a.alerts.send`},
		"insight code":           {"alerts:\n  send:\n    slow_turn: true\n", `unknown kind "slow_turn"`},
		"host kind per instance": {"instances:\n  a:\n    alerts:\n      send: {doctor: false}\n", "about the whole host"},
		"no value":               {"alerts:\n  send:\n    stalled_turn:\n", "alerts.send.stalled_turn must be true or false"},
		"not a bool":             {"alerts:\n  send:\n    stalled_turn: maybe\n", "alerts.send.stalled_turn must be true or false"},
		"not a map":              {"alerts:\n  send: 5\n", "cannot unmarshal"},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := Parse([]byte(tc.src))
			if !errors.Is(err, ErrSettings) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrSettings containing %q", err, tc.want)
			}
			if !reflect.DeepEqual(s, Settings{}) {
				t.Errorf("settings = %+v, want the defaults", s)
			}
			if strings.Contains(tc.want, "unknown") && !strings.Contains(err.Error(), "died_mid_turn") {
				t.Errorf("error doesn't list the valid kinds: %v", err)
			}
		})
	}
}

// testSender sends into got for a home with a webhook and the given config.
func testSender(t *testing.T, config string, got *[]string) Sender {
	t.Helper()
	home := t.TempDir()
	if err := discordnotify.Save(discordnotify.PathForHome(home), &discordnotify.Config{WebhookURL: "https://example.invalid/hook"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(SettingsPath(home), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return Sender{Home: home, Logf: t.Logf, post: func(_, m string) error {
		*got = append(*got, m)
		return nil
	}}
}

func TestSend(t *testing.T) {
	var got, logged []string
	s := testSender(t, "alerts:\n  send: {doctor: false}\n", &got)
	s.Logf = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }

	if o, err := s.Send(Doctor, "", "broken"); o != Off || err != nil || len(got) != 0 {
		t.Fatalf("switched off: %v, %v, sent %q", o, err, got)
	}
	if !strings.Contains(strings.Join(logged, "\n"), "broken") {
		t.Errorf("a message that wasn't sent wasn't logged: %q", logged)
	}
	if o, _ := s.Send(PaseoUpdated, "", "updated"); o != Off {
		t.Errorf("paseo_updated = %v, want off by default", o)
	}
	if o, err := s.Send(PaseoFailed, "", "failed"); o != Sent || err != nil {
		t.Fatalf("got %v, %v, want sent", o, err)
	}
	last, err := LogFor(s.Home).LastSent()
	if err != nil || last[PaseoFailed].IsZero() || len(last) != 1 {
		t.Errorf("LastSent = %v, %v, want only paseo_failed", last, err)
	}
}

// A mistake in the file must not silence a sender.
func TestSend_MistakeSendsByDefaults(t *testing.T) {
	var got, logged []string
	s := testSender(t, "alerts:\n  send: {doctor: false, oops: true}\n", &got)
	s.Logf = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }
	if o, err := s.Send(Doctor, "", "broken"); o != Sent || err != nil {
		t.Fatalf("got %v, %v, want sent", o, err)
	}
	if !strings.Contains(strings.Join(logged, "\n"), `unknown kind "oops"`) {
		t.Errorf("the mistake wasn't logged: %q", logged)
	}
}

func TestSend_NoWebhook(t *testing.T) {
	s := Sender{Home: t.TempDir(), Logf: t.Logf}
	if o, err := s.Send(Doctor, "", "broken"); o != NoWebhook || err != nil {
		t.Fatalf("got %v, %v, want no webhook", o, err)
	}
}

func TestSendLogin(t *testing.T) {
	var got []string
	s := testSender(t, "", &got)
	l := LogFor(s.Home)
	send := func(instance string, stage LoginStage, want Outcome) {
		t.Helper()
		if o, err := s.SendLogin(instance, stage, "x"); o != want || err != nil {
			t.Fatalf("%s stage %d: got %v, %v, want %v", instance, stage, o, err, want)
		}
	}

	// The warning doesn't hide the expiry, and the expiry hides the failures
	// it causes, until the login is renewed.
	send("a", LoginExpiring, Sent)
	send("a", LoginExpired, Sent)
	if news, _ := l.ClaimLogin("a", LoginFailed); news {
		t.Error("login failure reported again after its expiry was")
	}
	if news, _ := l.ClaimLogin("b", LoginFailed); !news {
		t.Error("another session's login was held back")
	}
	if err := l.LoginGood("a"); err != nil {
		t.Fatal(err)
	}
	if news, _ := l.ClaimLogin("a", LoginFailed); !news {
		t.Error("a failure after the login was renewed was held back")
	}

	// The other way round: b's failure was just reported.
	send("b", LoginExpiring, AlreadyTold)
	send("b", LoginExpired, AlreadyTold)

	// A failure only counts for a day.
	l.now = func() time.Time { return time.Now().Add(-25 * time.Hour) }
	if news, _ := l.ClaimLogin("c", LoginFailed); !news {
		t.Fatal("claim refused")
	}
	send("c", LoginExpired, Sent)

	// A send that fails can be tried again.
	s.post = func(string, string) error { return errors.New("down") }
	if _, err := s.SendLogin("d", LoginExpired, "x"); err == nil {
		t.Fatal("want an error")
	}
	if news, _ := l.ClaimLogin("d", LoginFailed); !news {
		t.Error("a failed send still counted as reporting the login")
	}
}

func TestLog_ConcurrentAndCorrupt(t *testing.T) {
	home := t.TempDir()
	l := LogFor(home)
	path := filepath.Join(home, ".local", "state", "agentmux", "alerts.json")
	if err := l.Sent(Doctor); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if news, err := LogFor(home).ClaimLogin(fmt.Sprint(i), LoginFailed); !news || err != nil {
				t.Errorf("claim %d: %v, %v", i, news, err)
			}
		})
	}
	wg.Wait()
	s, err := l.read()
	if err != nil || len(s.Logins) != 20 {
		t.Errorf("%d logins, %v; want 20", len(s.Logins), err)
	}
}

// If the log can't be written, say it twice rather than not at all.
func TestClaimLogin_UnusableLog(t *testing.T) {
	l := &Log{dir: "/dev/null/nope", now: time.Now}
	if news, err := l.ClaimLogin("a", LoginExpired); !news || err == nil {
		t.Errorf("got %v, %v, want true and an error", news, err)
	}
}
