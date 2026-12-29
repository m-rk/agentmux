package session

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/m-rk/agentmux/daemon/internal/liveguard"
	"github.com/m-rk/agentmux/daemon/internal/runas"
)

// AmpThreadURL is the public address of one amp thread.
const ampThreadURLPrefix = "https://ampcode.com/threads/"

// ampStreamInit is the first record `amp -x --stream-json` prints, whose
// session_id is the thread id `run` returns.
type ampStreamInit struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
}

// RunDuration sums complete, timestamped agentmux run segments in Amp or
// Codex logs. Legacy segments without timestamps are intentionally unknown.
func RunDuration(paths ...string) time.Duration {
	var total time.Duration
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		starts := map[string]time.Time{}
		s := bufio.NewScanner(f)
		for s.Scan() {
			var e struct{ Type, Run, At string }
			if json.Unmarshal(s.Bytes(), &e) != nil || e.At == "" {
				continue
			}
			at, err := time.Parse(time.RFC3339, e.At)
			if err != nil {
				continue
			}
			switch e.Type {
			case "agentmux.start":
				starts[e.Run] = at
			case "agentmux.exit":
				if start, ok := starts[e.Run]; ok && !at.Before(start) {
					total += at.Sub(start)
					delete(starts, e.Run)
				}
			}
		}
		_ = f.Close()
	}
	return total
}

// ampRunStartTimeout bounds waiting for the init record: amp prints it
// immediately on launch, so a missing one means the CLI failed (bad mode,
// no auth) rather than a slow agent — the run is refused instead of
// returning a thread that will never exist.
const ampRunStartTimeout = 60 * time.Second

// maxAmpModeBytes bounds a mode key/label. amp documents 24 characters for
// plugin modes; 256 leaves headroom for future built-ins without letting
// a garbage registry value ride along in argv unbounded.
const maxAmpModeBytes = 256

// AmpRunLogPath is the stream log for one run: per thread once the
// thread id is known, or a pending path until then. home is the run
// user's home; callers rename pending to threaded after the init record
// arrives.
func AmpRunLogPath(home, instance, thread string) string {
	name := "amp-run-pending.jsonl"
	if thread != "" {
		name = "amp-run-" + thread + ".jsonl"
	}
	return filepath.Join(ampRunStateDir(home, instance), name)
}

// ampRunStateDir is ~/.local/state/agentmux/sessions/<instance>, holding
// the stream logs. It parallels safesend's audit path: per-user state
// under the run user's home, not the registry.
func ampRunStateDir(home, instance string) string {
	return filepath.Join(home, ".local", "state", "agentmux", "sessions", instance)
}

// ampRunArgs builds the `amp` argv (without the binary itself) for
// starting (threadID "") or continuing a thread. Exported as AmpRunArgs so
// ops.Run builds the same argv the session layer spawns. Flags come before
// `-x` and the prompt goes last as -x's message: `-x` consumes the next
// argument as its message even when it names a flag, so `-x --stream-json
// "prompt"` fails (confirmed live 2026-10-05) while `--stream-json -x
// "prompt"` works. Piped stdin would arrive as extra "Input received on
// stdin" context text alongside the message (confirmed live), so the
// prompt rides argv instead. When mode is set it is passed as -m, since
// `-m "<label>"` runs the mode's own model and provider (confirmed live
// 2026-10-05). With no mode there is no -m at all and amp uses whatever
// it would by default.
//
// Every run carries `--no-archive-after-execute`, new or continued: amp
// archives a thread when an `-x` run ends (confirmed live 2026-10-05 — a
// continued thread vanishes from `threads list` without it), and a
// continued archived thread then refuses with "This thread is archived and
// cannot be continued". A title names a new thread only; continuing a
// thread ignores it. Every `-l` label rides both new and continued runs:
// `-l` on `threads continue` adds the label to the existing thread
// (confirmed live 2026-10-06), so a thread keeps its filter even though
// amp's own auto-title replaces the `--title` sidebar text while the
// agent works.
//
// Returned as an argv slice, not a shell string, so a mode label or title
// with spaces needs no quoting.
func AmpRunArgs(message, mode, threadID, title string, labels []string) []string {
	var args []string
	if threadID == "" {
		args = []string{"--stream-json"}
	} else {
		args = []string{"threads", "continue", threadID, "--stream-json"}
	}
	if mode != "" {
		args = append(args, "-m", mode)
	}
	if threadID == "" && title != "" {
		args = append(args, "--title", title)
	}
	for _, l := range CleanAmpLabels(labels) {
		args = append(args, "-l", l)
	}
	args = append(args, "--no-archive-after-execute")
	return append(args, "-x", message)
}

// WithAmpEffort adds --effort to a new thread's argv from AmpRunArgs,
// before -x and its message (AMUX-171). Amp sets the effort of a new
// thread on a model; a continued thread keeps its own.
func WithAmpEffort(argv []string, effort string) []string {
	out := make([]string, 0, len(argv)+2)
	for i, a := range argv {
		if a == "-x" && i == len(argv)-2 {
			out = append(out, "--effort", effort)
		}
		out = append(out, a)
	}
	return out
}

// ampRunCommand builds the detached child: plain `amp` normally, or `op
// run` with the instance's env-file when one exists (see openv.go), so
// AMP_API_KEY resolves only in the child's environment. The service
// account token rides the child's environment and is stripped again by
// `env -u` before amp starts, the same shape as ExecAmp — except the
// runner re-enters agentmux through `session exec` because tmux needs a
// plain argv, while here agentmux spawns the child directly and can set
// its environment itself.
//
// Every run child also carries the task identity from AmpRunEnv: the
// instance name plus AGENTMUX_TASK_SESSION=1 for task-* instances, so a
// guard check inside the agent's own subprocesses (see liveguard) refuses
// live side effects even though the child is a plain `amp -x`, not an
// agentmux-spawned session. The pair rides cmd.Env — never argv — so it
// stays out of the world-readable process table.
func ampRunCommand(ctx context.Context, envFile string, argv []string) (*exec.Cmd, error) {
	return ampRunCommandFor(ctx, instanceForRun(), envFile, argv)
}

// instanceForRun is the instance name ambient to this process: what
// sessions run stamped when it was itself dispatched (see ops.Run), so
// nested runs and unarchive/rename helpers inherit the identity without
// another parameter.
func instanceForRun() string {
	return os.Getenv(liveguard.InstanceEnv)
}

// ampRunCommandFor is ampRunCommand with the instance named explicitly,
// so ops.Run stamps fresh identity while helpers inherit the ambient one.
func ampRunCommandFor(ctx context.Context, instance, envFile string, argv []string) (*exec.Cmd, error) {
	var cmd *exec.Cmd
	if envFile == "" {
		cmd = runas.CurrentUserCommandContext(ctx, "amp", argv...)
	} else {
		tok, err := readOpToken()
		if err != nil {
			return nil, err
		}
		if _, err := runas.CurrentUserLookPath("op"); err != nil {
			return nil, fmt.Errorf("1Password CLI: %w", err)
		}
		cmd = runas.CurrentUserCommandContext(ctx, "op",
			opRunArgs(envFile, append([]string{"amp"}, argv...))...)
		cmd.Env = append(cmd.Env, opTokenEnv+"="+tok, runas.AmpUpdaterOff)
	}
	cmd.Env = append(cmd.Env, AmpRunEnv(instance)...)
	return cmd, nil
}

