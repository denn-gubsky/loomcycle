# Model routing

[All configuration pages](../CONFIGURATION.md)

## 0. Why this doc exists

Loomcycle's resolver runs **four nested decision layers** to pick the `(provider, model)` for any given agent run:

```
            ┌───────────────────────────────────────────┐
            │  4. Explicit pin on the agent             │  (highest)
            │     agent.provider + agent.model          │
            └─────────────────┬─────────────────────────┘
                              │ falls through if no pin
            ┌─────────────────▼─────────────────────────┐
            │  3. Per-agent override                    │
            │     agent.providers / agent.models[tier]  │
            └─────────────────┬─────────────────────────┘
                              │ falls through if no override
            ┌─────────────────▼─────────────────────────┐
            │  2. user_tier overlay                     │
            │     user_tiers.<tier>.provider_priority   │
            │     user_tiers.<tier>.tiers[agent.tier]   │
            └─────────────────┬─────────────────────────┘
                              │ falls through if user_tier
                              │ not set or has no tiers map
            ┌─────────────────▼─────────────────────────┐
            │  1. Library defaults                      │  (lowest)
            │     provider_priority / tiers             │
            └───────────────────────────────────────────┘
```

The doc's job is to make you confident about **which layer to touch when**. Most operators only need layer 1 (library defaults) and stop there. As your deployment grows — multi-tenant, multi-plan, mixed-provider — you climb the layers.

**One sentence**: configure routing top-down for the common case (library defaults), then push specific exceptions UP the precedence stack (user_tier overlay for plan-tier policy, per-agent override for "this agent is special," explicit pin for unambiguous "exactly this model").

The doc presents this as **four cookbook patterns**. Find the pattern matching your setup, copy the yaml, adjust to your providers.

---

## 1. The four resolution axes (overview)

| Axis | Yaml field | Purpose | When you touch it |
|---|---|---|---|
| **Library `provider_priority`** | top-level `provider_priority:` | The walk order across providers when nothing else overrides | Always — every config sets this |
| **Library `tiers`** | top-level `tiers:` | Per-task-tier (`low`/`middle`/`high`) ordered candidate lists | Always — every agent that uses `tier:` reads this |
| **`models:` alias map** | top-level `models:` | Aliases like `sonnet → {anthropic, claude-sonnet-5-5}`. Reference by name in tier candidate lists (`- sonnet`), per-agent pins (`model: sonnet`), and per-agent `models[tier]` — define the model once, single-source the id | The recommended way to name models — always; raw `{provider, model}` pairs still work but repeat the id |
| **`user_tiers:` overlay** | top-level `user_tiers:` | Per-user-class policy (free/low/medium/high). Restricts which providers + models a user's runs may touch | When your app has multiple plan tiers OR multi-tenant cost/privacy boundaries |
| **Per-agent `providers:`** | agent .md `providers:` | Replaces the priority order for THIS agent only | When one agent must skip certain providers (privacy, capability) |
| **Per-agent `models[tier]:`** | agent .md `models:` | Replaces the tier candidate list for THIS agent | When one agent needs specific models in its tier slot |
| **Explicit pin** | agent .md `provider:` + `model:` | Hard-pin to exactly one `(provider, model)` | When the agent has a sensitive-paths reason to never fall through |

The resolver walks **top-down** through this table on every request. The first axis that has something to say wins. See § 2 for the exact decision tree.

---

## 2. Resolution precedence — decision tree

The resolver is `Resolve` in `internal/resolve/matrix.go` (`Resolve(req AgentRequest) (Decision, error)`). The precedence is:

