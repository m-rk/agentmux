package dailycheck

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestNotificationDecisionDebouncesPersistentIssue(t *testing.T) {
	issue := HealthIssue{Instance: "one", Code: "remote-disconnected", Summary: "remote is disconnected"}
	report := Report{BeforeIssues: []HealthIssue{issue}, AfterIssues: []HealthIssue{issue}}
	previous := NotificationStateFor(report)
	if decision := DecideNotification(report, previous); decision.Notify {
		t.Fatalf("persistent unchanged issue should be debounced: %+v", decision)
	}
}

func TestNotificationDecision(t *testing.T) {
	issue := func(instance, code string) HealthIssue { return HealthIssue{Instance: instance, Code: code} }
	old, fresh := issue("one", "refresh-failed"), issue("two", "session-dead")
	restarted := []Outcome{{Instance: "one", Action: ActionRestart, Attempted: true}}
	known := NotificationStateFor(Report{AfterIssues: []HealthIssue{old}, Problems: []string{"gateway down"}})
	triedOnce := known
	triedOnce.RepairAttempts = map[string]RepairAttempt{"one": {Fingerprint: "one:refresh-failed", Action: ActionRestart, ConsecutiveIneffective: 1}}

	for name, tc := range map[string]struct {
		report   Report
		previous NotificationState
		want     NotificationDecision
	}{
		"new issue":              {Report{BeforeIssues: []HealthIssue{fresh}, AfterIssues: []HealthIssue{fresh}}, NotificationState{}, NotificationDecision{Notify: true}},
		"new beside an old one":  {Report{BeforeIssues: []HealthIssue{old, fresh}, AfterIssues: []HealthIssue{old, fresh}}, known, NotificationDecision{Notify: true}},
		"another code":           {Report{BeforeIssues: []HealthIssue{issue("one", "pane-empty")}, AfterIssues: []HealthIssue{issue("one", "pane-empty")}}, known, NotificationDecision{Notify: true}},
		"new problem":            {Report{Problems: []string{"paseo down"}}, known, NotificationDecision{Notify: true}},
		"old problem, one fewer": {Report{Problems: []string{"gateway down"}}, known, NotificationDecision{}},
		"found and repaired":     {Report{BeforeIssues: []HealthIssue{fresh}}, NotificationState{}, NotificationDecision{}},
		"all cleared":            {Report{}, known, NotificationDecision{Recovery: true}},
		"repair failed":          {Report{BeforeIssues: []HealthIssue{old}, AfterIssues: []HealthIssue{old}, Outcomes: restarted}, known, NotificationDecision{Notify: true}},
		"repair failed again":    {Report{BeforeIssues: []HealthIssue{old}, AfterIssues: []HealthIssue{old}, Outcomes: restarted}, triedOnce, NotificationDecision{}},
	} {
		if got := DecideNotification(tc.report, tc.previous); got != tc.want {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
}

func TestNotificationDecisionTreatsDoctorFailureAsIncident(t *testing.T) {
	previous := NotificationStateFor(Report{AfterIssues: []HealthIssue{{Instance: "one", Code: "session-dead"}}})
	report := Report{Problems: []string{"doctor run failed: daemon unavailable"}}
	decision := DecideNotification(report, previous)
	if !decision.Notify || decision.Recovery {
		t.Fatalf("doctor failure decision = %+v", decision)
	}
}

func TestNotificationStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "doctor.json")
	want := NotificationState{
		Fingerprint:    "one:dead",
		Issues:         []HealthIssue{{Instance: "one", Code: "dead"}},
		RepairAttempts: map[string]RepairAttempt{"one": {Fingerprint: "one:dead", Action: ActionStart, ConsecutiveIneffective: 2}},
		PendingMessage: "retry me",
	}
	if err := SaveNotificationState(path, want); err != nil {
		t.Fatalf("SaveNotificationState: %v", err)
	}
	got, err := LoadNotificationState(path)
	if err != nil {
		t.Fatalf("LoadNotificationState: %v", err)
	}
	if got.Fingerprint != want.Fingerprint || len(got.Issues) != 1 || got.PendingMessage != want.PendingMessage || got.RepairAttempts["one"].ConsecutiveIneffective != 2 {
		t.Fatalf("state = %+v", got)
	}
}

func TestAdvanceNotificationStateTracksAndClearsIneffectiveRepairs(t *testing.T) {
	issue := HealthIssue{Instance: "one", Code: "remote-disconnected"}
	report := Report{
		BeforeIssues: []HealthIssue{issue},
		AfterIssues:  []HealthIssue{issue},
		Outcomes:     []Outcome{{Instance: "one", Action: ActionRestart, Attempted: true}},
	}
	first := AdvanceNotificationState(report, NotificationState{})
	if got := first.RepairAttempts["one"].ConsecutiveIneffective; got != 1 {
		t.Fatalf("first ineffective count = %d", got)
	}
	second := AdvanceNotificationState(report, first)
	if got := second.RepairAttempts["one"].ConsecutiveIneffective; got != 2 {
		t.Fatalf("second ineffective count = %d", got)
	}
	recovered := AdvanceNotificationState(Report{}, second)
	if len(recovered.RepairAttempts) != 0 {
		t.Fatalf("repair attempts survived recovery: %+v", recovered.RepairAttempts)
	}
}

func TestFormatRecoveryNotificationIsStable(t *testing.T) {
	state := NotificationState{Issues: []HealthIssue{
		{Instance: "zeta", Summary: "dead"},
		{Instance: "alpha", Summary: "disconnected"},
	}}
	message := FormatRecoveryNotification("host", state)
	if !strings.Contains(message, "disconnected, 1 sessions (alpha)") || !strings.Contains(message, "dead, 1 sessions (zeta)") {
		t.Fatalf("recovery groups are missing or malformed: %q", message)
	}
}

func TestFormatRecoveryNotificationGroupsIssues(t *testing.T) {
	state := NotificationState{}
	for i := 0; i < 20; i++ {
		name := fmt.Sprintf("session-%02d", i)
		state.Issues = append(state.Issues,
			HealthIssue{Instance: name, Code: "pane-empty", Summary: "pane is empty"},
			HealthIssue{Instance: name, Code: "refresh-missing", Summary: "daily refresh unit is not loaded"},
		)
	}
	message := FormatRecoveryNotification("", state)
	if strings.Count(message, "• Fixed:") != 2 || len(message) >= 600 {
		t.Fatalf("recovery was not compactly grouped (%d chars): %q", len(message), message)
	}
	if !strings.Contains(message, "20 sessions") || !strings.Contains(message, "+18") {
		t.Fatalf("grouped recovery omitted counts or sample names: %q", message)
	}
}

func TestNotificationDecisionQuietlyClearsIdlePlaceholderFindings(t *testing.T) {
	previous := NotificationState{Issues: []HealthIssue{
		{Instance: "codex-one", Code: "pane-empty", Summary: "pane is empty"},
		{Instance: "codex-one", Code: "refresh-missing", Summary: "daily refresh unit is not loaded"},
		{Instance: "codex-two", Code: "pane-empty", Summary: "pane is empty"},
		{Instance: "codex-two", Code: "refresh-missing", Summary: "daily refresh unit is not loaded"},
	}}
	report := Report{Checked: 2, IdlePlaceholders: []string{"codex-one", "codex-two"}}
	if decision := DecideNotification(report, previous); decision.Notify || decision.Recovery {
		t.Fatalf("idle placeholder rule change should be quiet: %+v", decision)
	}
}
