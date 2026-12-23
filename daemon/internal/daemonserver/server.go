// Package daemonserver implements the AgentmuxDaemon gRPC service: it
// reports instance status from the discovery package, attaches clients to a
// tmux session's PTY, and drives systemctl for lifecycle control.
package daemonserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"

	"github.com/m-rk/agentmux/daemon/internal/discovery"
	"github.com/m-rk/agentmux/daemon/internal/pb"
	"github.com/m-rk/agentmux/daemon/internal/provision"
	"github.com/m-rk/agentmux/daemon/internal/runas"
	"github.com/m-rk/agentmux/daemon/internal/session"
	"github.com/m-rk/agentmux/daemon/internal/taskcheck"
	"google.golang.org/grpc/peer"
)

const pollInterval = 2 * time.Second

type Server struct {
	pb.UnimplementedAgentmuxDaemonServer
	runTaskCheck func(context.Context, taskcheck.Target) taskcheck.Result
	typing       sync.Map // instance name -> chan struct{}, see lockTyping
}

func New() *Server {
	return &Server{runTaskCheck: taskcheck.Run}
}

// RunTaskCheck runs the registered task project's trusted full test check.
// The RPC accepts only an instance name; paths, project IDs and command
// arguments are taken from the registry or fixed by taskcheck.
func (s *Server) RunTaskCheck(ctx context.Context, req *pb.RunTaskCheckRequest) (*pb.RunTaskCheckResponse, error) {
	if req == nil {
		return &pb.RunTaskCheckResponse{Message: "missing task instance", ExitCode: -1}, nil
	}
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil && p.Addr.Network() != "unix" && p.Addr.Network() != "bufconn" {
		return &pb.RunTaskCheckResponse{Message: "project check is available only through the local daemon socket", ExitCode: -1}, nil
	}
	if err := provision.ValidateInstanceName(req.Instance); err != nil || !strings.HasPrefix(req.Instance, "task-") {
		return &pb.RunTaskCheckResponse{Message: "project check is available only to task-* instances", ExitCode: -1}, nil
	}
	fields, err := session.ReadRegistry(req.Instance)
	if err != nil {
		return &pb.RunTaskCheckResponse{Message: fmt.Sprintf("reading task registry: %v", err), ExitCode: -1}, nil
	}
	target, err := taskcheck.Resolve(req.Instance, fields)
	if err != nil {
		return &pb.RunTaskCheckResponse{Message: err.Error(), ExitCode: -1}, nil
	}
	runner := s.runTaskCheck
	if runner == nil {
		runner = taskcheck.Run
	}
	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	result := runner(checkCtx, target)
	return &pb.RunTaskCheckResponse{
		Ok:              true,
		Project:         result.Project,
		Result:          result.Category,
		Output:          result.Output,
		ExitCode:        int32(result.ExitCode),
		DurationMs:      result.Duration.Milliseconds(),
		OutputTruncated: result.OutputTruncated,
	}, nil
}

func (s *Server) ListInstances(ctx context.Context, _ *pb.ListInstancesRequest) (*pb.ListInstancesResponse, error) {
	instances, err := discovery.List()
	if err != nil {
		return nil, err
	}
	resp := &pb.ListInstancesResponse{}
	for _, inst := range instances {
		resp.Instances = append(resp.Instances, toProto(inst))
	}
	return resp, nil
}