```
Given:  AgentRequest{ Name, Tier, PinProvider, PinModel, Providers, Models, UserTier }

   1. PinProvider AND PinModel both set?
      → resolvePin()
        - Looks up the matrix to confirm (provider, model) is reachable.
        - Returns Decision{provider, model} or ErrPinUnavailable.

   2. Only ONE of (PinProvider, PinModel) set?
      → ErrInvalidArgument (half-pin is config error, caught at load too)

   3. Tier required from here on. If Tier == "":
      → ErrInvalidArgument

   4. Build the candidate list (candidatesFor):
      a. agent.Models[tier] set?  use it. (per-agent override; full replacement)
      b. user_tier.Tiers[tier] set?  use it. (overlay)
      c. library tiers[tier] set?  use it.
      d. otherwise →                ErrTierUnavailable

   5. Build the provider walk order (priorityFor):
      a. agent.Providers AND user_tier.ProviderPriority both set?
         → intersection in agent-order
         → empty intersection → ErrTierAgentNotAvailable  (policy refusal)
      b. only agent.Providers set?               → agent.Providers
      c. only user_tier.ProviderPriority set?    → user_tier order
      d. neither set?                            → library provider_priority

   6. Walk the provider order; for each provider, take its candidates in
      list order, skipping any pair whose:
      - provider is excluded (no API key) OR
      - provider is unreachable (probe failed) OR
      - model is stalled (recent driver error) OR
      - model is rate-limited (until the limit window passes) OR
      - model is not listed by the provider's /v1/models (or equivalent)

   7. First survivor →  Decision{provider, model, effort, ...}
      No survivor    →  ErrTierUnavailable
```

Two error classes worth remembering, because they have different operator semantics:

| Error | When | Caller should |
|---|---|---|
| `ErrTierUnavailable` | Matrix-side problem — every candidate stalled / unreachable | Retry with backoff; surface as 503 |
| `ErrTierAgentNotAvailable` | **Policy-side** — agent's `providers:` and user_tier's `provider_priority` have no overlap, or none of the tier's candidates names a provider the user_tier grants | NOT retry — return 403/"upgrade your plan"; the user genuinely doesn't have access |

This distinction matters because a transient outage and "your plan doesn't allow this agent" are operationally different. Loomcycle separates them at the resolver layer so the app server can map them to different HTTP responses.

### Mutual exclusion at config-load

`ValidateRoutingMode` in `internal/config/config.go` enforces **pin XOR tier**. Config-load calls it for every agent:

```go
func ValidateRoutingMode(provider, model, tier string) error {
	if (provider != "" || model != "") && tier != "" {
		return errors.New("cannot set both explicit provider/model pin and tier (pick one)")
	}
	return nil
}
```

If you set both `tier: middle` AND `model: claude-sonnet-5-5` in an agent's frontmatter, loomcycle refuses to start (`agent "<name>": cannot set both explicit provider/model pin and tier (pick one)`). Pick one path.

---

## 3. Pattern 1 — Single provider, model tiers + model aliases

**Setup:** You have one provider (Anthropic). You want agents to declare `tier: low/middle/high` and pick the matching Anthropic model automatically. You also want short aliases (`sonnet`) so agents can pin a specific model without typing the full ID.

```yaml
# loomcycle.yaml — single-provider, tier-driven

# Aliases FIRST — name every model once; reference it by name everywhere
# (tier candidates, agent pins). Editing one right-hand side re-points
# every agent/tier that uses the alias.
models:
  haiku:  { provider: anthropic, model: claude-haiku-5-5 }
  sonnet: { provider: anthropic, model: claude-sonnet-5-5 }
  opus:   { provider: anthropic, model: claude-opus-5-5 }

provider_priority:
  - anthropic

# Tier candidates are bare ALIASES (v0.35.0+) — `- haiku` is the same as
# `- { provider: anthropic, model: claude-haiku-5-5 }`, single-sourced from
# the models: map above. A raw {provider, model} pair still works too.
tiers:
  low:    [haiku]
  middle: [sonnet]
  high:   [opus]

# Default for agents without tier or explicit pin (rare; back-compat path).
# NOT alias-expanded — pin a concrete provider+model (an alias name here is
# sent to the provider verbatim, not resolved).
defaults:
  provider: anthropic
  model:    claude-sonnet-5-5

concurrency:
  max_concurrent_runs: 8
  max_queue_depth: 32
```

