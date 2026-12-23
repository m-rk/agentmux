package ops

import (
	"context"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/safesend"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

func TestValidTaskID(t *testing.T) {
	for id, want := range map[string]bool{
		"AMUX-147": true, "FORG-16": true, "UP-42": true, "A1-9": true,
		"": false, "amux-147": false, "AMUX": false, "AMUX-": false, "AMUX-0": false,
		"AMUX-01": false, "-147": false, "AMUX-147 ": false, "AMUX-1-2": false, "AMUX-1\n": false,
	} {
		if got := ValidTaskID(id); got != want {
			t.Errorf("ValidTaskID(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestCreateRecordsTask(t *testing.T) {
	c := newCreateEnv(t)
	req := c.req()
	req.Task = "AMUX-147"
	res, err := c.env.Create(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.TaskID != "AMUX-147" {
		t.Errorf("result task_id = %q", res.TaskID)
	}
	if got := TaskIDOf("task-1"); got != "AMUX-147" {
		t.Errorf("registry %s = %q", TaskIDKey, got)
	}

	// Reused without -task: the recorded task stays.
	res, err = c.env.Create(context.Background(), c.req())
	if err != nil || res.Created || res.TaskID != "AMUX-147" {
		t.Fatalf("reuse without task: %+v, %v", res, err)
	}
	// Reused for another task: the record follows it, like the branch.
	req.Task = "AMUX-148"
	if res, err = c.env.Create(context.Background(), req); err != nil || res.TaskID != "AMUX-148" {
		t.Fatalf("reuse with task: %+v, %v", res, err)
	}
}

func TestCreateWithoutTaskRecordsNone(t *testing.T) {
	c := newCreateEnv(t)
	res, err := c.env.Create(context.Background(), c.req())
	if err != nil {
		t.Fatal(err)
	}
	fields, err := session.ReadRegistry("task-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fields[TaskIDKey]; ok || res.TaskID != "" {
		t.Errorf("task recorded without -task: registry %q, result %q", fields[TaskIDKey], res.TaskID)
	}
}

func TestCreateRefusesBadTask(t *testing.T) {
	c := newCreateEnv(t)
	req := c.req()
	req.Task = "amux 147"
	_, err := c.env.Create(context.Background(), req)
	wantReason(t, err, safesend.ReasonInvalid)
	if len(c.d.created) != 0 {
		t.Errorf("bad task still created %d instances", len(c.d.created))
	}
}

func TestCreateDryRunPlansTask(t *testing.T) {
	c := newCreateEnv(t)
	req := c.req()
	req.Task, req.DryRun = "AMUX-147", true
	res, err := c.env.Create(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(res.Plan, "\n"), "record task AMUX-147") {
		t.Errorf("plan = %q", res.Plan)
	}
	if got := TaskIDOf("task-1"); got != "" {
		t.Errorf("dry run recorded task %q", got)
	}
}

func TestCreateRecordsCPURole(t *testing.T) {
	c := newCreateEnv(t)
	if _, err := c.env.Create(context.Background(), c.req()); err != nil {
		t.Fatal(err)
	}
	if got := session.CPURoleOf("task-1"); got != session.CPURoleBuilder {
		t.Errorf("default role %q, want builder", got)
	}
	req := c.req()
	req.CPURole = session.CPURoleChat
	if _, err := c.env.Create(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := session.CPURoleOf("task-1"); got != session.CPURoleChat {
		t.Errorf("-cpu-role chat recorded %q", got)
	}
	req.CPURole = "turbo"
	_, err := c.env.Create(context.Background(), req)
	wantReason(t, err, safesend.ReasonInvalid)
}

func TestCreateDryRunRecordsNoCPURole(t *testing.T) {
	c := newCreateEnv(t)
	req := c.req()
	req.DryRun = true
	if _, err := c.env.Create(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := session.CPURoleOf("task-1"); got != "" {
		t.Errorf("dry run recorded role %q", got)
	}
}
