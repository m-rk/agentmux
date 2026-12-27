# Cross-device daemon + TUI

Status: phase 1 (localhost) and phase 2 (multi-host over TCP/Tailscale) implemented in `../../daemon`
Related: [`backends/agentmux`](../../backends/agentmux), [`backends/claude-code`](../../backends/claude-code)

## Problem

Today an agentmux instance is entirely single-host: a tmux session managed
by systemd (Linux) or a LaunchAgent (macOS), reattached locally with
`tmux attach`. There's no way to see, from one device, what instances are
running across all of a user's devices, or to attach/control a remote one
without first `ssh`-ing in.

Goal: run a daemon on every device that hosts agentmux instances, and a TUI
that can visualize and control sessions on any of those devices from any one
of them.

## Constraints / assumptions

- Devices reach each other over a Tailscale mesh (stable hostnames/IPs,
  no NAT traversal or relay needed).
- The TUI should support full control: list, attach (interactive), and
  lifecycle actions (start/stop/restart), not just read-only status.
- Built in Go: single static binary per platform, cross-compiles cleanly for
  the Linux/macOS split this repo already targets, and gRPC gives us unary +
  bidirectional streaming (needed for PTY attach) in one schema.

## Components

- **`agentmuxd`** — one per host. Runs as its own root-owned systemd unit
  (`agentmuxd.service`), separate from the per-instance units it manages.
  Root because it needs to call `systemctl {start,stop,restart}` on
  `agentmux-<instance>.service` units, which are themselves root-installed
  system units (see `backends/agentmux/agentmux.service.tmpl`). Scoping this
  down with a polkit rule instead of running fully as root is a reasonable
  later hardening step, not needed for v1 single-user boxes.
- **`agentmux`** — the TUI client. Run from any device; connects to one or
  more `agentmuxd` instances concurrently.

## Discovery & data model

`agentmuxd` does not maintain its own instance registry — it reads the
existing source of truth:

- Linux: `/etc/agentmux/*.env` (written by `backends/agentmux/install.sh`)
- macOS: the `com.agentmux.*` LaunchAgent plists

and cross-references with `tmux list-sessions` / `list-panes` for liveness.

Per instance it reports:

- name, agent, provider, model, workdir, tmux session name
- pid / uptime
- status: `running` / `idle` / `dead`, derived from tmux pane activity

Status heuristic (v1): idle-time based — no pane output change for N
seconds means `idle`. True "waiting for input" detection is agent-CLI
specific (each of zero/opencode/kilo/claude-code prompts differently) and is
deferred; the idle heuristic is a reasonable proxy and can be special-cased
per agent later without changing the wire protocol.

Note from implementation: tmux's own `#{pane_activity}` is only populated
when a window has `monitor-activity on`, which agentmux instances don't set
and shouldn't have to. Instead the daemon hashes `capture-pane` output and
tracks when that hash last changed itself (`internal/discovery`'s
`activityCache`).

Listing used to start a `list-panes` and a `capture-pane` per instance
socket on every call, and the daemon lists on every status, pane view, send
and event poll: on a busy host that was over a hundred tmux processes a
second. So the pane list is reused for a second and shared by callers at the
same moment, each pane is captured for activity at most every 5 seconds, and
a start, stop, rename, retire or create clears the cache. Running or idle can
therefore rest on a capture a few seconds old. Nothing that acts on a pane
uses it: `ViewPane`, `SendKeys` and `SendText` run their own tmux command on
the pane, a safe send classifies a fresh `ViewPane`, and the daily check
restarts an idle session only if a capture taken just before is unchanged
since its diagnosis.

tmux servers are also per-user, and — since a shared server means one
instance's systemd restart can cgroup-kill every other instance's session
along with it (hit in practice: an unattended-upgrades-triggered restart of
one instance silently took down two unrelated ones) — each instance now
runs its own tmux server, named `agentmux-<instance>` rather than the user's
default `default` socket. `agentmuxd` runs as root, so discovery globs every
per-user, per-instance socket (`/tmp/tmux-<uid>/agentmux-*`) directly rather
than talking to a single default server. Root can connect to any user's
tmux socket regardless of file ownership.

## Transport & auth

