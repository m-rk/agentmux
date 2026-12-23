# CPU weight: builders yield on a busy host

On Linux every agentmux instance runs in its own system service, and systemd
gives each service the same CPU weight (100) by default. When the host is
busy, a builder running its test suite gets as much of the processor as a
chat a person is waiting on, and as much as the daemon that answers every
`sessions status` and `agentmux list`.

Weights only matter when the processor is full: on a quiet host every
instance runs as fast as it would without them.

## Roles

An instance's CPU role is a setting in its registry file,
`AGENTMUX_CPU_ROLE`. It is never guessed from the instance's name.

| Role      | Weight            | Set by                                                 |
|-----------|-------------------|--------------------------------------------------------|
| `builder` | 20                | `sessions create` (the default), `sessions cpu-role`    |
| `chat`    | systemd's default | `sessions create -cpu-role chat`, `sessions cpu-role`   |
| none      | systemd's default | every instance made before roles existed, `agentmux new` |

Every instance `sessions create` makes is a task session, so it records
`builder` unless `-cpu-role chat` says otherwise. The same field is
`cpu_role` in the gateway's create request; an older gateway ignores it and
records nothing.

To change an existing instance on this host:

```sh
agentmux sessions cpu-role <instance>@<host> builder   # or chat, or none
```

## How it is applied

The daemon, which runs as root, checks every instance's role when it starts
and then once a minute. For a role with a weight it writes a drop-in,
`50-agentmux-cpu.conf`, setting `CPUWeight=` on the instance's main, tick
and update services (whichever exist), and removes it for any other role.
After a change it runs `systemctl daemon-reload`, which applies the new
weight to running services. It never rewrites, starts or restarts a unit, so
changing a role never restarts the instance. Units that are symlinks, and
registry files whose names aren't instance names, are skipped.

A builder's headless runs (`sessions run` for codex, amp and claude-code)
start in their own transient scope; that scope gets the same weight, so the
run yields as its session does. This matters most for runs started by a
service in the user's own slice, where they share the processor with
whatever else runs there.

The daemon's own service has `CPUWeight=500`, since the apps that ask about
sessions wait on it. A re-install (`agentmux daemon install`) applies it.

macOS has no CPU weights; roles are recorded there but change nothing.

## The host's slices

cgroup weights only share the processor between siblings. Instance services
and the daemon live under `system.slice`; a login user's services live under
`user.slice`. With the default weights the two slices get half each when
both are busy, however many services `system.slice` holds, so the weights
above mostly decide how `system.slice`'s half is shared. Changing
`user.slice`'s weight is a host setting for the operator, not something
agentmux does.
