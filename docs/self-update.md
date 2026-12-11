# Pull-based self-update (Mac)

## Recover a Mac with an old agentmux binary

From a terminal on the Mac, run this one command to build and install the
current `main` even when the installed binary lacks `self-update`:

```sh
curl -fsSL https://raw.githubusercontent.com/m-rk/agentmux/main/scripts/bootstrap-mac.sh | bash
```

The script fetches `main` into a temporary Git worktree, builds the daemon,
installs it, re-registers the installed gateway LaunchAgent, prints the installed commit, and
removes the temporary checkout. It states the daemon and gateway restart
before asking once for confirmation. Preview the steps without installing or
restarting anything by adding `--dry-run` to the command after the pipe:

```sh
curl -fsSL https://raw.githubusercontent.com/m-rk/agentmux/main/scripts/bootstrap-mac.sh | bash -s -- --dry-run
```

For a fork or mirror, set `AGENTMUX_BOOTSTRAP_REPO` to its Git URL before
running the script.

The Mac pulls its own builds: the hub gets no access into it. A
per-user launchd job, `com.m-rk.agentmux.self-update`, runs
`agentmux self-update run` every 10 minutes (600 seconds). The run
fetches `origin/main` for agentmux and mergentic, and when the
orchestrator's shipped commit moved, builds in a temporary worktree
and installs atomically (temp file, then rename). See AMUX-29.

- agentmux: install to the pinned daemon bin (`~/.agentmux/bin`),
  rewrite the daemon, doctor, gc and probe plists, reload only the ones
  whose content changed, kickstart the daemon and gateway, then smoke
  check. mergentic: install into `~/.local/bin` and the agents local
  bin, then `--version` check. No restart: it is a CLI, not a service.
- The ship gate: install only a commit the orchestrator recorded as
  shipped, not every push to main. The hub publishes it with
  `agentmux sessions ship <host> agentmux@<sha> mergentic@<sha>`
  (through the gateway), and the run installs up to that commit.
- Safety: only commits on `origin/main` (`merge-base --is-ancestor`
  proves it); only when `go vet` and the build pass; the previous
  binary stays as `<bin>.prev` for rollback; each event logs one line
  to `~/.agentmux/self-update/update.log`; a local session that is
  mid-deploy holds `deploy.lock` (`agentmux deploy begin|end`) and the
  run skips while it exists.
- Smoke test and rollback: after installing and restarting, the updater
  checks the daemon and gateway, then probes each instance template. A
  daemon or gateway failure, or a failure shared by every template,
  rolls back. It then checks the scheduled jobs the new build runs: the
  installed gc job's own arguments with `-dry-run`, and `models probe
  -dry-run`, which must find at least one provider tank to probe. A gc job
  that reaches another host's gateway and is refused, or a host whose probe
  has nothing to probe (no catalogue, and no targets from the hub yet), is
  a warning. Template and job failures are logged as warnings, each distinct
  one once per shipped SHA, and the update remains installed; the warnings
  appear in `sessions versions` and `sessions selfupdate-log`.
- Visibility: the installed commit per repo lives in
  `~/.agentmux/self-update/versions.json`; the gate in `shipped.json`.
  The gateway serves both plus the log tail, so the orchestrator can
  confirm "the Mac is on `<sha>`" or warn when it lags by more than 30
  minutes — with no access into the Mac:
  `agentmux sessions versions <host>`,
  `agentmux sessions selfupdate-log <host>`.
  On success the run writes one `deployed <repo>@<sha>` line the hub
  reads.

- Repeated failure alert: three consecutive failures with the same first
  error line for one repo and SHA open one asks thread mentioning the
  configured user. State lives in `failures.json`; that SHA is backed off
  until a different SHA is shipped. A successful update closes the alert.
  Set `~/.agentmux/self-update/failure-threshold` to a positive integer to
  change the default of 3. The asks forum and mention user must be configured
  in `~/.config/agentmux/discord.yaml`.

## Checking an update before it ships

`sessions ship <host>` first asks the host to dry-run the update
(AMUX-91), and publishes only when it passes. A bug that only the host's
real config shows (a template whose workdir is not a Git checkout, a
short instance name) then stops the ship, instead of reaching the host
and rolling back every 10 minutes.

1. The hub sends `selfupdate-check` with the commits. The host's gateway
   records a request in `~/.agentmux/self-update/checks/` and kickstarts
   the self-update job, so the check need not wait for the next run.
2. The run checks requested commits before it installs anything: the same
   fetch, `origin/main` ancestry check, `go vet` and build as an install,
   then the candidate binary runs the install's smoke check (daemon,
   gateway, every template, its own gc and probe jobs) against the host's
   real daemon. Nothing is installed or restarted. mergentic's check is
   the build plus `--version`. The result is written back for the hub and
   logged as `checked <repo>@<sha>: pass` or
   `check failed <repo>@<sha>: <reason>`.
3. The hub polls until every repo passed or one failed. It prints the
   check before it publishes. On a fail, or no result within
   `-check-timeout` (default 20 minutes), it publishes nothing, exits 1,
   and opens an ask in the same forum as the repeated-failure alert.

Smoke warnings do not fail a check; they are shown with the pass.
`agentmux self-update check repo@sha ...` runs the same check on the host
itself, in the foreground.

For an emergency, or a host whose gateway predates the check (it answers
`no such route`), publish without it and say why:

```sh
agentmux sessions ship -skip-check "host predates the check" <host> agentmux@<sha>
```

## Host setup (once, by hand on the Mac)

No personal paths, hostnames or usernames live in the repo; configure
them on the host. The URLs and checkout dirs below are examples —
substitute the real ones:

```sh
agentmux self-update install \
  -agentmux-url https://github.com/example/agentmux.git \
  -mergentic-url https://github.com/example/mergentic.git \
  -agentmux-dir /home/me/src/agentmux \
  -mergentic-dir /home/me/src/mergentic \
  -agents-bin-dir /home/me/.local/bin
