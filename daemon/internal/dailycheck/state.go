package dailycheck

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type NotificationState struct {
	Fingerprint    string                   `json:"fingerprint"`
	Issues         []HealthIssue            `json:"issues,omitempty"`
	Problems       []string                 `json:"problems,omitempty"`
	RepairAttempts map[string]RepairAttempt `json:"repair_attempts,omitempty"`
	PendingMessage string                   `json:"pending_message,omitempty"`
	UpdatedAt      time.Time                `json:"updated_at"`
}

type RepairAttempt struct {
	Fingerprint            string    `json:"fingerprint"`
	Action                 string    `json:"action"`
	ConsecutiveIneffective int       `json:"consecutive_ineffective"`
	LastAttemptAt          time.Time `json:"last_attempt_at"`
}

const MaxConsecutiveIneffectiveRepairs = 2

type NotificationDecision struct {
	Notify   bool
	Recovery bool
}

func LoadNotificationState(path string) (NotificationState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return NotificationState{}, nil
		}
		return NotificationState{}, err
	}
	var state NotificationState
	if err := json.Unmarshal(data, &state); err != nil {
		return NotificationState{}, fmt.Errorf("parsing %s: %w", path, err)
	}
	return state, nil
}

func SaveNotificationState(path string, state NotificationState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	state.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".doctor-state-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func NotificationStateFor(report Report) NotificationState {
	return NotificationState{
		Fingerprint: issueFingerprint(report.AfterIssues, report.Problems),
		Issues:      append([]HealthIssue(nil), report.AfterIssues...),
		Problems:    append([]string(nil), report.Problems...),
	}
}

// AdvanceNotificationState carries forward repair history only while the same
// issue remains unresolved. Two consecutive attempts with an unchanged
// before/after fingerprint are enough to suppress that action on later runs;
// any recovery or materially different issue clears the guard automatically.
func AdvanceNotificationState(report Report, previous NotificationState) NotificationState {
	next := NotificationStateFor(report)
	next.PendingMessage = previous.PendingMessage
	next.RepairAttempts = map[string]RepairAttempt{}
	after := issuesByInstance(report.AfterIssues)
	before := issuesByInstance(report.BeforeIssues)

	for instance, attempt := range previous.RepairAttempts {
		if instanceIssueFingerprint(after[instance]) == attempt.Fingerprint {
			next.RepairAttempts[instance] = attempt
		}
	}
	for _, outcome := range report.Outcomes {
		if !outcome.Attempted || outcome.Action == "" || outcome.Action == ActionNone {
			continue
		}
		beforeFingerprint := instanceIssueFingerprint(before[outcome.Instance])
		afterFingerprint := instanceIssueFingerprint(after[outcome.Instance])
		if beforeFingerprint == "" || afterFingerprint != beforeFingerprint {
			delete(next.RepairAttempts, outcome.Instance)
			continue
		}
		count := 1
		if prior, ok := previous.RepairAttempts[outcome.Instance]; ok &&
			prior.Fingerprint == beforeFingerprint && prior.Action == outcome.Action {
			count = prior.ConsecutiveIneffective + 1
		}
		next.RepairAttempts[outcome.Instance] = RepairAttempt{
			Fingerprint:            beforeFingerprint,
			Action:                 outcome.Action,
			ConsecutiveIneffective: count,
			LastAttemptAt:          time.Now().UTC(),
		}
	}
	if len(next.RepairAttempts) == 0 {
		next.RepairAttempts = nil
	}
	return next
}

func repairSuppressed(snapshot Snapshot, finding Finding, attempts map[string]RepairAttempt) (RepairAttempt, bool) {
	attempt, ok := attempts[snapshot.Name]
	if !ok || attempt.Action != finding.Action || attempt.ConsecutiveIneffective < MaxConsecutiveIneffectiveRepairs {
		return RepairAttempt{}, false
	}
	return attempt, attempt.Fingerprint == instanceIssueFingerprint(snapshot.Issues)
}

