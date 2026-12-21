//go:build linux

package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

const (
	senderHelperEnv = "AGENTMUX_TEST_SENDER_HELPER"
	senderRootEnv   = "AGENTMUX_TEST_SENDER_ROOT"
	senderAddrEnv   = "AGENTMUX_TEST_SENDER_ADDR"
)

// TestSendAmpRunSurvivesSenderServiceStop is AMUX-163's regression test: a
// send runs inside a transient systemd sender unit, and stopping that unit
// must not stop the amp run the send started. The run has to get its own
// scope (under the instance's name) rather than inherit the sender's cgroup.
func TestSendAmpRunSurvivesSenderServiceStop(t *testing.T) {
	if os.Getenv(senderHelperEnv) == "1" {
		senderHelper(t)
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("systemd scope isolation is Linux-only")
	}
	if os.Geteuid() == 0 {
		t.Skip("needs an unprivileged systemd user manager")
	}
	sd := requireUserSystemd(t)

	c := newSendEnv(t)
	root := filepath.Dir(c.home)
	thread := "T-77777777-7777-4777-8777-777777777777"
	logDir := filepath.Join(c.home, ".local", "state", "agentmux", "sessions", "probe")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "amp-run-"+thread+".jsonl")
	if err := os.WriteFile(logPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	binDir := filepath.Join(c.home, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cgroupFile := filepath.Join(root, "amp.cgroup")
	survivedFile := filepath.Join(root, "amp.survived")
	// The fake amp answers the unarchive step immediately, then for the
	// actual run records its cgroup, prints init, waits long enough for the
	// sender to be stopped, and only then prints its success result and the
	// survival marker.
	fakeAmp := "#!/bin/sh\n" +
		"for a in \"$@\"; do [ \"$a\" = \"--unarchive\" ] && exit 0; done\n" +
		"cat /proc/$$/cgroup > \"" + cgroupFile + "\"\n" +
		"printf '%s\\n' '{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"" + thread + "\"}'\n" +
		"sleep 4\n" +
		"printf '%s\\n' '{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"ok\"}'\n" +
		"echo survived > \"" + survivedFile + "\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "amp"), []byte(fakeAmp), 0o755); err != nil {
		t.Fatal(err)
	}

	unit := fmt.Sprintf("agentmux-test-sender-%d-%d.service", os.Getpid(), time.Now().UnixNano())
	args := []string{"--user", "--quiet", "--collect", "--unit=" + unit}
	for _, kv := range []string{
		senderHelperEnv + "=1",
		senderRootEnv + "=" + root,
		senderAddrEnv + "=" + localAddr(thread),
		"HOME=" + c.home,
		"PATH=" + os.Getenv("PATH"),
		"XDG_RUNTIME_DIR=" + sd.runtime,
		"DBUS_SESSION_BUS_ADDRESS=" + sd.bus,
	} {
		args = append(args, "--setenv="+kv)
	}
	args = append(args, "--", os.Args[0], "-test.run=^TestSendAmpRunSurvivesSenderServiceStop$")
	start := exec.Command("systemd-run", args...)
	start.Env = sd.env()
	if out, err := start.CombinedOutput(); err != nil {
		t.Fatalf("starting sender unit %s: %v: %s", unit, err, out)
	}
	t.Cleanup(func() {
		cleanup := exec.Command("systemctl", "--user", "stop", unit)
		cleanup.Env = sd.env()
		_ = cleanup.Run()
		session.StopAmpRuns("probe", filepath.Join(root, "work"))
	})

	waitForFile(t, filepath.Join(root, "sent"), 20*time.Second)
	var res SendResult
	data, err := os.ReadFile(filepath.Join(root, "send.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("send result %q: %v", data, err)
	}
	if !res.OK || res.Thread != thread {
		t.Fatalf("send through sender service = %+v, want ok on %s", res, thread)
	}

	waitForFile(t, cgroupFile, 10*time.Second)
	cgroup, err := os.ReadFile(cgroupFile)
	if err != nil {
		t.Fatal(err)
	}
	cg := strings.TrimSpace(string(cgroup))
	if !strings.Contains(cg, "agentmux-probe-run-") || !strings.HasSuffix(cg, ".scope") {
		t.Fatalf("amp run cgroup = %q, want its own agentmux-probe-run-*.scope", cg)
	}
	if strings.Contains(cg, strings.TrimSuffix(unit, ".service")) {
		t.Fatalf("amp run cgroup = %q, still inside the sender unit", cg)
	}

	stop := exec.Command("systemctl", "--user", "stop", unit)
	stop.Env = sd.env()
	if out, err := stop.CombinedOutput(); err != nil {
		t.Fatalf("stopping sender unit %s: %v: %s", unit, err, out)
	}
	waitForFile(t, survivedFile, 20*time.Second)

	deadline := time.Now().Add(10 * time.Second)
	for {
		if st := session.AmpRunStateOf(logPath); st.State == "done" {
			break
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(logPath)
			t.Fatalf("survived run did not reach done: log %s", log)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// senderHelper is the test process running inside the transient sender
// service: it sends the message, records the result and stays alive until
// the parent stops the unit.
func senderHelper(t *testing.T) {
	root := os.Getenv(senderRootEnv)
	t.Setenv("HOME", filepath.Join(root, "home"))
	discovery.EnvDir = filepath.Join(root, "env")
	res := Env{}.Send(context.Background(), SendRequest{
		Address: os.Getenv(senderAddrEnv), Text: "carry on", Via: "relayed", By: "orchestrator",
	})
	data, _ := json.Marshal(res)
	if err := os.WriteFile(filepath.Join(root, "send.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sent"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Second)
}

type userSystemd struct {
	runtime string
	bus     string
}

func (u userSystemd) env() []string {
	out := make([]string, 0, len(os.Environ())+2)
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "XDG_RUNTIME_DIR=") || strings.HasPrefix(e, "DBUS_SESSION_BUS_ADDRESS=") {
			continue
		}
		out = append(out, e)
	}
	return append(out, "XDG_RUNTIME_DIR="+u.runtime, "DBUS_SESSION_BUS_ADDRESS="+u.bus)
}

func requireUserSystemd(t *testing.T) userSystemd {
	t.Helper()
	for _, bin := range []string{"systemd-run", "systemctl"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("systemd %s not installed", bin)
		}
	}
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" || !pathExists(filepath.Join(rt, "bus")) {
		rt = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	bus := filepath.Join(rt, "bus")
	if !pathExists(bus) {
		t.Skip("no systemd user manager bus")
	}
	u := userSystemd{runtime: rt, bus: "unix:path=" + bus}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	probe := exec.CommandContext(ctx, "systemd-run", "--user", "--quiet", "--collect", "--scope", "--", "/bin/sh", "-c", "exit 0")
	probe.Env = u.env()
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("cannot create a user systemd scope: %v: %s", err, out)
	}
	return u
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func waitForFile(t *testing.T, path string, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s did not appear within %s", path, within)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
