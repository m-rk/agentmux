package dailycheck

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/pb"
)

type fakeAnalyzer struct {
	plan      Plan
	err       error
	snapshots []Snapshot
	calls     int
	onAnalyze func()
}

func (a *fakeAnalyzer) Analyze(_ context.Context, snapshots []Snapshot) (Plan, error) {
	a.calls++
	a.snapshots = snapshots
	if a.onAnalyze != nil {
		a.onAnalyze()
	}
	return a.plan, a.err
}

func TestRunDoesNotCallClaudeForHealthySessions(t *testing.T) {
	client := &fakeClient{
		instances: []*pb.Instance{{Name: "healthy", Agent: "opencode", Status: pb.Status_STATUS_IDLE, TmuxSession: "healthy", Pid: 42}},
		panes:     map[string]string{"healthy": "ready for input"},
	}
	analyzer := &fakeAnalyzer{err: errors.New("must not run")}
	report, err := Run(context.Background(), client, analyzer, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if analyzer.calls != 0 {
		t.Fatalf("Claude was called %d time(s) for a healthy session", analyzer.calls)
	}
	if report.Notable() || !strings.Contains(report.Summary, "all healthy") {
		t.Fatalf("report = %+v", report)
	}
}

func TestCoreHealthIssuesAreBackendAware(t *testing.T) {
	// claude-code's remote-disconnected check is currently a no-op: it
	// hinges on session.ClaudePaneRemoteConnected, which is deliberately
	// always true right now (see that function's doc comment — no known
	// indicator renders even when genuinely connected on claude-code
	// 2.1.271, and reporting false alarms here caused confirmed active
	// harm). The still-working "stuck-menu" check is what's left to verify
	// claude-code gets its own agent-specific handling.
	claude := &pb.Instance{Name: "claude", Agent: "claude-code", Status: pb.Status_STATUS_IDLE, TmuxSession: "claude", Pid: 1}
	if issues := coreHealthIssues(claude, Snapshot{Pane: "❯\n"}); len(issues) != 0 {
		t.Fatalf("Claude issues for a plain idle pane = %+v, want none", issues)
	}
	issues := coreHealthIssues(claude, Snapshot{Pane: "   Enter to select · Esc to continue\n"})
	if len(issues) != 1 || issues[0].Code != "stuck-menu" {
		t.Fatalf("Claude issues for an open Remote Control menu = %+v", issues)
	}
	kilo := &pb.Instance{Name: "kilo", Agent: "kilo", Status: pb.Status_STATUS_IDLE, TmuxSession: "kilo", Pid: 1}
	issues = coreHealthIssues(kilo, Snapshot{Pane: "ctrl+p commands\n"})
	if len(issues) != 1 || issues[0].Code != "remote-disconnected" {
		t.Fatalf("Kilo issues = %+v", issues)
	}
}

type fakeClient struct {
	instances []*pb.Instance
	panes     map[string]string
	controls  []string
	keys      []string
	onControl func(string, pb.ControlAction)
}

func (c *fakeClient) ListInstances(context.Context) ([]*pb.Instance, error) {
	return c.instances, nil
}

func (c *fakeClient) ViewPane(_ context.Context, req *pb.ViewPaneRequest) (*pb.ViewPaneResponse, error) {
	return &pb.ViewPaneResponse{Content: c.panes[req.Instance]}, nil
}

func (c *fakeClient) Control(_ context.Context, instance string, action pb.ControlAction) (*pb.ControlResponse, error) {
	c.controls = append(c.controls, instance+":"+action.String())
	if c.onControl != nil {
		c.onControl(instance, action)
	}
	return &pb.ControlResponse{Ok: true}, nil
}

func TestRunEscalatesOnlyUnhealthySessionsAndVerifiesRecovery(t *testing.T) {
	dead := &pb.Instance{Name: "dead", Agent: "opencode", Status: pb.Status_STATUS_DEAD}
	client := &fakeClient{
		instances: []*pb.Instance{
			dead,
			{Name: "healthy", Agent: "opencode", Status: pb.Status_STATUS_IDLE, TmuxSession: "healthy", Pid: 42},
		},
		panes: map[string]string{"healthy": "ready", "dead": "ready"},
	}
	client.onControl = func(instance string, action pb.ControlAction) {
		if instance == "dead" && action == pb.ControlAction_CONTROL_START {
			dead.Status = pb.Status_STATUS_IDLE
			dead.TmuxSession = "dead"
			dead.Pid = 99
		}
	}
	analyzer := &fakeAnalyzer{plan: Plan{Findings: []Finding{{Instance: "dead", Finding: "not running", Action: ActionStart}}}}
	report, err := Run(context.Background(), client, analyzer, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(analyzer.snapshots) != 1 || analyzer.snapshots[0].Name != "dead" {
		t.Fatalf("escalated snapshots = %+v", analyzer.snapshots)
	}
	if len(report.BeforeIssues) != 1 || len(report.AfterIssues) != 0 {
		t.Fatalf("report = %+v", report)
	}
	if !strings.Contains(report.Summary, "all recovered") {
		t.Fatalf("summary = %q", report.Summary)
	}
}

func (c *fakeClient) SendKeys(_ context.Context, req *pb.SendKeysRequest) (*pb.SendKeysResponse, error) {
	c.keys = append(c.keys, req.Instance+":"+strings.Join(req.Keys, ","))
	return &pb.SendKeysResponse{Ok: true}, nil
}

func TestRunAppliesConservativeRepairs(t *testing.T) {
	client := &fakeClient{
		instances: []*pb.Instance{
			{Name: "dead", Status: pb.Status_STATUS_DEAD},
			{Name: "menu", Agent: "claude-code", Status: pb.Status_STATUS_IDLE, TmuxSession: "menu", Pid: 2},
			{Name: "stuck", Status: pb.Status_STATUS_IDLE},
		},
		panes: map[string]string{
			"menu":  "Disconnect this session\nEnter to select · Esc to continue",
			"stuck": "fatal: connection closed\n",
		},
	}
	analyzer := &fakeAnalyzer{plan: Plan{
		Summary: "three sessions need help",
		Findings: []Finding{
			{Instance: "dead", Notable: true, Finding: "not running", Action: ActionStart},
			{Instance: "menu", Notable: true, Finding: "menu open", Action: ActionSendEscape},
			{Instance: "stuck", Notable: true, Finding: "terminal failure", Evidence: "fatal: connection closed", Action: ActionRestart},
		},
	}}

	report, err := Run(context.Background(), client, analyzer, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, want := strings.Join(client.controls, ","), "dead:CONTROL_START,stuck:CONTROL_RESTART"; got != want {
		t.Fatalf("controls = %q, want %q", got, want)
	}
	if got, want := strings.Join(client.keys, ","), "menu:Escape"; got != want {
		t.Fatalf("keys = %q, want %q", got, want)
	}
	if !report.Notable() {
		t.Fatal("report should be notable")
	}
}

func TestRunRejectsUnsafeRestart(t *testing.T) {
	client := &fakeClient{
		instances: []*pb.Instance{{Name: "busy", Status: pb.Status_STATUS_RUNNING}},
		panes:     map[string]string{"busy": "fatal: this text is part of a conversation"},
	}
	analyzer := &fakeAnalyzer{plan: Plan{Findings: []Finding{{
		Instance: "busy", Finding: "restart it", Evidence: "fatal: this text is part of a conversation", Action: ActionRestart,
	}}}}

	report, err := Run(context.Background(), client, analyzer, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(client.controls) != 0 {
		t.Fatalf("unsafe control was applied: %v", client.controls)
	}
	if len(report.Problems) != 1 || !strings.Contains(report.Problems[0], "only allowed for an idle session") {
		t.Fatalf("problems = %v", report.Problems)
	}
}

func TestRunReprobesBeforeApplyingRepair(t *testing.T) {
	// kilo (not claude-code) drives this: it's the vehicle for a
	// deterministic, pane-content-based remote-disconnected issue that
	// toggles on a mutation between diagnosis and repair. claude-code's own
	// remote-disconnected check is currently a permanent no-op — see
	// session.ClaudePaneRemoteConnected's doc comment — so it can no
	// longer produce the issue this test needs to flip.
	client := &fakeClient{
		instances: []*pb.Instance{{Name: "one", Agent: "kilo", Status: pb.Status_STATUS_IDLE, TmuxSession: "one", Pid: 42}},
		panes:     map[string]string{"one": "ctrl+p commands\nfatal: relay disconnected"},
	}
	analyzer := &fakeAnalyzer{
		plan: Plan{Findings: []Finding{{
			Instance: "one", Finding: "relay failed", Evidence: "fatal: relay disconnected", Action: ActionRestart,
		}}},
		onAnalyze: func() { client.panes["one"] = "ctrl+p commands\nfatal: relay disconnected\n◆ Remote" },
	}
	report, err := Run(context.Background(), client, analyzer, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(client.controls) != 0 {
		t.Fatalf("stale repair was applied: %v", client.controls)
	}
	if len(report.Outcomes) != 1 || !strings.Contains(report.Outcomes[0].Result, "changed since diagnosis") {
		t.Fatalf("outcomes = %+v", report.Outcomes)
	}
}

func TestRunSuppressesRepeatedIneffectiveRepair(t *testing.T) {
	client := &fakeClient{instances: []*pb.Instance{{Name: "dead", Status: pb.Status_STATUS_DEAD}}}
	analyzer := &fakeAnalyzer{plan: Plan{Findings: []Finding{{Instance: "dead", Action: ActionStart}}}}
	report, err := Run(context.Background(), client, analyzer, Options{RepairAttempts: map[string]RepairAttempt{
		"dead": {Fingerprint: "dead:session-dead", Action: ActionStart, ConsecutiveIneffective: MaxConsecutiveIneffectiveRepairs},
	}})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(client.controls) != 0 {
		t.Fatalf("suppressed repair was applied: %v", client.controls)
	}
	if len(report.Problems) != 1 || !strings.Contains(report.Problems[0], "suppressed after 2") {
		t.Fatalf("problems = %v", report.Problems)
	}
}

func TestValidateRestartRequiresCompatibleDeterministicIssue(t *testing.T) {
	snapshot := Snapshot{
		Status: "idle",
		Pane:   "fatal text",
		Issues: []HealthIssue{{Code: "refresh-failed"}},
	}
	err := validateRepair(snapshot, Finding{Action: ActionRestart, Evidence: "fatal text"})
	if err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateRepairRejectsConcurrentRefresh(t *testing.T) {
	snapshot := Snapshot{
		Status: "idle",
		Pane:   "fatal text",
		Issues: []HealthIssue{{Code: "remote-disconnected"}, {Code: "refresh-running"}},
	}
	err := validateRepair(snapshot, Finding{Action: ActionRestart, Evidence: "fatal text"})
	if err == nil || !strings.Contains(err.Error(), "refresh is still running") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunRejectsEscapeWithoutVisibleHint(t *testing.T) {
	client := &fakeClient{
		instances: []*pb.Instance{{Name: "prompt", Status: pb.Status_STATUS_IDLE}},
		panes:     map[string]string{"prompt": "> "},
	}
	analyzer := &fakeAnalyzer{plan: Plan{Findings: []Finding{{Instance: "prompt", Action: ActionSendEscape}}}}

	report, err := Run(context.Background(), client, analyzer, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(client.keys) != 0 || len(report.Problems) != 1 {
		t.Fatalf("keys = %v, problems = %v", client.keys, report.Problems)
	}
}

func TestRunCapsPaneAndDoesNotInspectDeadSession(t *testing.T) {
	client := &fakeClient{
		instances: []*pb.Instance{
			{Name: "alive", Status: pb.Status_STATUS_IDLE},
			{Name: "dead", Status: pb.Status_STATUS_DEAD},
		},
		panes: map[string]string{"alive": strings.Repeat("x", 2048)},
	}
	analyzer := &fakeAnalyzer{plan: Plan{Findings: []Finding{}}}

	if _, err := Run(context.Background(), client, analyzer, Options{MaxPaneBytes: 1024}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := analyzer.snapshots[0].Pane; len(got) > 1100 || !strings.HasPrefix(got, "[earlier pane output omitted]") {
		t.Fatalf("pane was not capped correctly: len=%d prefix=%q", len(got), got[:20])
	}
	if analyzer.snapshots[1].Pane != "" {
		t.Fatal("dead session pane should not be captured")
	}
}

func TestRunReturnsAnalyzerErrorAsNotableProblem(t *testing.T) {
	client := &fakeClient{instances: []*pb.Instance{{Name: "one", Status: pb.Status_STATUS_DEAD}}}
	analyzer := &fakeAnalyzer{err: errors.New("login expired")}
	report, err := Run(context.Background(), client, analyzer, Options{})
	if err == nil || !report.Notable() || !strings.Contains(report.Problems[0], "login expired") {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

func TestFormatNotificationNeutralizesMentions(t *testing.T) {
	report := Report{Summary: "found @everyone", Outcomes: []Outcome{{
		Instance: "one", Finding: "needs attention @here", Action: ActionNone, Notable: true, Result: "observed",
	}}}
	message := FormatNotification("host", report, nil)
	if strings.Contains(message, "@everyone") || strings.Contains(message, "@here") {
		t.Fatalf("Discord mentions were not neutralized: %q", message)
	}
}

func TestAmpUpdateDisabled(t *testing.T) {
	dir := t.TempDir()
	prev := discovery.EnvDir
	discovery.EnvDir = dir
	t.Cleanup(func() { discovery.EnvDir = prev })

	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name+".env"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("off", "AGENTMUX_AGENT=amp\nAGENTMUX_AMP_UPDATE=off\n")
	write("on", "AGENTMUX_AGENT=amp\nAGENTMUX_AMP_UPDATE=on\n")
	write("blank", "AGENTMUX_AGENT=amp\nAGENTMUX_AMP_UPDATE=\n")
	write("other", "AGENTMUX_AGENT=amp\n")

	for name, want := range map[string]bool{"off": true, "on": false, "blank": false, "other": false, "missing": false} {
		if got := ampUpdateDisabled(name); got != want {
			t.Errorf("ampUpdateDisabled(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestFormatNotificationGroupsByIssue(t *testing.T) {
	dead := func(n string) HealthIssue {
		return HealthIssue{Instance: n, Code: "session-dead", Summary: "session is not running"}
	}
	refresh := func(n string) HealthIssue {
		return HealthIssue{Instance: n, Code: "refresh-failed", Summary: "daily refresh failed"}
	}
	report := Report{
		Summary: "Found issues.",
		BeforeIssues: []HealthIssue{
			dead("scratch"), dead("foo"), dead("b"), refresh("task-x"), refresh("console"), refresh("family-llm"),
		},
		AfterIssues: []HealthIssue{refresh("task-x"), refresh("console"), refresh("family-llm"), dead("b")},
		Outcomes:    []Outcome{{Instance: "foo", Action: ActionRestart, Result: "restarted the idle session"}},
	}
	got := FormatNotification("host", report, nil)
	t.Log("\n" + got)
	broken1 := strings.Index(got, "✗ Broken (3): daily refresh failed")
	broken2 := strings.Index(got, "✗ Broken (1): session is not running — restart with `agentmux control -instance NAME -action restart`")
	fixed := strings.Index(got, "✓ Fixed (2): session is not running")
	if broken1 < 0 || broken2 < broken1 || fixed < broken2 {
		t.Fatalf("groups missing or misordered:\n%s", got)
	}
	for _, want := range []string{"   console, family-llm, task-x", "   foo (restarted the idle session), scratch"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if n := strings.Count(got, "daily refresh failed"); n != 1 {
		t.Errorf("shared issue printed %d times:\n%s", n, got)
	}
	if strings.Contains(got, "-instance console") || strings.Contains(got, "-instance b ") {
		t.Errorf("remedy not templated:\n%s", got)
	}
}

func TestFormatNotificationWrapsAndStaysWithinLimit(t *testing.T) {
	var report Report
	for i := 0; i < 200; i++ {
		n := fmt.Sprintf("session-%03d", i)
		report.AfterIssues = append(report.AfterIssues, HealthIssue{Instance: n, Code: "session-dead", Summary: "session is not running"})
		report.BeforeIssues = append(report.BeforeIssues, HealthIssue{Instance: n, Code: "session-dead", Summary: "session is not running"})
	}
	got := FormatNotification("host", report, nil)
	if len(got) > 2000 {
		t.Fatalf("message %d bytes exceeds Discord limit", len(got))
	}
	for _, line := range strings.Split(got, "\n") {
		if len(line) > 260 {
			t.Errorf("unwrapped line of %d bytes", len(line))
		}
	}
	small := Report{AfterIssues: report.AfterIssues[:30], BeforeIssues: report.BeforeIssues[:30]}
	out := FormatNotification("host", small, nil)
	if !strings.Contains(out, "session-029") || strings.Count(out, "\n") < 4 {
		t.Errorf("expected wrapped full list:\n%s", out)
	}
}

// A restart is refused when the pane, captured just before acting, has new
// output since diagnosis, even while the daemon still reports it idle (its
// activity capture can be a few seconds old).
func TestRunSkipsRestartWhenThePaneMoved(t *testing.T) {
	client := &fakeClient{
		instances: []*pb.Instance{{Name: "stuck", Status: pb.Status_STATUS_IDLE}},
		panes:     map[string]string{"stuck": "fatal: connection closed\n"},
	}
	analyzer := &fakeAnalyzer{
		plan: Plan{Findings: []Finding{{
			Instance: "stuck", Finding: "terminal failure", Evidence: "fatal: connection closed", Action: ActionRestart,
		}}},
		onAnalyze: func() { client.panes["stuck"] = "fatal: connection closed\nretrying...\n" },
	}
	report, err := Run(context.Background(), client, analyzer, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(client.controls) != 0 {
		t.Fatalf("restarted a pane that moved: %v", client.controls)
	}
	if len(report.Outcomes) != 1 || !strings.Contains(report.Outcomes[0].Result, "new output") {
		t.Fatalf("outcomes = %+v", report.Outcomes)
	}
}
