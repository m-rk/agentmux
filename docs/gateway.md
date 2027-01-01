# Gateway

`agentmux gateway` is a small HTTP service on a host's tailnet address. An
orchestrator on another tailnet host can list that host's agent sessions,
check whether one can take a message, read its transcript, and send it a
message. Who may do what is decided by the tailnet policy, not by anything
stored on the host. Design: [design/gateway.md](design/gateway.md) (phase 4).

The wire format is in `daemon/internal/gatewayapi`. The server is
`daemon/internal/gateway`.

## How a request is handled

1. The gateway only listens on a tailnet address (`100.64.0.0/10` or
   `fd7a:115c:a1e0::/48`). It refuses to bind anything else.
2. For each request it runs `tailscale whois --json <remote ip:port>` (results
   are cached per IP for 30 seconds, so a policy change takes up to that long
   to apply). That gives the calling node's name and the app capability the
   policy grants it.
3. The node name, lower-cased, is the **principal**. It is what shows in the
   provenance prefix of a sent message and in the host's send audit log. A
   request cannot set it.
4. An operation on `name@host` is allowed when some grant lists the operation
   and has a session pattern matching `name@host` (a `#thread` suffix is
   ignored). `list` is allowed when any grant lists it, and returns only the
   sessions those grants' patterns match. `create` is checked against the
   address of the session it would create, `<new instance>@<this host>`.
5. Rate limits apply per principal: sends and creates share one bucket, 30 a
   minute (burst 10); the two job requests
   share 60 a minute (burst 10); everything else 300 a minute (burst 60).

It fails closed. If whois fails, the node has no name, the capability is
missing, or its value is not an array, every request gets `403 forbidden`.
A grant with an unknown op name, no ops, no sessions, or a bad pattern is
ignored whole.

Replies: a problem with the request as a whole (unknown caller, bad route,
wrong method, bad or oversized body) is a non-2xx `{"error": {"reason", "detail"}}`.
For `send`, a request that parsed and was then refused (`forbidden`,
`rate_limited`, or any reason `ops.Send` gives, such as `busy`) is HTTP 200
with the same result object a delivered send has, `ok: false` and a `reason`.
Every other operation, `create` included, refuses with a non-2xx status from
`gatewayapi.HTTPStatus` (400, 403, 404, 421, 429, 501, 503, 500). `events` is
reserved and answers 501.

## Tailnet policy

One grant covers every host. Tag each host that runs the gateway
`tag:agentmux-host`, and tag or name the orchestrators however you like. The
capability name is a domain you own plus a path; `example.com` below is a
placeholder.

```json
"grants": [
  {
    "src": ["tag:agentmux-orchestrator"],
    "dst": ["tag:agentmux-host"],
    "ip":  ["tcp:4288"],
    "app": {
      "example.com/cap/agentmux-gateway": [
        {"ops": ["list", "read", "status", "threads"], "sessions": ["*@*"]},
        {"ops": ["send"], "sessions": ["web*@*"]},
        {"ops": ["create"], "sessions": ["task-*@build-box"]},
        {"ops": ["template-add"], "sessions": ["*@build-box"]}
      ]
    }
  }
]
```

Each entry of the array is a grant object:

| field      | meaning |
|------------|---------|
| `ops`      | any of `list`, `status`, `threads`, `read`, `send`, `create`, `template-add`, `run`, `stop`, `retire`, `gc`, `events`, `ship-publish`, `versions`, `selfupdate-log`, `selfupdate-check`, `runners`, `job-next`, `job-report`, `picture-next`, `picture-report` |
| `sessions` | `path.Match` patterns over `<instance>@<host>`; `*` does not match `/` |

Entries add up: a call is allowed if any one entry allows it. There is no
deny. `create` starts an agent and a Git worktree on the host, so it is never
implied by another op: grant it explicitly, with a session pattern that limits
the names it may create (`task-*@build-box` above). The same holds for
`retire` (ends a session and deletes its branch) and `gc` (deletes retired
leftovers host-wide). `stop` goes the other way: a `send` grant on a session
also allows stopping its run, which leaves the session and its thread intact. `ip: tcp:4288` is the network path; the `app` capability is the
authorization.

`template-add` provisions a same-project runner from an existing instance;
the grant is checked against the source instance address and should be limited
to the hosts and source instances that may be used for onboarding.

## Reading a transcript

`POST /v1/read` with `{"address": "name@host#thread", "cursor": "", "limit": 20}`
returns one page of messages, newest last (`transcript.Page` in
`daemon/internal/transcript`). `threads` lists the thread ids. Every message
is `untrusted: true`; its `text` is redacted and capped at 8 KiB.

For Claude Code sessions the read starts from the end of the transcript
file and parses backwards in growing windows until it has the page, so the
newest page costs about the same whether the file is 1 MB or 200 MB. A
window only counts from a prompt you or another person wrote onward, so a
very long run of tool calls with no prompt between needs a bigger window.
Its `older` cursor looks like `@<offset>.<n>`; a plain-number cursor from an
older agentmux still works, by parsing the whole file.

