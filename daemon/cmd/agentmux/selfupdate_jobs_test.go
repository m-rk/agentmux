package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/probe"
)

// fakeJobs answers gc dry runs and `models probe -dry-run -json` the way a
// host would, recording what ran.
type fakeJobs struct {
	gcOut   string
	gcErr   error
	probe   string
	probeEr error
	ran     []string
}

func (f *fakeJobs) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.ran = append(f.ran, name+" "+strings.Join(args, " "))
	if len(args) > 0 && args[0] == "gc" {
		return []byte(f.gcOut), f.gcErr
	}
	return []byte(f.probe), f.probeEr
}

func gcJob(args ...string) func() (string, []string, error) {
	return func() (string, []string, error) { return "/opt/agentmux/bin/agentmux", args, nil }
}

const oneTarget = `{"targets":[{"provider":"claude","label":"Claude","runner":"claude-code","model":"haiku"}]}`

// The faults AMUX-145 fixed, as the smoke check now sees them: the old gc
// job (every host, refused by the hub's gateway) and a probe with nothing
// to probe.
func TestSmokeJobsCatchOldGCJobAndEmptyProbe(t *testing.T) {
	f := &fakeJobs{
		gcOut: "gc: hub: forbidden: gc is not permitted\n", gcErr: errors.New("exit status 1"),
		probe: `{"targets":[]}`,
	}
	got := selfUpdateSmokeJobs(context.Background(), "/opt/agentmux/bin/agentmux", gcJob("gc"), f.run)
	if len(got) != 2 {
		t.Fatalf("warnings = %q, want gc then probe", got)
	}
	if !strings.Contains(got[0], "gc job (gc) fails its dry run") || !strings.Contains(got[0], "forbidden") {
		t.Errorf("gc warning = %q", got[0])
	}
	if !strings.Contains(got[1], "nothing to probe") {
		t.Errorf("probe warning = %q", got[1])
	}
	if f.ran[0] != "/opt/agentmux/bin/agentmux gc -dry-run" || f.ran[1] != "/opt/agentmux/bin/agentmux models probe -dry-run -json" {
		t.Errorf("ran %q", f.ran)
	}
}

func TestSmokeJobsQuietWhenHealthy(t *testing.T) {
	f := &fakeJobs{probe: oneTarget}
	if got := selfUpdateSmokeJobs(context.Background(), "/opt/agentmux/bin/agentmux", gcJob("gc", "-host", "local"), f.run); len(got) != 0 {
		t.Errorf("warnings = %q, want none", got)
	}
	if f.ran[0] != "/opt/agentmux/bin/agentmux gc -host local -dry-run" {
		t.Errorf("gc ran %q", f.ran[0])
	}
}

func TestSmokeJobsReportUnreadableJobAndProbe(t *testing.T) {
	f := &fakeJobs{probe: "flag provided but not defined: -dry-run\n", probeEr: errors.New("exit status 2")}
	missing := func() (string, []string, error) { return "", nil, errors.New("no gc plist") }
	got := selfUpdateSmokeJobs(context.Background(), "/opt/agentmux/bin/agentmux", missing, f.run)
	if len(got) != 2 || !strings.Contains(got[0], "no gc plist") || !strings.Contains(got[1], "-dry-run: exit status 2") {
		t.Errorf("warnings = %q", got)
	}
}

func TestPrintProbeTargets(t *testing.T) {
	var b bytes.Buffer
	printProbeTargets(&b, nil, true)
	if strings.TrimSpace(b.String()) != `{"targets":[]}` {
		t.Errorf("empty json = %q", b.String())
	}
	b.Reset()
	printProbeTargets(&b, []probe.Target{{Provider: "ollama", Runner: "kilo", Model: "ollama/m", Instance: "box-kilo"}}, false)
	if strings.TrimSpace(b.String()) != "ollama: kilo ollama/m via box-kilo" {
		t.Errorf("text = %q", b.String())
	}
}
