# Cross-references and code index

[All configuration pages](../CONFIGURATION.md)

## 10. Cross-references

- [`loomcycle.example.yaml`](../../loomcycle.example.yaml) — the repo-root reference yaml. All six user_tiers wired, inline comments on every section. Copy-paste and edit.
- [`loomcycle.example.yaml`](../../loomcycle.example.yaml) — the comprehensive example config (aliases-first, every tool/feature exercised). Start here.
- [`loomcycle.local-interactive.example.yaml`](../../loomcycle.local-interactive.example.yaml) — a focused config for driving interactive agents on local (Ollama) models, with the slow-model knobs from §6b wired together.
- [`.env.local.example`](../../.env.local.example) + [`.env.insecure.example`](../../.env.insecure.example) — the two env-file templates (secrets vs. non-secret config; see [§9c](environment-files.md#9c-environment-files--secrets-vs-config-envlocal--envinsecure)). Every operational env var is documented inline in one or the other.
- [`docs/MCP_INTEGRATION.md`](../MCP_INTEGRATION.md) — MCP server configuration (deliberately out of scope for this doc).
- [`docs/ARCHITECTURE.md`](../ARCHITECTURE.md) — broader runtime context, provider driver table, probe semantics.
- [`docs/TOOLS.md`](../TOOLS.md) — tool policy and built-in tool reference (the `tools` / `tools` axis).
- [`docs/DECISION-MODELS.md`](../DECISION-MODELS.md) — decision models: the `kind` tag, the `decision:` block, the request and answer formats.
- [`docs/MEDIA.md`](../MEDIA.md) — generated media: choosing and running the engines of the `media:` block, and their licences.
- [`docs/DOCUMENTS.md`](../DOCUMENTS.md) — the memory search settings (`memory.fulltext`, `memory.reranker`, `memory.unit_generator`) and the per-agent `memory_rerank` / `memory_units`, with the document search pipeline they tune.
- [`docs/POSTGRES.md`](../POSTGRES.md) — storage backend configuration.
- [`docs/PLAN.md`](../PLAN.md) — historical design rationale, including the v0.8.2 `user_tiers` RFC and the precedence design decisions.
- [`examples/observability/`](../../examples/observability/) — three drop-in observability profiles (Grafana+Tempo self-hosted / Honeycomb / Datadog) for sending loomcycle's OTEL traces + Prometheus metrics to your existing stack. Five-minute quickstart per profile.
- [`deploy/observability/`](../../deploy/observability/) — the Grafana dashboards, Prometheus alert rules and Alloy configuration shipped with loomcycle, checked against what `/metrics` emits.
- MCP spec: https://modelcontextprotocol.io (only relevant if you're also wiring MCP servers — see `MCP_INTEGRATION.md` first).

## 11. Code path index

Single jump-list of the resolver, config-merge and frontmatter code that sections 2, 7 and 8 cite by symbol. The symbol name is the stable handle: grep for it. The line numbers were checked against v1.107.0 and move with every commit, so treat them as a starting point.

| What | Symbol | Where (line at v1.107.0) |
|---|---|---|
| Operator yaml top-level keys | `Config` struct | `internal/config/config.go:34` |
| Alias map value type | `ModelRef` struct | `internal/config/config.go:837` |
| User-tier overlay | `UserTier` struct | `internal/config/config.go:1120` |
| Alias expansion | `ExpandModelAlias` | `internal/config/config.go:5948` |
| Pin-path model resolution (calls the alias expansion) | `ResolveAgentDefModel` | `internal/config/config.go:5985` |
| Agent .md discovery + yaml overlay | `discoverAgents` | `internal/config/config.go:6283` |
| Agent .md / yaml merge logic, including the `system_prompt` / `system_prompt_file` clear | `mergeAgentDef` | `internal/config/config.go:6398` |
| `system_prompt` / `system_prompt_file` mutual-exclusion refusal | `resolveSystemPromptFiles` | `internal/config/config.go:6600` |
| Pin XOR Tier validation | `ValidateRoutingMode` | `internal/config/config.go:6932` |
| Frontmatter struct (every accepted field) | `frontmatter` struct | `internal/agents/loader.go:381` |
| Frontmatter parse | `parseAgent` | `internal/agents/loader.go:433` |
| `tools` comma-string / list coercion | `coerceToolsField` | `internal/agents/loader.go:523` |
| Resolver entry | `Resolve` | `internal/resolve/matrix.go:383` |
| Pin path | `resolvePin` | `internal/resolve/matrix.go:534` |
| Tier candidate-list precedence | `candidatesFor` | `internal/resolve/matrix.go:624` |
| Provider-priority intersection | `priorityFor` | `internal/resolve/matrix.go:653` |
| Per-candidate availability check | `isAvailableLocked` | `internal/resolve/matrix.go:710` |
| Excluded-provider marker | `SetExcluded` | `internal/resolve/matrix.go:921` |
| Provider probe sweep (marks keyless providers excluded) | `runResolveProbeOnce` | `cmd/loomcycle/main.go:3981` |
