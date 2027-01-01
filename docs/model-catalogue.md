# Model catalogue

agentmux keeps one catalogue of what each runner can be launched as. Each
entry (an *offering*) has a runner, a model id and version, a short label, a
family, the effort levels and speeds it accepts, the usage pool it draws from,
a difficulty tier, and the hosts it is on. `agentmux models list -json`
returns the catalogue with a live availability check per host.

The repo holds the format, the checks and a redacted example
([`examples/catalogue.example.yaml`](examples/catalogue.example.yaml)). The real
entries live in `~/.config/agentmux/catalogue.yaml` on the host that runs the
command.

## JSON shape

```json
{
  "version": 1,
  "offerings": [
    {
      "id": "claude-large",
      "runner": "claude-code",
      "icon": "claude",
      "model": "example-large-1",
      "version": "1",
      "label": "Large",
      "family": "example-large",
      "efforts": ["low", "medium", "high"],
      "speeds": ["standard", "fast"],
      "usage": "claude",
      "fuel": "claude",
      "tier": "hardest",
      "hosts": [
        {"host": "local", "label": "box-1", "available": true, "checked_at": "2026-01-01T00:00:00Z"},
        {"host": "host-a", "available": false, "reason": "host unreachable", "checked_at": "2026-01-01T00:00:00Z"}
      ]
    }
  ],
  "usage": [{"name": "chatgpt", "cap_percent": 50, "cap_source": "manual"}],
  "fuel": [{"name": "chatgpt", "cap_percent": 50, "cap_source": "manual"}]
}
```

- `runner`: `claude-code`, `codex`, `amp`, `opencode` or `kilo`.
- `icon`: a stable key per runner (`claude`, `codex`, `amp`, `opencode`,
  `kilo`) for UIs to map to an icon.
- `usage`: `claude`, `chatgpt`, `amp` or `provider`. `tier`: `easy`, `hard` or
  `hardest`.
- `mode`: only on `amp` offerings. Each Amp mode is its own offering, and a
  launch passes it instead of the host-wide mode in `amp.yaml`.
- `instances`: existing instances that carry the offering (opencode and kilo fix
  provider and model when an instance is created).
- `hosts[]`: one live result per configured host. A check that failed is
  listed with `available: false` and a `reason`; an entry is never dropped.
- `unavailable`: set when the provider dropped the model. The entry stays,
  and every host reads `available: false` with this as the reason. Clear it
  to offer the entry again. [Model discovery](models-discover.md) proposes
  it; `models accept` sets it.
- Fields are only ever added. Readers must ignore fields they don't know.

## Models, providers and runners

Next to `offerings`, the catalogue has a provider-first view (`providers`
and `models`). A **provider** is whoever bills a model's use, so it decides
the usage. A **model** belongs to one provider. A **runner** is what reaches
it, and one model lists every runner that can, with one marked as the
default. Amp is a runner, never a provider: a model reached through Amp is
billed by whichever connected provider serves it.

```json
{
  "providers": [
    {"id": "subco", "label": "Sub Co", "usage": "subco", "fuel": "subco", "billing": "subscription",
     "trains_on_prompts": false, "hosted_in": "somewhere", "runners": ["amp", "opencode"]}
  ],
  "models": [
    {
      "id": "subco/example-2",
      "provider": "subco",
      "model": "example-2",
      "label": "Example 2",
      "maker": "example-lab",
      "family": "example",
      "version": "2",
      "release_date": "2026-05-01",
      "older": false,
      "efforts": ["low", "medium", "high"],
      "tier": "hard",
      "usage": "subco",
      "fuel": "subco",
      "billing": "subscription",
      "trains_on_prompts": false,
      "hosted_in": "somewhere",
      "enabled": true,
      "test": "ok",
      "tested_at": "2026-06-01T00:00:00Z",
      "runners": [
        {"runner": "opencode", "icon": "opencode", "default": true,
         "launch": {"runner": "opencode", "model": "subco/example-2"},
         "hosts": [{"host": "local", "label": "box-1", "available": true}],
         "offering_id": "oc-example"},
        {"runner": "amp", "icon": "amp", "default": false,
         "launch": {"runner": "amp", "model": "example-lab/example-2"},
         "efforts": ["high", "max"],
         "hosts": [{"host": "local", "available": false, "reason": "amp is not installed"}]}
      ]
    }
  ]
}
```