### Agent .md examples in this pattern

**Tier-driven** — let the resolver pick the model:

```markdown
---
name: ats-filter
description: Score CV bullets against a job posting; return JSON.
tier: low
tools: [Read]
---
You are an ATS filter...
```

→ resolves to `(anthropic, claude-haiku-5-5)` via `tiers.low`.

**Alias pin** — agent specifically wants sonnet:

```markdown
---
name: cv-rewriter
description: Rewrites CV text in the user's voice.
model: sonnet
tools: [Read]
---
You rewrite text while preserving voice...
```

→ resolves to `(anthropic, claude-sonnet-5-5)` via the `models:` alias.

**Full pin** — bypass aliases entirely:

```markdown
---
name: cv-rewriter
provider: anthropic
model: claude-sonnet-5-5
tools: [Read]
---
```

Same effective result. Use whichever reads more naturally to your team.

### Why this pattern

Operators who only use Anthropic still benefit from the tier abstraction: when Anthropic ships a new model family (haiku-5, sonnet-5), you change ONE place (the `tiers:` block) and every tier-driven agent picks up the new model. Aliases give you the same benefit for explicitly-pinned agents.

---

## 4. Pattern 2 — Multiple providers, model tiers + model names

**Setup:** Anthropic + DeepSeek + Gemini. You want a cost-floor cascade: try DeepSeek first (cheapest), fall through to Gemini, fall through to Anthropic. Some agents (privacy-sensitive ones) override that order.

```yaml
# loomcycle.yaml — multi-provider, cost-floor-first

provider_priority:
  - deepseek          # cost floor
  - gemini            # cheap quality alternative
  - anthropic         # last-resort fallback

tiers:
  low:
    - { provider: deepseek,  model: deepseek-flash }      # cost floor
    - { provider: gemini,    model: gemini-2.5-flash-lite }
    - { provider: anthropic, model: claude-haiku-5-5 }    # baseline
  middle:
    - { provider: deepseek,  model: deepseek-v4-pro }
    - { provider: gemini,    model: gemini-2.5-pro }
    - { provider: anthropic, model: claude-sonnet-5-5 }
  high:
    # Premium-privacy: anthropic only at high tier.
    - { provider: anthropic, model: claude-sonnet-5-5 }
    - { provider: anthropic, model: claude-opus-5-5 }

models:
  haiku:  { provider: anthropic, model: claude-haiku-5-5 }
  sonnet: { provider: anthropic, model: claude-sonnet-5-5 }
  opus:   { provider: anthropic, model: claude-opus-5-5 }

defaults:
  provider: anthropic
  model:    claude-sonnet-5-5
```

### Cascade behaviour

A `tier: low` agent resolves to `deepseek-flash` first. What happens when DeepSeek then returns a retryable error (429, 5xx, a network timeout, a stream-idle deadline) depends on `fallback_on_error`, which is a `user_tiers` setting (§5) and is **off unless you set it**. The yaml above has no `user_tiers:` block, so as written there is no mid-run fallback: the error surfaces to the caller. The candidate order still matters when a run starts — a provider the availability probe has marked unreachable, or one with no API key, is skipped and the run begins on the next candidate.

To get the mid-run cascade, add an overlay that turns it on:

```yaml
user_tiers:
  default:
    fallback_on_error: true
```

With that set, the resolver marks the failed `(provider, model)` pair stalled and re-picks from the same candidate list, this time selecting the next provider (`gemini`). This continues until a candidate succeeds, the candidates run out, or the run has switched providers `max_fallback_attempts` times (default 3); the run then fails with the original provider error.

### Agent .md: per-agent `providers:` override