`agentmuxd` always binds a Unix socket (local use, phase 1) and can
optionally also bind a TCP address via `-listen` — point it at the host's
Tailscale IP:port to make it reachable from other devices. No embedded
`tsnet` node, no custom TLS/auth layer for v1 — access control is delegated
to the tailnet's ACLs (document restricting the agentmux port to the user's
own devices). This can be revisited if agentmux is ever shared across
users/tailnets.

## Protocol (`proto/agentmuxd.proto`)

gRPC service, four RPCs:

- `ListInstances() -> InstanceList` — unary snapshot, used on connect and
  on demand.
- `StreamEvents() -> stream InstanceEvent` — server-streaming; pushes status
  changes so the TUI updates reactively instead of polling every host.
- `Attach(instance) <-> stream PtyData` — bidirectional stream of PTY bytes
  plus resize events. Backed by `tmux attach-session -t <name>` spawned in a
  pty on the daemon side. This is what makes remote control feel native:
  the TUI becomes the terminal, no separate `ssh` + `tmux attach` hop.
  Note: the spawned `tmux` needs `TERM` set explicitly — under systemd (no
  controlling terminal) it's unset, and tmux refuses to attach without it.
- `Control(instance, action: start|stop|restart) -> ControlResult` — unary;
  shells to `systemctl <action> agentmux-<instance>` (Linux) or
  `launchctl kickstart` (macOS).

## TUI

Bubble Tea. Config at `~/.config/agentmux/hosts.yaml` lists known hosts —
each a `name` plus a dial `address` (`unix:///path/to.sock` for a local
daemon, `tcp://100.x.y.z:4287` for one over Tailscale). The TUI dials every
host concurrently and merges their `StreamEvents` feeds into one table,
tagged by host; if no `hosts.yaml` exists it falls back to a single local
host over `-socket`, matching phase 1 exactly. If one host's stream errors
(e.g. temporarily unreachable over Tailscale), that host's rows just sit
still and an inline `host: error (retrying)` line appears — the rest of the
table keeps updating; it retries on a fixed delay rather than tearing down
the whole TUI.

Current layout: a single flat table (HOST/NAME/AGENT/MODEL/STATUS/WORKDIR),
sorted by host then name. A host/instance tree with a separate detail pane
is a reasonable follow-up once there's more than a couple of hosts and
columns get cramped — not needed yet. Keys: `a` attach in place, `r`/`s`/`x`
restart/stop/start (each requires a `y` confirmation keypress before
firing), `q` quit. `l` scrollback/log view is not implemented yet.

## CLI: daemon self-install + instance wizard

`agentmuxd` and `agentmux` have since merged into one binary. Subcommands:

- `agentmux` (no args) — the TUI, unchanged.
- `agentmux daemon install|uninstall|status` — installs/removes/checks the
  background daemon on this host: a systemd unit (Linux, requires root) or
  a per-user LaunchAgent (macOS, no root — matches the instance-level
  provisioning's own no-root stance below). Pins a stable copy of the
  running binary (`/usr/local/bin/agentmux` on Linux,
  `~/.agentmux/bin/agentmux` on macOS) so the installed unit doesn't depend
  on wherever the binary was originally built/downloaded.
- `agentmux daemon run` — the daemon's foreground process (what `agentmuxd`
  used to be). What the installed unit execs.
- `agentmux new` — a `charmbracelet/huh` wizard that creates a real
  instance on any device from the same host list the TUI already dials,
  via a new `CreateInstance` RPC.
- `agentmux session run|update|stop --instance NAME` — hidden; the
  per-instance unit's ExecStart/ExecStop, replacing `rc-start.sh`/
  `rc-update.sh`.

### Registry file

Every instance — either OS — gets a `KEY=VALUE` file in the format
`discovery.go` already parses:

- Linux: `/etc/agentmux/<name>.env` (root-owned, as before).
- macOS: `~/.agentmux/registry/<name>.env` (new — macOS instances had no
  registry at all before this work, and so were invisible to
  `discovery`/the TUI entirely; a real gap this incidentally fixed).

`agentmux session run/update/stop` reads its own registry file by instance
name instead of relying on systemd's `EnvironmentFile=` or launchd's
`EnvironmentVariables` dict — both unit templates just pass `--instance
NAME` now, and the Go binary looks up its own config.

### Provisioning architecture

