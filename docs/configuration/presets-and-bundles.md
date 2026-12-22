# 9f. Embedded presets & bundles (RFC AQ)

[All configuration pages](../CONFIGURATION.md)

The binary ships a curated set of config layers so an install resolves a sane
base — and built-in agents — **without a source checkout**. Two kinds:

- **Presets** — pure provider/tier/model config (no agents, no secrets — only
  `token_env` *names*). `base` is the full provider matrix (mirrors the provider
  half of `loomcycle.example.yaml`); `oauth` and `local` are one-provider-per-file
  overlays that `!prepend` their provider onto `base` ([§9e](config-layering.md#9e-config-layering--stacking-multiple-config-files-rfc-an)) — `oauth` puts
  Anthropic OAuth-dev on top, `local` puts Ollama on top, each keeping base's
  matrix as fallback. `bedrock` adds two Amazon Bedrock providers that
  authenticate with AWS credentials for `LOOMCYCLE_BEDROCK_REGION`, and routes
  nothing to them on its own (see "Amazon Bedrock with AWS credentials" in
  [PROVIDERS.md](../PROVIDERS.md)). `workspace` declares the egress routes
  `pypi`, `pypi-files` and `npm` (GET and HEAD, no credential) for
  workspaces whose agents name them, and turns nothing on itself (see
  "Workspace workers").
- **Profile presets** — `personal` and `server` each stand for a whole stack,
  so a deployment selects one name instead of a list. A preset may list other
  presets and bundles under a top-level `include:` key; these two do:

  | Preset | Includes | Sets itself |
  |---|---|---|
  | `personal` | `base`, `local`, `chat`, `document-agent` | nothing: SQLite, SQL Memory on it and the loopback address are already the defaults |
  | `server` | `base`, `chat`, `document-agent`, `memory` | `metrics: {enabled: true, collect_system: true}` |

  Neither sets a volume, a sign-in gate, retention, a listen address or a
  secret: those are a host path, a decision about who gets in or what is
  deleted, or a credential, and stay yours. Their agents list tools such as
  `HTTP` and `WebFetch`, which stay idle: the switch that enables
  them (`LOOMCYCLE_HTTP_HOST_ALLOWLIST`) exists only
  in the environment, so no preset can set it. [`examples/profiles/`](../../examples/profiles/) has a complete
  configuration for each, and `loomcycle init [--profile server]` writes its
  yaml, which names the preset with `presets:` (below).
- **Bundles** — a preset that *also* defines an agent and its skills **inline**
  (the top-level `skills:` map, [§7](agent-frontmatter.md#7-agent-md-frontmatter-reference)). `document-agent` ships the `doc/manager`
  Document Assistant agent + its four skills — no skills directory, no
  `LOOMCYCLE_SKILLS_ROOT`. A bundle may also ship pure *declarations* rather
  than agents — `system-channels` is one.
- **`knowledge-base`** (opt-in) ships the links agent. `kb/linker` is a
  `code-js` pass that builds and maintains statements between a document's
  passages and the rest of the store, from rules the tenant ontology
  declares. Its layers:
  - the document's class, by the ontology's rules (the runtime's `classify`:
    one class by rule is applied, anything less certain is proposed); with
    `file: {root}`, a classified document also gets a name in its class's
    home;
  - anchors (report);
  - citations from the class grammar;
  - a concept scheme's terms, as `uses_term`, or `defines` in a definitions
    passage;
  - semantic relations judged by the tool-less `kb/verdict`, against
    candidates of `target_types` when given (else of the ontology's `@norm`
    classes, when it marks any) and never a copy or version of
    the document, after headings, contents lines, legends and short
    passages are skipped. A kind the tenant ontology declares itself may be
    proposed, with both quotes verbatim and outside the class's
    `@boilerplate`; `elaborates`, `conflicts_with` and `stricter_than` stay
    in the report. A pass whose verdict calls mostly failed ends `failed`,
    and `time_budget_seconds` (25 minutes) stops it `budget_stopped` with
    its report;
  - with `check_against`, a comparison of each passage with the norms it
    answers to, written as a report document (not a legal opinion), never
    as statements;
  - upkeep of the statements already there: verify, expire, demote, merge,
    re-point or flag, and with `rejudge: true` a second verdict on a
    model-made statement whose text changed. A person's statement is only
    verified or flagged.

  It runs on one document, drains the `documents/ingested` queue (`queue:
  documents`, user scope by default, or tenant scope on a deployment that
  re-declares the channel `scope: tenant` because its documents live there)
  or the `memory/subjects` queue of adopted, merged, re-typed, removed and
  erased subjects (`queue: subjects`, tenant scope), checks one subject's statements, or sweeps a Path subtree least recently verified
  first. A sweep reports the expired statements a purge may delete and deletes
  them only with `purge: true`; a rejected statement is never purged. `write:
  report` (the default) only counts, while `write: propose` takes a scope
  lease and writes. The bundle installs no schedule. It needs
  SQL Memory and a confirmed ontology; the
  semantic layers also need an embedder on the Postgres vector tier and a
  `low` tier. Input, report and limits:
  [`bundles/knowledge-base/README.md`](../../bundles/knowledge-base/README.md).
- **`skybits-sync`** (opt-in) keeps tenant Documents under `/skybits` in
  step with one Skybits account, read through a tenant MCP server named
  `skybits`. `skybits/sync` (`code-js`) lists and diffs the account against a
  manifest in tenant SQL Memory and, in `apply` mode, spawns one
  `skybits/import` (`code-js`) per changed item: DOCX/XLSX export or download,
  extract with heading recovery, OCR for images, speech-to-text for
  recordings, a heading outline from the tool-less `skybits/structure`
  (validated line by line), then File import onto the work key
  `skybits:<id>` with `source.kind: skybits`. Items that cannot become text
  are `SourceStub` documents; removed and trashed items are marked with
  `mark_source`, never deleted; copies are proposed as `duplicate_of`. No
  Skybits write tool is on any agent. It needs
  SQL Memory and tenant `memory_scopes`/
  `sql_scopes` on the two code agents in an overlay, and installs no
  schedule. See [`bundles/skybits-sync/README.md`](../../bundles/skybits-sync/README.md).