// AmpRunEnv is the task identity every amp run child carries: the
// instance name, plus AGENTMUX_TASK_SESSION=1 for task-* instances so
// the live guard fires inside the agent's own subprocesses (see
// liveguard). Non-task instances name themselves without the flag — the
// guard ignores them either way — so every run child is identifiable,
// not just task ones. Callers append it to cmd.Env, never argv.
func AmpRunEnv(instance string) []string {
	env := []string{liveguard.InstanceEnv + "=" + instance}
	if strings.HasPrefix(instance, liveguard.TaskPrefix) {
		env = append(env, liveguard.TaskEnv+"=1")
	}
	return env
}

// ampStartNew spawns the run child detached: argv resolved through
// ampRunCommand (plain `amp`, or `op run` with the instance's env-file),
// workdir as its directory, stdout/stderr appended to logPath, stdin empty
// (with stdin open amp waits on it and fails — see transcript.ampCommand).
// Detached means a double fork: the middle child exits immediately so the
// grandchild is reparented to init and survives this process; the caller
// releases the middle child, never the agent itself. A ".done" sentinel
// appears at logPath+".done" once the agent exits, which is how
// scanAmpInit tells "no init yet" from "exited without init".
// Replaceable in tests (this package swaps ampStartNew directly; ops
// tests use the Amp*ForTest helpers below since unexported vars don't
// cross packages).
var ampStartNew = startAmpProcessDetached

// StartAmpRun launches argv detached in workdir with output to logPath
// and returns once the init record arrives. argv holds the amp arguments
// (AmpRunArgs shape, without the binary); the binary resolves through
// ampRunCommand, so an instance env-file runs amp under `op run` exactly
// like the mode check. The child outlives this process: callers report
// the thread while the agent keeps working.
//
// instance names the run's own instance for the task identity stamped on
// the child (see AmpRunEnv). ops.Run passes the target instance; helpers
// that don't know it pass "" and inherit whatever the ambient process
// already carries.
func StartAmpRun(ctx context.Context, instance, envFile string, argv []string, workdir, logPath string) (string, error) {
	// Continues to one thread serialize on a lock beside its log: a second
	// continue waits for the first launched process to print its init (or
	// exit) before capturing its own offset and spawning. Without that, a
	// concurrent continue could capture an offset before the first's init
	// landed and then count the first process's init as its own (AMUX-165).
	if thread := ampContinueThread(argv); thread != "" {
		release, err := lockAmpThread(ctx, thread, logPath)
		if err != nil {
			return "", err
		}
		defer release()
		// A live run holds the thread open for its whole life, not just
		// startup: a continue while that segment is still running or
		// waiting is refused busy here, before spawning another amp or
		// touching the active run log or its .done sentinel (AMUX-166).
		if pid, live := ampRunActive(logPath); live {
			if !ampRunIdle(logPath) {
				return "", fmt.Errorf("amp thread %s is already open and active in another Amp (PID %d)", thread, pid)
			}
			// The live process still holds Amp's thread lock, but its run
			// segment is over (done, failed or stopped): it is only
			// lingering, so stop it and wait for it to exit rather than
			// refusing every send as busy forever (AMUX-167).
			stopAmpRun(ctx, thread, workdir)
			if !waitAmpRunGone(ctx, logPath, ampHandoffWait) {
				return "", fmt.Errorf("amp thread %s is already open and active in another Amp (PID %d)", thread, pid)
			}
		}
		ampClearStaleRunPID(logPath)
		// Continuing an archived thread refuses in amp, so restore it
		// before spawning. This runs after the busy check so a refused
		// continue leaves the live thread untouched (AMUX-166).
		unarchiveAmpThread(ctx, envFile, thread)
	}
	// A continue appends to the thread's existing log, which already holds
	// earlier runs' init records. Only bytes written after this point
	// belong to the run being started.
	from := ampLogSize(logPath)
	proc, err := ampStartNew(ctx, instance, envFile, argv, workdir, logPath)
	if err != nil {
		return "", err
	}
	// The process is detached by design (it keeps working after run
	// returns), so release it rather than waiting: its output goes to
	// the log file, never a pipe that could fill and block it.
	_ = proc.Release()
	return waitAmpInit(ctx, logPath, from)
}

// ampLogSize is logPath's current byte size, or 0 when it doesn't exist:
// the offset where the next run's records will begin.
func ampLogSize(logPath string) int64 {
	if info, err := os.Stat(logPath); err == nil {
		return info.Size()
	}
	return 0
}

func startAmpProcessDetached(ctx context.Context, instance, envFile string, argv []string, workdir, logPath string) (*os.Process, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("amp run needs a command")
	}
	// Resolve through ampRunCommandFor, not a bare PATH lookup: with an
	// instance env-file the child is `op run --env-file=... --
	// /usr/bin/env -u ... amp <args>`, and cmd.Path/Args carry the full
	// spawn shape (resolved binary plus env) the double-fork replays.
	// The instance stamps the task identity (see AmpRunEnv) so the guard
	// fires inside the agent's own run; "" keeps whatever the ambient
	// process already carries.
	if instance == "" {
		instance = instanceForRun()
	}
	cmd, err := ampRunCommandFor(ctx, instance, envFile, argv)
	if err != nil {
		return nil, err
	}
	if len(cmd.Args) == 0 {
		return nil, fmt.Errorf("amp run needs a command")
	}
	bin, rest := cmd.Args[0], cmd.Args[1:]
	if !filepath.IsAbs(bin) {
		bin, err = runas.CurrentUserLookPath(bin)
		if err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return nil, fmt.Errorf("creating amp run state dir: %w", err)
	}
	// A new run never inherits an old failure: drop a leftover ".done"
	// sentinel from an earlier segment before appending, so state readers
	// see only this run's outcome. A stale marker that somehow survives
	// (e.g. an older launcher wrote it) is also ignored by ampDoneStale.
	ampClearRunSentinel(logPath)
	ampClearStaleRunPID(logPath)
	// Double fork through sh: the middle child starts the agent in the
	// background with the log as its stdout/stderr and exits at once, so
	// the agent is reparented to init and survives this process. argv
	// after the command are passed positionally — never interpolated — so
	// a prompt, title, or mode label with spaces or quotes can't break
	// the shell. Log path and workdir are absolute (AmpRunLogPath joins
	// the run user's home), so the script uses them as given: no
	// `$(pwd)` prefix, which would double the path and write the log
	// somewhere waitAmpInit never looks. Positional order after -c's
	// script is: $0=bin, $1=log, $2=workdir, $3...=agent args.
	// Last, and in the background so nothing ever waits for it, the
	// completed-turn usage hook reads this run's thread id from fd 4 (a read
	// handle that survives the log's rename) at $o, where the run's segment
	// starts. The launcher exits at once: a launcher still alive would make
	// the next send think this run holds the thread.
	launch := "f=\"$1\"; d=\"$2\"; shift 2; cd \"$d\" || exit 1; exec 3>>\"$f\"; o=$(wc -c <\"$f\" | tr -d ' '); exec 4<\"$f\"; echo $$ > \"$f.pid\"; s=$(date -u +%Y-%m-%dT%H:%M:%SZ); echo \"{\\\"type\\\":\\\"agentmux.start\\\",\\\"at\\\":\\\"$s\\\",\\\"pid\\\":$$}\" >&3; \"$0\" \"$@\" >&3 2>&3 4<&- & pid=$!; wait $pid; code=$?; e=$(date -u +%Y-%m-%dT%H:%M:%SZ); echo \"{\\\"type\\\":\\\"agentmux.exit\\\",\\\"at\\\":\\\"$e\\\",\\\"code\\\":$code}\" >&3; [ $code -ne 0 ] && touch \"$f.done\"; rm -f \"$f.pid\"; " +
		"[ -n \"$AGENTMUX_USAGE_HOOK\" ] && \"$AGENTMUX_USAGE_HOOK\" usage-hook amp --instance \"$AGENTMUX_INSTANCE_NAME\" --offset \"$o\" --since \"$s\" <&4 >/dev/null 2>&1 3>&- 4<&- & exit 0"
	midArgs := append([]string{"-c", launch, bin, logPath, workdir}, rest...)
	mid := runas.CurrentUserCommandContext(ctx, "sh", midArgs...)
	// Inherit the resolved spawn environment (notably OP_SERVICE_ACCOUNT_TOKEN
	// under `op run`, stripped again by `env -u` before amp starts): the
	// middle child is plain sh, so without this the grandchild would lose
	// the `op` token and the instance's secret references.
	mid.Env = cmd.Env
	if hook := usageHookBinary(); hook != "" {
		mid.Env = append(mid.Env, usageHookBinEnv+"="+hook)
	}
	// Empty stdin, like every other amp spawn here: with stdin open amp
	// waits on it and fails.
	mid.Stdin = strings.NewReader("")
	// Start in a transient scope named for the instance where systemd can
	// make one, so a restart of whichever service sent the message cannot
	// cgroup-kill the run (AMUX-163).
	proc, err := startRunProcess(ctx, instance, mid)
	if err != nil {
		return nil, fmt.Errorf("spawning amp run: %w", err)
	}
	return proc, nil
}