- `id` is `provider/model` and is stable. `launch` is what to pass to start
  it on that runner: runners name one model differently. `launch.mode` is
  set instead of `launch.model` only when Amp can reach a model through a
  mode alone.
- `older`: a newer model of the same line from the same provider exists
  (by release date, else version). Pickers can fold these away.
- `billing`: `subscription`, `per-use` or `unknown` (nobody could say who
  pays, so it counts as per use).
- `trains_on_prompts`: `true`, `false`, or `null` when nobody has recorded
  whether the provider trains on what it is sent. Read `null` as not known,
  never as no. A provider's own value is `true` when it trains on any of its
  models' prompts, and `false` only when it is recorded as training on none
  of its models here.
- `enabled` false with `off_reason`: turned off by hand, or by default
  because the model bills per use (or `unknown`) or its provider trains on
  prompts. Such models stay off until turned on in config.
- `test`: the last tiny run, `ok`, `failed` (with `test_reason`) or
  `untested`.
- `runners[].efforts`: the efforts to offer on that runner. It is the
  runner's own list when it has one (Amp takes only the efforts it lists
  for each model, and refuses others when the thread is made), else the
  model's `efforts`.
- `runners[].hosts` has the same shape as an offering's `hosts`, with the
  reason the model can't start there.
- `offering_id`: the hand-written offering this route is. Every offering
  that names a model also shows up here, kept on, so saved choices keep
  working. Amp mode offerings name no model and stay in `offerings` only.

In config, accepted models and what is known of their providers live in
two sections of `catalogue.yaml`:

```yaml
providers:
  - id: subco
    billing: subscription          # or per-use; omitted is unknown
    trains_on_prompts: ["*-free"]  # model-name globs; "*" is all
    does_not_train: ["example-*"]  # models the provider says it doesn't train on
    hosted_in: somewhere
    amp_connection: model_provider_subco  # the Amp connection type it serves through
models:
  - provider: subco
    model: example-2
    label: Example 2
    release_date: "2026-05-01"
    enabled: true                  # omit for the default rules
    runners:
      - {runner: opencode, model: subco/example-2}
      - {runner: amp, model: example-lab/example-2, default: true, efforts: [high, max]}
```

### Training on prompts

No runner's model list says whether a provider trains on prompts, so a person
records it from the provider's own terms: `trains_on_prompts` for the models
it trains on, `does_not_train` for those it says it doesn't. A model in both
trains. A model in neither has no record and shows as not known.

`models accept` adds a new model with no record turned off
(`enabled: false`), whichever way it comes in, and says so; `models discover`
says so first. In the proposals file, a batch lists those models in
`training_unknown`, and a single proposal has `training_unknown: true`. To
turn one on, set `enabled: true`, or remove `enabled` once its record says
`does_not_train`.

A model already in the config, listed as a model or through an offering,
stays as it is. So does one that only gains a runner.

### Discovering models

`agentmux models discover` (and the daily discovery run) lists every model
of every signed-in provider, whichever runner reaches it, and proposes
them as one batch per provider:

- Claude Code, codex and opencode list their own models. opencode's list
  (`opencode models --verbose`) covers every provider its user has signed
  in to, with names, families, release dates and efforts. A model with a
  price per use marks its provider per use.
- Amp is only a runner (AMUX-172). An Amp model is offered only when a
  provider the user connected to their Amp account serves it, and finding
  that out spends no Amp credits. Discovery reads Amp's connection list
  (`amp config model-providers list --json`, which runs no model), keeping
  only each connection's type, active flag, priority and model mapping;
  nothing else in it is read, kept or printed. As in Amp, the first active
  connection, by priority, whose mapping includes a model serves it. The
  Claude and ChatGPT subscriptions have no mapping: they serve the
  Anthropic or OpenAI models that Claude Code or codex itself lists.
  The connection type names the provider (a provider's `amp_connection`,
  else the types discovery knows).
  - A model no connected provider serves is Amp's own. It is never
    listed, proposed or checked, only counted.
  - A model that only a run could place, a run that might be billed to
    Amp, is skipped and reported with the reason. For example, an
    Anthropic model that Claude Code doesn't list, or any model while a
    connection with no mapping of a kind discovery doesn't know is
    active.
  - If Amp's connection list can't be read, no Amp model is offered.