func (s *Server) StreamEvents(_ *pb.StreamEventsRequest, stream pb.AgentmuxDaemon_StreamEventsServer) error {
	ctx := stream.Context()
	known := map[string]discovery.Instance{}

	send := func() error {
		current, err := discovery.List()
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, inst := range current {
			seen[inst.Name] = true
			if prev, ok := known[inst.Name]; !ok || !sameState(prev, inst) {
				known[inst.Name] = inst
				if err := stream.Send(&pb.InstanceEvent{Type: pb.EventType_EVENT_UPDATED, Instance: toProto(inst)}); err != nil {
					return err
				}
			}
		}
		for name, inst := range known {
			if !seen[name] {
				delete(known, name)
				if err := stream.Send(&pb.InstanceEvent{Type: pb.EventType_EVENT_REMOVED, Instance: toProto(inst)}); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if err := send(); err != nil {
		return err
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := send(); err != nil {
				return err
			}
		}
	}
}

func (s *Server) Control(ctx context.Context, req *pb.ControlRequest) (*pb.ControlResponse, error) {
	// The pane list is cached briefly; what this changes must show at once.
	defer discovery.Invalidate()
	instances, err := discovery.List()
	if err != nil {
		return nil, err
	}
	var inst *discovery.Instance
	for i := range instances {
		if instances[i].Name == req.Instance {
			inst = &instances[i]
			break
		}
	}
	if inst == nil {
		return &pb.ControlResponse{Ok: false, Message: fmt.Sprintf("unknown instance %q", req.Instance)}, nil
	}

	var action string
	switch req.Action {
	case pb.ControlAction_CONTROL_START:
		action = "start"
	case pb.ControlAction_CONTROL_STOP:
		action = "stop"
	case pb.ControlAction_CONTROL_RESTART:
		action = "restart"
	default:
		return &pb.ControlResponse{Ok: false, Message: "unknown action"}, nil
	}

	ok, message := applyControl(ctx, *inst, action)
	return &pb.ControlResponse{Ok: ok, Message: message}, nil
}

func (s *Server) CreateInstance(ctx context.Context, req *pb.CreateInstanceRequest) (*pb.CreateInstanceResponse, error) {
	// The pane list is cached briefly; what this changes must show at once.
	defer discovery.Invalidate()
	message, err := provision.Create(provision.Options{
		InstanceName:     req.InstanceName,
		Agent:            req.Agent,
		HostName:         req.HostName,
		Provider:         req.Provider,
		Model:            req.Model,
		Workdir:          req.Workdir,
		ResumeSessionID:  req.ResumeSessionId,
		RunUser:          req.RunUser,
		CompactOnUpdate:  req.CompactOnUpdate,
		BaseURL:          req.ProviderBaseUrl,
		APIKeyEnv:        req.ProviderApiKeyEnv,
		ProviderSignedIn: req.ProviderSignedIn,
		AmpDirs:          req.AmpDirs,
		AmpDiscoverDirs:  req.AmpDiscoverDirs,
		AmpUpdate:        req.AmpUpdate,
		AmpMode:          req.AmpMode,
		AllowFiles:       req.AllowFiles,
		AllowWorktree:    req.AllowWorktree,
		ClaudeModel:      req.ClaudeModel,
		ClaudeEffort:     req.ClaudeEffort,
		ClaudeSpeed:      req.ClaudeSpeed,
		ExistingWorkdir:  req.ExistingWorkdir,
		Env:              req.Env,
	})
	if err != nil {
		return &pb.CreateInstanceResponse{Ok: false, Message: err.Error()}, nil
	}
	return &pb.CreateInstanceResponse{Ok: true, Message: message}, nil
}

func (s *Server) GetCreateOptions(context.Context, *pb.GetCreateOptionsRequest) (*pb.GetCreateOptionsResponse, error) {
	return &pb.GetCreateOptionsResponse{DefaultHostName: provision.DefaultHostName()}, nil
}

func (s *Server) ListResumableSessions(ctx context.Context, req *pb.ListResumableSessionsRequest) (*pb.ListResumableSessionsResponse, error) {
	sessions, err := provision.ListResumable(req.Workdir, req.RunUser)
	if err != nil {
		return nil, err
	}
	resp := &pb.ListResumableSessionsResponse{}
	for _, s := range sessions {
		resp.Sessions = append(resp.Sessions, &pb.ResumableSession{
			SessionId:        s.SessionID,
			LastModifiedUnix: s.LastModified.Unix(),
		})
	}
	return resp, nil
}

func (s *Server) Attach(stream pb.AgentmuxDaemon_AttachServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	attach := first.GetAttach()
	if attach == nil {
		return errors.New("first message must be an AttachRequest")
	}

	socket, session, err := resolveTmuxTarget(attach.Instance)
	if err != nil {
		return err
	}

	cmd := runas.CurrentUserCommand("tmux", "-S", socket, "attach-session", "-t", session)
	// agentmuxd usually runs under systemd/launchd with no controlling
	// terminal, so TERM is unset; tmux refuses to attach without one.
	cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	f, err := pty.Start(cmd)
	if err != nil {
		return fmt.Errorf("attaching to tmux session %q: %w", session, err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = f.Close()
	}()

	errc := make(chan error, 2)

	// PTY -> client
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				if sendErr := stream.Send(&pb.ServerMessage{Payload: &pb.ServerMessage_Stdout{Stdout: append([]byte(nil), buf[:n]...)}}); sendErr != nil {
					errc <- sendErr
					return
				}
			}
			if err != nil {
				if err != io.EOF {
					errc <- err
				} else {
					errc <- nil
				}
				return
			}
		}
	}()

	// client -> PTY
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				errc <- err
				return
			}
			switch p := msg.Payload.(type) {
			case *pb.ClientMessage_Stdin:
				if _, err := f.Write(p.Stdin); err != nil {
					errc <- err
					return
				}
			case *pb.ClientMessage_Resize:
				_ = pty.Setsize(f, &pty.Winsize{Cols: uint16(p.Resize.Cols), Rows: uint16(p.Resize.Rows)})
			}
		}
	}()

	err = <-errc
	if err != nil && err != io.EOF {
		log.Printf("attach %s: %v", attach.Instance, err)
	}
	return nil
}