// waitAmpInit polls logPath after offset from for the stream init record and
// returns its session_id. A child that exits first, or never prints init
// within ampRunStartTimeout, is a failed launch (bad mode, no auth, another
// Amp holding the thread): its stderr tail becomes the refusal reason. A
// bogus -m fails in seconds (confirmed live ~8s), so the 60s bound is only
// for a hung launch, not the mode-rejection path.
func waitAmpInit(ctx context.Context, logPath string, from int64) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, ampRunStartTimeout)
	defer cancel()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		id, done, err := scanAmpInit(logPath, from)
		if err != nil {
			return "", err
		}
		if id != "" {
			return id, nil
		}
		if done {
			return "", fmt.Errorf("amp exited before printing its init record: %s", ampLogTailFrom(logPath, from))
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("amp printed no init record within %s: %s", ampRunStartTimeout, ampLogTailFrom(logPath, from))
		case <-tick.C:
		}
	}
}

// ampFirstAssistant reports whether the stream log holds an assistant
// record: the agent's first turn has started, so amp's auto-title has had
// its chance to replace the `--title` sidebar text. Runs re-apply the
// title from here on (see RetitleAmpThread), keeping `<ID> <title>`
// against the auto-titler without a watcher process.
func ampFirstAssistant(logPath string) bool {
	f, err := os.Open(logPath)
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var rec struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) != nil || rec.Type != "assistant" {
			continue
		}
		return true
	}
	return false
}

// RetitleAmpThread waits for the agent's first assistant record in
// logPath, then re-applies title to threadID — the point where amp's
// auto-title overwrites `--title` with its own summary. Best-effort and
// bounded: a run whose first turn never arrives (failed launch, stuck
// spawn) stops waiting after retitleWait, leaving the launch-time rename
// in ops.Run as the title. Callers run it in the background: the run
// itself already returned its thread.
func RetitleAmpThread(ctx context.Context, envFile, threadID, title, logPath string) {
	RetitleAmpThreadFor(waitForFirstAssistant, ctx, envFile, threadID, title, logPath)
}

// waitForFirstAssistant is the RetitleAmpThread wait var: production
// polls the log for the first assistant record, tests substitute a fake.
var waitForFirstAssistant = waitForFirstAssistantImpl

// retitleWait bounds the first-turn wait: a launch that never produces a
// turn (failed launch, stuck spawn) must not hold a goroutine — or a
// test — open-ended.
const retitleWait = 10 * time.Minute

func waitForFirstAssistantImpl(ctx context.Context, logPath string) bool {
	ctx, cancel := context.WithTimeout(ctx, retitleWait)
	defer cancel()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		if ampFirstAssistant(logPath) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
	}
}

// RetitleAmpThreadFor is RetitleAmpThread with the wait named explicitly,
// so tests drive the rename path without a real stream log.
func RetitleAmpThreadFor(wait func(context.Context, string) bool, ctx context.Context, envFile, threadID, title, logPath string) {
	if title == "" || threadID == "" {
		return
	}
	if !wait(ctx, logPath) {
		return
	}
	RenameAmpThread(ctx, envFile, threadID, title)
}

// retitleSpawn launches the background re-title; a var so ops tests
// observe the request without waiting out the real first-turn poll.
var retitleSpawn = func(ctx context.Context, envFile, threadID, title, logPath string) {
	go RetitleAmpThread(ctx, envFile, threadID, title, logPath)
}

// RetitleSpawn starts the background re-title after a run returned its
// thread: the rename that keeps `<ID> <title>` against amp's auto-title
// once the agent's first turn lands. Production calls it through the
// retitleSpawn var; tests swap it through AmpSwapForTest.
func RetitleSpawn(ctx context.Context, envFile, threadID, title, logPath string) {
	retitleSpawn(ctx, envFile, threadID, title, logPath)
}

// ampStreamAssistant is the content shape of a stream-json assistant
// record's message: text plus tool_use calls with their ids and inputs.
type ampStreamAssistant struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// AmpWaitingOn is a pending question the agent asked through amp's
// built-in `ask_user_choice` tool: the latest assistant record in the
// stream log is a tool_use for it with no result record after it. In `-x`
// mode nothing can answer that dialog, so the run just waits — status and
// read surface it so an orchestrator can answer or intervene instead of
// watching a stuck run.
type AmpWaitingOn struct {
	// Tool is always "ask_user_choice".
	Tool string `json:"tool"`
	// ToolUseID is the stream tool_use id (TU-…) the answer must address.
	ToolUseID string `json:"tool_use_id,omitempty"`
	// Question is the question the agent asked.
	Question string `json:"question,omitempty"`
	// Options are the choices the agent offered.
	Options []string `json:"options,omitempty"`
	// AllowOther reports whether the agent also accepts a free-text
	// answer outside the options.
	AllowOther bool `json:"allow_other,omitempty"`
}

