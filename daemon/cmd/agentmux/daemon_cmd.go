package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/m-rk/agentmux/daemon/internal/daemoninstall"
	"github.com/m-rk/agentmux/daemon/internal/daemonserver"
	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/liveguard"
	"github.com/m-rk/agentmux/daemon/internal/pb"
	"github.com/m-rk/agentmux/daemon/internal/provision"
	"github.com/m-rk/agentmux/daemon/internal/session"
)

func runDaemonCmd(args []string) {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: agentmux daemon <install|uninstall|status|run>")
		os.Exit(1)
	}
	switch args[0] {
	case "install":
		// Installing the daemon rewrites host services: never from a task
		// session (see liveguard).
		if err := liveguard.Check(); err != nil {
			log.Fatalf("daemon install: %v", err)
		}
		fs := flag.NewFlagSet("daemon install", flag.ExitOnError)
		doctorTime := fs.String("doctor-time", daemoninstall.DefaultDoctorTime, "daily doctor time in HH:MM (after the refresh window)")
		fs.Parse(args[1:])
		if err := daemoninstall.Install(*doctorTime); err != nil {
			log.Fatalf("daemon install: %v", err)
		}
	case "uninstall":
		if err := daemoninstall.Uninstall(); err != nil {
			log.Fatalf("daemon uninstall: %v", err)
		}
	case "status":
		status, err := daemoninstall.Status()
		if err != nil {
			log.Fatalf("daemon status: %v", err)
		}
		fmt.Println(status)
	case "run":
		runDaemon(args[1:])
	default:
		fmt.Fprintf(os.Stderr, "unknown daemon subcommand %q\n", args[0])
		os.Exit(1)
	}
}

// runDaemon is `agentmux daemon run`: the foreground daemon process
// (formerly the standalone agentmuxd binary). This is what the unit
// installed by `agentmux daemon install` execs.
func runDaemon(args []string) {
	fs := flag.NewFlagSet("daemon run", flag.ExitOnError)
	socketPath := fs.String("socket", daemoninstall.SocketPath(), "Unix socket to listen on")
	listenAddr := fs.String("listen", "", "TCP address to also listen on, e.g. the host's Tailscale IP:port (disabled if empty). No TLS/auth is applied here; restrict access via tailnet ACLs.")
	envDir := fs.String("env-dir", discovery.EnvDir, "directory to read instance *.env files from (override for testing without root)")
	fs.Parse(args)
	discovery.EnvDir = *envDir

	// One-time self-heal for registry files left root-owned by
	// provisioning that predates chownRegistryForUser, so hosts that
	// already existed before that fix shipped don't stay broken — see
	// registry_owner_linux.go.
	provision.SelfHealRegistryOwnership()

	if err := os.Remove(*socketPath); err != nil && !os.IsNotExist(err) {
		log.Fatalf("removing stale socket %s: %v", *socketPath, err)
	}

	unixLis, err := net.Listen("unix", *socketPath)
	if err != nil {
		log.Fatalf("listening on %s: %v", *socketPath, err)
	}
	if err := os.Chmod(*socketPath, 0o666); err != nil {
		log.Printf("warning: could not chmod %s: %v", *socketPath, err)
	}

	go syncCPUWeights()

	grpcServer := grpc.NewServer()
	pb.RegisterAgentmuxDaemonServer(grpcServer, daemonserver.New())

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		log.Printf("agentmuxd listening on %s", *socketPath)
		if err := grpcServer.Serve(unixLis); err != nil {
			log.Fatalf("serve %s: %v", *socketPath, err)
		}
	}()

	if *listenAddr != "" {
		tcpLis, err := net.Listen("tcp", *listenAddr)
		if err != nil {
			log.Fatalf("listening on %s: %v", *listenAddr, err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			log.Printf("agentmuxd listening on %s (tcp)", *listenAddr)
			if err := grpcServer.Serve(tcpLis); err != nil {
				log.Fatalf("serve %s: %v", *listenAddr, err)
			}
		}()
	}

	wg.Wait()
}

// cpuWeightInterval is how often the daemon brings instances' CPU weights in
// line with their registry's CPU role, so a role set by `sessions create`
// or `sessions cpu-role` (which run as the user) takes effect within it.
const cpuWeightInterval = time.Minute

// syncCPUWeights applies instances' CPU roles to their units now and then
// every cpuWeightInterval. Only a root daemon on Linux can write unit
// drop-ins; elsewhere it does nothing. A change is applied with
// `systemctl daemon-reload`, which never restarts a running instance.
func syncCPUWeights() {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return
	}
	reload := func() error { return exec.Command("systemctl", "daemon-reload").Run() }
	pending := false
	for {
		pending = cpuWeightPass(discovery.EnvDir, "/etc/systemd/system", pending, reload)
		time.Sleep(cpuWeightInterval)
	}
}

// cpuWeightPass is one sync of instances' drop-ins. A daemon-reload that
// fails is tried again on the next pass even when nothing else changed;
// it returns whether one is still owed.
func cpuWeightPass(envDir, unitDir string, pending bool, reload func() error) bool {
	changed, err := session.ApplyCPUWeights(envDir, unitDir)
	if err != nil {
		log.Printf("cpu weights: %v", err)
	}
	if len(changed) == 0 && !pending {
		return false
	}
	if err := reload(); err != nil {
		log.Printf("cpu weights: systemctl daemon-reload failed, trying again next minute: %v", err)
		return true
	}
	log.Printf("cpu weights: applied %d drop-in change(s)", len(changed))
	return false
}
