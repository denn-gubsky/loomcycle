# 9. Validation + verification

[All configuration pages](../CONFIGURATION.md)

## At config-load

Loomcycle validates the yaml at startup. Common errors:

| Error message | What's wrong |
|---|---|
| `agent "X": cannot set both explicit provider/model pin and tier (pick one)` | `tier:` AND `provider:`/`model:` both present on the same agent |
| `agent "X": no model, no tier, and no defaults.model` | Agent has neither and operator has no `defaults.model` fallback. An agent that declares only capability grants gets a longer form of this message, pointing at a bundle missing from `LOOMCYCLE_PRESETS` / `LOOMCYCLE_CONFIG_DIR`. |
| `user_tiers: a "default" entry is required when the user_tiers block is populated (…)` | You set `user_tiers:` but didn't include `default:` |
| `provider_priority[N]: unknown provider "X" (known: […])` | A `provider_priority` entry doesn't match a registered provider. Per overlay: `user_tiers.<name>.provider_priority[N]: unknown provider "X"`; per agent: `agent "X": providers[N]: unknown provider "X"`. |
| `tiers.<tier>[N]: unknown provider "X"` | A tier candidate names an unregistered provider. Per overlay the path is `user_tiers.<name>.tiers.<tier>[N]`; per agent, `agent "X": models.<tier>[N]`. |
| `models.<alias>: unknown provider "X"` | A `models:` alias names an unregistered provider |

Every message is prefixed `config: `. There is no alias-cycle error: an alias expands once, to the literal `model` it names, so aliases cannot chain.

## At runtime — inspect the resolver matrix

`/v1/_resolver` returns the live availability matrix (auth-gated by `LOOMCYCLE_AUTH_TOKEN`):

```sh
curl -s -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  http://localhost:8787/v1/_resolver | jq .
```

Shows: which providers are reachable, which models each lists, which models are stalled, the last probe time. Useful for confirming "is ollama-local actually probing successfully?"

## At runtime — force an immediate re-probe

The resolver re-probes every provider every 15 minutes. If a transient outage (DNS hiccup, brief upstream blip, the VM losing egress for a few seconds) stalls every provider mid-probe, runs can 503 for up to a full interval until the next tick. `POST /v1/_resolve/probe` triggers an immediate, synchronous re-probe so an operator can unstick the matrix without a restart (a restart drops in-flight runs):

```sh
curl -s -X POST -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  http://localhost:8787/v1/_resolve/probe | jq .
```

Returns the **post-probe** matrix in the same shape as `GET /v1/_resolver`. A provider still unreachable after the probe comes back as `reachable: false` with its `last_error` set — that's data, not an error (200). The endpoint only 503s when it can't probe at all: `resolver_unavailable` (degraded startup, no resolver) or `probe_unavailable` (no probe loop wired, e.g. a degraded startup). Also handy for post-deploy / post-config validation before serving traffic.

The same operation is available through every transport that consumes the Connector: gRPC `ResolveProbe`, the MCP meta-tool `resolve_probe`, and the TypeScript client's `client.resolveProbe()`.

## At runtime — reload changed config (`POST /v1/_config/reload`)

Edited a config file and want it live without a restart (which drops in-flight runs)? `POST /v1/_config/reload` **re-assembles** the layered stack the server booted with (presets → `LOOMCYCLE_CONFIG_DIR` → `--config`), re-globbing the `loomcycle.*.yaml` section siblings and re-reading `LOOMCYCLE_CONFIG_DIR` fresh — so a config or section file **added or removed** since boot is picked up too — validates it, and applies the sections it can apply live — reporting the rest.

```sh
# Preview the diff without applying:
curl -s -X POST -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  'http://localhost:8787/v1/_config/reload?dry_run=1' | jq .
# Apply:
curl -s -X POST -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  http://localhost:8787/v1/_config/reload | jq .
# → { "dry_run": false, "applied": ["providers"], "restart_required": [] }
```

- **Validate-before-apply.** A candidate that fails to load or validate (a YAML typo, a bad driver) is rejected whole — `422 config_invalid` with the parse/validation error, and the **running config is left untouched** (the server keeps serving). A reload never crashes a live server.
- **Applied live (this build):** `providers`, `models`, `tiers`, `provider_priority`, `user_tiers`, `agents`, `defaults`, `channels`, `concurrency`, `scheduled_runs`. Two mechanisms back them:
  - *Rebuilt in place* — a changed `providers` / `models` / `tiers` / `provider_priority` rebuilds the provider set + resolver policy; a changed `concurrency` retunes the global semaphore caps + per-user cap + the providers' call caps (`max_concurrent` / `lanes` / `max_models_in_flight`); a changed `scheduled_runs` re-materializes the static schedules into the store (the sweeper picks them up next tick). In-flight runs keep the global slot and the provider they already hold; the new values apply to subsequent admissions, and a changed provider cap to the next model call.
  - *Live off the config holder* — `user_tiers` / `agents` / `defaults` (read at run admission) and `channels` defs/scope/ACL are read through an atomic config pointer, so the reload's one swap makes the next run see them.