// AmpAskUserChoice parses a pending `ask_user_choice` tool_use out of one
// assistant record's content: the tool_use id plus the question, options,
// and allow_other from its input. ok is false for any other record shape,
// so callers can scan a log and keep the last match. The built-in tool's
// input is `{question, options[, allowOther]}` (confirmed live
// 2026-10-05; the older plugin variant used `ctx.ui.select`, whose option
// dialog also accepts an `allowOther` free-text field).
func AmpAskUserChoice(line []byte) (waiting AmpWaitingOn, ok bool) {
	var rec struct {
		Type    string `json:"type"`
		Message *struct {
			Content []ampStreamAssistant `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &rec) != nil || rec.Type != "assistant" || rec.Message == nil {
		return AmpWaitingOn{}, false
	}
	for _, b := range rec.Message.Content {
		if b.Type != "tool_use" || b.Name != "ask_user_choice" || b.ID == "" {
			continue
		}
		waiting = AmpWaitingOn{Tool: "ask_user_choice", ToolUseID: b.ID}
		var in struct {
			Question   string   `json:"question"`
			Options    []string `json:"options"`
			AllowOther bool     `json:"allowOther"`
		}
		if json.Unmarshal(b.Input, &in) == nil {
			waiting.Question, waiting.Options, waiting.AllowOther = in.Question, in.Options, in.AllowOther
		}
		return waiting, true
	}
	return AmpWaitingOn{}, false
}

// AmpRunState describes what the stream log says about a run thread:
// running (the agent hasn't finished), done, failed with a reason, or
// waiting on a question the agent asked through `ask_user_choice`.
type AmpRunState struct {
	// State is "running", "done", "failed", "waiting" or "stopped".
	State string `json:"state"`
	// Reason is set when State is "failed": the tail of the log.
	Reason string `json:"reason,omitempty"`
	// ThreadID is the thread the log belongs to.
	ThreadID string `json:"thread_id,omitempty"`
	// WaitingOn is set when State is "waiting": the pending question.
	WaitingOn *AmpWaitingOn `json:"waiting_on,omitempty"`
	// StoppedAt and StoppedBy are set when State is "stopped": the run was
	// ended by `sessions stop` (see StopAmpRunThread).
	StoppedAt string `json:"stopped_at,omitempty"`
	StoppedBy string `json:"stopped_by,omitempty"`
}

// AmpRunStateOf reads the stream log for a run thread. A result record
// ends the current segment: subtype "success" means done, anything else
// (or a .done sentinel from a launch failure) means failed — including
// "error_during_execution" with an "error" field (not "result"), which is
// how a crashed run ends while amp still shows the thread as
// running_tools. Each `system init` record starts a new segment (the run
// resumed: `amp threads continue` appends a fresh init to the same log),
// resetting the state to running — only a result after the last init
// decides done or failed. No result record in the current segment means
// the agent is still working — including a log that doesn't exist yet,
// since the first run may still be spawning — except when the latest
// assistant record is a pending `ask_user_choice` tool_use, which means
// waiting with the question.
//
// Exported as AmpRunStateOfFile so the transcript package's run-log read
// path shares it; session must not import transcript (transcript reads
// session state, not the other way round).
func AmpRunStateOf(logPath string) AmpRunState {
	return AmpRunStateOfFile(logPath)
}

// AmpRunStateOfFile is AmpRunStateOf: the stream-log state of one run log
// file. It lives behind a second name so transcript can call it without
// importing session.
func AmpRunStateOfFile(logPath string) AmpRunState {
	st := AmpRunState{State: "running"}
	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return st
		}
		st.State, st.Reason = "failed", fmt.Sprintf("reading amp run log: %v", err)
		return st
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var lastID string
	var waiting *AmpWaitingOn
	// stop is a `sessions stop` record in the current segment, and
	// stopExited whether the launcher's exit record followed it.
	var stop *runStopRecord
	var stopExited bool
	// launcher is the current segment's agentmux.start record (its pid and
	// start time) and exited whether its agentmux.exit record followed.
	var launcher ampLauncherRecord
	var exited bool
	for sc.Scan() {
		line := sc.Bytes()
		var rec runStopRecord
		if json.Unmarshal(line, &rec) == nil && strings.HasPrefix(rec.Type, "agentmux.") {
			switch rec.Type {
			case "agentmux.start":
				stop, stopExited = nil, false
				launcher, exited = ampLauncherRecord{}, false
				_ = json.Unmarshal(line, &launcher)
			case "agentmux.stop":
				r := rec
				stop, stopExited = &r, false
			case "agentmux.exit":
				stopExited = stop != nil
				exited = true
			}
			continue
		}
		var init ampStreamInit
		if json.Unmarshal(line, &init) == nil && init.Type == "system" && init.Subtype == "init" && init.SessionID != "" {
			lastID = init.SessionID
			// A fresh init starts a new segment: the run resumed and is
			// working again, so an earlier segment's result no longer
			// decides the state — nor does its pending question.
			st.State, st.Reason, waiting = "running", "", nil
			stop, stopExited = nil, false
			continue
		}
		var res struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			IsError bool   `json:"is_error"`
			Result  string `json:"result"`
			Error   string `json:"error"`
		}
		if json.Unmarshal(line, &res) != nil || res.Type != "result" {
			// A tool_result user record answers a pending question, so a
			// question asked earlier is no longer pending — but only a
			// result record ends the run, so anything else just clears the
			// candidate. (In -x stream logs the tool_result rides a user
			// record; answered questions never reach this path in practice,
			// since the run continues to its result — this only keeps a
			// stale earlier question from shadowing a later one.)
			if w, ok := AmpAskUserChoice(line); ok {
				c := w
				waiting = &c
			} else if isAmpToolResult(line) {
				waiting = nil
			}
			continue
		}
		waiting = nil
		st.ThreadID = lastID
		switch {
		case res.Subtype == "success" && !res.IsError:
			st.State = "done"
		default:
			st.State, st.Reason = "failed", ampResultReason(res.Subtype, res.Result, res.Error)
		}
	}
	if err := sc.Err(); err != nil {
		st.State, st.Reason = "failed", fmt.Sprintf("reading amp run log: %v", err)
		return st
	}
	st.ThreadID = lastID
	// A launcher killed, or lost to a restart, writes no exit record and
	// leaves no result: the run would read running forever (AMUX-168).
	gone := !exited && st.State == "running" && ampLauncherGone(logPath, launcher)
	if stop != nil && (stopExited || gone) && st.State != "done" {
		st.State, st.Reason, st.WaitingOn = "stopped", "stopped", nil
		if stop.By != "" {
			st.Reason = "stopped by " + stop.By
		}
		st.StoppedAt, st.StoppedBy = stop.At, stop.By
		return st
	}
	if st.State == "running" {
		if _, serr := os.Stat(logPath + ".done"); serr == nil && !ampDoneStale(logPath) {
			// A live launcher's marker outranks a .done left behind by a
			// busy attempt or another process: the active run is still
			// working, not failed (AMUX-166).
			if _, live := ampRunActive(logPath); !live {
				st.State, st.Reason = "failed", ampLogTail(logPath)
			}
		}
		if st.State == "running" && waiting != nil {
			st.State, st.WaitingOn = "waiting", waiting
		}
		if st.State == "running" && gone {
			st.State = "failed"
			st.Reason = "amp's launcher is gone (killed, or the machine restarted) and the run never finished: " + ampLogTail(logPath)
		}
	}
	return st
}

// ampLauncherRecord is the launcher's agentmux.start record.
type ampLauncherRecord struct {
	PID int `json:"pid"`
}

// ampLauncherGone reports whether the run's launcher is known to be gone:
// its pid (from the segment's start record, else the pid marker) is not a
// live process, or its pid marker was written before this machine last
// booted, so the pid may now name some other process. With no pid to
// check (an older run, or one whose launcher has not written its start
// record yet) it is not judged gone.
func ampLauncherGone(logPath string, l ampLauncherRecord) bool {
	pid := l.PID
	if pid <= 0 {
		if mp, present := ampRunPID(logPath); present && mp > 0 {
			pid = mp
		}
	}
	if pid <= 0 {
		return false
	}
	if !runPIDAlive(pid) {
		return true
	}
	if fi, err := os.Stat(ampRunPIDPath(logPath)); err == nil {
		if boot := machineBootTime(); !boot.IsZero() && fi.ModTime().Before(boot) {
			return true
		}
	}
	return false
}

// machineBootTime is when this machine last booted, from /proc/stat's
// btime on Linux; zero where it can't be read. A variable for tests.
var machineBootTime = func() time.Time {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			if sec, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return time.Unix(sec, 0)
			}
		}
	}
	return time.Time{}
}

// AmpRunStalledAfter is how long a running amp run log may go without an
// append before a send-originated continue treats it as stalled (see
// ops.Run's InterruptStalled): long enough that a healthy turn's normal
// inter-record gaps never trip it, short enough that a nudge rescues a
// stuck worker within the quarter-hour rather than queuing behind it.
const AmpRunStalledAfter = 10 * time.Minute

// AmpRunLogStalled reports whether the stream log at logPath looks like a
// stuck run: it exists, and neither it nor its ".done" sentinel has been
// touched for at least AmpRunStalledAfter. A missing log (spawn still in
// flight), an unreadable one, or any recent write means not stalled — a
// send must never interrupt a turn that may still be making progress.
// Only mtimes are read; the log's content is untouched.
func AmpRunLogStalled(logPath string) bool {
	info, err := os.Stat(logPath)
	if err != nil {
		return false
	}
	cutoff := time.Now().Add(-AmpRunStalledAfter)
	if !info.ModTime().Before(cutoff) {
		return false
	}
	if done, err := os.Stat(logPath + ".done"); err == nil {
		if !done.ModTime().Before(cutoff) {
			return false
		}
	}
	return true
}

// ampRunIdle reports whether the stream log's current segment has ended
// (done, failed or stopped), so a live process still holding the thread is
// only lingering after its turn rather than running one. A missing log, or
// a running or waiting segment, is not idle.
func ampRunIdle(logPath string) bool {
	switch AmpRunStateOf(logPath).State {
	case "done", "failed", "stopped":
		return true
	}
	return false
}

// ampHandoffWait bounds how long a continue waits for a stopped idle
// holder to disappear before refusing busy again (AMUX-167).
const ampHandoffWait = 2 * time.Second

// waitAmpRunGone polls until logPath no longer belongs to a live run, the
// handoff deadline passes, or ctx ends. It reports whether the run is gone.
func waitAmpRunGone(ctx context.Context, logPath string, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for {
		if _, live := ampRunActive(logPath); !live {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// ampClearRunSentinel drops a leftover ".done" launch-failure sentinel
// before a new run appends to the log, so the fresh segment never
// inherits an earlier segment's failure. Called by the launcher on every
// start (fresh or continued: a continue appends a new init to the same
// log, which is exactly the resume case the sentinel must not shadow).
func ampClearRunSentinel(logPath string) {
	_ = os.Remove(logPath + ".done")
}

// ampRunPIDPath is the active-run pid marker beside logPath: the launcher
// writes its pid there before amp starts and removes it when the run
// ends, so a later send can tell a thread still held open from an idle
// one without spawning another amp (AMUX-166).
func ampRunPIDPath(logPath string) string {
	return logPath + ".pid"
}

// ampRunPID reads the pid from logPath's active-run marker and whether
// the marker file exists at all (present with pid 0 means unreadable or
// mid-write).
func ampRunPID(logPath string) (pid int, present bool) {
	data, err := os.ReadFile(ampRunPIDPath(logPath))
	if err != nil {
		return 0, false
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, true
	}
	return pid, true
}

// ampRunActive reports whether logPath belongs to a live amp run and
// returns that process's pid. The launcher's pid marker is the portable
// check; only when no marker is present is a launcher started before
// markers existed (or whose marker was lost) looked for on Linux by its
// argv still naming logPath. A present marker with a dead pid means the
// launcher is gone, even if an old shell is still finishing its cleanup.
func ampRunActive(logPath string) (pid int, live bool) {
	if markerPID, present := ampRunPID(logPath); present && markerPID > 0 {
		return markerPID, runPIDAlive(markerPID)
	}
	if pid = ampLogProcessLive(logPath); pid > 0 {
		return pid, true
	}
	return 0, false
}

// ampLogProcessLive scans /proc for a live amp run launcher whose argv
// names logPath, covering runs started before pid markers were written.
// Elsewhere /proc is absent and only the marker applies.
func ampLogProcessLive(logPath string) int {
	if logPath == "" {
		return 0
	}
	matches, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		return 0
	}
	for _, p := range matches {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		fields := strings.Split(string(data), "\x00")
		named, ampRun := false, false
		for i, f := range fields {
			if f == logPath {
				named = true
			}
			switch {
			case f == "threads" && i+1 < len(fields) && fields[i+1] == "continue":
				ampRun = true
			case f == "-x" && i > 0:
				ampRun = true
			}
		}
		if !named || !ampRun {
			continue
		}
		var pid int
		if _, err := fmt.Sscanf(filepath.Base(filepath.Dir(p)), "%d", &pid); err == nil && pid > 0 {
			return pid
		}
	}
	return 0
}

// ampClearStaleRunPID removes an active-run marker left by a launcher
// that died without cleaning up. A live run's marker is never removed.
func ampClearStaleRunPID(logPath string) {
	pid, present := ampRunPID(logPath)
	if !present || (pid > 0 && runPIDAlive(pid)) {
		return
	}
	_ = os.Remove(ampRunPIDPath(logPath))
}

// RenameAmpRunLog moves a pending run's stream log to the thread's own
// name and carries its active-run pid marker with it, so a later send to
// the thread sees the still-running launcher.
func RenameAmpRunLog(oldPath, newPath string) error {
	if err := os.Rename(oldPath, newPath); err != nil {
		return err
	}
	if err := os.Rename(ampRunPIDPath(oldPath), ampRunPIDPath(newPath)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ampDoneStale reports whether the ".done" launch-failure sentinel at
// logPath+".done" predates later log writes: the launcher removes the
// marker on every start, so a marker older than the log itself is left
// over from an earlier segment — a run that has since resumed and
// appended — and must not fail the new segment.
func ampDoneStale(logPath string) bool {
	doneInfo, err := os.Stat(logPath + ".done")
	if err != nil {
		return false
	}
	logInfo, err := os.Stat(logPath)
	if err != nil {
		return false
	}
	return doneInfo.ModTime().Before(logInfo.ModTime())
}

// isAmpToolResult reports whether a stream-log line is a user record
// carrying tool_result blocks: the run answered a pending tool_use.
func isAmpToolResult(line []byte) bool {
	var rec struct {
		Type    string `json:"type"`
		Message *struct {
			Content []struct {
				Type string `json:"type"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &rec) != nil || rec.Type != "user" || rec.Message == nil {
		return false
	}
	for _, b := range rec.Message.Content {
		if b.Type == "tool_result" {
			return true
		}
	}
	return false
}

func ampResultReason(subtype, result, resultErr string) string {
	r := strings.TrimSpace(result)
	if r == "" {
		r = strings.TrimSpace(resultErr)
	}
	if len(r) > 300 {
		r = r[:300] + "…"
	}
	if subtype != "" && subtype != "success" {
		if r != "" {
			return subtype + ": " + r
		}
		return subtype
	}
	if r != "" {
		return r
	}
	return "error"
}

// scanAmpInit reads the init record from logPath after byte offset from: a
// continued thread's log already holds earlier runs' init records, so only
// bytes appended by this run count. If the file is shorter than from (it
// was replaced or truncated), scanning starts from the beginning. done
// reports the child already exited — approximated by a ".done" sentinel the
// spawner writes after wait, since the released process can't be waited on
// here.
func scanAmpInit(logPath string, from int64) (id string, done bool, err error) {
	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("reading amp run log %s: %w", logPath, err)
	}
	defer f.Close()
	if from > 0 {
		info, serr := f.Stat()
		if serr != nil {
			return "", false, fmt.Errorf("reading amp run log %s: %w", logPath, serr)
		}
		if info.Size() >= from {
			if _, err := f.Seek(from, io.SeekStart); err != nil {
				return "", false, fmt.Errorf("reading amp run log %s: %w", logPath, err)
			}
		}
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		var init ampStreamInit
		if json.Unmarshal(sc.Bytes(), &init) != nil {
			continue
		}
		if init.Type == "system" && init.Subtype == "init" && init.SessionID != "" {
			return init.SessionID, false, nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", false, fmt.Errorf("reading amp run log %s: %w", logPath, err)
	}
	if _, serr := os.Stat(logPath + ".done"); serr == nil {
		return "", true, nil
	}
	return "", false, nil
}

// ampLogTail is the last few lines of the log: what a failed launch
// printed instead of an init record (amp's mode rejection lands on
// stderr, which the spawner redirects to the same log).
func ampLogTail(logPath string) string {
	return ampLogTailFrom(logPath, 0)
}

// ampLogTailFrom is ampLogTail over the bytes appended at or after from, so
// a failed continue quotes its own error rather than an earlier run's last
// lines on the shared log.
func ampLogTailFrom(logPath string, from int64) string {
	data, err := os.ReadFile(logPath)
	if err != nil {
		return "(no log)"
	}
	if from > 0 && int64(len(data)) >= from {
		data = data[from:]
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	s := strings.Join(lines, " ")
	if len(s) > 500 {
		s = s[len(s)-500:]
	}
	if strings.TrimSpace(s) == "" {
		return "(empty log)"
	}
	return s
}

// AmpFakeSpawn holds what an ops test's fake spawn recorded.
type AmpFakeSpawn struct {
	// Argv is the argv the fake was asked to spawn.
	Argv []string
	// Connections is what the fake `amp config model-providers list
	// --json` prints (AMUX-172); by default one connection serving
	// subco/mdl-2.
	Connections string
	// ConnectionsRead counts the reads of it.
	ConnectionsRead int
	// Instance is the instance the fake was asked to spawn for — the
	// identity ops.Run stamps on the run child (see AmpRunEnv).
	Instance string
	// Mode is the mode the check was asked about.
	Mode string
	// Checked counts mode checks, so tests can assert the check runs (or
	// doesn't) without spawning.
	Checked int
	// Renamed is the title the fake rename was asked to apply; RenameSeen
	// reports whether a rename ran at all.
	Renamed    string
	RenameSeen bool
	// Unarchived is the thread the fake unarchive was asked to restore;
	// UnarchiveSeen reports whether an unarchive ran at all.
	Unarchived    string
	UnarchiveSeen bool
	// Stopped is the thread the fake stop was asked to kill; StopSeen
	// reports whether a stop ran at all. StopWorkdir is the workdir it
	// was scoped to.
	Stopped     string
	StopWorkdir string
	StopSeen    bool
	// Retitled is the background re-title request the run queued: the
	// thread, title, and log it watches for the first assistant record.
	// RetitleSeen reports whether a background re-title was requested at
	// all (synchronously, so tests never race the goroutine).
	Retitled     RetitleRequest
	RetitleSeen  bool
	UnarchivedAt int
	StoppedAt    int
	spawnedAt    int
}

// RetitleRequest is one background re-title: the thread and title to
// re-apply once the agent's first turn lands, plus the stream log the
// waiter watches.
type RetitleRequest struct {
	Thread  string
	Title   string
	LogPath string
}

// AmpSwapForTest substitutes the detached spawn, the mode check, the
// rename, the unarchive, and the run stop so ops tests never touch a real
// amp CLI. The fake spawn records argv and returns a stand-in process;
// spawnLog, when non-nil, is written to the log instead of an init record
// (plus the .done sentinel), standing in for a child that exits before
// any init — e.g. amp rejecting the mode. checkErr is the check's
// verdict, except nil means "run the real shape validation" rather than
// "succeed unconditionally" — so a shape-bad mode is still refused by the
// check under test while a well-formed one passes through without
// spawning. Pass an explicit non-nil error only to force a check failure
// for another reason. The fake rename records its title and succeeds;
// the fake unarchive records its thread id, and the fake stop records its
// thread id and workdir. UnarchivedAt/StoppedAt count spawns before each,
// so continue tests can assert the ordering: stop, then unarchive, then
// spawn. It returns a restore func the test defers, and the record the
// fakes fill in.
func AmpSwapForTest(threadID string, checkErr error) (restore func(), fake *AmpFakeSpawn) {
	return AmpSwapSpawnForTest(threadID, nil, checkErr)
}

// AmpSwapSpawnForTest is AmpSwapForTest with a spawn-level log override:
// spawnLog replaces the init record the fake child would write (plus the
// .done sentinel marking its exit), so tests can drive the real run's
// launch-failure path — e.g. amp's own mode rejection — without a real
// CLI. A nil spawnLog writes the init record for threadID as usual.
func AmpSwapSpawnForTest(threadID string, spawnLog []byte, checkErr error) (restore func(), fake *AmpFakeSpawn) {
	fake = &AmpFakeSpawn{}
	oldStart, oldCheck, oldRename := ampStartNew, checkAmpMode, renameAmpThread
	oldUnarchive, oldStop, oldRetitle := unarchiveAmpThread, stopAmpRun, retitleSpawn
	oldConns := ampConnectionsList
	ampStartNew = func(_ context.Context, instance, _ string, argv []string, _ string, logPath string) (*os.Process, error) {
		fake.Argv = append([]string(nil), argv...)
		fake.Instance = instance
		fake.spawnedAt++
		if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, err
		}
		if spawnLog != nil {
			if _, err := f.Write(spawnLog); err != nil {
				_ = f.Close()
				return nil, err
			}
			_ = f.Close()
			done, err := os.Create(logPath + ".done")
			if err != nil {
				return nil, err
			}
			_ = done.Close()
			return os.FindProcess(os.Getpid())
		}
		if _, err := f.WriteString(`{"type":"system","subtype":"init","session_id":"` + threadID + `"}` + "\n"); err != nil {
			_ = f.Close()
			return nil, err
		}
		_ = f.Close()
		return os.FindProcess(os.Getpid())
	}
	checkAmpMode = func(_ context.Context, _ string, mode string) error {
		fake.Mode = mode
		fake.Checked++
		if checkErr != nil {
			return checkErr
		}
		// oldCheck is the real validation captured above (calling
		// CheckAmpMode here would recurse into this fake).
		return oldCheck(context.Background(), "", mode)
	}
	fake.Connections = `[{"type":"model_provider_subco","active":true,"priority":0,"config":{"modelMapping":"subco/mdl-2"}}]`
	ampConnectionsList = func(_ context.Context, _ string) ([]byte, error) {
		fake.ConnectionsRead++
		return []byte(fake.Connections), nil
	}
	renameAmpThread = func(_ context.Context, _, _, title string) {
		fake.RenameSeen = true
		fake.Renamed = title
	}
	unarchiveAmpThread = func(_ context.Context, _, threadID string) {
		fake.UnarchiveSeen = true
		fake.Unarchived = threadID
		fake.UnarchivedAt = fake.spawnedAt
	}
	stopAmpRun = func(_ context.Context, threadID, workdir string) {
		fake.StopSeen = true
		fake.Stopped = threadID
		fake.StopWorkdir = workdir
		fake.StoppedAt = fake.spawnedAt
	}
	retitleSpawn = func(_ context.Context, _, threadID, title, logPath string) {
		fake.RetitleSeen = true
		fake.Retitled = RetitleRequest{Thread: threadID, Title: title, LogPath: logPath}
	}
	return func() {
		ampStartNew, checkAmpMode, renameAmpThread = oldStart, oldCheck, oldRename
		unarchiveAmpThread, stopAmpRun = oldUnarchive, oldStop
		retitleSpawn = oldRetitle
		ampConnectionsList = oldConns
	}, fake
}

// unarchiveAmpThread restores an archived thread so it can be continued:
// amp archives a thread when an `-x` run ends, and continuing an archived
// thread refuses with "This thread is archived and cannot be continued".
// It runs `amp threads archive --unarchive <id>` the way the transcript
// reader runs amp (empty stdin, through the instance's op env-file when
// one exists). Unarchiving an active thread succeeds (confirmed live
// 2026-10-05), so this is safe before every continue — no need to detect
// the archived state first. StartAmpRun calls it under the thread lock
// after the busy check, so a refused continue never runs it.
//
// Why not `amp threads list --include-archived` to detect it: the list
// only shows archived threads with that flag and costs an extra call on
// every continue for a state that unarchiving fixes unconditionally.
//
// It is a var so tests swap it through AmpSwapForTest.
var unarchiveAmpThread = unarchiveAmpThreadImpl

func unarchiveAmpThreadImpl(ctx context.Context, envFile, threadID string) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd, err := ampRunCommand(ctx, envFile, []string{"threads", "archive", "--unarchive", threadID})
	if err != nil {
		return
	}
	_ = cmd.Run()
}

