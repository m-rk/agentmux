# Discord alerts

agentmux sends messages to Discord on its own when something needs you. This
page lists every kind and how to switch each one on or off. Setting up the
webhook is `agentmux notify discord setup`.

```sh
agentmux notify list          # every kind, whether it's on, when it last sent
agentmux notify list -json
```

| Kind | Sent when | Per session |
|---|---|---|
| `stalled_turn` | a turn is running but has gone quiet | yes |
| `awaiting_user` | a session is waiting on you | yes |
| `usage_limit` | a usage, credit or rate limit stopped a turn | yes |
| `error_loop` | the same error keeps happening | yes |
| `auth_failed` | a login failed, has expired or soon will | yes |
| `died_mid_turn` | a session ended mid-turn | yes |
| `resolved` | one of the above clears (not for `awaiting_user` or `usage_limit`) | yes |
| `workspace_trust` | Claude Code is stuck on its folder trust prompt | yes |
| `amp_broken` | Amp is missing or can't run, on two checks in a row; once per outage | no |
| `doctor` | the [daily doctor](doctor.md) finds a new problem, or a repair fails | no |
| `paseo_failed` | a [Paseo update](paseo-update.md) fails or is rolled back | no |
| `paseo_updated` | a Paseo update works (**off by default**) | no |
| `nightly_review` | the [nightly review](thread-watch.md#nightly-review) has something notable and its model worked | no |

The first seven need [thread watch](thread-watch.md) running, apart from the
login expiry warnings under `auth_failed`.

## Switching kinds on and off

The switches are under `alerts.send` in `~/.config/agentmux/threadwatch.yaml`,
for every sender and not only thread watch. A kind that isn't listed keeps its
default: on, except `paseo_updated`.

```yaml
alerts:
  send:
    stalled_turn: false
    paseo_updated: true

instances:
  some-session:
    alerts:
      send:
        stalled_turn: true   # this session's own setting wins over the host's
```

- What isn't sent is still recorded or logged: thread watch's kinds in
  `threadwatch status`, the nightly review in its report file, and the rest in
  the log of the job that would have sent them.
- `resolved` follow-ups are only sent for an alert that was.
- Restart thread watch after a change: `sudo systemctl restart
  agentmux-threadwatch`. Everything else reads the file each time it runs.
- **A mistake in the switches**, such as an unknown kind, stops thread watch
  from starting. The other senders log it and go by the defaults, ignoring
  every switch until it's fixed. `agentmux notify list` shows the mistake and
  exits 1, so run it after an edit.

## One alert per broken login

Two checks watch logins: one reads when a Claude Code login expires, and thread
watch sees a login fail. Both are `auth_failed`, and once one has reported a
session's login as expired or failed, the other doesn't. A warning that a login
will expire soon doesn't hold back the alert that it has.

This works within one OS user, since each user has their own settings, webhook
and record of what was sent (`~/.local/state/agentmux/alerts.json`).

## Changed from earlier versions

A setup with no switches gets what it got before, except:

- The doctor no longer sends for a repair that worked, a problem that cleared,
  or a session that was stopped on purpose.
- A successful Paseo update isn't sent unless you switch on `paseo_updated`.
- The nightly review isn't sent when its model fails. It used to send counts
  with a warning.
- One broken login isn't reported by both checks.
