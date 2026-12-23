package daemoninstall

import (
	"fmt"
	"strings"
	"testing"

	"github.com/m-rk/agentmux/daemon/internal/gateway"
)

func TestDoctorSystemdScheduleFollowsRefresh(t *testing.T) {
	service := fmt.Sprintf(doctorUnitTemplate, binPath)
	for _, want := range []string{
		"After=agentmuxd.service network-online.target",
		"ExecStart=/usr/local/bin/agentmux doctor",
		"TimeoutStartSec=15min",
	} {
		if !strings.Contains(service, want) {
			t.Errorf("service is missing %q", want)
		}
	}
	timer := fmt.Sprintf(doctorTimerTemplate, "03:30")
	if !strings.Contains(timer, "OnCalendar=*-*-* 03:30:00 Australia/Perth") {
		t.Fatal("doctor timer must run after the default 03:00 refresh")
	}
	if !strings.Contains(timer, "Persistent=true") {
		t.Fatal("doctor timer should catch up after host downtime")
	}
}

func TestDoctorSystemdNamesDoNotOverlapInstanceUnits(t *testing.T) {
	if strings.HasPrefix(doctorUnitName, "agentmux-") || strings.HasPrefix(doctorTimerName, "agentmux-") {
		t.Fatalf("doctor units overlap the agentmux-<instance> namespace: %s / %s", doctorUnitName, doctorTimerName)
	}
	if strings.HasPrefix(gcUnitName, "agentmux-") || strings.HasPrefix(gcTimerName, "agentmux-") {
		t.Fatalf("gc units overlap the agentmux-<instance> namespace: %s / %s", gcUnitName, gcTimerName)
	}
}

func TestGCSystemdSchedule(t *testing.T) {
	service := fmt.Sprintf(gcUnitTemplate, binPath)
	for _, want := range []string{
		"After=agentmuxd.service network-online.target",
		"Requires=agentmuxd.service",
		"ExecStart=/usr/local/bin/agentmux gc -host local\n",
		"TimeoutStartSec=15min",
	} {
		if !strings.Contains(service, want) {
			t.Errorf("gc service is missing %q", want)
		}
	}
	if !strings.Contains(gcTimerTemplate, "OnCalendar=daily") {
		t.Error("gc timer should run daily")
	}
	if !strings.Contains(gcTimerTemplate, "Persistent=true") {
		t.Error("gc timer should catch up after host downtime")
	}
}

func TestTaskcheckBrokerUnitIsNarrow(t *testing.T) {
	service := fmt.Sprintf(taskcheckServiceTemplate, binPath)
	if !strings.Contains(service, "ExecStart=/usr/local/bin/agentmux taskcheck-broker serve") || strings.Contains(service, "agentmuxd.sock") {
		t.Fatalf("broker service does not have a dedicated entry point: %s", service)
	}
}

// `systemctl enable` only makes a unit start at boot when it has an [Install]
// section; without one the broker was "static" and stayed down after a reboot.
func TestTaskcheckBrokerUnitStartsWithTheDaemon(t *testing.T) {
	service := fmt.Sprintf(taskcheckServiceTemplate, binPath)
	_, install, ok := strings.Cut(service, "\n[Install]\n")
	if !ok {
		t.Fatalf("broker service has no [Install] section, so enable cannot start it at boot:\n%s", service)
	}
	if strings.TrimSpace(install) != "WantedBy=agentmuxd.service" {
		t.Errorf("[Install] = %q, want WantedBy=agentmuxd.service", strings.TrimSpace(install))
	}
	for _, want := range []string{"After=agentmuxd.service", "Requires=agentmuxd.service"} {
		if !strings.Contains(service, "\n"+want+"\n") {
			t.Errorf("broker service lacks %s", want)
		}
	}
}

func TestProbeTimerIsHourlyAndRunsAsTheOperator(t *testing.T) {
	service := fmt.Sprintf(probeUnitTemplate, "op", binPath)
	for _, want := range []string{"User=op", "ExecStart=/usr/local/bin/agentmux models probe", "Type=oneshot"} {
		if !strings.Contains(service, want) {
			t.Errorf("probe service is missing %q", want)
		}
	}
	if strings.Contains(service, "Requires=agentmuxd.service") {
		t.Error("the probe needs no daemon: it must not start or stop with it")
	}
	if !strings.Contains(probeTimerTemplate, "OnCalendar=hourly") {
		t.Error("probe timer should run hourly")
	}
	if strings.Contains(probeTimerTemplate, "Persistent=true") {
		t.Error("a missed hourly probe is not worth catching up")
	}
	if strings.HasPrefix(probeTimerName, "agentmux-") || !strings.HasSuffix(probeUnitPath, "agentmuxd-probe.service") {
		t.Errorf("probe units overlap the agentmux-<instance> namespace: %s", probeTimerName)
	}
	if probeUnitPath != gateway.ProbeUnitPath {
		t.Errorf("the gateway reads %s, install writes %s", gateway.ProbeUnitPath, probeUnitPath)
	}
}

func TestProbeRunUserNeedsARealNonRootSudoUser(t *testing.T) {
	t.Setenv("SUDO_USER", "")
	if ProbeRunUser() != "" {
		t.Error("no sudo user")
	}
	t.Setenv("SUDO_USER", "root")
	if ProbeRunUser() != "" {
		t.Error("root is not the operator")
	}
	t.Setenv("SUDO_USER", "no-such-user-amux139")
	if ProbeRunUser() != "" {
		t.Error("unknown user")
	}
}

func TestExecStartArgv(t *testing.T) {
	bin, args, err := execStartArgv([]byte("[Service]\nType=oneshot\nExecStart=/usr/local/bin/agentmux gc -host local\n"), "x.service")
	if err != nil || bin != "/usr/local/bin/agentmux" || strings.Join(args, " ") != "gc -host local" {
		t.Errorf("bin=%q args=%q err=%v", bin, args, err)
	}
	if _, _, err := execStartArgv([]byte("[Service]\n"), "x.service"); err == nil {
		t.Error("a unit without ExecStart must be an error")
	}
}

// The daemon answers every status and list the apps ask for, so it gets a
// bigger share of a busy host than the instances it serves.
func TestDaemonUnitHasHighCPUWeight(t *testing.T) {
	if unit := fmt.Sprintf(unitTemplate, binPath, "/run/agentmux/agentmuxd.sock"); !strings.Contains(unit, "\nCPUWeight=500\n") {
		t.Errorf("daemon unit has no CPUWeight=500:\n%s", unit)
	}
}
