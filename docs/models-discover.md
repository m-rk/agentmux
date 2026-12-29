# Model discovery

```
agentmux models discover [-json] [-dry-run] [-catalogue PATH] [-proposals PATH]
agentmux models accept [-catalogue PATH] [-proposals PATH] [-dry-run] all|ID...
```

The [catalogue](model-catalogue.md) is written by hand, so a new model shows
up only once someone adds it. `models discover` asks each installed runner
what it offers, tests each new model with one tiny run, and writes what it
found as **proposals**. It never edits the catalogue. `models accept` applies
the proposals you choose in one step.

`-dry-run` lists what discovery would test or check, and the Amp models it
leaves out or skips, without running any of it or saving anything: only
the listing commands run. See [Discovering
models](model-catalogue.md#discovering-models).

## What it asks

| Runner | Listing | Test run |
|---|---|---|
| Claude Code | No list command. One run per family the catalogue offers, by the family's alias. The reply names the model the alias resolved to. Then the next minor and next major ids past the newest entry are tried by name, up to three steps, because a model can work before the alias moves to it. | The same runs: a model counts only when its reply names that exact id. |
| Codex | `codex debug models`, listed models only (`visibility: list`) | One run per new model |
| OpenCode | `opencode models`, the providers this user's opencode lists (OpenCode Go among them) | One run per new model, borrowing the provider config of an instance that already carries that provider |
| Amp | `amp plugins show-agent-options --json` | None. An Amp entry is a mode, which an operator writes, so new models are only reported. |

Every test run is the [provider probe](models-probe.md)'s run: "Reply with
the single word OK.", headless, no tools, nothing saved, one try, no retries.
Its tokens go to the usage file as `models-probe` lines, as the probe's do.
Listings run no model.

## What it proposes

- **add**: a new model whose test answered OK, as a complete entry. It copies
  tier, hosts, usage, family, efforts and speeds from the newest entry of the
  same model line (same runner and model id without its version), with
  efforts and speeds narrowed to what the provider supports. With no entry of
  that line it copies from another entry of the runner and lists the copied
  fields under `guessed`, so check them before accepting.
- **retire**: an entry whose model the provider no longer lists. Accepting it
  sets the entry's `unavailable` field; the entry is never deleted.
- **restore**: an entry marked unavailable whose model is listed again.
  Accepting it clears the mark.

Not proposed, but reported under `seen`:

- a model whose test run failed;
- a model older than the newest entry of its line;
- providers with no catalogue entry, so no instance to run them with;
- new Amp models.

A runner older than its newest npm release is reported too, since an old
runner can hide new models.

Only what a listing can speak for is judged. A listing that fails is an
error, never a reason to retire. Hand-written opencode providers defined in
an instance's own config are never retired, and neither is any Claude entry.

## Accepting

`models accept ID...` (or `all`) edits the catalogue as a YAML tree, so
comments, flow-style entries and hand-written fields stay as they were. It
appends new entries and sets or clears `unavailable`, then checks that the
result still loads before writing. The old file is kept as
`catalogue.yaml.bak`. `-dry-run` prints the result and changes nothing.
Accepted proposals leave the proposals file.

## When it runs

The hourly `models probe` runs discovery once a day on a host whose
catalogue lists entries, after its own probe. A failure there is logged and
never fails the probe. Proposals are kept in
`~/.local/state/agentmux/catalogue-proposals.json`.