A Claude Code message the session took mid-turn is returned as a user
message where Claude absorbed it, even though the transcript logs it as a
`queue-operation` removal rather than a user record. A message also recorded
as a queued user prompt is returned once. Messages another Claude session
sent (cross-session relays and subagent hand-backs) stay out, as before.

A short update Claude Code shows while it is still working comes through as
assistant text, in its place, in the same message as the tool call it came
with. Claude Code records it as a `thinking` block on a line whose
`thinkingDisplay` is `updates`. All other thinking stays out, whether its line
has another value there or none. An update that is the newest thing in the
session is held back until the next line, usually its tool call a few seconds
later, so it never looks like a finished reply.

Image data (pasted screenshots, images a tool returned) is never included.
It is cut out of each line before parsing, without being decoded, and the
message instead lists it under `images`:

```json
"images": [{"part": "content[0].content[1]", "media_type": "image/png", "bytes": 48213}]
```

`part` is where the image sits in that record's `message.content`
(`content[0].content[1]` is inside a tool result), and `bytes` is the
decoded size. A caller that needs the image reads it from the session's
JSONL record with that message's id. A user message that is only an image
shows up with empty `text` and its `images`.

A Claude Code or Codex assistant message carries its `model` and token
`usage`:

```json
"model": "example-model",
"usage": {"input_tokens": 12, "output_tokens": 340, "cache_read_tokens": 41000, "cache_write_tokens": 900}
```

A field the runtime didn't record is left out, never zero. `input_tokens` is
uncached input only, for both agents (Codex itself counts cached input in
it), and `output_tokens` includes reasoning. A reply split over several
transcript lines is one message with its usage once, so a thread's messages
can be added up. Codex records tokens per run, not per message: a run's use
is on its last message, its other messages have none, and a run still going,
failed or stopped has neither usage nor model (what a failed or stopped run
used is counted with the next completed one). A Claude reply that was only
thinking isn't a message, so its tokens don't show.