// StopAmpRun kills the stuck run process behind a waiting thread: in `-x`
// mode nothing can answer a pending `ask_user_choice` dialog, so the run
// just waits, and continuing without stopping it first leaves the stuck
// process holding the thread. It scans the process table for the
// `threads continue <threadID>` child spawned for this instance's workdir
// and SIGKILLs it, leaving the stream log for the continued run to append
// to. Best-effort: a missing process (already exited, run on another
// host) is not an error — the continue still proceeds.
//
// Production calls it through the stopAmpRun var; tests swap it through
// AmpSwapForTest.
func StopAmpRun(ctx context.Context, threadID, workdir string) {
	stopAmpRun(ctx, threadID, workdir)
}

// stopAmpRun is the stop var: production calls it through StopAmpRun,
// tests swap it through AmpSwapForTest.
var stopAmpRun = stopAmpRunImpl

func stopAmpRunImpl(ctx context.Context, threadID, workdir string) {
	if threadID == "" {
		return
	}
	matches, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		return
	}
	var killed []int
	for _, p := range matches {
		if !ampRunCmdlineMatch(p, threadID, workdir) {
			continue
		}
		var pid int
		if _, err := fmt.Sscanf(filepath.Base(filepath.Dir(p)), "%d", &pid); err != nil || pid <= 0 {
			continue
		}
		if proc, err := os.FindProcess(pid); err == nil {
			_ = proc.Kill()
			killed = append(killed, pid)
		}
	}
	// Wait briefly for the killed processes to exit so a caller that
	// immediately continues or hands off the thread cannot race a still
	// live holder or its zombie pid marker (AMUX-167).
	waitPidsDead(ctx, killed, ampStopWait)
}