func (s *Server) ViewPane(ctx context.Context, req *pb.ViewPaneRequest) (*pb.ViewPaneResponse, error) {
	socket, session, err := resolveTmuxTarget(req.Instance)
	if err != nil {
		return nil, err
	}
	args := []string{"-S", socket, "capture-pane", "-p", "-t", session}
	if req.Escapes {
		args = append(args, "-e")
	}
	if req.ScrollbackLines > 0 {
		args = append(args, "-S", fmt.Sprintf("-%d", req.ScrollbackLines))
	}
	out, err := runas.CurrentUserCommand("tmux", args...).Output()
	if err != nil {
		return nil, fmt.Errorf("capturing pane for %q: %w", req.Instance, err)
	}
	return &pb.ViewPaneResponse{Content: string(out)}, nil
}

func (s *Server) SendKeys(ctx context.Context, req *pb.SendKeysRequest) (*pb.SendKeysResponse, error) {
	if len(req.Keys) == 0 {
		return &pb.SendKeysResponse{Ok: false, Message: "no keys given"}, nil
	}
	socket, session, err := resolveTmuxTarget(req.Instance)
	if err != nil {
		return &pb.SendKeysResponse{Ok: false, Message: err.Error()}, nil
	}
	args := append([]string{"-S", socket, "send-keys", "-t", session}, req.Keys...)
	if out, err := runas.CurrentUserCommand("tmux", args...).CombinedOutput(); err != nil {
		return &pb.SendKeysResponse{Ok: false, Message: fmt.Sprintf("sending keys to %s: %v: %s", req.Instance, err, out)}, nil
	}
	return &pb.SendKeysResponse{Ok: true}, nil
}