An assistant message's `tools` lists its tool calls. Each has a `name`, a
one-line `summary`, and since AMUX-149 an `input`: the call's arguments as a
JSON object. A session sending a file (Claude Code's `SendUserFile`) shows
up as:

```json
{"name": "SendUserFile",
 "input": {"files": ["/path/to/chart.png"], "status": "normal", "caption": "Weekly chart"}}
```

so a client can show the file next to the message: read `files` and
`caption` from the call's `input`, then fetch the file from the session's
host by some other route (the transcript holds the path, not the file).

`input` gets the same redaction as message text, plus some limits of its own:

- A string under a secret-looking key (`api_key`, `password`, `*_token`,
  `authorization`, ...) becomes `"[redacted]"`.
- Each string is capped at 1 KiB, keeping its head and tail.
- The whole input is capped at 4 KiB. Past that, the largest top-level
  fields are dropped first, so paths and captions survive while file
  contents go, and the call gets `"input_truncated": true`.

`input` is absent for tool results, for calls that recorded no arguments,
and for runners whose reader doesn't keep tool calls (codex keeps only the
agent's messages). Claude Code, opencode and amp records all have it,
including transcripts written before this change, because it is read from
the runtime's own records each time. Clients that ignore `input` see the
same `{name, summary, error}` as before.

## Starting a task session

`create` makes a Git worktree and a new instance on the gateway's host, so an
orchestrator can start a task there.

```json
POST /v1/create
{"template": "web@build-box", "instance": "task-42", "branch": "feature/task-42",
 "base": "main", "worktree": "task-42", "allow_files": ["/home/me/notes/task-42.md"]}
```

| field         | meaning |
|---------------|---------|
| `template`    | an existing instance on this host; its agent, provider, model, provider base URL, API key env var name and run user are copied |
| `instance`    | name of the new instance; the grant is checked against `<instance>@<this host>` |
| `branch`      | branch the worktree is on |
| `base`        | optional branch on `origin` a new branch starts from (`main`; a leading `origin/` is accepted). It is fetched first, and the call is refused (`failed`) if the fetch fails or `origin/<base>` is missing; a local ref is never used instead. Default (no `base`): the `origin/HEAD` target, else `HEAD`, after a best-effort `git fetch origin` |
| `worktree`    | optional directory name, default the instance name |
| `allow_files` | optional absolute paths on this host the agent may read and edit, as for `agentmux new -allow-file` |

The worktree goes in `<parent of the template's repo>/<repo>-worktrees/<worktree>`,
made from the template's workdir with `git worktree add -b <branch> <path>
<start>`. With `base`, that is `git fetch origin <base>` followed by
`origin/<base>`. If the branch already exists
and is not checked out, the worktree uses it. A worktree already at that path
on that branch is reused; any other existing path is refused (`invalid`). An
instance with that name and workdir is reused; with another workdir it is
refused. The call returns when the instance is created, not when it is ready;
poll `status`.

```json
{"address": "task-42@build-box", "name": "task-42", "agent": "claude-code",
 "status": "running", "workdir": "/home/me/src/app-worktrees/task-42",
 "project": "owner/app", "branch": "feature/task-42", "created": true,
 "base": "main", "base_commit": "9fceb02d0ae598e95dc970b74767f19372d61af8"}
```

`base` and `base_commit` (the commit the worktree started from) are present
when the request had a `base`. When this call made the branch it is the fetched
`origin/<base>` commit; when the branch already existed (typically a retry
after an earlier create made the worktree but failed later) it is the
merge-base of the branch and `origin/<base>`. If that cannot be determined the
result carries a `warnings` entry saying so instead of silently omitting it.

A claude instance create checks `claude auth status --json` as the run user
and, if that does not report `loggedIn`, checks once more after about 20
seconds (a credentials refresh can make a logged-in host look logged out for a
moment). If both checks fail the `failed` detail names what each one saw
(command failure, unparseable output, or `loggedIn=false`), and callers should
show that detail, retry once, then ask rather than switch runner.

`created` is false when an existing instance was reused. A refusal is a non-2xx
`{"error": {"reason", "detail"}}`: `invalid` (names, branch, base name, worktree
path, allow-file, or an instance name clash), `not_found` (template),
`forbidden`, `rate_limited`, `unsupported` (the template's workdir is not in a
Git checkout, or its run user is not the gateway's user), `failed` (including a `base` that could not be fetched or is missing on origin).

From a shell, routed by the template's host:

```sh
agentmux sessions create -template web@build-box -instance task-42 -branch feature/task-42
agentmux sessions create -template web@build-box -instance task-42 -branch feature/task-42 -base main
```

`-base` is listed in `agentmux sessions create -h`; a caller can detect support
from that line. `-json` adds `base` and `base_commit` to the result.
`-dry-run` checks everything a real create would — including fetching
`origin/<base>` — but creates nothing; see [Deploy](deploy.md).

### Recording the task (AMUX-147)

`-task KEY-N` (for example `-task AMUX-147`) records the task the
instance works on as `AGENTMUX_TASK_ID` in its registry. `agentmux list
-json`, the gateway's list and status, and the create result then show it
as `task_id`. A key that is not `KEY-N` (upper-case letters and digits, a
hyphen, then a number) is refused as `invalid` before anything is created.
Reusing an instance with `-task` records the new key, like the branch;
reusing it without `-task` keeps the recorded one. Instances made without
`-task` have no `task_id`, and their session and lane names are unchanged,
so a reader that falls back to the name still works. `-task` is listed in
`agentmux sessions create -h`, so a caller can check for it there before
passing it.

### Commit hygiene: no agent trailers (AMUX-64)

Commits in task worktrees carry no agent, AI or `Co-Authored-By` trailers
outside `go1com` repos (MERG-7's attribution rule). `sessions create`
enforces that with a `commit-msg` hook instead of hand-stripping at ship
time: for repos whose origin lives outside the `go1com` GitHub org, the
create writes a `commit-msg` hook into the worktree's own git dir and
scopes `core.hooksPath` to it (worktree-scoped, so the main checkout and
every other worktree keep their own hooks). The hook deletes
`Amp-Thread-ID`, `Co-Authored-By`, `Claude-Session`, `Generated-With`
and `Generated with ...` lines, drops the blank lines left behind, chains
a pre-existing `commit-msg` hook first (preserved as `commit-msg.local`
in the same dir), and logs one line to stderr when it stripped anything.
A `go1com` origin skips the install; a dry-run create installs nothing.

The ship-side check is `agentmux ship-check`:

```sh
agentmux ship-check task-42-feature       # branch past the origin default branch
agentmux ship-check -base main task-42-feature
agentmux ship-check -json -workdir /path/to/worktree task-42-feature
```

It fetches `origin` first (so a stale remote-tracking ref cannot hide a
trailer that already merged), then refuses — exit 1, naming each
offending commit hash and subject — when any commit on the branch past
the base still carries one of those trailers. It also scans the
worktree's uncommitted changes (staged, unstaged, and untracked files,
capped at 20 findings) for private hostnames (`*.tail*.ts.net`,
`*.local`, `*.lan`) and personal home paths (anything but the generic
`/home/alice` and `/Users/alice` placeholders) and prints those as
advisory `ship-check privacy:` lines — they never hold the ship, which
is what review used to catch by hand. `-json` prints
`{"ok", "trailers": [{"hash", "subject"}], "privacy": [...]}` instead.

### Pinning a claude model and effort

(Speed is pinned the same way, see [Fast mode](#fast-mode) below.)

A claude-code instance is otherwise created with whatever model the account
or the template's settings default to. To pin one:

```sh
agentmux sessions create -template web@build-box -instance task-42 -branch feature/task-42 \
  -model opus -effort high
```

`-model` takes an alias (`fable`, `opus`, `sonnet`, `haiku`, optionally `[1m]`) or a
full id (`claude-<family>-<version>`); `-effort` is `low`, `medium`, `high`,
`xhigh` or `max`. They are recorded in the instance's registry
(`AGENTMUX_CLAUDE_MODEL`, `AGENTMUX_CLAUDE_EFFORT`) before the first launch
and passed as `claude --model` / `--effort` on every launch, so a restart
keeps them. A model chosen later with `/model` in the chat replaces the
pinned one at the next restart, and is kept in an unpinned session too, even
if Claude hasn't replied since (AMUX-186). Without a pin the new instance inherits the template's pin, and
a template with none launches with no flags, exactly as before.

An unsupported model or effort is refused (`invalid`) before anything is
created, never replaced by a default; so is a pin on a template that takes
none (`unsupported`) or a pin that differs from an existing instance's (a pin
applies only at creation).

An opencode template takes `-model provider/model` (AMUX-171), so an instance
can start on any model nobody set up beforehand:

```sh
agentmux sessions create -template oc@build-box -instance task-43 -branch feature/task-43 \
  -model subco/example-2
```

The template's own provider keeps its base URL and key env with the new
model. Any other provider must be one the run user's opencode already knows
(signed in, or in the user's own opencode config). That instance is recorded
with `AGENTMUX_PROVIDER_SIGNED_IN=1` and no base URL, and its `opencode.json`
names only the model. Create first checks that the run user's
`opencode models <provider>` lists the model, and refuses it otherwise.
`-effort` and `-speed` stay claude-code only. The model id to pass is a
model's `launch.model` for the opencode runner in `models list -json`.

`sessions run` takes the same flags for a claude-code instance:

```sh
agentmux sessions run -file prompt.md -model opus -effort high task-42@build-box
```

The prompt is pasted into the running session. A claude session's model and
effort are fixed by the flags it was launched with, so when `-model` or
`-effort` differs from the instance's current pin, the pin is recorded in its
registry (as above), the session is restarted so it launches with
`claude --model` / `--effort`, and the prompt is delivered once it is ready;
the old pin is restored if delivery fails. A value that already matches, or
no flags, leaves the session untouched. Restarting ends the live conversation
(it is resumed only if the instance has a `AGENTMUX_RESUME` session), so pass
a different model or effort only to an idle session or one made for the run.
A model the [catalogue](model-catalogue.md#what-sessions-run--model-accepts)
doesn't offer is refused (`unsupported`), for every agent.
An unsupported model or effort is refused (`invalid`) before anything
changes, as is `-sandbox` or a `#thread` suffix; the same flags on codex are
unchanged (see [codex-run.md](codex-run.md)).

Confirm what started with `sessions status`: for claude-code it reports
`claude.pinned_model`, `claude.pinned_effort` and `claude.actual_model` (the
model the newest transcript's assistant replies used, read from the end of
the file; empty until the first reply, or when none is in its last 64 MB), and `claude.mismatch: true` when the two disagree. A caller that
posts the launch should read `actual_model`, say so on a mismatch, and raise
a question rather than carry on. The gateway of an older host ignores the
unknown `model`/`effort` fields, so check `status` rather than assuming.

For codex, `sessions status`, the gateway's `list` and
`agentmux list -json` give `running_model` and `running_effort`: the model and
reasoning effort of the last `turn_context` record in codex's own session
file for the instance's newest run thread. The thread id picks the file, so
two sessions in one folder never answer for each other. Only the end of the
file is read, and only those two fields are kept. Both are empty before the
first run, when the file is missing, or when no such record is near enough
to the end; they are never filled in from codex's configured default.
`agentmux list` shows them in its MODEL column when no model is pinned.

#### Fast mode

`-speed standard|fast` pins the speed of a claude-code instance, on
`sessions create` and `sessions run`, exactly like `-model` and `-effort`:
recorded in the registry (`AGENTMUX_CLAUDE_SPEED`), inherited from the
template when the request has none, applied on every launch, and for a run
the session is restarted when it differs from the current pin. The catalogue
lists `fast` in an offering's `speeds`; this is what launches it.

Claude Code has no fast-mode flag, only a `fastMode` setting, so agentmux
writes it into the per-instance settings file that already carries the
allow-file grant (`~/.agentmux/.settings/<instance>.claude.json`, passed as
`claude --settings`): `fast` writes `fastMode: true`, and `standard` writes
`fastMode: false`, which also keeps off a fast mode the account saved from an
earlier `/fast`. No pin writes nothing.

Whether the session really runs fast is up to the model and the account, so
confirm it: `sessions status` reports `claude.pinned_speed`,
`claude.actual_speed` (from the newest reply's usage record; empty until the
first reply) and `claude.speed_mismatch: true` when they disagree. A caller
should say so and raise a question rather than carry on. An unknown speed is
refused (`invalid`); `-speed` on a codex, amp or opencode instance is refused
(`unsupported`). The gateway of an older host ignores the unknown `speed`
field and runs at the account's default, so check `status` there too.

## Running an amp thread

`sessions send` to an amp instance never pastes into the runner's
terminal — that starts a new thread on amp's default model instead of
the host-configured mode, whose output nobody reads (AMUX-37). It
resumes the instance's thread through the `run` path instead: the
address's thread suffix, else the instance's current thread (newest
`sessions run` log, else the newest thread listed on its runner), with
the host/instance mode. With no thread to resume the send is refused as
`not_found` with the `sessions run` to use instead. The result names
the resumed thread and `confirmed` means its run reports running — poll
`sessions status` for `<instance>#<thread>` for what happens next, and
the audit log records the outcome as `resumed`, never `delivered`.
`-doorbell` is refused for amp instances.

`run` starts an amp thread on an amp instance (or continues one with a
thread id), for prompts that should become their own thread rather than a
paste into the runner's TUI. It shares `send`'s rate bucket, and refuses
with a non-2xx status like `create`. See [Starting amp
threads](amp-run.md).

```json
POST /v1/run
{"address": "site-amp@build-box", "text": "do the thing", "title": "AMUX-17 do the thing", "labels": ["agentmux-task"]}
```

| field     | meaning |
|-----------|---------|
| `address` | `<instance>@<host>` to start a thread, or with `#<thread>` to continue one; the grant is checked against the session without the thread suffix |
| `text`    | the prompt |
| `title`   | names the thread (`<task id> <task name>`); re-applied after every run, since amp's auto-title overwrites it |
| `labels`  | thread labels; every entry rides `amp -l` on the run so `amp threads list --label X` finds it |

The reply is the thread plus its state (`running` when just launched):

```json
{"ok": true, "address": "site-amp@build-box#T-11111111-1111-4111-8111-111111111111",
 "agent": "amp", "thread": "T-11111111-1111-4111-8111-111111111111",
 "thread_id": "T-11111111-1111-4111-8111-111111111111",
 "thread_url": "https://ampcode.com/threads/T-11111111-1111-4111-8111-111111111111",
 "state": "running"}
```

From a shell, routed by the instance's host:

```sh
agentmux sessions run -file prompt.md site-amp@build-box
agentmux sessions run -file followup.md -thread T-11111111-1111-4111-8111-111111111111 site-amp@build-box
```

## Stopping a run

`stop` cancels the active run of an instance and leaves the instance, its
worktree and its branch alone: the Stop button for a worker, where `retire`
would remove it. It takes the same principal as `send` (`-by`, `-via`,
`-from`, `-correlation` on the CLI; through the gateway the principal is
the caller's tailnet identity) and is audited in the same log, with the
outcome `stop:<state>`. A task session refuses to run it, as for `send`.

- **codex** and **amp**: the run of the address's `#thread`, else the
  instance's newest run thread. The stop appends an `agentmux.stop` record
  (who and when) to the thread's stream log, sends SIGTERM to everything
  under the run's launcher, and SIGKILL to what is left after a grace
  period. The launcher outlives it and writes its own `agentmux.exit`
  record, so the run never reads as busy; if the launcher is already gone,
  the stop writes that record itself. `sessions status` then reports
  `state: stopped` with `run.stopped_at` and `run.stopped_by`, and
  `sessions run -thread <id>` continues the thread like any finished one.
- **claude-code**: a session mid-turn gets Escape, Claude Code's own
  interrupt. A pane showing a prompt or a draft is left alone. The session
  then reads `ready`.
- Other agents are refused (`unsupported`).

Stopping an idle instance, or a thread whose run already finished,
succeeds without touching anything: `stopped` is false and `state` is
`idle`, or the run's own `done`, `failed` or `stopped`.

```json
POST /v1/stop
{"address": "task-42@build-box#<thread>", "from": "MERG-94"}
```

| field         | meaning |
|---------------|---------|
| `address`     | `<instance>@<host>[#<thread>]`; the grant is checked against the session without `#thread` |
| `via`         | optional; `relayed` (default), `dispatched` or `sent` |
| `from`, `correlation` | optional; recorded in the audit log |
| `dry_run`     | optional; say what would be stopped without stopping it |

A grant for `stop` or for `send` on the session allows it, and it shares
`send`'s rate bucket. The reply:

```json
{"ok": true, "address": "task-42@build-box", "agent": "codex",
 "thread": "<thread>", "state": "stopped", "stopped": true,
 "stopped_at": "2026-11-23T12:00:00Z"}
```

From a shell, routed by the instance's host:

```sh
agentmux sessions stop -by orchestrator task-42@build-box
agentmux sessions stop -by mark -dry-run task-42@build-box#<thread>
```

## Retiring a task session

Once a task is done and its work is on `main`, its runner session has
served its purpose. `retire` ends it: for an amp instance it re-applies
the task title (`amp threads rename`, before the archive — amp refuses
to rename an archived thread) and archives the thread with
`amp threads archive` (the thread stays readable on
ampcode.com) and kills any in-flight `amp -x` / `threads continue` runs
for that instance, so a detached run can't keep working in the worktree
being removed; for every agent it stops the session, removes the
instance's units and registry entry, and removes the worktree. The
worktree's branch — plus the recorded and sibling `task/<ID>-*` branches
— is deleted only when origin's default branch provably contains every
commit (directly, or as a squash/cherry-pick equivalent); otherwise the
branch is kept and reported (`keep branch …: <reason>`) while the retire
still goes through — the dry run and the real retire agree. Pass
`require_merged: true` (CLI `-require-merged`) for the old stricter mode,
which refuses the whole retire (`invalid`) when any branch is unmerged.
Claude Code
transcripts are kept; an opencode session's stored rows are recorded so
`gc` can delete them later. Only `task-*` instances are ever touched —
anything else is refused (`forbidden`) — and a dirty worktree or a
detached HEAD holding commits no branch points at is refused (`invalid`)
so the caller
can raise an ask instead. A dry run reports the branch check
truthfully: it names "keep branch …" with the reason rather than
claiming containment it never verified. On Linux the privileged half
(stop, units, registry) runs through the daemon, so `sessions retire`
works unprivileged; git and worktree operations always run as the
instance's run user, never as root.

```json
POST /v1/retire
{"address": "task-42@build-box"}
```

| field     | meaning |
|-----------|---------|
| `address` | `<instance>@<host>` (no `#thread`); the grant is checked against it |
| `dry_run` | optional; list what would go without changing anything |
| `require_merged` | optional; refuse the whole retire when any branch is unmerged instead of keeping it |

From a shell, routed by the instance's host:

```sh
agentmux sessions retire task-42@build-box
agentmux sessions retire -dry-run task-42@build-box
```

## Garbage-collecting retired sessions

`gc` deletes the leftovers of retired sessions older than the host
retention (`~/.config/agentmux/retention.yaml`, default 14 days):
archived amp threads (`amp threads delete`) and stored opencode
sessions. Claude Code transcripts are never deleted. Unlike every other
op, `gc` names no session, so the grant only needs the op itself:

```json
"example.com/cap/agentmux-gateway": [
  {"ops": ["retire"], "sessions": ["task-*@build-box"]},
  {"ops": ["gc"], "sessions": ["*@*"]}
]
```

```json
POST /v1/gc
{"dry_run": true}
```

`dry_run` lists what would go. Show the operator a first `gc -dry-run`
to approve before the first real collection. From a shell (every known
host, or one with `-host`):

```sh
agentmux gc -dry-run
agentmux gc -dry-run -host build-box
agentmux gc -dry-run -host local
```

`-host local` (or this machine's own name) collects this machine only and
does not read `hosts.yaml`. The daily gc job on each host runs
`agentmux gc -host local`: every host collects itself, so a `hosts.yaml`
that lists other hosts never sends the job to their gateways, which refuse
`gc` to a peer without the grant.

### Sweeping junk amp threads

Retire and gc only reach threads tied to a task instance through a
retired record — but relay strays (`[relayed by ...]` sends that never
reached a live worker) and probe threads (`"ok"`, `"reply with
exactly ..."`) belong to no instance at all, so nothing could ever
archive them. `agentmux amp sweep` covers that gap: it lists this
host's amp account threads and archives the clearly-junk ones, never
deleting anything itself:

- a first message starting `[relayed by` or `[sent by`, older than an
  hour (a stray owned by no instance);
- 6 messages or fewer, older than 6 hours, and neither a dispatched
  worker thread nor a nightly review (an abandoned probe);
- an untitled thread in error state older than an hour;
- a nightly review thread older than 3 days.

It never touches a thread with more than 6 messages, a dispatched
worker of a live task (`[dispatched by ...]` prefix, or recorded for a
live `task-*` instance), or anything younger than the limits above.
Archiving is reversible (`amp threads archive --unarchive`), and every
archived thread is printed with its reason — the same output with
`-dry-run` lists without archiving. The daily gc timer runs the sweep
first (remote hosts sweep through their own timer), then this same gc
deletes the swept threads after the same retention, so archived junk
of either kind ages out together:

```sh
agentmux amp sweep -dry-run
agentmux amp sweep
```

The local gc pass runs the sweep first (remote hosts sweep through
their own daily gc timer): junk threads belong to no task instance,
so no retired record could ever reach them — the sweep archives them,
records each under `~/.local/state/agentmux/swept/`, and this same gc
deletes them after the same retention.

## Self-update state (pull updater)

Like `gc`, these name no session — the grant only needs the op. They
are the hub side of the Mac's pull-based self-update (see
[self-update](self-update.md)): the hub publishes the shipped commit
per repo, and reads back what the Mac runs plus its updater log.

```json
"example.com/cap/agentmux-gateway": [
  {"ops": ["ship-publish"], "sessions": ["*@*"]},
  {"ops": ["versions", "selfupdate-log"], "sessions": ["*@*"]}
]
```

```json
POST /v1/ship-publish
{"commits": {"agentmux": "2fe1a235a6f68f54bafcdcf2479e85c97b47a32e"}}

POST /v1/versions
{}

POST /v1/selfupdate-log
{"lines": 50}

POST /v1/selfupdate-check
{"commits": {"agentmux": "2fe1a235a6f68f54bafcdcf2479e85c97b47a32e"}}
```

`ship-publish` merges into the gate and echoes it; unknown repos and
malformed shas are dropped. `versions` answers the installed commit
per repo plus the host. `selfupdate-log` tails the updater's event
log, including the `deployed <repo>@<sha>` line. `selfupdate-check`
asks the host to dry-run an update to the named commits and answers each
repo's check (`requested`, `running`, `pass` or `fail`, with the reason
and any smoke warnings); asking again for the same commits polls it. A
grant with `ship-publish` also allows `selfupdate-check`, so a hub that
publishes needs no policy change to check first. From a shell:

```sh
agentmux sessions ship my-mac agentmux@2fe1a235a6f68f54bafcdcf2479e85c97b47a32e
agentmux sessions versions my-mac
agentmux sessions selfupdate-log my-mac
```

## Jobs for another machine

`job-next` and `job-report` let one other machine ask this host for its
approved jobs and report on them. The machine always makes the request: this
host never connects to it, and it listens on nothing. agentmux doesn't know
what a job is. It checks who is asking, then hands the request to a command
of yours, which decides everything else.

Both are off until `~/.config/agentmux/gateway-jobs.yaml` names the machine:

```yaml
machine:
  name: mac-one            # its tailnet machine name, lower case
  node_id: nEXAMPLE1CNTRL  # Node.StableID in `tailscale whois --json <its ip>`
command: [/usr/local/bin/job-desk, gateway]
```

- Only the file's owner may be able to write it (`chmod 600`), because it
  names a command to run. An incomplete file or an unknown field turns jobs
  off.
- It is read on every request, so changing or removing it needs no restart.
- The command runs as the gateway's user, without a shell. Its first word is
  an absolute path. Nothing from a request is ever in its arguments.

The caller must match both the name and the node ID, and also needs a grant.
Give the job ops an entry of their own, because an older gateway ignores a
whole entry that has an op it doesn't know:

```json
{"ops": ["job-next", "job-report"], "sessions": ["*@*"]}
```

The machine posts one JSON object of its own. The command gets it on stdin,
unread, beside the machine as the gateway checked it:

```json
{"contract": 1, "request": "job-next",
 "machine": {"name": "mac-one", "node_id": "nEXAMPLE1CNTRL"}, "body": {}}
```

It exits 0 and prints one JSON object:

| stdout | the machine gets |
|---|---|
| `{"status": "ok", "reply": {...}}` | 200 with `reply` as it is |
| `{"status": "refused", "reason": "invalid", "detail": "..."}` | 400 |
| `{"status": "refused", "reason": "forbidden", "detail": "..."}` | 403 |
| anything else, another exit code, over 64 KiB, or no answer in 10 seconds | 503 `unavailable` |

`unavailable` means keep the report and send it again. The gateway also
answers it when jobs are off, the settings can't be used, the caller can't be
looked up, or two job commands are already running. A body over 4 KiB for
`job-next`, or 128 KiB for `job-report`, gets 413.

The gateway keeps nothing between requests, so the command has to notice a
repeated report. It must also cope with being run twice at once, and with a
caller that hung up: the command is left to finish, so a report can be kept
although the machine never saw the answer. The two requests share their own
limit of 60 a minute (burst 10). The log never has a request's body or the
command's output.

## Pictures drawn on another machine

`picture-next` and `picture-report` let one other machine fetch pages to draw
from this host and send the pictures back. They work exactly as
[`job-next` and `job-report`](#jobs-for-another-machine) do: the machine always
asks, one command of yours gets the request unread and decides everything else,
and its answer goes back as it came. They differ in this:

| | jobs | pictures |
|---|---|---|
| settings | `gateway-jobs.yaml` | `~/.config/agentmux/gateway-pictures.yaml` |
| largest request body | 4 KiB, and 128 KiB for a report | 1.5 MiB for either |
| most the command may print | 64 KiB | 1.5 MiB, its `status` wrapper included |
| requests a minute | 60 (burst 10) | 240 (burst 20) |
| commands at once | 2 | 2 of their own |

Files go in pieces: 1 MiB in base64 fits, with about 170 KB left for the fields
around it. Nothing is shared with the jobs or any other op, so pictures never
use up another op's allowance. `contract` is a number of their own too.

To turn them on, write the settings file, with the same fields and the same
`chmod 600` as for jobs:

```yaml
machine:
  name: mac-one
  node_id: nEXAMPLE1CNTRL
command: [/usr/local/bin/picture-desk, gateway]
```

and grant them in an entry of their own:

```json
{"ops": ["picture-next", "picture-report"], "sessions": ["*@*"]}
```

To turn them off, remove the file. Neither needs a restart. While they are off,
both get 503 `unavailable`. A gateway from before they existed answers 404.

The gateway keeps nothing between requests, so the command has to put the
pieces in order, notice a repeated one, and hold any limit on a whole page.

## Running it

```sh
agentmux gateway run -capability example.com/cap/agentmux-gateway
```

Flags:

| flag | default | |
|------|---------|--|
| `-capability NAME` | required, except with `-insecure-test-grants` | the app capability name from the policy |
| `-listen ADDR` | `tailscale ip -4` on port 4288 | must be a tailnet address |
| `-socket PATH` | the platform's `agentmuxd` socket | |
| `-tailscale PATH` | `tailscale` | CLI used for whois and `ip -4` |
| `-send-rate N/min`, `-send-burst N` | 30/min, 10 | per principal; `0` turns the limit off |
| `-rate N/min`, `-burst N` | 300/min, 60 | per principal, all other ops |
| `-jobs FILE` | `~/.config/agentmux/gateway-jobs.yaml` | see [Jobs for another machine](#jobs-for-another-machine); no file means off |
| `-pictures FILE` | `~/.config/agentmux/gateway-pictures.yaml` | see [Pictures drawn on another machine](#pictures-drawn-on-another-machine); no file means off |
| `-insecure-test-grants FILE` | off | see below |

The process needs the `agentmuxd` socket and the ability to run
`tailscale whois`. On Linux, as a non-root user, run
`sudo tailscale set --operator=USER` once.

## Installing as a service

```sh
agentmux gateway install -capability example.com/cap/agentmux-gateway [-listen ADDR] [-bin PATH] [-print]
```

- macOS: a per-user LaunchAgent, `com.m-rk.agentmux.gateway`, with
  `RunAtLoad` and `KeepAlive`. No sudo. The binary defaults to
  `~/.agentmux/bin/agentmux`. Logs: `~/.agentmux/log/gateway.log` and
  `gateway.err.log`.
- Linux: `agentmux-gateway.service`, run as `-run-user` (default: the user
  that owns the sessions, as for `doctor`), `Restart=always`. Run as root.
  Logs: `journalctl -u agentmux-gateway`.

`-print` shows the unit without installing it. The installer records the
absolute path of the `tailscale` CLI it finds, since a service starts with a
minimal `PATH`. Without `-listen` the service looks up the tailnet address on
each start, so it waits out tailscale coming up late (it exits and is
restarted until `tailscale ip -4` answers).

When it is told to stop, the gateway takes no new requests and gives the open
ones up to 10 seconds to finish. Any still open then are cut off and the log
says so. On Linux this needs `KillMode=mixed` in the unit, so that the
commands a request runs aren't stopped with it; a unit written by an older
version gets it when `gateway install` is run again.

## Trying it without a tailnet policy

```sh
cat > /tmp/test-grants.json <<'JSON'
[{"ops": ["list", "status", "read", "threads"], "sessions": ["*@*"]},
 {"ops": ["send"], "sessions": ["my-test-instance@*"]}]
JSON
agentmux gateway run -listen 127.0.0.1:4288 -insecure-test-grants /tmp/test-grants.json
curl -s -X POST 127.0.0.1:4288/v1/list -d '{}'
```

In this mode the gateway binds loopback only (any other address is refused),
does no whois, treats every request as principal `loopback-test` with the
grants in the file, and logs a warning at start. Anyone who can reach the
loopback port as any local user gets those grants. Do not use it in a service.

## Reaching another host

On the calling host, give each other host a `gateway:` URL in
`~/.config/agentmux/hosts.yaml`. Name the entry after that host's own
agentmux host name (its short hostname), so addresses match:

```yaml
hosts:
  - name: local
    address: unix:///run/agentmux/agentmuxd.sock
  - name: build-box
    gateway: http://100.64.0.2:4288
```

`agentmux sessions status|threads|read|send|create|run` and `agentmux list` then reach
`build-box` through its gateway. An `address:` (the daemon's own port) is
optional; without one, the TUI and the commands that manage instances skip
that host.

## Logs

One line per request on stderr:

```text
gateway: principal=orch-box op=send target="web-opencode@hostA" status=200 result=ok remote=100.64.0.9:51234 took=1.5s
```

`result` is `ok` or the refusal reason. Message text and transcript content
are never logged; sends and runs, refused or not, are audited by length and
hash in the host's send audit log, sends with the principal.

## Troubleshooting

- `403 forbidden: caller is not a known tailnet node`: `tailscale whois`
  failed. Run `tailscale whois <caller ip>` as the service user. Check the
  CLI is reachable (`-tailscale`) and, on Linux, that the user is the
  tailscale operator.
- `403 forbidden: caller has no agentmux gateway capability`: the policy has
  no grant for this source and destination, the capability name differs from
  `-capability` (compare with the `CapMap` of
  `tailscale whois --json <caller ip>` on the host), or every entry is
  invalid. Policy changes can take 30 seconds to be seen.
- `forbidden` on one operation: no entry lists that op with a pattern
  matching the session. The address is `<instance>@<host>` with the host
  lower-cased.
- `refusing to bind` / `not a tailnet address`: pass a `-listen` inside the
  tailnet ranges.
- `421 not_local`: the address names another host than this one.
- `429` / `rate_limited`: the principal is over its limit; `Retry-After`
  says when to retry. Raise `-rate` / `-send-rate` if needed.
- `host "build-box" is up, but its gateway isn't running (connection
  refused)`: the host refused the connection, so nothing is listening on the
  gateway's address and port. Start the gateway service there, and check its
  `-listen` address and the port in `hosts.yaml`. A refused connection doesn't
  say why the gateway stopped, so the message gives no cause. Every command
  that calls a gateway shows it, including `models list` and the
  `models probe` log.
- A timeout or `unreachable`: this doesn't show whether the host is up. The
  host may be down, asleep or off the tailnet, its name may not resolve, or
  the grant's `ip` rule may not allow `tcp:4288`.