- The same model from several runners is one model with each runner as a
  route.

Accept a whole provider with `agentmux models accept models:<provider>`,
or single models by id (`provider/model`). A batch for a provider the
config doesn't have adds its entry too, with billing filled in from what
discovery could tell, so its models come in off. For a provider opencode
reaches, how opencode signs in to it (`opencode auth list`) says who pays:
OAuth is a plan's login, so use counts against the plan (opencode's docs
say this of a plan's sign-in), and an API key is `per-use`. Otherwise it
is `per-use` when its models list a price, and empty for unknown. Each
report says who pays for every provider the config gives no billing for,
and why. A configured model that a provider no longer lists is proposed
as `retire`, which marks it `unavailable`, but never after that
provider's sign-in was refused in the same run.

opencode's detailed model list is large and has come back cut short, the
models listed last missing. Discovery checks it against opencode's short
list of names and reads it again when the two disagree; a model still
missing is listed by name alone. When neither list could be read whole,
nothing is proposed for retiring from it.

Only subscription providers are test-run, since a test on anything else
would be billed. Each route is tested on its own (AMUX-175): a model is
offered on the runners whose test passed, Amp alone if only Amp's did,
and a failure on one runner never hides the model on another. An Amp
route is tested with one `amp config model-providers check-access` run on
an empty private thread, archived afterwards, billed to the connected
provider that serves it. Only the connection type and the error message
are read from the answer. If a check is answered by Amp itself, against
what the connections say, Amp checks stop for the rest of that run and
the run says so.

A provider's first pass on a runner tests all its routes there, one at a
time. After that only new and failed routes are tested, 5 a day per
provider and runner, so a runner that works again joins the model on a
later search. A provider that answers out of usage, or that the hourly
probe last found out of usage, is left alone for the rest of the day. A
runner whose sign-in fails is left for that provider until the next
search, so an expired key costs one test, and the failure is not held
against the models: they wait for a test, and the provider's batch says
so. The error says what fixes it, in the runner's own words where it gave
any (such as opencode saying to create a new key and that signing in
again won't renew it), with links and anything that could identify the
account removed; it is kept in the results, so a dry run names it too.
opencode tests run with the user's normal opencode
data, so the sign-in is never copied or moved. Each test runs in an empty
folder, and the one session it made is deleted afterwards. A failed test
keeps the provider's own reason (such as a model not included in a plan,
or deprecated), with links, email addresses and long ids removed.

`agentmux models discover -dry-run` lists every test and check a real run
would make, and the Amp models left out or skipped. It runs only the
listing commands, which use no model, and saves nothing. Use it before a
first real run.

Results are kept in `~/.local/state/agentmux/model-tests.json`:

```json
{
  "models": {"subco/example-2": {"ok": true, "at": "2026-06-01T00:00:00Z"}},
  "routes": {"subco/example-2 opencode": {"ok": false, "reason": "Model example-2 is deprecated", "at": "..."},
             "subco/example-2 amp": {"ok": true, "at": "..."}},
  "amp_routes": {"example-lab/example-2": {"connection": "model_provider_subco", "at": "..."}},
  "first_pass": {"subco amp": "2026-06-01T00:00:00Z"},
  "out_of_usage": {"subco": "2026-06-02"},
  "sign_in": {"subco opencode": {"words": "This API key has expired. Create a new API key...", "at": "..."}}
}
```

### Launching a speed

