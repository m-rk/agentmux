package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/alerts"
	"github.com/m-rk/agentmux/daemon/internal/dailycheck"
	"github.com/m-rk/agentmux/daemon/internal/discordnotify"
)

// A doctor message that doesn't go out is kept for the next run, and one
// whose kind is switched off isn't.
func TestSendDoctorNotification_PendingMessage(t *testing.T) {
	status, posts := http.StatusInternalServerError, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts++
		w.WriteHeader(status)
	}))
	defer srv.Close()
	home := t.TempDir()
	if err := discordnotify.Save(discordnotify.PathForHome(home), &discordnotify.Config{WebhookURL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(home, "doctor.json")
	sender := alerts.Sender{Home: home, Logf: t.Logf}
	send := func(wantErr bool, wantPending string, wantPosts int) {
		t.Helper()
		err := sendDoctorNotification(sender, statePath, "broken", dailycheck.NotificationState{Fingerprint: "one:dead"})
		state, loadErr := dailycheck.LoadNotificationState(statePath)
		if (err != nil) != wantErr || loadErr != nil || state.PendingMessage != wantPending || state.Fingerprint != "one:dead" || posts != wantPosts {
			t.Fatalf("err %v, %v; state %+v; %d posts", err, loadErr, state, posts)
		}
	}

	send(true, "broken", 1)
	status = http.StatusNoContent
	send(false, "", 2)
	if err := os.WriteFile(alerts.SettingsPath(home), []byte("alerts:\n  send: {doctor: false}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	send(false, "", 2)
}

func TestAlertRows(t *testing.T) {
	at := time.Date(2030, 1, 2, 3, 4, 0, 0, time.UTC)
	rows := alertRows(alerts.Settings{Host: alerts.Switches{alerts.StalledTurn: false}}, map[string]time.Time{alerts.Doctor: at})
	if len(rows) != len(alerts.Kinds) {
		t.Fatalf("%d rows, want every kind (%d)", len(rows), len(alerts.Kinds))
	}
	for _, r := range rows {
		if want := r.Kind != alerts.StalledTurn && r.Kind != alerts.PaseoUpdated; r.On != want {
			t.Errorf("%s: on = %v", r.Kind, r.On)
		}
		if (r.LastSent != nil) != (r.Kind == alerts.Doctor) {
			t.Errorf("%s: last sent = %v", r.Kind, r.LastSent)
		}
	}
}
