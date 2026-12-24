# Codex runner

`codex` is a headless agentmux runner shaped like [amp](amp-run.md): a
detached `codex exec --json` writes a JSONL stream to a log, state is read
from the log, and a continue resumes the same thread. There is no resident
codex process and no TUI; the instance keeps only a placeholder tmux session.

## Setup

1. Install the `codex` CLI for the run user and log in (see Auth).
2. Fix the sandbox if the host is Ubuntu 24.04+ — see
   [codex-sandbox.md](codex-sandbox.md). `agentmux doctor` runs the self-test.
3. Create an instance: `agentmux new -y -agent codex -model MODEL ...`
   (`-model` becomes the instance's `AGENTMUX_MODEL`; leave it unset for
   codex's own default). Task instances come from `sessions create` with a
   codex template, like any agent.
4. Run a prompt (the prompt always comes from `-file`, never argv):

```sh
agentmux sessions run -file prompt.md [-model M] [-effort E] [-sandbox MODE] task-1@build-box
agentmux sessions run -file followup.md -thread THREAD_ID task-1@build-box
agentmux sessions status 'task-1@build-box#THREAD_ID'
agentmux sessions read   'task-1@build-box#THREAD_ID'
```

`-model` must be one the [catalogue](model-catalogue.md#what-sessions-run--model-accepts)
offers for codex on that host.

A run launches `codex exec --json -C <worktree> -s <sandbox> [-m M] [-c
model_reasoning_effort=E] -` with the prompt on stdin from a private file. A
continue is the same with `resume <thread_id>` before the trailing `-`. Output
is appended to `~/.local/state/agentmux/sessions/<instance>/codex-run-<thread>.jsonl`,
bracketed per run by `agentmux.start` / `agentmux.exit` records.

On Linux each run gets its own transient systemd scope named for the instance
(`agentmux-<instance>-run-<random>.scope`) through `systemd-run --user --scope`
(or `--system` when run as root), with a plain detached launch as the fallback
where no systemd manager is reachable. The run does not inherit the sender
service's cgroup, so restarting that service cannot stop it (AMUX-163).

## State

Each `thread.started` / `agentmux.start` begins a segment. `turn.completed` is
`done`; `turn.failed` is `failed` with the flattened error (`rate_limited` for a
429 or a rate/usage limit); a bare `error` event is not terminal; an
`agentmux.exit` with no result is `failed`; no event for 10 minutes while
running reports `stalled`. A continue of a still-working thread is refused
(`busy`). An `agentmux.stop` record from `sessions stop` followed by the
launcher's exit record is `stopped` (with who and when); a continue resumes
the thread as usual. See [Stopping a run](gateway.md#stopping-a-run).

## Send

`agentmux send` to a codex worker never pastes into a terminal. A healthy
running turn gets the message through `codex queue` and keeps running; a stalled
turn is stopped and replaced by `codex exec resume`; an idle, done or failed
thread is resumed. A queued message is guaranteed to arrive with the next
continue (probed headless: `codex queue --thread ID --message TEXT` persists it
and the next `exec resume` answers it); whether a running `exec` picks it up
mid-turn is not proved. `-doorbell` is unsupported.

## Auth

One ChatGPT login per run user, shared by all of that user's codex instances
through `$CODEX_HOME`. `agentmux auth status -all` reports it using `codex
login status` only; agentmux never reads `auth.json`. `agentmux auth login` is
claude-only; re-auth codex with `codex login --device-auth` as the run user (it
prints a URL and a one-time code, no pasted code needed — see AGENTS.md).
`OPENAI_API_KEY` and `CODEX_API_KEY` are dropped from the run child so a run can
never silently switch the account to metered billing.

## Sandbox and approvals

Default `workspace-write`; `read-only` is allowed. `danger-full-access` and the
bypass flags are refused unless the instance registry has
`AGENTMUX_CODEX_ALLOW_UNSAFE_SANDBOX=1` (set by hand; never copied from a
template). Codex has no per-file allowlist, so `-allow-file` is unsupported
(create warns). The task-note vault directory is granted with `--add-dir` from
the registry key `AGENTMUX_CODEX_ADD_DIRS` (comma-separated absolute paths,
copied from the template by create, which also appends the git dirs a commit
writes so the worker can commit in its worktree: the worktree's own admin dir
and the shared `objects`, `refs` and `logs` dirs; put the mergentic state dir
in the template's value). Codex's workspace-write also makes the
system temp directory writable. Task instances carry the liveguard identity, so
they cannot reach live Discord or the live daemon.

`agentmux sessions template add -from INSTANCE@HOST -agent codex` creates a
Codex instance for the same project, workdir and run user as the source. An
optional host default in `~/.config/agentmux/codex.yaml` has this shape:

```yaml
add_dirs:
  - /home/alice/shared-work
```

Those directories are added to the runner's writable directories.

Codex task runs keep `workspace-write` filesystem confinement and enable
Codex's managed network policy with an allowlist for package registries:
npm, Go modules, and Python packages. Local/private network binding remains
disabled. This policy is attached by the runner to `task-*` instances only;
regular Codex instances retain their configured network policy. The allowlist
does not include source-control hosts, so dependencies that fetch directly
from Git repositories still need to be vendored or otherwise available from
the configured registries.

### Committing from the sandbox

Codex (0.160.x) workspace-write keeps any directory named `.git` read-only
even when it is a writable root, so granting the repo's shared `.git` does not
let a worker commit (`index.lock: Read-only file system`). Proved with `codex
exec -s workspace-write` against a scratch repo: `--add-dir` of `.git` fails;
`--add-dir` of `.git/worktrees/<name>`, `.git/objects`, `.git/refs` and
`.git/logs` commits and moves the branch ref; a `git clone
--separate-git-dir=<path not named .git>` checkout with that path as the root
also commits. The subdirectory grant keeps the worktree layout, and `.git/config`
and `.git/hooks` stay read-only (a worker's write to either fails), so it
cannot change config or plant a hook. Existing instances keep the add-dirs they
were created with; recreate them to pick up the grant.

### Making a worktree from a run

A `workspace-write` run in a Git checkout can also make its own worktree and
commit there, without `danger-full-access` (AMUX-155). Before it starts the
thread, the run:

- grants the repo's shared `worktrees`, `objects`, `refs` and `logs` dirs and
  `~/<repo>-worktrees`, creating `.git/worktrees` and the worktrees root if
  they are missing (the sandbox could not create them inside `.git`);
- fetches `origin` outside the sandbox, which has no network, so the thread
  starts from a fresh `origin/main`. A failed fetch is a warning on the run,
  not a refusal;
- turns off automatic upstream tracking for the thread's git
  (`branch.autosetupmerge=false` through `GIT_CONFIG_PARAMETERS`), because
  recording an upstream writes `.git/config`, which stays read-only. Without
  it `git worktree add -b NAME PATH origin/main` fails and rolls back.

So the thread runs `git worktree add -b NAME ~/<repo>-worktrees/NAME
origin/main`, then commits in it. It cannot fetch or push itself. A
`read-only` run gets none of this. A repo with per-worktree config
(`extensions.worktreeConfig`) gets no worktree grants and a warning: a writable
worktrees dir would let the thread set another worktree's hooks path. Make
the worktree with `sessions create` there instead.

### Full project tests from a Codex task

Inside a Codex task session run `agentmux sessions check`. The CLI sends only
the stamped task instance name to a dedicated task-check broker mailbox; it
does not connect to `agentmuxd`. The broker checks the request file owner
against the task run user in the instance registry. It accepts only
the fixed `go test ./...` check for `m-rk/agentmux`, and `go vet ./...` followed
by `go test ./...` for `m-rk/mergentic`. A root-managed transient systemd
service runs the fixed Go command as the ordinary task user with low CPU
priority. The service uses a private network namespace with loopback, private
temporary storage, hides home and runtime socket directories, makes system
paths read-only, and bind-mounts only the assigned worktree read-only. A
root-owned bind source exposes private writable home, cache, and temp
directories to that service. Module and automatic
toolchain downloads are disabled, and the private directories are removed
when the check finishes. The root broker service accepts only small request
files from the dedicated `/tmp` mailbox and returns a response readable only
by the requesting task user. If the root system service cannot enforce these
properties, the check fails without an unsandboxed fallback. Unknown request
fields are rejected, so the broker accepts no caller-supplied command, path,
or environment.

The CLI prints combined stdout/stderr and a final result line with project,
exit code and duration in the same Codex thread. `sandbox_denial` identifies
host permission or local-listener restrictions, `test_failure` identifies a
failed check, `mixed_failure` reports both, and `execution_error` means the
check could not start or finish. This route does not grant access to the
general daemon socket or change Codex's sandbox settings. The normal ship
check remains authoritative.

### Screenshots of a local preview from a Codex task

A Codex task cannot screenshot its own preview. The sandbox denies the worker
TCP sockets (so it cannot serve a page, whatever `allow_local_binding` says,
which governs only the managed proxy) and headless Chromium aborts at startup
inside it. The managed network allowlist stays as it is; the capture runs on
the host instead.

Build the page to a static folder inside the worktree, then run
`agentmux sessions preview [-page /index.html] [-width N] [-height N] [-json] FOLDER`.
It prints the path of the PNG, which the worker can read (and which an image-
capable review step can open). The request goes through a preview mailbox in
`/tmp`, served by the same root broker service as `sessions check` (one unit to
install and restart); it does not connect to `agentmuxd`.

The broker serves the folder read-only on a loopback port and runs a headless
Chromium as the task's run user. Limits are fixed:

- The folder must resolve, symlinks included, to a directory inside the
  instance's own workspace, which comes from the instance registry and never
  from the request. The request file's owner must be the task's run user.
- One capture at a time per instance, and two at once on the host.
- A 45 s timeout for the whole capture, a viewport of at most 2560 by 2560, and
  a picture of at most 8 MiB.
- The browser is pointed at a dead proxy with only loopback bypassed, so it
  never fetches a remote URL, whatever the page asks for. Chromium's own
  sandbox is off, because current Ubuntu disables the unprivileged user
  namespaces it needs; the unprivileged user, the dead proxy and a static
  folder are what contain it.
- Unknown request fields are rejected: the broker takes no command, browser
  flag or environment from a worker.

Pictures are stored under `/var/lib/agentmux-preview/<instance>/`, a
root-owned directory the worker can read but not write (the newest 20 are
kept), and removed when the instance is retired. The root broker never works
inside a path the run user owns: the store is created by walking from `/` and
refusing any symlink, every operation in it goes through an `os.Root` that
refuses a link leaving the store, the worker's folder is pinned to the
directory that was validated, and the browser's profile and output sit in a
scratch directory under the store that is handed to the run user with an
fd-based chown and read back through the same `os.Root`. A server the worker
runs on a unix socket is not supported: the task profile denies `bind` and
`connect` on every socket, not just TCP ones.

Inside the Codex sandbox host root is not mapped into the task's user
namespace, so the root-owned mailbox and store read as the kernel's overflow
uid (usually 65534). The worker side of `sessions preview` and `sessions check`
accepts that uid in place of root only when it is running in a user namespace;
the broker itself still refuses to start on a mailbox it does not own. Every
directory from `/` down to the store is kept searchable (0755) so the worker can
open the picture at the path it is given; the broker refuses to capture into a
store a task user could not reach.

The browser is pinned to Chromium revision 1243, the headless shell that
playwright-core 1.63.x installs under `~/.cache/ms-playwright`. Anything else on
the host that drives that Chromium through playwright-core must stay on 1.63.x;
bump both together. `AGENTMUX_PREVIEW_CHROME` in the broker's environment points
it at a different binary.

This is Linux only, like the task-check broker.

## Spend

Usage draws on the logged-in ChatGPT plan's quota and rate limits, not
per-token credits — a shared, finite allowance. Tests and deploy never make
live model calls (see the fake codex below); the only live path is the opt-in
`agentmux deploy -codex-live`. Per-turn usage appears in `turn.completed` but is
not accounted by agentmux yet.

## Retire

`agentmux retire` on a codex task instance stops its in-flight `codex exec`
children (matched by the instance identity in the process environment plus the
worktree as cwd) before the worktree goes. The branch is kept unless merged,
like any agent, and codex's own rollout files under
`$CODEX_HOME/sessions/` are kept, like Claude transcripts. Archiving the thread
with `codex archive <id>` is left to the operator.

## Deploy smoke

`agentmux deploy` includes a codex dry run on each host that has a codex
instance: a dry-run `sessions run` of the smoke name validated against that
instance. It starts no process and spends nothing. Hosts without a codex
instance, or whose gateway grants no run for the smoke name, are skipped.
`agentmux deploy -codex-live` additionally runs one tiny read-only, low-effort
turn on the local host's first codex instance and waits for it to finish `done`.

## Fake codex

`daemon/testdata/fakecodex/codex` is a test double that prints canned,
synthetic `--json` JSONL and never touches a network or a model. Select a
scenario with `FAKE_CODEX_SCENARIO=success|turn_failed|error_item|rate_limit|hang`
(`FAKE_CODEX_HANG_SECONDS`, `FAKE_CODEX_THREAD_ID`, `FAKE_CODEX_QUEUE_LOG`
tune it). Tests put it on the run PATH. Task instances also get a wrapper that
refuses a real `codex exec` unless `AGENTMUX_ALLOW_LIVE_CODEX=1`.

## Spike notes (codex-cli 0.160.x)

- `codex exec --json` emits `thread.started{thread_id}`, `turn.started`,
  `item.completed`, `turn.completed{usage}` and `turn.failed{error}`; the exit
  code is non-zero on failure. Always give a prompt or `</dev/null`; stdin is
  read when there is none.
- `codex exec resume <id>` continues with context and emits a new
  `thread.started` with the same id, so a log with several segments looks like
  amp's.
- Effort is `-c model_reasoning_effort=...`; valid models and levels are
  per-model (codex's own cache), so no model ids live in agentmux.
- Saved sessions live at `$CODEX_HOME/sessions/YYYY/MM/DD/rollout-*.jsonl`;
  `codex archive|delete|unarchive <id>` manage them.
- A model the account may not use fails with a 400 `invalid_request_error`.
- A rate-limit event shape was not provoked on purpose; the parser treats 429
  and rate/usage-limit text as `rate_limited`.
- TUI codex instances are not supported (a pasted prompt needs a delay before
  Enter, and footer markers were not captured).
