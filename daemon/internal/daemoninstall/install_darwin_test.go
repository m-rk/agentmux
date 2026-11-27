package daemoninstall

import (
	"encoding/xml"
	"fmt"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/launchagent"
)

func TestDoctorLaunchAgentScheduleFollowsRefresh(t *testing.T) {
	plist := fmt.Sprintf(doctorPlistTemplate, doctorLabel, "/tmp/agentmux", 3, 30, "/tmp/log", "/tmp/log")
	if err := xml.Unmarshal([]byte(plist), new(any)); err != nil {
		t.Fatalf("doctor plist is not valid XML: %v", err)
	}
	for _, want := range []string{
		"<string>doctor</string>",
		"<key>Hour</key>\n        <integer>3</integer>",
		"<key>Minute</key>\n        <integer>30</integer>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist is missing %q", want)
		}
	}
}

func TestDoctorLaunchAgentDoesNotOverlapInstanceLabels(t *testing.T) {
	if strings.HasPrefix(doctorLabel, "com.agentmux.") {
		t.Fatalf("doctor label overlaps the com.agentmux.<instance> namespace: %s", doctorLabel)
	}
}

func TestProbeLaunchAgentRunsHourly(t *testing.T) {
	plist := fmt.Sprintf(probePlistTemplate, probeLabel, "/tmp/agentmux", "/tmp/log", "/tmp/log")
	if err := xml.Unmarshal([]byte(plist), new(any)); err != nil {
		t.Fatalf("probe plist is not valid XML: %v", err)
	}
	for _, want := range []string{"<string>models</string>\n        <string>probe</string>", "<key>StartInterval</key>\n    <integer>3600</integer>"} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist is missing %q", want)
		}
	}
	if strings.HasPrefix(probeLabel, "com.agentmux.") {
		t.Fatalf("probe label overlaps the com.agentmux.<instance> namespace: %s", probeLabel)
	}
}

// The daemon, doctor, gc and probe jobs start the binary through the
// launcher, so an update does not change what launchd registered (AMUX-143).
func TestLaunchAgentsUseLauncher(t *testing.T) {
	for name, plist := range map[string]string{
		"daemon": fmt.Sprintf(plistTemplate, label, "/tmp/agentmux", "/tmp/sock", "/tmp/log", "/tmp/log"),
		"doctor": fmt.Sprintf(doctorPlistTemplate, doctorLabel, "/tmp/agentmux", 3, 30, "/tmp/log", "/tmp/log"),
		"gc":     fmt.Sprintf(gcPlistTemplate, gcLabel, "/tmp/agentmux", "/tmp/log", "/tmp/log"),
		"probe":  fmt.Sprintf(probePlistTemplate, probeLabel, "/tmp/agentmux", "/tmp/log", "/tmp/log"),
	} {
		argv := launchagent.ProgramArguments([]byte(plist))
		if !launchagent.Launched(argv) || argv[3] != "/tmp/agentmux" {
			t.Errorf("%s ProgramArguments = %q", name, argv)
		}
	}
}

// The daily gc job collects this host only: a hosts.yaml listing other
// hosts must not send it to their gateways, which refuse gc (AMUX-145).
func TestGCJobCollectsLocalHostOnly(t *testing.T) {
	plist := fmt.Sprintf(gcPlistTemplate, gcLabel, "/opt/agentmux/bin/agentmux", "/var/empty/log", "/var/empty/log")
	argv := launchagent.ProgramArguments([]byte(plist))
	if !launchagent.Launched(argv) {
		t.Fatalf("gc job does not use the launcher: %q", argv)
	}
	got := argv[3:]
	want := []string{"/opt/agentmux/bin/agentmux", "gc", "-host", "local"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("gc job args = %q, want %q", got, want)
	}
}

func TestJobArgvSplitsLauncherAndPlainArgv(t *testing.T) {
	plist := fmt.Sprintf(gcPlistTemplate, gcLabel, "/opt/agentmux/bin/agentmux", "/var/empty/log", "/var/empty/log")
	bin, args, err := jobArgv(launchagent.ProgramArguments([]byte(plist)), "gc.plist")
	if err != nil || bin != "/opt/agentmux/bin/agentmux" || strings.Join(args, " ") != "gc -host local" {
		t.Fatalf("bin=%q args=%q err=%v", bin, args, err)
	}
	bin, args, err = jobArgv([]string{"/opt/agentmux/bin/agentmux", "gc"}, "old.plist")
	if err != nil || bin != "/opt/agentmux/bin/agentmux" || strings.Join(args, " ") != "gc" {
		t.Fatalf("plain argv: bin=%q args=%q err=%v", bin, args, err)
	}
	if _, _, err := jobArgv(nil, "empty.plist"); err == nil {
		t.Fatal("no ProgramArguments must be an error")
	}
}