`internal/provision` (native Go port of `backends/*/install.sh` and
`install-macos.sh`) and `internal/session` (native Go port of
`rc-start.sh`/`rc-update.sh`) implement the full instance lifecycle with no
bash in the loop, for every agent/platform combination this repo supports
(`claude-code`, `zero`, `opencode`, `kilo` × Linux, macOS). Both packages split
three ways per agent:

- A shared file (`claudecode.go`, `agentmux.go`) for logic that's genuinely
  identical cross-platform: input validation, the login-check JSON-response
  shape, workspace-trust patching, provider/model defaults.
- `*_linux.go`: root-context specifics — drops privileges to the instance's
  `run_user` via `internal/runas` (a `Credential`-based `exec.Cmd`, not
  `su`/`sudo`), renders systemd units.
- `*_darwin.go`: current-user-context specifics — no privilege drop needed
  (a macOS instance always runs as whoever invoked `agentmux new`, matching
  `install-macos.sh`'s own "must not run as root" check), renders
  LaunchAgent plists.

This split exists because the alternative — copying the per-OS glue instead
of sharing it — is exactly what caused two of the real bugs found while
building this (see Status below): a PATH-resolution helper existed once,
correctly, for one exec call site, but a second, separately-written copy
for a different call site didn't get the same fix when the first one did.

`internal/runas` centralizes the PATH-resolution gotcha that caused those
bugs: `exec.Command`'s own binary lookup uses the *calling* process's
ambient `$PATH` (`os.Getenv`, not `cmd.Env`), not whatever's about to be
set on the child — so both `Command` (drops to another user via a
Credential) and `CurrentUserCommand` (same PATH fixup, no privilege drop)
resolve the binary explicitly before building the `exec.Cmd`, rather than
setting `cmd.Env` on an already-built one and hoping.

### Safety: cross-agent overwrite guard

The wizard chooses its instance-name default after the agent is selected
(`claude-code` for Claude Code, `agentmux` for the other agents) and renders
only that agent's relevant settings. `provision.Create` still refuses to
proceed if the requested name already belongs to a different agent, covering
non-interactive callers and explicit name collisions. It checks two ways:
`existingAgentFor`
(the registry, for instances this provisioner itself created) and
`unitFileExists` (the plist/unit file directly, for older instances
installed by the bash scripts, which predate the registry and so have no
`*.env` file for the first check to find). Re-provisioning the *same*
agent under the same name is still allowed — that's the bash installers'
own "safe to re-run, rewrites config" behavior.

### Resume picker

`ListResumableSessions` scans `~/.claude/projects/<slug>/*.jsonl` — Claude
Code's own undocumented project-directory naming, where every `/` and `.`
in the working directory path becomes `-` — for a given workdir, returning
session IDs newest-first. The wizard shows a picker instead of a free-text
session-ID field when claude-code is selected and an explicit workdir was
typed (a blank workdir means "use the provisioner's own default," which
the wizard can't predict for an arbitrary remote device, so resume falls
back to "fresh session" in that case). A lookup failure or empty result is
treated as "fresh session," not an error — resume is an enhancement, not
core to creating an instance.

### Only the nightly update updates Claude Code

All of a run user's claude-code instances share one Claude Code install.
Left alone, each running `claude` also updates that install on its own
schedule, and while one reinstalls it the binary is briefly missing:
`claude` fails for every other session and shell for up to a minute, and
two sessions updating at once race each other. So every instance's pane
starts with `DISABLE_AUTOUPDATER=1`, set after any stored launch variables
so one of the same name can't undo it. Every other `claude` agentmux
starts, such as a probe, a review or an auth check, gets it too: Claude
Code checks for updates on startup, and its docs don't exempt `claude -p`.
Claude Code's docs say this stops
only the background check; `claude update` still works. The nightly update
is then the only thing that updates, one instance at a time under the npm
lock. Nothing is stored for this, so an instance made earlier picks it up at
its next nightly restart, and no running session needs restarting early.

### Only the nightly update updates Amp

Amp instances share an install in the same way, and a headless runner
checks for a new version about once an hour and installs it. Two runners
doing that in the same moment have left no `amp` at all. So every amp
instance's pane, and every other `amp` agentmux starts, gets
`AMP_SKIP_UPDATE_CHECK=1`, which Amp documents as turning off all update
checks. `amp update` still works with it set, and the nightly update runs
that under the npm lock.

A runner with its updater on also relaunches itself when another process
has updated the install. With it off, that is the nightly update's job:
each session records the version it started on in its tmux environment
(`AGENTMUX_AMP_VERSION`), and the update restarts any session whose version
isn't the installed one. A session started before this existed has no record
and is restarted by the next nightly update.

An instance created with `-amp-update off` has no nightly update and keeps
Amp's own updater. It can still collide with another updater, so don't mix
the two kinds under one user.

The five-minute tick of a user's amp instances also checks, once between
them, that `amp --version` works. If it fails on two checks in a row, one
`amp_broken` [alert](../alerts.md) is sent for that outage. A host with no
amp instance has no such check.

### Compact-before-resume on every nightly update

Claude Code has no documented flag/setting to suppress its own "this
session is huge, resume from a summary?" interactive prompt — a session
left running long enough eventually needs a human sitting at it just to
answer that before it's usable again, which defeats the point for an
unattended instance. Since the nightly update cycle already exists, it now
prevents this instead of needing to work around it: every run — not just
one that finds a new Claude Code version — sends `/compact` to the live
session (waiting for the pane to go idle first, via the same content-hash
approach `discovery` uses for status, so it doesn't land mid-response) and
restarts, keeping the session small enough that a later `--resume`
shouldn't hit that threshold.

The restart needed one more fix to be safe: most instances never got an
explicit resume ID recorded in their registry (that field is only set once,
at creation time, only if the wizard's resume picker was used), so a naive
restart would silently launch fresh and lose history for almost every real
instance. The restart now resolves the actual current session ID via the
same `~/.claude/projects` scan `ListResumableSessions` uses, preferring
that over the registry's (usually empty) field, and persists it back —
self-correcting the gap going forward.

This is opt-out, not hardcoded: `AGENTMUX_COMPACT_ON_UPDATE` in the
registry (set via `CreateInstanceRequest.compact_on_update`, exposed as a
wizard field) controls it per instance — `"off"` falls back to the old
version-change-only restart, anything else (including unset, so every
already-migrated instance keeps today's behavior) keeps compacting nightly.

An instance that sat idle since its last nightly update has nothing new to
compact — its transcript's last message is already the compact-boundary
summary from that earlier run. Sending another `/compact` in that state
should be a pure no-op, which would otherwise burn the idle-wait/compact
timeouts on a prompt that was never going anywhere.

`LastMessageIsCompactSummary` checks the newest `~/.claude/projects`
transcript for this before sending `/compact` at all — but it can't just
look at the literal last line. Every restart (`rc-start.sh`'s
`claude --remote-control ... --resume <id>`, which the nightly cycle
itself triggers right after compacting) makes the CLI inject a synthetic
"Continue from where you left off." turn into the transcript, met with a
canned "No response requested." reply (`message.model` on that reply is
the literal string `"<synthetic>"`, and the injected prompt itself carries
`isMeta:true` — the two reliable markers this check keys off). That
exchange becomes the new last message after every compact, is never
itself an `isCompactSummary` line, and — before this was accounted for —
silently defeated the whole check on every subsequent run: instances were
recompacting every single night regardless of whether anything had
actually happened. `atCompactBoundary` (`daemon/internal/provision/
provision.go`) now walks back past exactly that synthetic pair (and any
bookkeeping entries around it) to the last real conversation turn before
deciding; if that's a compact summary, the run skips straight to
resolving the resume ID as intended.

### Renaming an instance

`RenameInstance` updates an existing instance's tmux session name and/or
(claude-code only) its Remote Control display name — wired into the TUI as
`R`. A tmux session name change applies live via `tmux rename-session`,
no restart needed. A display name change can't be applied live (it's baked
into the `claude --remote-control` argv at launch), so it goes through the
same restart path `Control`'s own restart action uses.

That restart is issued **by the daemon**, a separate always-running
process — not by hand-driving `systemctl stop && systemctl start` as two
shell commands from inside the instance being restarted. The latter is a
real trap, hit once while migrating this repo's own hosting instance onto
the new provisioner: `stop`'s side effect (killing the tmux session) also
kills the shell running the command, so the chained `start` never executes
— the unit is left stopped until something else notices and starts it by
hand. `RenameInstance`/`Control`'s restart doesn't have this problem
because the daemon process lives outside any instance's own tmux session
tree, even when the instance being restarted is the one hosting whoever's
driving the TUI.

### Kilo Code's remote relay

Claude Code's Remote Control (mobile/web app visibility into a running
session) is a launch flag, `--remote-control <display>`, baked straight
into the `claude` argv at session-create time. Kilo CLI (the
`@kilocode/cli` npm package, an opencode fork) has no launch-flag
equivalent for its own version of the same feature — the only way to turn
it on is the in-TUI `/remote` slash command. So `RunAgentmux` drives it the
same way the nightly compact does for claude-code: after starting a brand
new kilo session (never on the idempotent no-op path), it types `/remote`
into the running pane and confirms it.

Two timing traps showed up doing this against a real kilo process, both
found by testing against actual provisioned instances rather than a fake
binary:

- **Idle-stability detection is the wrong readiness signal for a cold
  boot.** The nightly-compact code already waits for a pane to stop
  changing before typing into it, but that assumes the pane is already
  showing real content. A tmux pane that exists but hasn't been painted to
  yet (node/kilo still starting, fetching its model list, indexing the
  workspace) is *also* unchanging — idle-stability can't tell "settled"
  apart from "hasn't started yet," so it fired on a not-yet-interactive
  pane and the keystrokes went nowhere. Fixed by polling for a
  known-only-once-ready piece of text (`kiloReadyMarker`) instead of
  content stability. That marker started as the empty-input placeholder
  ("Ask anything"), but that text turned out to be absent whenever a
  session is resumed with existing history (see the fourth issue below) —
  switched to the footer command-hint bar ("ctrl+p commands"), confirmed
  present at the same instant as the placeholder on a fresh boot, but
  also present on a resumed one where the placeholder isn't.
- **The command palette's fuzzy filter updates asynchronously.** Typing
  `/remote` and pressing Enter in the same `tmux send-keys` call raced the
  palette's own filter/selection update: Enter could arrive before
  `/remote` was actually the selected item, leaving the palette open with
  the text typed but nothing chosen. Fixed by sending the text and Enter
  as two separate `send-keys` calls with a short pause between them.

A third issue only showed up once the first two kilo instances sat idle
for a while: neither appeared in the Kilo mobile app, despite `/remote`
having connected successfully (confirmed via an active TLS connection to
`ingest.kilosessions.ai` at the OS level). `kilo session list` explained
why — a session doesn't exist as an entity at all, remote-visible or
otherwise, until its first message is sent; enabling `/remote` alone just
opens the relay channel; it doesn't register anything for the app to
show. That's a real gap for agentmux's actual use case: a remote-only
user has no terminal to type that first message from. So `RunAgentmux`
sends one more thing after `/remote` — `kiloSeedMessage`, a fixed,
low-cost "just checking in, no action needed" message — via the same
send-text-then-Enter-as-two-calls pattern, purely to make the session
exist. It doesn't wait for a reply; submitting is what creates the
session record, not the model actually answering it.

A fourth issue only showed up after a live instance survived a nightly
`kilo upgrade` restart: unlike Claude Code's `--resume`, launching plain
`kilo` always starts a brand new conversation — there's no notion of "the
session that was running before this restart." Since `RunAgentmux`
recreates the tmux session (and therefore relaunches `kilo`) any time it
isn't already running — which a version-triggered restart guarantees —
every such restart was quietly abandoning the previous kilo session and
running the seed-message step again, creating a fresh, separately-numbered
session each time. Confirmed live: a single instance that had only been
restarted once by the nightly timer already had two session rows for the
same directory, one of them dead the moment it was created. Left alone,
that's an unbounded number of "Agentmux startup check-in" rows piling up
in the mobile app forever, one per restart, with no way to tell them
apart. Kilo does support resuming, just not automatically: `kilo --session
<id>` (or `-s`) continues an existing session in place — same id, full
history replayed, confirmed via `kilo db` that no new row appears. So
`RunAgentmux` now looks up the most recently updated session already
recorded for the workdir (`latestKiloSessionID`) before deciding how to
launch: found one → `kilo --session <id>`, skip the seed step entirely;
found none → plain `kilo`, seed as before. `kilo session list`'s own
default scoping isn't reliable for this lookup — directories without a
distinct git identity all fall into a shared "global" project bucket and
list *each other's* sessions together — so results are filtered by the
`directory` field client-side rather than trusted by scope. Two more kilo
quirks fell out of building this: `kilo session list --all --format json`
crashes outright (`undefined is not an object (evaluating
'J.time.updated')`) when combined with a directory that has no sessions of
its own yet, so `--all` is deliberately not used; and a directory with
zero sessions prints nothing at all on stdout, not `[]`, so empty output
has to be treated as "no sessions" rather than a JSON parse error.

### Setting a kilo session's display name

Claude Code's Remote Control display name and kilo's session title are
conceptually the same thing — a human-readable label distinguishing one
instance from another across hosts, in the same "&lt;user&gt;:&lt;host&gt;
🤹 &lt;workdir-basename&gt;" format (`provision.DisplayNameFor`) — but kilo
has no way to set one while `/remote` is active. `kilo run --title` only
exists in `kilo run --interactive` (split-footer) mode, and that mode has
no `/remote` support at all; the two are mutually exclusive in this kilo
version. Filing that gap upstream was considered and explicitly declined
(remote matters more right now).

The workaround is `kilo db` — kilo's own sanctioned tool for running SQL
against its local SQLite database — writing directly to the session
table's `title` column. Confirmed working end-to-end against a live,
already-remote-connected production session: the local write took effect
immediately, and the new title did eventually appear in the mobile app,
but only after a multi-minute delay and only for a *live* session (an
identical write against a dead/abandoned session, tested for comparison,
never synced at all). This points to the sync being driven by the
connected kilo process's own periodic heartbeat, not any kind of
immediate or global push — there's no way to force it, and the delay is a
real, undocumented characteristic of this mechanism, not a bug in
agentmux's implementation of it. `time_updated` also doesn't reliably
reflect whether a sync happened.

Given that, `titleNewKiloSession` treats the title as a nice-to-have, not
a core feature: it's called once, right after `seedKiloSession` creates a
session for the first time (never on a `--session <id>` resume, so a
title the user changes by hand afterward is never clobbered), and every
failure is logged to stderr and swallowed rather than propagated —
`RunAgentmux` must never fail just because a cosmetic, privately-reverse-
engineered write against kilo's own undocumented schema didn't go
through. `waitForKiloSessionID` polls for up to 10s first, since
`seedKiloSession` returns as soon as the message is submitted, without
waiting for kilo to actually register the resulting session row.

### Local kilo env overlay

kilo already merges a personal global config (`~/.config/kilo/`) into
every project automatically, so extending kilo with an extra
provider — a private/paid gateway, a different model catalog, whatever —
needs no agentmux involvement at all; that's just kilo's own config
system, and belongs entirely in the user's own global config, never in
this repo.

The one gap agentmux does need to close: kilo flatly refuses any
`"{env:VAR}"` reference inside *project*-level config
(`kilo.json`) — "environment references are not allowed in project
config", confirmed via `kilo config check` — while allowing it fine in
the global config an interactive terminal session would already have the
right environment for, via its normal shell profile. agentmux's
tmux-launched kilo processes are non-interactive and don't source a
shell profile, so without help, a provider needing an API key via
`{env:VAR}` in the global config would work from a terminal but silently
resolve to nothing inside every agentmux-managed instance.

`readKiloExtraEnv` reads an optional, never-committed dotenv-style file
at `~/.config/agentmux/kilo-env` (`NAME=VALUE` per line, optional
leading `export `, `#` comments and blank lines skipped — deliberately
carrying no opinion about what's in it) and `RunAgentmux` appends its
entries to `Cmd.Env` on the `tmux new-session` call that starts a
socket's server (only runs when no server/session exists yet, see the
`hasSession` check earlier in `RunAgentmux`) — every pane subsequently
opened under that socket, including a later `--session <id>` resume,
inherits it from the server. Deliberately not a `tmux -e`/`setenv` CLI
argument: those land in `/proc/<pid>/cmdline`, which is world-readable,
unlike `/proc/<pid>/environ`. A missing file is not an error, just
"nothing to add" — most boxes won't have one, and behavior is unchanged
from before this mechanism existed.

## Repo layout

`daemon/`, one Go module, one binary (`cmd/agentmux`):

```
daemon/
  proto/agentmuxd.proto
  cmd/agentmux/       # dispatcher: tui (default) / daemon / new / session
  internal/
    discovery/        # reads registry files, cross-references tmux
    daemonserver/      # gRPC service: ListInstances/StreamEvents/Attach/
                        # Control/CreateInstance/ListResumableSessions
    daemoninstall/     # installs the daemon as a systemd unit/LaunchAgent
    provision/         # native Go port of install.sh / install-macos.sh
    session/           # native Go port of rc-start.sh / rc-update.sh
    runas/             # exec-as-another-user / PATH-fixup helper
    tuiclient/
    hostsconfig/       # parses ~/.config/agentmux/hosts.yaml
```

The bash installers in `backends/` are unchanged and still fully
functional standalone — kept as a documented, working fallback during the
transition, not removed. `agentmux new`'s native Go provisioning is a
parallel implementation, not a wrapper around them.

## Phased rollout

1. **Localhost only.** `agentmuxd` and `agentmux` talk over a Unix socket
   on one machine. Proves out discovery, the attach PTY plumbing, and
   control actions without any networking involved.
2. **Multi-host.** Point `agentmuxd` at the Tailscale interface, add the
   `hosts.yaml` config, verify against a second device.
3. **Polish.** Live event streaming refinements, per-agent status
   heuristics, confirmation UX, log/scrollback view.
4. **CLI + daemon self-install.** Merge `agentmuxd`/`agentmux` into one
   binary; `agentmux daemon install/uninstall/status` replaces manual unit
   files.
5. **Instance wizard.** `CreateInstance` RPC + `agentmux new`; native Go
   port of every backend this repo supports (`claude-code`, `zero`,
   `opencode`) on both Linux and macOS — no bash in the instance lifecycle.
6. **Resume picker.** `ListResumableSessions`, wired into the wizard.
7. **Docs, migration.** This write-up; a migration story for hosts with
   pre-existing bash-installed instances is still open (see Known gaps).

## Status

**Phases 1–3** (transport/TUI): implemented and locally verified —
instance listing, live status, a read-only PTY attach, and multi-host merge
over both a Unix socket and a TCP loopback all work correctly against this
box's real instances. Not yet verified: `Control` (restart/stop/start)
against a real instance on Linux specifically (only the unknown-instance
error path — see phase 5's note below for why), and an actual cross-device
link over Tailscale (every "multi-host" test so far has been one daemon
dialed twice on the same machine, not two separate devices).

**Phases 4–6** (CLI, wizard, provisioning, resume): implemented and
live-tested on **both Linux and macOS**. Every agent × platform combination
this repo supports produces a real registry file, systemd unit/LaunchAgent,
and live tmux session via `CreateInstance`, correctly reported by
`discovery`; the cross-agent-overwrite guard was verified against real
production instances on both platforms (refused as designed, instance
files confirmed byte-identical afterward); `ListResumableSessions` was
verified against this repo's own real Claude Code session history. The
interactive wizard *form* itself (not just the RPCs it calls) has been
driven end-to-end through a real pty on both platforms. `Control`
restart/stop/start has been verified for real on macOS (via
`control_darwin.go`) but only against the unknown-instance error path on
Linux — deliberately, to avoid disrupting real live sessions on the box
this was developed on. Compact-before-resume was verified end-to-end
(manually invoked, confirmed the idle-wait, `/compact`, restart, and
discovered/persisted `--resume` ID all worked) against a throwaway
instance too small to have ever hit the actual "resume from summary"
prompt — the prevention mechanism is proven, not the specific failure
mode it's meant to prevent, since manufacturing a genuinely huge session
isn't practical for a test.

Two real bugs surfaced by live testing, both in `internal/session`'s
PATH-resolution helper (see "Provisioning architecture" above for why this
keeps happening and how `internal/runas` now centralizes the fix):
`$HOME` isn't reliably set for a bare `Type=oneshot` + `User=` systemd unit
(breaking `PATH` resolution for the spawned agent binary), and `tmux -S
<bare-name>` is a literal CWD-relative path, not the named socket in
`/tmp/tmux-<uid>/` that `-L <bare-name>` resolves to.

**Known gaps:**
- No real cross-device test (see phase 1–3 status above).
- `Control` not live-tested against a real instance on Linux.
- No migration story yet for a host with pre-existing bash-installed
  instances, or the very first ad hoc `systemd-run` transient daemon setup
  used before `agentmux daemon install` existed.
