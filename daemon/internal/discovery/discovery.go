// Package discovery finds agentmux instances by reading each instance's
// registry file (see EnvDir), then cross-references them with tmux for
// liveness.
package discovery

import (
	"bufio"
	"hash/fnv"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/runas"
)

// EnvDir is where List reads *.env files from: /etc/agentmux on Linux,
// ~/.agentmux/registry on macOS (see envdir_linux.go/envdir_darwin.go).
// Overridable (e.g. by `agentmux daemon run`'s -env-dir flag) for testing
// without root, such as on a host with no systemd-managed instances.
var EnvDir = defaultEnvDir()

const idleThreshold = 30 * time.Second

type Status int

const (
	StatusUnknown Status = iota
	StatusRunning
	StatusIdle
	StatusDead
)

type Instance struct {
	Name         string
	Agent        string
	RunUser      string // local OS account that owns the agent/tmux process
	Provider     string
	Model        string
	Workdir      string
	TmuxSession  string
	TmuxSocket   string // -S path of the tmux server hosting TmuxSession, if found
	ServiceName  string
	Status       Status
	PID          int64
	LastActivity time.Time
	StartedAt    time.Time // tmux session creation time; zero if no live session
}

// List reads every *.env file in EnvDir and merges in tmux liveness.
func List() ([]Instance, error) {
	entries, err := os.ReadDir(EnvDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	panes, err := cachedPanes()
	if err != nil {
		// tmux not installed, no server running yet, or genuinely
		// misconfigured (e.g. tmux not resolvable in PATH) — log so a
		// systemic failure like the latter doesn't look identical to the
		// benign "no instances yet" case, then treat every instance as dead.
		log.Printf("discovery: tmux liveness check failed, treating all instances as dead: %v", err)
		panes = nil
	}

	var out []Instance
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".env") {
			continue
		}
		fields, err := parseEnvFile(filepath.Join(EnvDir, e.Name()))
		if err != nil {
			continue
		}
		out = append(out, instanceFromEnv(e.Name(), fields, panes))
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func instanceFromEnv(filename string, fields map[string]string, panes map[string]tmuxPane) Instance {
	name := fields["AGENTMUX_INSTANCE_NAME"]
	if name == "" {
		name = strings.TrimSuffix(filename, ".env")
	}

	session := fields["AGENTMUX_TMUX_SESSION_NAME"]
	if session == "" {
		session = fields["AGENTMUX_SESSION_NAME"]
	}
	if session == "" {
		session = name
	}

	service := fields["AGENTMUX_SERVICE_NAME"]
	if service == "" {
		service = "agentmux-" + name + ".service"
	}

	agent := fields["AGENTMUX_AGENT"]
	if agent == "" {
		// backends/claude-code doesn't set AGENTMUX_AGENT; it's the only
		// other backend today.
		agent = "claude-code"
	}

	inst := Instance{
		Name:        name,
		Agent:       agent,
		RunUser:     fields["AGENTMUX_RUN_USER"],
		Provider:    fields["AGENTMUX_PROVIDER"],
		Model:       fields["AGENTMUX_MODEL"],
		Workdir:     fields["AGENTMUX_WORKDIR"],
		TmuxSession: session,
		ServiceName: service,
		Status:      StatusDead,
	}

	if pane, ok := panes[session]; ok {
		inst.PID = pane.pid
		inst.LastActivity = pane.lastChanged
		inst.TmuxSocket = pane.socket
		inst.StartedAt = pane.startedAt
		if clock().Sub(pane.lastChanged) < idleThreshold {
			inst.Status = StatusRunning
		} else {
			inst.Status = StatusIdle
		}
	}

	return inst
}

func parseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	fields := map[string]string{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		fields[strings.TrimSpace(key)] = strings.TrimSpace(val)
	}
	return fields, scanner.Err()
}

type tmuxPane struct {
	pid         int64
	lastChanged time.Time
	socket      string
	startedAt   time.Time
}

// activityCache tracks, per session, a hash of the pane's last-seen content
// and when it last changed. tmux's own #{pane_activity} is only populated
// when a window has "monitor-activity on" set, which agentmux instances
// don't set and shouldn't have to — so instead we track it ourselves by
// diffing capture-pane output across polls.
var activityCache = struct {
	mu      sync.Mutex
	entries map[string]activityEntry
}{entries: map[string]activityEntry{}}

type activityEntry struct {
	hash        uint64
	lastChanged time.Time
	captured    time.Time // when the pane was last captured for this
}

func observeActivity(session string, content []byte) time.Time {
	h := fnv.New64a()
	h.Write(content)
	sum := h.Sum64()

	activityCache.mu.Lock()
	defer activityCache.mu.Unlock()

	now := clock()
	prev, ok := activityCache.entries[session]
	if !ok || prev.hash != sum {
		activityCache.entries[session] = activityEntry{hash: sum, lastChanged: now, captured: now}
		return now
	}
	prev.captured = now
	activityCache.entries[session] = prev
	return prev.lastChanged
}

// recentActivity is a session's last change when its pane was captured
// within activityCaptureTTL, so the capture can be skipped.
func recentActivity(session string) (time.Time, bool) {
	activityCache.mu.Lock()
	defer activityCache.mu.Unlock()
	prev, ok := activityCache.entries[session]
	if !ok || clock().Sub(prev.captured) >= activityCaptureTTL {
		return time.Time{}, false
	}
	return prev.lastChanged, true
}

