package main

import (
	"bufio"
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/gatewayapi"
)

// TestGatewayStopHelper isn't a test: it is the gateway program that
// TestGatewayStopAnswersOpenRequest starts and stops.
func TestGatewayStopHelper(t *testing.T) {
	grants := os.Getenv("GATEWAY_STOP_HELPER_GRANTS")
	if grants == "" {
		t.Skip("only runs as a helper process")
	}
	runGatewayRun([]string{"-listen", "127.0.0.1:0", "-insecure-test-grants", grants,
		"-socket", grants + ".sock", "-jobs", grants + ".jobs"})
	os.Exit(0)
}

// A real gateway process is told to stop while it is still reading a request.
// The caller gets its answer, and then the process exits cleanly.
func TestGatewayStopAnswersOpenRequest(t *testing.T) {
	dir := t.TempDir()
	grants := filepath.Join(dir, "grants.json")
	if err := os.WriteFile(grants, []byte(`[{"ops": ["`+gatewayapi.OpSelfUpdateLog+`"], "sessions": ["*@*"]}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestGatewayStopHelper$")
	cmd.Env = append(os.Environ(), "GATEWAY_STOP_HELPER_GRANTS="+grants, "HOME="+dir)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()

	var addr string
	logs := bufio.NewScanner(stderr)
	for addr == "" && logs.Scan() {
		if _, rest, ok := strings.Cut(logs.Text(), "listening on "); ok {
			addr, _, _ = strings.Cut(rest, " ")
		}
	}
	if addr == "" {
		t.Fatal("the gateway never said where it listens")
	}
	exited := make(chan error, 1)
	go func() {
		io.Copy(io.Discard, stderr)
		exited <- cmd.Wait()
	}()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(8 * time.Second))
	// The server answers "100 Continue" once the handler reads the body, so
	// the request is known to be open before the stop.
	io.WriteString(conn, "POST "+gatewayapi.Path(gatewayapi.OpSelfUpdateLog)+" HTTP/1.1\r\nHost: gateway\r\nContent-Length: 2\r\nExpect: 100-continue\r\n\r\n")
	answers := bufio.NewReader(conn)
	if line, err := answers.ReadString('\n'); err != nil || !strings.Contains(line, "100") {
		t.Fatalf("waiting for 100 Continue: %q, %v", line, err)
	}
	answers.ReadString('\n')

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitRefused(t, addr)
	// Time for a process that doesn't wait to be gone.
	select {
	case err := <-exited:
		t.Fatalf("the gateway exited with a request open: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	io.WriteString(conn, "{}")
	resp, err := http.ReadResponse(answers, nil)
	if err != nil {
		t.Fatalf("the open request got no answer: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Errorf("answer = %d %q, %v; want a whole 200", resp.StatusCode, body, err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("exit: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the gateway still runs after its last answer")
	}
}

func waitRefused(t *testing.T, addr string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			return
		}
		c.Close()
	}
	t.Fatal("the gateway still takes new connections after the stop")
}

// A request that never ends holds up the stop for the wait and no longer.
func TestServeGatewayStopLimit(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	open, never := make(chan struct{}), make(chan struct{})
	defer close(never)
	// It ignores its cancelled context too.
	srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(open)
		<-never
	})}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var logged strings.Builder
	done := make(chan error, 1)
	const wait = 200 * time.Millisecond
	go func() { done <- serveGateway(ctx, srv, ln, wait, log.New(&logged, "", 0)) }()
	caller := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err == nil {
			resp.Body.Close()
		}
		caller <- err
	}()
	<-open
	start := time.Now()
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serveGateway: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a request that never ends held up the stop")
	}
	if took := time.Since(start); took < wait {
		t.Errorf("gave up after %v, want %v", took, wait)
	}
	if !strings.Contains(logged.String(), "still open") {
		t.Errorf("nothing logged about the open request: %q", logged.String())
	}
	if err := <-caller; err == nil {
		t.Error("the unfinished request got an answer")
	}
}

// A server that fails by itself is reported at once, not waited on.
func TestServeGatewayReportsServeError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if err := serveGateway(context.Background(), &http.Server{}, ln, time.Minute, log.New(io.Discard, "", 0)); err == nil {
		t.Error("no error for a closed listener")
	}
}
