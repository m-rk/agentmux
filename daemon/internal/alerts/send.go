package alerts

import (
	"fmt"
	"log"

	"github.com/m-rk/agentmux/daemon/internal/discordnotify"
)

// Outcome is what became of a message that didn't fail to send.
type Outcome string

const (
	Sent        Outcome = "sent"
	Off         Outcome = "off"          // its kind is switched off
	NoWebhook   Outcome = "no webhook"   // Discord isn't set up for this user
	AlreadyTold Outcome = "already told" // another check reported the same login
)

// Sender sends one user's alerts, reading their webhook and switches each
// time. A mistake in the switches is logged, and the message goes by the
// defaults. Thread watch, which runs for good, has its own (Alerter).
type Sender struct {
	Home string
	// Record notes that a kind was sent. Nil writes to LogFor(Home); a root
	// process sending for someone else must set it.
	Record func(kind string) error
	Logf   func(format string, args ...any)

	post func(webhook, message string) error // tests
}

func (s Sender) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Send sends message if kind is on. instance is "" for a host-wide kind.
// What isn't sent because its kind is off is logged instead.
func (s Sender) Send(kind, instance, message string) (Outcome, error) {
	return s.send(kind, instance, message, nil, nil)
}

// SendLogin is Send for an auth_failed alert, sent only if thread watch
// hasn't already reported that instance's login.
func (s Sender) SendLogin(instance string, stage LoginStage, message string) (Outcome, error) {
	l := LogFor(s.Home)
	claim := func() bool {
		news, err := l.ClaimLogin(instance, stage)
		if err != nil {
			s.logf("alert log: %v", err)
		}
		return news
	}
	release := func() {
		if err := l.ReleaseLogin(instance, stage); err != nil {
			s.logf("alert log: %v", err)
		}
	}
	return s.send(AuthFailed, instance, message, claim, release)
}

func (s Sender) send(kind, instance, message string, claim func() bool, release func()) (Outcome, error) {
	settings, err := Load(SettingsPath(s.Home))
	if err != nil {
		s.logf("ignoring the alert switches until this is fixed: %v", err)
	}
	if !settings.Sends(instance, kind) {
		s.logf("%s alerts are switched off; not sent: %s", kind, message)
		return Off, nil
	}
	cfg, err := discordnotify.Load(discordnotify.PathForHome(s.Home))
	if err != nil {
		return "", fmt.Errorf("loading Discord config: %w", err)
	}
	if cfg.WebhookURL == "" {
		return NoWebhook, nil
	}
	if claim != nil && !claim() {
		s.logf("%s: login already reported; not sent: %s", instance, message)
		return AlreadyTold, nil
	}

	post := s.post
	if post == nil {
		post = discordnotify.Send
	}
	if err := post(cfg.WebhookURL, message); err != nil {
		if release != nil {
			release()
		}
		return "", err
	}
	record := s.Record
	if record == nil {
		record = LogFor(s.Home).Sent
	}
	if err := record(kind); err != nil {
		s.logf("alert sent, but not recorded: %v", err)
	}
	return Sent, nil
}
