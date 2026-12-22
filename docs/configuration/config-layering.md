# 9e. Config layering — stacking multiple config files (RFC AN)

[All configuration pages](../CONFIGURATION.md)

`--config` is **repeatable**, and the files are **deep-merged left→right, last
wins** — so you can compose a bundled config with your own without copy-paste:

```sh
loomcycle --config bundles/document-agent/loomcycle.yaml \
          --config ~/.config/loomcycle/loomcycle.yaml
```

Put your authoritative file **LAST**: the bundle contributes its `agents:` (e.g.
`doc/manager`), and your file wins on `provider_priority` / `tiers` / `volumes` /
`defaults` — so the bundle's agent runs on *your* routing and reads *your*
`default` Volume. Containers/systemd that cannot pass flags mount the files into
`LOOMCYCLE_CONFIG_DIR` instead (layered in lexical order, before any `--config`).
The `LOOMCYCLE_CONFIG_FILES` variable that used to list files is no longer read:
set to a file list it stops the boot, since those files would silently not load.
Pass each file as `--config`, in the same order, or place them in the config dir.

**Section-per-file (`loomcycle.*.yaml`).** For a large config, split it by section
into sibling files next to `loomcycle.yaml` and they auto-layer with **no flags or
env** — run `loomcycle` (no `--config`) in the directory and it loads the base
`loomcycle.yaml` **plus every `loomcycle.*.yaml`** beside it, deep-merged in
lexical order after the base:

```
loomcycle.yaml            # defaults, agents — the small "main" file
loomcycle.providers.yaml  # providers: / models: / tiers: / provider_priority:
loomcycle.memory.yaml     # memory:
loomcycle.channels.yaml   # channels:
```

Because it's the same deep-merge, a section file simply *owns* its section (put
`providers:` in `loomcycle.providers.yaml` and leave it out of `loomcycle.yaml`).

**A `loomcycle.yaml` base brings its siblings however it's reached** — by
auto-discovery or by `--config loomcycle.yaml` — so
`loomcycle validate loomcycle.yaml` / `doctor` see the *same* split config the
server runs (no lockstep drift). `LOOMCYCLE_CONFIG_DIR` is unaffected: it already
layers every `*.yaml` in the directory.

**The CLI loads what the server loads.** `loomcycle validate`, `doctor`,
`agents list`, `migrate --config`, `tokens` and `audit` assemble their stack with
the same function the server boots and reloads with: presets (the primary
file's `presets:` key included, [§9f](presets-and-bundles.md#9f-embedded-presets--bundles-rfc-aq)), the config dir, the
named files, section files and the `auth.env` beside the last file. `--config` is
repeatable in each (and `validate` takes several paths), layered in the order
given, as the server's own flag is. With no file named (`loomcycle validate`,
`loomcycle doctor`, `loomcycle agents list`) they load what a bare `loomcycle`
would: the auto-discovered file, or the presets and config dir alone. A file
named explicitly must exist, as at boot. Each says which layers it loaded.

Two exceptions (`loomcycle hash agent --config <file>` is no longer one: it
loads that file's whole stack, so an agent that comes from a preset the file
names with `presets:` is found and hashes as deployed):

- `memory-calibrate`, `memory-eval-live` and `memory-eval-judge` use the same
  assembly without the auto-discovery: presets, the config dir and the files
  named with `--config`. They measure what ships, so a `loomcycle.yaml` that
  happens to be in the working directory is not loaded unless it is named.
- `tokens rewrap`, `audit verify` and `migrate` load the same stack, but warn
  where the server would refuse to start over a retired variable or a bad value
  in a variable they do not read, so that they still run when the server will
  not. A `LOOMCYCLE_PG_AUTOMIGRATE` that is neither `1` nor `0` is a warning
  for them too, and is read as `0`: they do not migrate the schema under a
  value they cannot read. They stop, as the server does, on anything about
  which store is opened.

A command given a file answers for a server started with `--config <that file>`
under the same environment, not for a server started without it. Two things
follow. The named file is the primary file, so a `presets:` key in the config
directory's `loomcycle.yaml` is refused when you name another file, exactly as
the server refuses it with that `--config`; to check a config-directory
deployment as it runs, name nothing (`loomcycle validate`). And a server started
with several `--config` flags is checked by naming the same files in the same
order: `loomcycle validate a.yaml b.yaml`. `doctor --config` takes one file.

Files are compared by resolved path. The config directory's `loomcycle.yaml`
named again with `--config` (by a relative path, another spelling or a symlink)
is one file: it is layered once, at its `--config` position, and stays the file
`presets:` is read from.