// Every List used to start two tmux processes per instance socket (a
// list-panes and a capture-pane), and the daemon lists on every status,
// pane view, send and event poll: on a host with dozens of instances that
// was over a hundred tmux processes a second. So the pane list is cached
// for PaneListTTL and shared by callers at the same moment, and a pane is
// captured for activity tracking at most every activityCaptureTTL. What a
// send or a prompt check acts on is never taken from here: ViewPane,
// SendKeys and SendText run their own tmux command on the pane.
const activityCaptureTTL = 5 * time.Second

// PaneListTTL is how long a pane list is reused; tests lengthen it.
var PaneListTTL = time.Second

var (
	// SocketPattern globs every instance's tmux socket; tests point it
	// elsewhere.
	SocketPattern = "/tmp/tmux-*/agentmux-*"

	// clock and tmuxOutput are replaced in tests.
	clock      = time.Now
	tmuxOutput = func(args ...string) ([]byte, error) {
		return runas.CurrentUserCommand("tmux", args...).Output()
	}

	paneCache struct {
		mu    sync.Mutex
		at    time.Time
		panes map[string]tmuxPane
		err   error
	}
)

// cachedPanes is tmuxPanes, reused for PaneListTTL. Callers that arrive
// while a refresh runs wait for it and share its answer.
func cachedPanes() (map[string]tmuxPane, error) {
	paneCache.mu.Lock()
	defer paneCache.mu.Unlock()
	if !paneCache.at.IsZero() && clock().Sub(paneCache.at) < PaneListTTL {
		return copyPanes(paneCache.panes), paneCache.err
	}
	panes, err := tmuxPanes()
	paneCache.at, paneCache.panes, paneCache.err = clock(), panes, err
	return copyPanes(panes), err
}

func copyPanes(in map[string]tmuxPane) map[string]tmuxPane {
	if in == nil {
		return nil
	}
	out := make(map[string]tmuxPane, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// Invalidate drops the cached pane list, so the next List asks tmux again:
// for callers that just started, stopped, renamed or removed an instance.
func Invalidate() {
	paneCache.mu.Lock()
	paneCache.at = time.Time{}
	paneCache.mu.Unlock()
}

// tmuxPanes returns the lead pane per session, keyed by session name, across
// every tmux server on the host.
//
// tmux servers are per-user, and each agentmux instance now runs its own
// (named "agentmux-<instance>", not the user's default server — sharing one
// server across instances meant killing any single instance's systemd unit
// could SIGKILL the whole shared server via cgroup cleanup, taking every
// other instance down with it). agentmuxd typically runs as root (it needs
// to call systemctl), which has no tmux server of its own and can't see
// other users' sessions through a bare "tmux list-panes" — so instead this
// globs every per-user, per-instance socket directly. tmux lets root
// connect to any user's socket regardless of file ownership.
func tmuxPanes() (map[string]tmuxPane, error) {
	sockets, err := filepath.Glob(SocketPattern)
	if err != nil {
		return nil, err
	}

	panes := map[string]tmuxPane{}
	var lastErr error
	for _, socket := range sockets {
		// "|" rather than a tab: without a locale set (LANG/LC_CTYPE unset,
		// as under launchd/systemd), tmux's format engine treats tab as a
		// non-printable byte and silently replaces it with "_", which is
		// indistinguishable from "_" appearing for other reasons and quietly
		// corrupts parsePaneLine's split below. "|" is printable in the C
		// locale too.
		out, err := tmuxOutput("-S", socket, "list-panes", "-a", "-F",
			"#{pane_pid}|#{session_created}|#{session_name}")
		if err != nil {
			lastErr = err
			continue
		}
		scanner := bufio.NewScanner(strings.NewReader(string(out)))
		for scanner.Scan() {
			session, pid, startedAt, ok := parsePaneLine(scanner.Text())
			if !ok {
				continue
			}
			if _, exists := panes[session]; exists {
				continue // already recorded the lead pane for this session
			}

			lastChanged, fresh := recentActivity(session)
			if !fresh {
				if content, capErr := tmuxOutput("-S", socket, "capture-pane", "-p", "-t", session); capErr == nil {
					lastChanged = observeActivity(session, content)
				}
			}

			panes[session] = tmuxPane{pid: pid, lastChanged: lastChanged, socket: socket, startedAt: startedAt}
		}
	}
	if len(panes) == 0 {
		return panes, lastErr
	}
	return panes, nil
}

// parsePaneLine parses one line of `tmux list-panes -F
// "#{pane_pid}|#{session_created}|#{session_name}"` output. session_name is
// free-form (tmux allows "|" in it) and comes last, split with SplitN, so a
// literal "|" in a session name ends up entirely inside that final field
// instead of shifting pane_pid/session_created and getting the whole line
// dropped by the parts-count check below.
func parsePaneLine(line string) (session string, pid int64, startedAt time.Time, ok bool) {
	parts := strings.SplitN(line, "|", 3)
	if len(parts) != 3 {
		return "", 0, time.Time{}, false
	}
	pid, _ = strconv.ParseInt(parts[0], 10, 64)
	if created, err := strconv.ParseInt(parts[1], 10, 64); err == nil {
		startedAt = time.Unix(created, 0)
	}
	return parts[2], pid, startedAt, true
}