func instanceIssueFingerprint(issues []HealthIssue) string {
	return issueFingerprint(issues, nil)
}

// DecideNotification says whether a run is worth a message: something is
// broken that wasn't after the previous run, or a repair was tried and didn't
// work. Problems that are unchanged, repaired or gone aren't. Recovery is set
// when everything reported before has cleared, for the printed report.
func DecideNotification(report Report, previous NotificationState) NotificationDecision {
	if len(report.BeforeIssues) == 0 && len(report.Problems) == 0 {
		return NotificationDecision{Recovery: previous.Fingerprint != "" && !staleIdlePlaceholderState(previous, report)}
	}
	return NotificationDecision{Notify: newlyBroken(report, previous) || repairFailed(report, previous)}
}

func newlyBroken(report Report, previous NotificationState) bool {
	known := map[string]bool{}
	for _, issue := range previous.Issues {
		known[issueFingerprint([]HealthIssue{issue}, nil)] = true
	}
	for _, problem := range previous.Problems {
		known[issueFingerprint(nil, []string{problem})] = true
	}
	for _, issue := range report.AfterIssues {
		if !known[issueFingerprint([]HealthIssue{issue}, nil)] {
			return true
		}
	}
	for _, problem := range report.Problems {
		if !known[issueFingerprint(nil, []string{problem})] {
			return true
		}
	}
	return false
}

// repairFailed reports a repair that left the session exactly as it was, the
// first time that repair does so.
func repairFailed(report Report, previous NotificationState) bool {
	before := issuesByInstance(report.BeforeIssues)
	after := issuesByInstance(report.AfterIssues)
	for _, outcome := range report.Outcomes {
		if !outcome.Attempted {
			continue
		}
		fingerprint := instanceIssueFingerprint(after[outcome.Instance])
		if fingerprint == "" || fingerprint != instanceIssueFingerprint(before[outcome.Instance]) {
			continue
		}
		prior := previous.RepairAttempts[outcome.Instance]
		if prior.Fingerprint != fingerprint || prior.Action != outcome.Action {
			return true
		}
	}
	return false
}

func staleIdlePlaceholderState(previous NotificationState, report Report) bool {
	if len(previous.Issues) == 0 || len(previous.Problems) != 0 || len(report.IdlePlaceholders) == 0 {
		return false
	}
	idle := make(map[string]bool, len(report.IdlePlaceholders))
	for _, name := range report.IdlePlaceholders {
		idle[name] = true
	}
	for _, issue := range previous.Issues {
		if (issue.Code != "pane-empty" && issue.Code != "refresh-missing") || !idle[issue.Instance] {
			return false
		}
	}
	return true
}

func FormatRecoveryNotification(host string, previous NotificationState) string {
	title := "✅ agentmux doctor"
	if host != "" {
		title += " on " + cleanOneLine(host)
	}
	lines := []string{title, "Previously reported session problems are no longer present."}
	groups := map[string][]string{}
	for _, issue := range previous.Issues {
		summary := cleanOneLine(issue.Summary)
		if summary == "" {
			summary = cleanOneLine(issue.Code)
		}
		groups[summary] = append(groups[summary], issue.Instance)
	}
	var summaries []string
	for summary := range groups {
		summaries = append(summaries, summary)
	}
	sort.Strings(summaries)
	for _, summary := range summaries {
		names := groups[summary]
		sort.Strings(names)
		shown := names
		if len(shown) > 2 {
			shown = append(append([]string(nil), names[:2]...), fmt.Sprintf("+%d", len(names)-2))
		}
		lines = append(lines, fmt.Sprintf("• Fixed: %s, %d sessions (%s)", summary, len(names), strings.Join(shown, ", ")))
	}
	for _, problem := range previous.Problems {
		lines = append(lines, "• recovered from: "+cleanOneLine(problem))
	}
	message := strings.ReplaceAll(strings.Join(lines, "\n"), "@", "@\u200b")
	if len(message) > 1900 {
		message = message[:1900] + "…"
	}
	return message
}