// ampStopWait bounds how long StopAmpRun waits for killed processes to
// disappear before returning.
const ampStopWait = 5 * time.Second

// waitPidsDead polls until none of pids is alive, within elapses, or ctx
// ends. Zombies count as dead (see runPIDAlive).
func waitPidsDead(ctx context.Context, pids []int, within time.Duration) {
	if len(pids) == 0 {
		return
	}
	deadline := time.Now().Add(within)
	for {
		alive := false
		for _, pid := range pids {
			if runPIDAlive(pid) {
				alive = true
				break
			}
		}
		if !alive || time.Now().After(deadline) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// ampRunCmdlineMatch reports whether the /proc/<pid>/cmdline file holds an
// amp run child for this thread in this workdir: an `amp threads continue
// <threadID>` argv whose cwd is workdir. NUL-separated cmdline bytes are
// compared field-wise so a thread id that is a prefix of another can't
// false-match.
func ampRunCmdlineMatch(cmdlinePath, threadID, workdir string) bool {
	data, err := os.ReadFile(cmdlinePath)
	if err != nil {
		return false
	}
	fields := strings.Split(string(data), "\x00")
	want := []string{"threads", "continue", threadID}
	found := false
	for i := 0; i+len(want) <= len(fields); i++ {
		match := true
		for j, w := range want {
			if fields[i+j] != w {
				match = false
				break
			}
		}
		if match {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	if workdir != "" {
		if link, err := os.Readlink(filepath.Join(filepath.Dir(cmdlinePath), "cwd")); err != nil || link != workdir {
			return false
		}
	}
	return true
}

// StopAmpRuns kills every in-flight amp run child for an instance: both
// fresh `amp -x` starts and `threads continue` follow-ups, scoped by the
// task identity stamped on the child environment (see AmpRunEnv) and the
// run workdir. Retire calls it before removing the worktree so a detached
// run can't keep working in a deleted directory — MERG-31's run kept going
// for 24 minutes after its instance was retired. Best-effort and Linux
// only: no /proc, no scan. A missing process is not an error.
func StopAmpRuns(instance, workdir string) {
	for _, pid := range ampRunPidsForInstance(instance, workdir) {
		if proc, err := os.FindProcess(pid); err == nil {
			_ = proc.Kill()
		}
	}
}

// stopAmpRunsForTest exposes the scan for tests: the pids StopAmpRuns
// would kill for this instance and workdir.
func stopAmpRunsForTest(instance, workdir string) []int {
	return ampRunPidsForInstance(instance, workdir)
}

// ampRunPidsForInstance scans the process table for amp run children of
// one instance: an `amp -x` or `amp threads continue` argv whose stamped
// AGENTMUX_INSTANCE_NAME matches and whose cwd is the run workdir. The
// environ check needs same-user (or root) readability; unreadable
// processes are skipped, never fatal.
func ampRunPidsForInstance(instance, workdir string) []int {
	if instance == "" {
		return nil
	}
	matches, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		return nil
	}
	var out []int
	for _, p := range matches {
		if !ampRunCmdlineMatchAny(p) {
			continue
		}
		if !ampRunEnvironMatch(p, instance) {
			continue
		}
		if workdir != "" {
			if link, err := os.Readlink(filepath.Join(filepath.Dir(p), "cwd")); err != nil || link != workdir {
				continue
			}
		}
		var pid int
		if _, err := fmt.Sscanf(filepath.Base(filepath.Dir(p)), "%d", &pid); err != nil || pid <= 0 {
			continue
		}
		out = append(out, pid)
	}
	return out
}

// ampRunCmdlineMatchAny reports whether the /proc/<pid>/cmdline file
// holds an amp run child at all: a bare `amp -x` start or an
// `amp threads continue` follow-up. NUL-separated cmdline bytes are
// compared field-wise so a thread id that is a prefix of another can't
// false-match.
func ampRunCmdlineMatchAny(cmdlinePath string) bool {
	data, err := os.ReadFile(cmdlinePath)
	if err != nil {
		return false
	}
	fields := strings.Split(string(data), "\x00")
	for i := 0; i < len(fields); i++ {
		switch fields[i] {
		case "-x":
			// A bare `amp --stream-json ... -x <prompt>` start: the
			// binary is argv[0], so -x anywhere after it counts —
			// except `threads continue` argv, which also carries -x
			// after its thread id and is matched below.
			if i > 0 {
				return true
			}
		case "continue":
			// An `amp threads continue <threadID>` follow-up.
			if i > 0 && fields[i-1] == "threads" {
				return true
			}
		}
	}
	return false
}

// ampRunEnvironMatch reports whether the /proc/<pid>/environ file carries
// the stamped instance identity (see AmpRunEnv). NUL-separated environ
// bytes are compared as whole entries so AGENTMUX_INSTANCE_NAME=task-9
// can't false-match a longer value.
func ampRunEnvironMatch(cmdlinePath, instance string) bool {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(cmdlinePath), "environ"))
	if err != nil {
		return false
	}
	want := liveguard.InstanceEnv + "=" + instance
	for _, entry := range strings.Split(string(data), "\x00") {
		if entry == want {
			return true
		}
	}
	return false
}

// checkAmpMode is the mode check var: production calls it through
// CheckAmpMode, tests swap it (this package directly, ops through
// AmpSwapForTest).
var checkAmpMode = checkAmpModeImpl

// maxAmpTitleBytes bounds a run title. amp titles are short sidebar
// labels; 256 leaves headroom without letting a garbage caller value ride
// along in argv unbounded.
const maxAmpTitleBytes = 256

// CleanAmpTitle trims a run title and rejects what amp can't use: empty,
// overlong, or carrying line breaks or NUL bytes (argv rides through a sh
// double-fork, so a newline could smuggle a second command). Empty means
// "no title" — not an error — so callers keep one code path for titled
// and untitled runs.
func CleanAmpTitle(raw string) (string, error) {
	title := strings.TrimSpace(raw)
	if title == "" {
		return "", nil
	}
	if len(title) > maxAmpTitleBytes {
		return "", fmt.Errorf("amp title is %d bytes (limit %d)", len(title), maxAmpTitleBytes)
	}
	if strings.ContainsAny(title, "\x00\r\n") {
		return "", fmt.Errorf("amp title %q contains a line break or NUL byte", title)
	}
	return title, nil
}

// maxAmpLabelBytes bounds one run label. amp labels are short filter
// tokens; 64 leaves headroom without letting a garbage caller value ride
// along in argv unbounded.
const maxAmpLabelBytes = 64

// CleanAmpLabels trims run labels and drops what amp can't use: empty,
// overlong, or carrying line breaks, NUL bytes, or commas (argv rides
// through a sh double-fork, so a newline could smuggle a second
// command). Empty in, empty out — not an error — so callers keep one
// code path for labeled and unlabeled runs.
func CleanAmpLabels(raw []string) []string {
	var out []string
	for _, r := range raw {
		l := strings.TrimSpace(r)
		if l == "" || len(l) > maxAmpLabelBytes {
			continue
		}
		if strings.ContainsAny(l, "\x00\r\n,") {
			continue
		}
		out = append(out, l)
	}
	return out
}

// ampRenameCommand builds the bounded rename call that re-applies a run
// title once the thread exists: amp's auto-title replaces `--title` with
// its own summary while the agent works (confirmed live 2026-10-06 —
// workers showed "Host mode enforcement", not the task title), so the
// rename keeps the sidebar on the task's name. Only re-applied while the
// thread is unarchived: amp refuses to rename an archived thread, and
// the retire archives after renaming, not before. Best-effort by design
// — callers ignore a rename error once the run itself succeeded.
func ampRenameCommand(ctx context.Context, envFile, threadID, title string) (*exec.Cmd, error) {
	return ampRunCommand(ctx, envFile, []string{"threads", "rename", threadID, title})
}

// renameAmpThread is the rename var: production calls it through
// RenameAmpThread, tests swap it through AmpSwapForTest.
var renameAmpThread = renameAmpThreadImpl

// RenameAmpThread re-applies title to threadID and ignores every failure:
// the run already succeeded, and a rename must never turn that into a
// refusal. That includes archived threads, which amp refuses to rename —
// they keep whatever title they had.
func RenameAmpThread(ctx context.Context, envFile, threadID, title string) {
	if title == "" {
		return
	}
	renameAmpThread(ctx, envFile, threadID, title)
}

func renameAmpThreadImpl(ctx context.Context, envFile, threadID, title string) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd, err := ampRenameCommand(ctx, envFile, threadID, title)
	if err != nil {
		return
	}
	_ = cmd.Run()
}