// SendText loads text into a one-off tmux buffer and pastes it with -p, so
// tmux wraps it in bracketed-paste markers when the pane's program asked for
// them (Claude Code, opencode and kilo all do) and a multi-line message is
// one paste rather than several submits. -d deletes the buffer afterwards.
func (s *Server) SendText(ctx context.Context, req *pb.SendTextRequest) (*pb.SendTextResponse, error) {
	if req.Text == "" {
		return &pb.SendTextResponse{Ok: false, Message: "no text given"}, nil
	}
	socket, session, err := resolveTmuxTarget(req.Instance)
	if err != nil {
		return &pb.SendTextResponse{Ok: false, Message: err.Error()}, nil
	}
	unlock, err := s.lockTyping(ctx, req.Instance)
	if err != nil {
		return &pb.SendTextResponse{Ok: false, Message: fmt.Sprintf("waiting to paste into %s: %v", req.Instance, err)}, nil
	}
	defer unlock()
	buffer := fmt.Sprintf("agentmux-send-%d", time.Now().UnixNano())
	load := runas.CurrentUserCommand("tmux", "-S", socket, "load-buffer", "-b", buffer, "-")
	load.Stdin = strings.NewReader(req.Text)
	if out, err := load.CombinedOutput(); err != nil {
		return &pb.SendTextResponse{Ok: false, Message: fmt.Sprintf("loading text for %s: %v: %s", req.Instance, err, out)}, nil
	}
	if out, err := runas.CurrentUserCommand("tmux", "-S", socket, "paste-buffer", "-p", "-d", "-b", buffer, "-t", session).CombinedOutput(); err != nil {
		_ = runas.CurrentUserCommand("tmux", "-S", socket, "delete-buffer", "-b", buffer).Run()
		return &pb.SendTextResponse{Ok: false, Message: fmt.Sprintf("pasting into %s: %v: %s", req.Instance, err, out)}, nil
	}
	if req.Submit {
		// Give the TUI a moment to finish handling the paste, or the Enter
		// can land inside it as a literal newline.
		time.Sleep(300 * time.Millisecond)
		if out, err := runas.CurrentUserCommand("tmux", "-S", socket, "send-keys", "-t", session, "Enter").CombinedOutput(); err != nil {
			return &pb.SendTextResponse{Ok: false, Message: fmt.Sprintf("submitting in %s: %v: %s", req.Instance, err, out)}, nil
		}
	}
	return &pb.SendTextResponse{Ok: true}, nil
}

// lockTyping waits until no other SendText is between its paste and its
// Enter in instance. Callers take turns themselves (ops.sendTurn), but one
// that dies mid-call gives up its turn while its paste is still finishing
// here.
func (s *Server) lockTyping(ctx context.Context, instance string) (unlock func(), err error) {
	v, _ := s.typing.LoadOrStore(instance, make(chan struct{}, 1))
	ch := v.(chan struct{})
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// resolveTmuxTarget looks up instance's live tmux session/socket the same
// way Attach does, so ViewPane/SendKeys fail with the same "unknown
// instance" / "no live tmux session" errors instead of guessing at socket
// naming conventions themselves.
func resolveTmuxTarget(instance string) (socket, session string, err error) {
	instances, err := discovery.List()
	if err != nil {
		return "", "", err
	}
	for _, inst := range instances {
		if inst.Name == instance {
			if inst.TmuxSocket == "" {
				return "", "", fmt.Errorf("instance %q has no live tmux session", instance)
			}
			return inst.TmuxSocket, inst.TmuxSession, nil
		}
	}
	return "", "", fmt.Errorf("unknown instance %q", instance)
}

func toProto(inst discovery.Instance) *pb.Instance {
	var status pb.Status
	switch inst.Status {
	case discovery.StatusRunning:
		status = pb.Status_STATUS_RUNNING
	case discovery.StatusIdle:
		status = pb.Status_STATUS_IDLE
	case discovery.StatusDead:
		status = pb.Status_STATUS_DEAD
	default:
		status = pb.Status_STATUS_UNKNOWN
	}
	return &pb.Instance{
		Name:             inst.Name,
		Agent:            inst.Agent,
		Provider:         inst.Provider,
		Model:            inst.Model,
		Workdir:          inst.Workdir,
		TmuxSession:      inst.TmuxSession,
		Status:           status,
		Pid:              inst.PID,
		LastActivityUnix: unixOrZero(inst.LastActivity),
		StartedAtUnix:    unixOrZero(inst.StartedAt),
	}
}

// unixOrZero avoids reporting the zero time.Time's Unix() value (a large
// negative number, year 1) as a real timestamp for instances with no live
// tmux session.
func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func sameState(a, b discovery.Instance) bool {
	a.LastActivity, b.LastActivity = time.Time{}, time.Time{}
	return reflect.DeepEqual(a, b)
}