An offering's `speeds` are what a launch may ask for. For a Claude offering,
`fast` is passed through `sessions create -speed` / `sessions run -speed`,
which sets the session's `fastMode` setting at start; see
[Fast mode](gateway.md#fast-mode). Whether it took is checked from the
session's own replies, not assumed. Codex and Amp instances refuse `-speed`.

## Live checks

`agentmux models list -json` returns `{"sources": [...], "catalogue": {...},
"providers": [...]}`; `providers` is the last [provider probe](models-probe.md)
of each provider pool on each host.
For each host named in `hosts`, it asks:

- this machine (`local`, or its own hostname): which runner executables are on `PATH`;
- any other host: the host's gateway `runners` op, from `hosts.yaml`. The gateway
  grant needs `runners` in its ops list. A host without a gateway, a gateway
  that predates the op, a missing grant or an unreachable host is reported as
  unavailable with the reason; the entry stays. If the host refuses the
  connection, the reason is `check failed: host "host-a" is up, but its gateway
  isn't running (connection refused)`.

`host` is the name as written in config (a `hosts.yaml` name, or `local`);
`label` is a display name, which for `local` is the short hostname. Amp modes
are not verified: an Amp offering is available when `amp` is installed.
"Available" means the runner and its config are there, not that the provider
answers; the plain-text list shows the last provider probe beside each entry.

## Amp modes per launch

Each Amp mode is its own offering with a `mode`. A launch passes it instead of
the host-wide `mode:` in `amp.yaml`: `agentmux sessions run -mode MODE`, or
`-amp-mode MODE` when creating an instance.

## What `sessions run -model` accepts

`agentmux sessions run -model M` runs only what `models list` offers for the
instance's runner on its host, whoever makes the model: listed, on, not marked
unavailable, and with its last test ok. Anything else is refused
(`unsupported`) before anything changes, saying which of those it is; a model
whose last test failed and one never tested are told apart. A dry run is
checked the same way.

- `M` is the name that runner is given: the route's `launch.model`.
- A Claude alias (`opus`, `sonnet`, `haiku`, `fable`) is judged as the newest
  model of that line in the catalogue. `best` and `opusplan` name no one model
  and are refused. A `[1m]` suffix is ignored.
- Without `-model` nothing is checked: the instance runs on the model it has.
  Sends, continues without `-model` and restarts are unaffected.
- The runner is not looked for again, so a runner in the middle of updating
  itself does not make its models unavailable to a run.
- For another host, the calling machine's catalogue decides, after a dry run
  there has said which agent the instance runs. A machine with no catalogue
  file checks nothing.

## Usage

`usage[]` records caps that can't be read from a provider as `cap_source:
manual`. When Amp is installed, the `chatgpt` pool also gets `subscription`:
`present`, `absent` or `unreadable: <why>`, from `amp config model-providers list`.
That output is read only after a check that no key appears in the clear
(an unmasked-looking word makes the read fail and the output is dropped); only
the yes/no is kept, and no key is ever stored or printed.

### The old name, `fuel`

`usage` was called `fuel`. The old name keeps working:

- **JSON:** wherever `models list -json` and the saved proposals say `usage`
  (offerings, providers, models and the top-level list), `fuel` is there too
  with the same value. New readers should read `usage`, and fall back to
  `fuel` when it's missing, as it is from an older agentmux.
- **`catalogue.yaml`:** a file that says `fuel` still loads, and one file can
  use both names in different entries. An entry that gives both with
  different values is refused, naming the entry. `models accept` leaves
  existing entries as they are and writes new ones with `usage`.
- **Saved results:** `out_of_fuel` in `model-tests.json` is read as
  `out_of_usage`, which is what the next search saves.
- **Plain text:** `models list` and `models discover` say `usage` only.

## Opencode chats on any catalogue model

`agentmux sessions chat -template <opencode-instance>@<host> -instance NAME
-model provider/model` starts an opencode chat on this host with no branch,
worktree or repository: the instance gets the provisioner's own folder
(`~/.agentmux/<name>`), runs as the template's run user, and is created
signed in, with no base URL or key variable, so provisioning checks that the
run user's opencode lists the model. The model must be in the catalogue with
an opencode route and switched on; an unknown model, one offered only on
another runner, and one that is off are refused with the catalogue's reason.
The instance's CPU role is `chat` (see [cpu-weight.md](cpu-weight.md)). A
name that already exists is refused, not reused. `-dry-run` checks all of
this without creating anything.
