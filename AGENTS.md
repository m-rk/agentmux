# AGENTS.md

Guidance for a coding agent (e.g. a Claude Code instance) either developing
this repo or *operating* a live agentmux deployment — managing instances on
a host where `agentmuxd` is running.

## This repo is public

agentmux is an open-source, public repository. Everything committed here,
including code, tests, docs, commit messages and pull request text, is
readable by anyone.

- Keep features generic: they work for any host and any operator, and
  anything specific to one deployment comes from configuration
  (flags, env, `hosts.yaml`, files under `~/.config`). Never hard-code
  one operator's setup.
- Never write real deployment details: hostnames, usernames, home paths,
  email addresses, people's names, tailnet names, chat, channel or session
  names, vault paths, or task IDs from the operator's own tracker.
- Test fixtures and doc examples use synthetic values instead, such as
  `example-host`, `alice` and `/home/user`.
- The private specifics belong in the operator's own config, never in the
  repo.

`scripts/check` runs a leak check against a private denylist kept outside
the repo (see "Leak check" under "Developing agentmux itself").

## Operating the local host

When the user says "this host" / "the local box", they mean the machine the
daemon is running on — there is no remote hop. Do not try to SSH to it;
operate the local daemon directly instead. If the user names a host alias
(a Tailscale name, a `hosts.yaml` entry, or similar) that resolves to this
same machine, treat the reference as a request to operate the local daemon,
not a remote one.

## Re-authenticating Claude Code

When Claude credentials need refreshing (`agentmux auth status -all` shows an
approaching or past refresh-token expiry), prefer driving the whole re-auth
itself — don't tell the operator to run `agentmux auth login` themselves
That command is interactive: it prints an authorize URL, then blocks waiting
for a pasted code on stdin. An agent has no TTY, so run it inside a throwaway
helper tmux session and shuttle the URL/code with the operator:

1. `agentmux auth status -all` to confirm who needs re-auth.
2. `tmux -L agentmux-auth new-session -d -s auth 'agentmux auth login -run-user USER -force; echo "AUTH-EXIT:$?"; sleep 600'` (`-force` re-authenticates while still logged in; `-instance NAME` works in place of `-run-user`).
3. `tmux -L agentmux-auth capture-pane -p -t auth` to read the authorize URL, and hand exactly that URL to the operator to open on another computer.
4. When the operator pastes the code back, feed it to the waiting prompt: `tmux -L agentmux-auth send-keys -t auth -l '<code>'`, then `tmux -L agentmux-auth send-keys -t auth Enter` (up to five tries; `auth login` never prints or logs pasted codes — don't echo them anywhere else either).
5. Verify with `agentmux auth status -all` (fresh refresh expiry ~30 days out), then `tmux -L agentmux-auth kill-server`.

Raw tmux is fine here: the helper session is not agentmux-managed, so the
"never reach around agentmux sessions with raw tmux" rule doesn't apply to it.

### Re-authenticating codex

Codex has one ChatGPT login per run user, shared by all that user's codex
instances through `$CODEX_HOME`. `agentmux auth status -all` (or `-instance
NAME`) shows it, using `codex login status` only; it never reads auth files.
`agentmux auth login` is claude-only. For codex use the same helper tmux
session as above but run `codex login --device-auth` (as the run user) instead:
it prints a verification URL and a one-time code for the operator to enter on
another computer, and needs no pasted code back, so skip steps 4-5's
send-keys and just wait for the command to exit. Confirm with
`agentmux auth status -instance NAME`.

Setup, sandbox, spend, retire and the fake codex used in tests are in
[docs/codex-run.md](docs/codex-run.md).

## Reading secrets from 1Password

Secrets (Discord tokens, API keys, etc.) live in 1Password and must be
read without ever being printed, logged, or committed. Use `op run`
with a scoped `op://` reference so the value is injected straight into
the subprocess's environment and never returns to the calling agent.
Always export the per-host service account token inline — without it
`op` falls back to the interactive account and hangs with no output and
no error on a non-tty shell:

```sh
OP_SERVICE_ACCOUNT_TOKEN=$(cat ~/.config/op/service_account_token) \
  op run --env-file=<(cat <<'EOF'
SOME_KEY=op://<vault>/<item>/<field>
EOF
) -- command-that-uses-$SOME_KEY
```

The token file lives at `~/.config/op/service_account_token`,
provisioned per-host by the operator. Check it with
`stat -f '%Lp %z %N' ~/.config/op/service_account_token` (macOS) or
`stat -c '%a %s %n' ~/.config/op/service_account_token` (Linux) —
expect mode `600` and a non-zero size.

Raw `op item get` / `op read` puts the secret into the tool call's own
output, which leaks into transcripts and trips safety classifiers.
`op run` avoids that. Never enumerate (`op vault list`, `op item list`,
`op account list`): a sandbox block and an interactive-auth hang look
identical — no output, no error — so listing can neither succeed nor
usefully fail. Always reach for the specific item ID instead. A worked
example for the Discord collab credentials lives in
[`docs/discord-collaboration.md`](docs/discord-collaboration.md); reuse
that pattern and its field names. This repo is public, so it only has
placeholder IDs: the real item references are in the operator's private
`~/docs/secrets-and-agents.md` ("Item references kept out of public repos").

When the input is a 1Password share URL
(`https://start.1password.com/open/i?a=<account>&v=<vault-id>&i=<item-id>&h=...`),
derive the reference as `op://<vault-id>/<item-id>/<field>`: the `v=`
param is the vault, `i=` is the item. The field name is not in the URL —
try `credential` first (the conventional primary-secret field), then the
field label shown in the 1Password UI.

To give an amp instance a secret (e.g. an access token so its login never
expires), see [`docs/amp-secrets.md`](docs/amp-secrets.md).

If `op run` still hangs, triage in this order and stop at the first
failure:
1. Re-check the constructed `op://` reference against the source IDs —
   a wrong vault, item, or field fails exactly as silently as an auth
   problem.
2. Check the token file exists, is mode `600`, and is non-empty (see
   the `stat` commands above).
3. Stop and report to the operator: the host's 1Password setup is
   broken. Do not ask for biometric unlock, do not paste secrets into
   the session.

## Prefer the CLI over the TUI or raw tmux

`agentmux`'s default UI is an interactive TUI (`agentmux` with no args) built
for a human at a real terminal. An agent invoking commands through a
non-interactive shell tool has no TTY, so the TUI isn't usable, and
`agentmux new`/`agentmux rename`'s interactive forms aren't either — use
their non-interactive/scriptable forms instead. Every TUI action has a
headless CLI equivalent:

| TUI key | Headless CLI |
|---|---|
| `a` (attach) | no headless equivalent by design — see below |
| `n` (new instance) | `agentmux new -y ...` |
| `R` (rename) | `agentmux rename -instance NAME -tmux-name ... -display-name ...` |
| `r` / `s` / `x` (restart/stop/start) | `agentmux control -instance NAME -action restart\|stop\|start` |
| `D` (Discord setup) | `agentmux notify discord setup -y -webhook-url URL` |
| (list) | `agentmux list` (`-json` for scripts) |
| — | `agentmux view -instance NAME` — read-only pane snapshot |
| — | `agentmux send-keys -instance NAME KEY...` — type into a pane |
| — | `agentmux sessions check` — run the registered Codex task's fixed project check on the daemon host and return output/status |
| — | `agentmux doctor -dry-run` — preview the host-wide health/recovery pass |
| — | `agentmux threadwatch status` — open thread-watch intervene signals |
| — | `agentmux notify list` — every kind of Discord alert: on or off, and when it last sent |
| — | `agentmux threadwatch jev-test` — check a configured TypeSafe key |

**Do not shell out to raw `tmux -L`/`-S ...` commands against agentmux-managed
sessions.** It's tempting — every instance's tmux session is easy to find by
guessing the `agentmux-<name>` socket convention — but that convention is an
implementation detail, not a stable contract, and reaching around agentmux
this way risks exactly the kind of divergence that caused a real incident:
an instance got renamed underneath agentmux's own registry, leaving a stray
duplicate `claude --resume` process attached to the same session transcript
as the still-live original. `agentmux view`/`agentmux send-keys` resolve the
correct socket/session the same way `agentmux control`/the TUI's attach do
(via the daemon's own `discovery.List()`), so they can't drift from what
agentmux itself considers the live session.

- **`agentmux view -instance NAME [-lines N]`** — headless, read-only
  snapshot of the instance's current tmux pane (add `-lines N` for trailing
  scrollback). Use this to check what state a session is actually in before
  deciding whether/how to act — e.g. whether it's mid-response (don't type
  into it), sitting at a stuck confirmation menu, or genuinely idle.
- **`agentmux send-keys -instance NAME KEY...`** — headless equivalent of
  typing into the pane. Trailing args are passed straight through as tmux
  `send-keys` arguments: literal text and/or key names (`Escape`, `Enter`,
  `C-c`, ...). Example: `agentmux send-keys -instance minecraft Escape`
  dismisses a stuck Claude Code Remote Control confirmation menu (see
  `daemon/internal/session/claudecode.go`'s `ensureClaudeRemoteControl` for
  the automated version of the same fix).
- Interactive `attach` deliberately has no headless equivalent — a real PTY
  session isn't something a non-interactive command should be driving
  unattended. If you need to hand a session to a human, tell them to run
  `agentmux`, select the instance, and press `a` in the TUI. `agentmux list
  -json` reports the host and tmux session but deliberately doesn't expose the
  daemon's resolved socket path as a public contract.

## Thread watch

Before intervening in an instance, or telling the operator one needs
attention, check `agentmux threadwatch status` first — it lists every open
intervene signal (waiting on the user, stuck, failing in a loop) so you're
not guessing from a raw pane. Setting up its optional TypeSafe key follows
the same op reference pattern as everything else in "Reading secrets from
1Password" above (`jev.api_key_ref: op://<vault-id>/<item-id>/<field>` in
`~/.config/agentmux/threadwatch.yaml`); `agentmux threadwatch jev-test`
checks it and only ever prints Jev's verdict, never the key itself. See
[docs/thread-watch.md](docs/thread-watch.md).