```

The installer resolves Go and stores its absolute executable path in the
LaunchAgent, so vet and build work with launchd's minimal environment. After
upgrading agentmux with this fix, reinstall the existing job once using the
same `agentmux self-update install` command and host-specific URL/path flags;
the installer will pin the Go executable it finds on the interactive PATH
or in a standard macOS Go location. If Go is installed somewhere else, pass
`-go-bin /absolute/path/to/go`.

`-print` shows the plist without installing it. `self-update status`
prints installed vs shipped per repo on the host itself.

## Hub flow (after every merge to main)

1. The orchestrator records the shipped commit per repo:
   `agentmux sessions ship <host> agentmux@<sha> mergentic@<sha>`.
   The host checks the commits first and only a pass is recorded (see
   "Checking an update before it ships").
2. Within 10 minutes the launchd job installs it and writes
   `deployed <repo>@<sha>` to its log.
3. The orchestrator confirms with `agentmux sessions versions <host>`
   (or greps `sessions selfupdate-log <host>` for the deployed line),
   and warns when shipped stays ahead of installed for over 30
   minutes.

`sessions versions <host>` also prints `WARNING` lines the host reports about
itself (the gateway adds a `warnings` list to its versions reply):

- an installed commit that differs from the shipped one for more than 30
  minutes (the age is when `shipped.json` was last written);
- agentmux launchd jobs that are not running and last exited non-zero, such
  as exit 78 after a binary swap left a job pinned to the old binary, or a
  scheduled job (doctor, gc, probe) whose last run failed. Each job is
  followed by the last line of its own stderr log, when the host can read
  it, so the warning says why;
- the self-update smoke check's warnings for the installed agentmux build,
  as `ship smoke check: ...` (the last 5; older ones stay in
  `sessions selfupdate-log`).

### Launchd jobs and macOS background activity

Every agentmux LaunchAgent (daemon, doctor, gc, probe, gateway,
self-update, paseo update, and each instance and instance-update job)
starts the binary through a fixed launcher:

```
/bin/sh -c 'exec "$0" "$@"' ~/.agentmux/bin/agentmux <args>
```

The shell replaces itself with agentmux, keeping the pid launchd watches.
agentmux is ad-hoc signed, so each build has a new code identity. A job
that started the binary directly was tied to that identity: after an update
it failed to spawn with exit 78 until re-registered (AMUX-125), and each
re-registration made macOS post an "App Background Activity" notification,
one per job per update (AMUX-143). Through the launcher, launchd only sees
`/bin/sh`, which changes only with macOS itself.

An install re-registers (boots out and bootstraps) only a plist whose
content changed, or a loaded job launchd still runs agentmux for directly.
Otherwise it kickstarts the daemon and gateway onto the new binary and
leaves the rest alone: the scheduled jobs and instance jobs pick the new
binary up the next time they start.

The first install with the launcher moves each existing job onto it, once,
so that update can still notify once per job. The self-update job cannot
reload itself from its own run: `daemon install` rewrites its plist, and the
run then re-registers it from a detached shell a few seconds later. After
that, the run only re-registers the self-update job if launchd still runs
agentmux for it directly.

Follow-up once this works (not here): remove the "deploy pending"
lines and the console observer's Mac-deploy watch.