// CheckAmpMode validates the shape of mode without spawning anything:
// empty means "no mode" and always succeeds, while an overlong value or
// one carrying line breaks or NUL bytes is refused before it can ride
// along in argv. A mode that passes the shape check but names nothing
// real is rejected by the real run itself, which refuses quoting amp's
// own error — so no turn is ever spent on a throwaway check thread and no
// junk thread reaches the sidebar or the phone notification.
func CheckAmpMode(_ context.Context, _ string, mode string) error {
	return checkAmpMode(context.Background(), "", mode)
}

func checkAmpModeImpl(_ context.Context, _ string, mode string) error {
	if mode == "" {
		return nil
	}
	if len(mode) > maxAmpModeBytes {
		return fmt.Errorf("amp mode %q is %d bytes (limit %d)", mode, len(mode), maxAmpModeBytes)
	}
	if strings.ContainsAny(mode, "\x00\r\n") {
		return fmt.Errorf("amp mode %q contains a line break or NUL byte", mode)
	}
	return nil
}

// ampConnectionsList is the connection-list var: production reads amp's
// list as the instance's own amp account, tests swap it through
// AmpSwapForTest.
var ampConnectionsList = ampConnectionsImpl

func ampConnectionsImpl(ctx context.Context, envFile string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd, err := ampRunCommand(ctx, envFile, []string{"config", "model-providers", "list", "--json"})
	if err != nil {
		return nil, err
	}
	return cmd.Output()
}

// AmpConnections returns `amp config model-providers list --json` for the
// instance's amp account (AMUX-172). It runs no model. The caller reads
// only routing fields from it (see ampproviders) and never prints it.
func AmpConnections(ctx context.Context, envFile string) ([]byte, error) {
	return ampConnectionsList(ctx, envFile)
}