This pairs with runtime reload: edit a section file present at boot and
`POST /v1/_config/reload` picks it up. **Adding or removing** a section file after
boot is also picked up on reload — the reload re-globs the `loomcycle.*.yaml`
siblings (and re-reads `LOOMCYCLE_CONFIG_DIR`) fresh each time, so a newly-dropped
section file takes effect and a removed one is dropped, with no restart. (If a
removal leaves the candidate invalid, the reload fails `422` and the running
config is kept, never corrupted.)

Notes: a base `loomcycle.yaml` must exist (it may be minimal); `*.example.yaml`
siblings are ignored (so the shipped `loomcycle.example.yaml` left beside a live
config can't silently override it), but any *other* `loomcycle.*.yaml` in the
directory is loaded — mind dated backups like `loomcycle.2026-08.yaml`.

**The merge rule (one rule, all sections).** Files are merged at the YAML-tree
level *before* typed unmarshal, so a key's presence is explicit:

> **mapping ⊕ mapping → merge keys recursively. Otherwise (scalar, sequence, or
> type mismatch) → the later layer replaces.**

| Section | Merge result |
|---|---|
| `agents`, `models`, `mcp_servers`, `channels`, `volumes`, `user_tiers`, `webhooks`, `a2a_*`, `memory_backends`, `scheduled_runs`, `principals` | **by key** — a new entry is added; a same-named entry **field-merges** (last wins per field, matching the `LOOMCYCLE_AGENTS_ROOT` / `mergeAgentDef` precedent) |
| `tiers` | per-tier **by key**; each tier's candidate list **replaces** wholesale (or composes when the overlay tags it `!prepend` / `!append` — see below) |
| `provider_priority`, `context_plugins` | **replaced** wholesale by default; an overlay can **compose** instead by tagging the sequence `!prepend` / `!append` (RFC AQ — see below) |
| `defaults`, `concurrency`, `storage`, `interruption`, `hooks`, `memory` | **field-by-field** (a layer may override one field) |
| top-level scalars | last layer wins |

**Composing sequences — `!prepend` / `!append` (RFC AQ).** An overlay sequence
tagged `!prepend` merges its items in FRONT of the accumulated sequence;
`!append` merges them AFTER; an **untagged** sequence still replaces wholesale.
Duplicates (deep-equal) are dropped keeping the **first** occurrence — so
`!prepend`-ing a re-listed provider promotes it. A tagged merge is a deliberate
compose, so it is **not** a cross-layer conflict (no override warning, never trips
`LOOMCYCLE_CONFIG_STRICT`). This is what lets the embedded `oauth` / `local`
presets ([§9f](presets-and-bundles.md#9f-embedded-presets--bundles-rfc-aq)) be one-provider-per-file:

```yaml
# an overlay that puts OAuth on top WITHOUT restating the base matrix:
provider_priority: !prepend [anthropic-oauth-dev]
tiers:
  middle: !prepend [oauth-sonnet]
```

**Conflicts are explicit.** Every leaf a later layer *replaces* (a key set
differently in an earlier layer) is logged at startup
(`config layer override: <dotted.path> (set by <file>, …)`). Set
**`LOOMCYCLE_CONFIG_STRICT=1`** to make any cross-layer conflict a **fatal load
error** (recommended for production — an accidental clobber of `provider_priority`
or a host allowlist can't slip through silently). Adding a new key or re-setting a
key to the *same* value is not a conflict.

**An empty key replaces.** A key with nothing under it — typically a section whose
entries are all commented out — is a YAML null, not "no change", and by the rule
above it **replaces** what an earlier layer set there: a bare `providers:` in any
layer drops every built-in provider (it shows as `config layer override: providers`).
Comment the key out along with its entries.

**Notes.** Each file keeps its own `${ENV}` expansion (a later layer can't inject
into an earlier layer's text). The merged whole runs the **same `validate()`** as a
single file — layering only *assembles* a config, it can't produce one a single
file couldn't. A single `--config` is byte-identical to before. This is orthogonal
to the `.env.local` / `.env.insecure` split ([§9c](environment-files.md#9c-environment-files--secrets-vs-config-envlocal--envinsecure)) — that's env vars; this is YAML.
Relative `system_prompt_file` paths resolve against the **last** file's directory
(bundles should inline the prompt or use an absolute path). An `include:` key
works only inside a preset built into the binary ([§9f](presets-and-bundles.md#9f-embedded-presets--bundles-rfc-aq)); in your own config file
it stops the load.

---