For one agent that must skip DeepSeek (e.g., a CV-handling agent where you don't want CV text leaving the Anthropic boundary):

```markdown
---
name: cv-adapter
description: Adapts a CV to a target job posting.
tier: middle
providers: [anthropic]         # ← full replacement of provider_priority
tools: [Read]
---
```

The resolver now walks `[anthropic]` only, so this agent always resolves to `claude-sonnet-5-5` (the only middle-tier anthropic candidate). It never touches DeepSeek or Gemini.

### Agent .md: per-agent `models[tier]:` override

If you want full control over the candidate list (e.g., an analytical agent that benefits from opus, not sonnet):

```markdown
---
name: research-analyst
description: Deep analytical reasoning for the high-tier slot.
tier: high
models:
  high:
    - { provider: anthropic, model: claude-opus-5-5 }
    - { provider: anthropic, model: claude-sonnet-5-5 }   # fallback
tools: [Read, WebFetch]
---
```

The library `tiers.high` is ignored for this agent; the resolver walks the agent-declared list instead.

### Per-agent `routing:` — skip a busy provider

The cascade takes the first *available* candidate, however busy its provider is. With a capped local model (`providers.<id>.max_concurrent`), a run can then wait minutes for a slot while a cloud candidate further down the tier sits idle. `routing.queue_aware` lets an agent go past it:

```yaml
agents:
  triage:
    tier: middle
    routing:
      queue_aware: true
      switch_after_ms: 20000   # default 20000
```

When a run of this agent starts (a new run, a session continuation, a sub-agent), each available candidate's estimated wait is checked in cascade order, and one over `switch_after_ms` is passed over for the next. If every available candidate is over, the one with the shortest wait wins. The estimate is the provider's chat lane: nothing while a slot is free; otherwise the calls queued ahead that could take a freed slot (not those held back by their own model's `model_caps`), shared over the lane's slots, times the model's median call time (measured by `timeout_scaling`, which is on by default) — or, for a model at its own `model_caps` cap, the calls queued for that model shared over its cap, slots free or not — plus one call when `max_models_in_flight` is reached without this model. A model with no measured call yet counts as no wait, so it is never passed over on a guess. A pass-over is logged (`queue-aware routing: agent "triage" runs on …, passing over …`).

- After the start, a run moves at most once more, and only when it has lost its place: at a call boundary after its first turn, if it holds no slot of its provider's chat lane (its `affinity_hold_ms` reservation was preempted by `quantum_calls` or expired, or the lane keeps none) and its next call there would wait past `switch_after_ms`, the cascade is resolved again as at a run start, and the run moves if that picks another candidate. A run that still holds its slot never moves — the slot is its warm prompt cache. The move is a provider switch like a fallback: an `EventProviderFallback` with reason `queue_wait`, the reasoning trace stripped from history, and the prompt cache lost on the new provider. It does not happen under `fallback.pin_after_success` once a turn has succeeded, nor to a provider without vision for a run that carries an image (an `EventFallbackSuppressed` instead).
- A resume or a compaction summary resolves the run where it is, and a retune of the model or tier is adopted at the next operator turn as usual; a retuned routing block (below) governs the move above from the next call boundary.
- Tier-routed agents only. Setting it on an agent with a provider/model pin is refused (config load and AgentDef create/fork), and a fork that pins a model drops the block.
- It is part of the agent's content hash, like `sampling`. It is set in yaml or through AgentDef create/fork; agent `.md` frontmatter does not carry it.
- Estimates are per replica, like the lanes they read.

**Per run.** A run may set its own block, on every run-start surface: `routing` on `POST /v1/runs`, `POST /v1/sessions/{id}/messages`, each `POST /v1/runs:batch` child and a configured run's draft; the `routing` argument of the MCP `spawn_run` / `spawn_runs` tools; `RunRequest.routing` / `ContinueRequest.routing` (a `RunRouting` message) over gRPC; `routing` in the TypeScript and Python clients. It works on an agent with no block of its own:

```json
{"agent": "triage", "prompt": "…", "routing": {"queue_aware": true, "switch_after_ms": 15000}}
```

- It replaces the agent's block whole, like `tool_choice`: fields it leaves out take their defaults, not the agent's values. `"routing": {}` turns queue-aware routing off for that run.
- It chooses only among the candidates the definition declares, so it reaches nothing the agent could not. `queue_aware: true` on an agent pinned to a provider or model — or on a run that pins one itself with `model` (or `provider` on an agent without a tier) — is refused with 400 (gRPC `INVALID_ARGUMENT`, an MCP tool error) naming `routing.queue_aware`. A negative `switch_after_ms` is refused the same way.
- It is a per-run override like the others: an agent with `allow_overrides: false`, or a token whose `overrides` policy does not list `routing`, refuses it (403 `override_not_allowed`). The run's spec records it as `queue_routing`, and `GET /v1/runs/{id}/effective-config` reports it under `routing` with source `run`.
- Untrusted trigger surfaces (webhooks, A2A, schedules) cannot set it, as they cannot set the model.
- **A sub-agent of the same definition inherits it**, as it inherits a per-run model, and records it; a child of another definition runs on its own. A child's provider and model are resolved after inheritance, so whatever it inherits — a model, a tier, a routing block — is what it runs on.
- **It can be retuned while the run is going**: `routing` on `POST /v1/runs/{id}/retune` (and in `overrides` on `POST /v1/runs/{id}/input`), `RetuneRunRequest.routing` / `RunInputRequest.routing` over gRPC, the MCP `retune_run` tool, and `retuneRun` / `retune_run` in the TypeScript and Python clients. It replaces the run's block whole (`{}` turns it off), is validated as at start, and is read at the run's next call boundary — it decides whether the run moves after losing its lane slot. The start is not decided again.

### Why this pattern

This is the most common production setup for operators with multiple provider keys. The library `provider_priority` does the cost-cascade work; per-agent overrides handle the exceptions (privacy, capability, cost-cap-on-sensitive-paths).

---

## 5. Pattern 3 — Single provider, multiple user tiers

**Setup:** Only Anthropic, but per-plan model gating: free users get haiku, medium gets sonnet, high gets opus. The agent's `tier:` field stays the same; what changes is **which user's run is asking**, conveyed via the `user_tier` field on the run request.

```yaml
# loomcycle.yaml — single-provider, multi-user-tier

provider_priority:
  - anthropic

tiers:
  low:
    - { provider: anthropic, model: claude-haiku-5-5 }
  middle:
    - { provider: anthropic, model: claude-sonnet-5-5 }
  high:
    - { provider: anthropic, model: claude-opus-5-5 }

models:
  haiku:  { provider: anthropic, model: claude-haiku-5-5 }
  sonnet: { provider: anthropic, model: claude-sonnet-5-5 }
  opus:   { provider: anthropic, model: claude-opus-5-5 }

# v0.8.2+: per-user-class policy overlays.
user_tiers:
  default:
    # Inherits library tiers. Used when a caller omits user_tier.
    provider_priority: [anthropic]
    fallback_on_error: true

  free:
    # Free users get haiku only — regardless of agent's tier:.
    provider_priority: [anthropic]
    fallback_on_error: true
    tiers:
      low:    [{ provider: anthropic, model: claude-haiku-5-5 }]
      middle: [{ provider: anthropic, model: claude-haiku-5-5 }]   # locked down
      high:   [{ provider: anthropic, model: claude-haiku-5-5 }]   # locked down

  medium:
    # Medium users get haiku + sonnet (no opus).
    provider_priority: [anthropic]
    fallback_on_error: true
    tiers:
      low:    [{ provider: anthropic, model: claude-haiku-5-5 }]
      middle: [{ provider: anthropic, model: claude-sonnet-5-5 }]
      high:   [{ provider: anthropic, model: claude-sonnet-5-5 }]   # cap at sonnet

  high:
    # High users get the full menu.
    provider_priority: [anthropic]
    fallback_on_error: true
    tiers:
      low:    [{ provider: anthropic, model: claude-haiku-5-5 }]
      middle: [{ provider: anthropic, model: claude-sonnet-5-5 }]
      high:   [{ provider: anthropic, model: claude-opus-5-5 }]

defaults:
  provider: anthropic
  model:    claude-sonnet-5-5
```

### How the caller picks a user_tier

The app server includes a `user_tier` field on the run request:

```http
POST /v1/runs
{
  "agent": "my-tier-middle-agent",
  "user_id": "u_42",
  "user_tier": "free",          ← caller-supplied; loomcycle reads it
  "segments": [...]
}
```

Loomcycle looks up `user_tiers.free` in the operator yaml, applies the overlay, and resolves. With the yaml above, a `tier: middle` agent run on `user_tier: free` resolves to `claude-haiku-5-5`. The same agent on `user_tier: high` resolves to `claude-opus-5-5`. The agent .md file doesn't change; the user's plan controls the model.

### Required: the `default` user_tier

If you set `user_tiers:` at all, you must include a `default:` entry — config-load fails without it. It's the overlay used when the caller omits `user_tier` from the run request (e.g., legacy callers).

An unrecognized name (`"premium"` when you only defined `"high"`) does **not** fall back to `default`: `POST /v1/runs` refuses it with `400 unknown user_tier "premium"`.

### `fallback_on_error`

Per overlay. When `true`, a retryable provider error (429, 5xx, a network timeout, a stream-idle deadline) triggers fallback to the next candidate. When `false`, the error surfaces directly to the caller.

**The default is `false`.** The loader applies no default, on `default` or on any other overlay, so an overlay that omits the key has no mid-run fallback — and neither does a config with no `user_tiers:` block at all (the §3 and §4 examples as written). Write `fallback_on_error: true` on every overlay that should cascade.

Leave it off on the free tier if you want a strict no-cascade behaviour (the operator doesn't want a free-tier user accidentally falling into a more expensive provider during an outage). Set to `true` everywhere else for resilience.

### Why this pattern

The simplest "SaaS with plan tiers" shape: one provider, but the cost/capability boundary lives in the user_tier overlay rather than in agent .md frontmatter. Adding a new agent: just give it a `tier:` and you don't have to touch each plan's gating — the overlay already handles it.

---

## 6. Pattern 4 — Multiple providers + multiple user tiers (production-grade)

**Setup:** All the providers, all the plan tiers, with a privacy boundary on the top tier. This is what real production loomcycle deployments look like.

```yaml
# loomcycle.yaml — multi-provider, multi-user-tier

provider_priority:
  - ollama-local    # local first when available (denn-desktop.local)
  - ollama          # Ollama Cloud (subscription billing — counts as cost floor)
  - gemini
  - deepseek
  - anthropic
  - openai

# Library tiers — the "default user_tier" backstop.
tiers:
  low:
    - { provider: ollama-local, model: glm-4.7-flash:q4_K_M }
    - { provider: ollama,       model: glm-4.7 }
    - { provider: deepseek,     model: deepseek-flash }
    - { provider: gemini,       model: gemini-2.5-flash-lite }
    - { provider: anthropic,    model: claude-haiku-5-5 }
  middle:
    - { provider: ollama,       model: deepseek-v4-pro }   # cloud-ollama subscription path
    - { provider: deepseek,     model: deepseek-v4-pro }   # per-token fallback
    - { provider: gemini,       model: gemini-2.5-pro }
    - { provider: anthropic,    model: claude-sonnet-5-5 }
  high:
    # Premium-privacy: anthropic only at library high.
    - { provider: anthropic,    model: claude-sonnet-5-5 }

models:
  haiku:  { provider: anthropic, model: claude-haiku-5-5 }
  sonnet: { provider: anthropic, model: claude-sonnet-5-5 }
  opus:   { provider: anthropic, model: claude-opus-5-5 }

user_tiers:
  default:
    # Inherits library priority + tiers. Local-first cascade.
    provider_priority: [ollama-local, ollama, gemini, deepseek, anthropic, openai]
    fallback_on_error: true

  free:
    # Cost cap: subscription-billing only. NO per-token providers.
    # Ollama-local + Ollama Cloud (subscription) + Gemini cloud.
    provider_priority: [ollama-local, ollama, gemini]
    fallback_on_error: true
    tiers:
      low:
        - { provider: ollama-local, model: glm-4.7-flash:q4_K_M }
        - { provider: ollama,       model: glm-4.7 }
        - { provider: gemini,       model: gemini-2.5-flash-lite }
      middle:
        - { provider: ollama,       model: deepseek-v4-pro }
        - { provider: gemini,       model: gemini-2.5-pro }
      high:
        # Defined for safety; free-tier high-tier agents should be
        # blocked at the app's route layer, not just here.
        - { provider: ollama,       model: deepseek-v4-pro }
        - { provider: gemini,       model: gemini-2.5-pro }

  low:
    # Cheapest paid tier. Local floor → cloud subscription → per-token → anthropic.
    provider_priority: [ollama-local, ollama, deepseek, gemini, anthropic]
    fallback_on_error: true
    tiers:
      low:
        - { provider: ollama-local, model: glm-4.7-flash:q4_K_M }
        - { provider: ollama,       model: glm-4.7 }
        - { provider: deepseek,     model: deepseek-flash }
        - { provider: gemini,       model: gemini-2.5-flash-lite }
        - { provider: anthropic,    model: claude-haiku-5-5 }
      middle:
        - { provider: ollama,       model: deepseek-v4-pro }
        - { provider: deepseek,     model: deepseek-v4-pro }
        - { provider: gemini,       model: gemini-2.5-pro }
        - { provider: anthropic,    model: claude-sonnet-5-5 }
      high:
        - { provider: ollama,       model: deepseek-v4-pro }
        - { provider: deepseek,     model: deepseek-v4-pro }
        - { provider: anthropic,    model: claude-sonnet-5-5 }

  medium:
    # Same cost-floor pattern as low, plus anthropic-premium for high-tier agents.
    provider_priority: [ollama-local, ollama, deepseek, gemini, anthropic, openai]
    fallback_on_error: true
    tiers:
      low:
        - { provider: ollama-local, model: glm-4.7-flash:q4_K_M }
        - { provider: ollama,       model: glm-4.7 }
        - { provider: deepseek,     model: deepseek-flash }
        - { provider: gemini,       model: gemini-2.5-flash-lite }
        - { provider: anthropic,    model: claude-haiku-5-5 }
      middle:
        - { provider: ollama,       model: deepseek-v4-pro }
        - { provider: deepseek,     model: deepseek-v4-pro }
        - { provider: gemini,       model: gemini-2.5-pro }
        - { provider: anthropic,    model: claude-sonnet-5-5 }
      high:
        # Medium tier IS allowed anthropic-premium for the high slot.
        - { provider: anthropic,    model: claude-sonnet-5-5 }
        - { provider: anthropic,    model: claude-opus-5-5 }

  high:
    # PREMIUM-PRIVACY. NO third-party LLMs touch user data, EVER.
    # provider_priority alone enforces this — no ollama / gemini /
    # deepseek anywhere. Falls back from anthropic → openai (if key)
    # → hard fail. Never escapes the anthropic/openai boundary.
    provider_priority: [anthropic, openai]
    fallback_on_error: true
    # No tiers: override — library tiers are filtered to anthropic+openai
    # by the provider_priority intersection. With library high tier =
    # [sonnet], high user_tier traffic gets sonnet.

defaults:
  provider: gemini
  model:    gemini-2.5-flash
```

### Routing table for this yaml

| `agent.tier` | `user_tier=free` | `user_tier=low` | `user_tier=medium` | `user_tier=high` |
|---|---|---|---|---|
| `low` | `ollama-local/glm-4.7-flash` | same | same | `anthropic/sonnet` (library high) |
| `middle` | `ollama/deepseek-v4-pro` | `ollama/deepseek-v4-pro` | `ollama/deepseek-v4-pro` | `anthropic/sonnet` |
| `high` | `ollama/deepseek-v4-pro` | `ollama/deepseek-v4-pro` | `anthropic/sonnet` | `anthropic/sonnet` |

(First-pick on a healthy resolver matrix. Stalled candidates fall through to the next entry in the list.)

### Privacy boundary on user_tier=high

The `high` user_tier deliberately omits `tiers:` so the library tiers are inherited — BUT `provider_priority: [anthropic, openai]` filters them. Any candidate whose provider isn't in `[anthropic, openai]` is skipped at resolve time. So a library `tiers.low` that lists `ollama-local/glm` first will, for `user_tier=high`, walk past it and land on `anthropic/haiku`.

This is the **strict privacy boundary**: no matter what library tiers say, a high-tier user's run never touches a third-party cloud. If both anthropic and openai are down, the user gets a hard 503 — never a silent fallback to deepseek.

### Per-agent overrides intersect with user_tier

An agent with `providers: [anthropic]` on a request with `user_tier=free` (whose `provider_priority` is `[ollama-local, ollama, gemini]`) produces an **empty intersection** → `ErrTierAgentNotAvailable`. The app server sees this as "this user's plan doesn't cover this agent — upgrade required." The same agent on `user_tier=high` resolves cleanly.

This is the load-bearing security property: the resolver enforces "the agent can use anthropic" AND "the user is allowed to use anthropic" at the same gate.

### Why this pattern

It's what real production deployments look like. The library is the backstop; user_tiers carve out specific cost/privacy/capability boundaries; per-agent overrides handle the exceptions. Most agents stay tier-driven and inherit from this matrix.

## 8. Conflict resolution — what wins when

Single reference table:

| Conflict | Winner | Where enforced |
|---|---|---|
| `tier:` AND (`provider:` / `model:`) both set | **Config-load fails** (an AgentDef create / fork is refused the same way) | `ValidateRoutingMode` in `internal/config/config.go` |
| `tools:` AND the old `allowed_tools:` both set | `tools:` is read; `allowed_tools:` is an unknown key and is ignored, with or without `tools:` | the `frontmatter` struct in `internal/agents/loader.go` (it has no such field) |
| Body AND `system_prompt_file:` both set | **Config-load fails** when one definition ends up with both. A YAML overlay that sets either one clears the other first, so an overlay never trips this | `resolveSystemPromptFiles` (the refusal) and `mergeAgentDef` (the clear) in `internal/config/config.go` |
| Agent `providers:` AND user_tier `provider_priority` both set | **Intersection** (agent-order); empty → `ErrTierAgentNotAvailable` | `priorityFor` in `internal/resolve/matrix.go` (`Resolve` returns the error) |
| Agent `models[tier]:` set | Replaces library `tiers[tier]` AND user_tier `tiers[tier]` for this agent | `candidatesFor` in `internal/resolve/matrix.go` |
| user_tier `tiers[tier]:` set (no agent override) | Replaces library `tiers[tier]` | `candidatesFor` in `internal/resolve/matrix.go` |
| Discovered .md field AND operator-yaml `agents:` overlay both set | YAML non-zero wins; nil slice keeps .md value | `mergeAgentDef` in `internal/config/config.go` |
| `model: sonnet` (alias) AND `models:` map has `sonnet` | Alias expands to `{provider, model}` from the map | `ExpandModelAlias` in `internal/config/config.go` |
| `model: claude-sonnet-5-5` (literal, no alias) | Used as-is as the model ID | `ExpandModelAlias` in `internal/config/config.go` (a non-alias passes through) |
| Probe says provider unreachable | Resolver skips all that provider's candidates | `isAvailableLocked` in `internal/resolve/matrix.go` |
| Provider has no API key set | Marked excluded, treated like unreachable | `runResolveProbeOnce` in `cmd/loomcycle/main.go` calls `SetExcluded` in `internal/resolve/matrix.go` |

---
