package dailycheck

import (
	"context"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/pb"
)

func TestCommandsAreCodexIdle(t *testing.T) {
	idle := []string{"sh -c while :; do sleep 3600; done codex-idle", "sleep 3600"}
	if !commandsAreCodexIdle(idle) {
		t.Error("idle placeholder tree not detected")
	}
	running := append(append([]string{}, idle...), "/home/u/.npm-global/bin/codex exec task")
	if commandsAreCodexIdle(running) {
		t.Error("tree with live codex treated as placeholder")
	}
	if commandsAreCodexIdle([]string{"bash"}) {
		t.Error("plain shell treated as placeholder")
	}
}

func TestCodexIdlePlaceholderSkipsPaneEmpty(t *testing.T) {
	prev := codexIdlePlaceholder
	t.Cleanup(func() { codexIdlePlaceholder = prev })
	for _, idle := range []bool{true, false} {
		codexIdlePlaceholder = func(context.Context, *pb.Instance) bool { return idle }
		client := &fakeClient{instances: []*pb.Instance{{Name: "cx", Agent: "codex", TmuxSession: "s", Pid: 5, Status: pb.Status_STATUS_RUNNING}}}
		_, issues, err := collectHealth(context.Background(), client, Options{MaxPaneBytes: 1024})
		if err != nil {
			t.Fatal(err)
		}
		has := false
		for _, i := range issues {
			has = has || i.Code == "pane-empty"
		}
		if has == idle {
			t.Errorf("idle=%v: pane-empty present=%v", idle, has)
		}
	}
}

// A session someone stopped has nothing to report or repair; one that died does.
func TestRunLeavesOutSessionsStoppedOnPurpose(t *testing.T) {
	saved := stoppedOnPurpose
	defer func() { stoppedOnPurpose = saved }()
	stoppedOnPurpose = func(_ context.Context, i *pb.Instance) bool { return i.Name == "stopped" }

	client := &fakeClient{instances: []*pb.Instance{
		{Name: "died", Status: pb.Status_STATUS_DEAD},
		{Name: "stopped", Status: pb.Status_STATUS_DEAD},
	}}
	_, issues, err := collectHealth(context.Background(), client, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 || issues[0].Instance != "died" {
		t.Errorf("issues = %+v, want only the session that died", issues)
	}

	client.instances = client.instances[1:]
	report, err := Run(context.Background(), client, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Stopped) != 1 || report.Checked != 0 || len(report.BeforeIssues) != 0 {
		t.Errorf("report = %+v, want one stopped session and no issues", report)
	}
}