- **`restart_required` (with reasons):** `memory` — the embedder is captured by-value in many consumers and changing its model/dimension invalidates every stored vector (use the `/v1/_memory/reembed` migration, then restart); `skills` — three aliased holders plus runtime skill authoring make a live swap unsafe; the **queue timeout** and **scheduler tick/allowlist** knobs, **heartbeat-channel timing**, the **listen address**, and the **store DSN**. Host allowlists are **ENV-only** (`LOOMCYCLE_HTTP_HOST_ALLOWLIST`), so a YAML reload can't change them at all. Also: a static `scheduled_runs` entry **removed** from YAML keeps its store row (add/change reload; remove needs a restart).
- **A reload never loosens how the server authenticates.** Both checks read the config alone — a minted admin operator token in the store never counts, because it can be retired right after the reload (from another replica, say). A candidate that would turn auth off (it declares no principals and sets no `LOOMCYCLE_AUTH_TOKEN` while the running config turns auth on) is refused `422 config_invalid`, and so is one that would drop the last **admin credential in config** (no `substrate:admin` principal that can log in and no `LOOMCYCLE_AUTH_TOKEN`, while the running config has one). To drop the admin principal of a deployment that will rest on minted admin tokens, restart, or set `LOOMCYCLE_AUTH_TOKEN` in the new config. A candidate with a hand-set secret under 32 characters is refused too when the server listens beyond loopback, as at boot (unless `LOOMCYCLE_ALLOW_SHORT_SECRETS=1`). A dry run reports the same refusals.
- Admin-token-gated. The response's `applied` / `restart_required` are the top-level config sections that changed since the last successful reload (or boot).

Every run's SSE stream includes an early event carrying the resolved pair. Smoke run:

```sh
curl -N -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"agent":"<your-agent>","user_tier":"free","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hello"}]}]}' \
  http://localhost:8787/v1/runs
```

The first `event: started` (or `event: resolved`) frame carries `provider=...` and `model=...`. Confirms your config picked what you expected.

The model is also persisted at run start, so `GET /v1/users/{user_id}/agents` shows it during the run, not just at completion.

## `GET /v1/config`

The out-of-band twin of the in-band `Context op=capabilities`: what this instance is and what it can do, without starting a run. Both share one probe (`internal/capabilities`), so they cannot report different answers to the same question.

```sh
curl -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" http://localhost:8787/v1/config
```

It returns the build identity, the feature matrix, the **live** provider/model cascade flattened and deduplicated across plans (`active` = at least one tier would route there now; `selected` = it is what actually runs), and the search-provider cascade.

Three disclosure levels, named in the response as `view` so a consumer can tell "this deployment has none" from "you weren't shown them":

| | `public` | `authenticated` | `admin` |
|---|---|---|---|
| version, features, providers, models, search | ✅ | ✅ | ✅ |
| commit, build_time, `url`, `limits`, `user_tiers` | — | ✅ | ✅ |
| `features.storage` (backend kind) | — | — | ✅ |

**Publishing it.** Set `LOOMCYCLE_PUBLIC_CONFIG=1` to allow a **bearer-less** read, which returns the `public` view — intended for a hosted instance whose landing page shows which providers and models are live. Default OFF, so upgrading never makes a deployment's inventory world-readable without asking. A presented-but-**invalid** bearer still `401`s: a bad credential is an error, not a request for less detail.

The public view never carries a provider error string, a plan name, a request ceiling, the storage backend, or any URL. Its `features` are reduced to plain booleans by reading only each capability's `available` field — a whitelist by **shape**, so a field added to the capability probe later cannot reach a public reader without someone choosing to expose it.

Notes: `active`/`selected` come from the resolver's in-memory snapshot, so a read costs no upstream probe. Under `LOOMCYCLE_OPERATOR_KEY_RESTRICTION` a non-admin (and a public) caller sees only providers it could key itself, exactly as on `/v1/_routing`. `/v1/_routing` remains the per-caller operator view, with `last_error` and the full per-tier cascade.

---