## Paseo daemon updates

`agentmux paseo update -check` says whether a newer stable Paseo release
exists; `agentmux paseo update` installs it, restarts the daemon, and rolls
back automatically (with a Discord message) if it doesn't come back healthy.
Prefer it over a manual `npm install -g @getpaseo/cli`. It restarts the
daemon, which can interrupt running Paseo agents. See
[docs/paseo-update.md](docs/paseo-update.md).

## Developing agentmux itself

### UX screenshots in pull requests

UX-affecting pull requests should include screenshots produced from mocked,
sanitised state rather than a live agentmux deployment. Use fixed synthetic
users, host names, paths, instance names, providers, and credential variable
names so no local or private details can reach a public artifact.

- Reuse the production UI builders instead of recreating the interface for a
  screenshot. For the instance wizard, run
  `./scripts/generate-ux-screenshots.sh` and verify the checked-in output with
  `./scripts/generate-ux-screenshots.sh -check`.
- Inspect every screenshot before publishing it. Do not upload captures from a
  live daemon, terminal, browser session, or machine-derived configuration.
- Run `gh auth status` before publishing and repair authentication with
  `gh auth login` if needed. Upload the sanitised screenshot files with
  `gh image --repo m-rk/agentmux ...`, then embed the returned
  `user-attachments` Markdown in the pull request body.
- When a pull request description contains multiple screenshots, arrange them
  in a Markdown table and give every screenshot a clear heading.
- When a pull request changes UX, include before and after screenshots in the
  description as a Markdown table with headings.
- Never print, persist, commit, or paste an authentication or browser-session
  token. The pull request should contain only the uploaded attachment URLs.

- `daemon/proto/agentmuxd.proto` is the source of truth for the daemon's
  gRPC API. After editing it, regenerate stubs (see `daemon/README.md`):
  ```sh
  protoc --go_out=internal/pb --go_opt=paths=source_relative \
    --go-grpc_out=internal/pb --go-grpc_opt=paths=source_relative \
    -I proto proto/agentmuxd.proto
  ```
  `protoc`/`protoc-gen-go`/`protoc-gen-go-grpc` may not be preinstalled;
  `dnf install protobuf-compiler` (or your distro's equivalent) plus
  `go install google.golang.org/protobuf/cmd/protoc-gen-go@latest` and
  `go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest` (added
  to `$(go env GOPATH)/bin`, which needs to be on `PATH`) is enough — an old
  system `protoc` (even a 2017-era 3.5.0) is fine, only the version comment
  in the generated header differs.
- Leak check: `scripts/check` looks for denylisted strings in every
  tracked file and in the messages of commits not yet on `origin/main`.
  The denylist is a private file outside the repo:
  `$AGENTMUX_PRIVATE_DENYLIST`, or `~/.config/agentmux/private-denylist`
  when that variable is unset. It holds one literal string per line,
  matched case-insensitively; blank lines and lines starting with `#` are
  skipped. When the file is absent, the check prints a notice and passes,
  so contributors without one are not affected. A hit names the file and
  line (or commit) and the denylist line number, never the string itself.
- Build/test from `daemon/`: `go build ./...`, `go test ./...`.
  Before merge also run the cross-platform checks that catch
  OS-specific breaks (e.g. a symbol declared only in a
  `//go:build linux` file): `GOOS=darwin go build ./...` and
  `GOOS=linux go vet ./...`.
- Deploying a locally built binary. `agentmux daemon install` does most
  of the work: it copies itself (atomically, via temp+rename — which is
  what sidesteps macOS's codesign SIGKILL when overwriting a running
  binary in place) to a stable path, writes the unit/plist, and starts
  the service. The sudo split below is enforced by `daemon install`
  itself: it returns an error if run as root on macOS, and if not run
  as root on Linux. Run from `daemon/`:

  Linux (host-scoped systemd unit under `/etc/systemd/system`):
  ```sh
  go build -o agentmux ./cmd/agentmux
  sudo ./agentmux daemon install
  # only on upgrade — install's `enable --now` does not pick up the
  # replaced binary on its own
  sudo systemctl restart agentmuxd.service
  ```

  macOS (per-user LaunchAgent under `~/Library/LaunchAgents` — do not prefix
  with sudo). Install does
  `launchctl kickstart -k` itself, which restarts the running daemon on
  upgrade:
  ```sh
  go build -o agentmux ./cmd/agentmux
  ./agentmux daemon install
  ```

  Restarting `agentmuxd` is safe to do at will — it doesn't touch the
  independently-managed per-instance tmux sessions (or, on Linux, the
  per-instance systemd units) — only the supervising daemon process.
- Kilo instances can isolate their data and state directories, but existing
  instances require an explicit, one-at-a-time migration. Follow
  [`docs/kilo-xdg-isolation.md`](docs/kilo-xdg-isolation.md); never create the
  readiness marker or restart a live instance until its isolated login and
  session history have been verified and the operator has approved the
  cutover.
