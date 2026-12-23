# Vector / semantic search (v0.9.0)

[Tools and tool policy](../TOOLS.md)

The `search` op turns Memory into a retrieval substrate: agents `set` a row with `embed: true` and `embed_text: "..."`, then later `search` for rows by **semantic similarity** to a query. Exact-key lookup (`get`, `list`) is for state retrieval; semantic search is for "what have I learned that's *close to* this?"

```jsonc
// embedding-on-set
{
  "op": "set", "scope": "agent", "key": "rec1",
  "value": { "name": "Alice", "skills": ["Go", "Rust"] },
  "embed": true, "embed_text": "Alice is a Go and Rust developer"
}
// → { "ok": true, "embedded": true }

// search
{
  "op": "search", "scope": "agent",
  "query": "systems programmer",
  "top_k": 5
}
// → { "entries": [
//       { "key": "rec1", "value": {...}, "score": 0.91,
//         "embedded_with": {"provider": "openai", "model": "text-embedding-3-large"},
//         "expires_at": null }, ... ],
//     "query_embedding_dim": 3072, "truncated": false }
```

**Score** is cosine similarity in `[0, 1]` (higher = closer). Backends convert from their native distance function before returning.

**top_k** defaults to 10 and is hard-capped at 50 (RFC §6). Use the `prefix` field to scope `search` to a key-prefix the same way `list` does.

**`embedded_with`** carries the `(provider, model)` of the row's stored embedding so callers can spot rows under an older embedder before running a reembed migration.

## Configuration

Two pieces of operator config gate vector ops:

1. **Backend** — Postgres with the `pgvector` extension is the only supported backend in v0.9.0. SQLite refuses with `vector_unsupported` (sqlite-vec ships in v0.9.1). Set `LOOMCYCLE_PGVECTOR_ENABLED=1` to opt in; loomcycle probes `pg_extension` at boot and refuses to start when the extension isn't installed.
2. **Embedder** — exactly one embedder per loomcycle instance, declared in yaml:

   ```yaml
   memory:
     embedder:
       provider: openai     # a provider id: openai | gemini | anthropic (Voyage proxy) | ollama-local | ollama, or any declared provider whose driver has an embedder
       model: text-embedding-3-large
       api: ""              # optional; the embedder protocol, needed only for bedrock (below)
       base_url: ""         # optional; self-hosted / alternative endpoint
       api_key_env: ""      # optional; env-var NAME holding the credential
       dimensions: 0        # optional; 0 = the model's native vector width
       timeout_ms: 30000    # optional; one embedder call's timeout (default 30000)
       batch_size: 100      # optional; texts per embedder call (default 100)
   ```

When `memory.embedder:` is unset, the `search` op and `embed: true` on `set` refuse with `embedder_not_configured`. The k/v ops are unaffected — operators not wanting semantic search don't have to configure anything.

**Which embedder serves the provider.** In order: `api:` when set; the provider id when an embedder is registered under it (`openai`, `gemini`, `ollama`, `ollama-local`, and `anthropic`, which is Voyage); then the provider's driver, so a provider declared under its own id (`my-gateway: { driver: openai, base_url: … }`) embeds with the `openai` embedder at its own endpoint, with its own key. A custom id with `driver: anthropic` has no embedder (Anthropic has no embeddings API; Voyage is reachable only as `anthropic`), and a provider with an `auth:` block needs `api: bedrock`.

**Queries and stored text.** Some models embed a search query differently from the text it is matched against (Cohere's `search_query` and `search_document`). loomcycle embeds what it stores as documents (Memory `set` with `embed`, Document chunks, past chats, traces, backfill and re-embed, SQL Memory `$embed`) and what it searches with as queries (Memory `search` and `recall`, Document `search`, graph seeds and verbatim answers, `Recall`, History search by query, the help index). Today only the Bedrock embedder distinguishes the two; for every other embedder both are the same call. `loomcycle memory-calibrate` measures a query against stored text, the comparison the consolidation merge pass makes.

**Anthropic embedder note:** v0.9.0 ships an Anthropic *stub* that refuses with `embedder_not_implemented`. Anthropic has no native embeddings API today; v0.9.1 will wire Voyage AI under this driver name. Use `openai` or `gemini` for v0.9.0.

### Self-hosted embedders

Vector Memory does not require a vendor account. Two routes:

**Native Ollama.** `provider: ollama-local` speaks Ollama's `POST /api/embed` directly, keyless:

```yaml
memory:
  embedder:
    provider: ollama-local
    model: embeddinggemma:latest
    # base_url inherits `providers: ollama-local: base_url:`;
    # set it here only to point embeddings at a DIFFERENT host than chat
```

- **You must pull an embedding model first — this is required, not optional.** A stock Ollama ships none, and every call 404s until you run `ollama pull embeddinggemma` (or `nomic-embed-text`, `qwen3-embedding`, …) on the Ollama host. The error names the model and the pull command.
- `base_url` must be reachable **from inside the loomcycle container**. In a container `localhost` is the container itself, not the host running Ollama — use the host's LAN address or a compose service name. loomcycle logs the endpoint it defaulted to at boot for exactly this reason.
- **Precedence:** `memory.embedder.base_url` > `providers.ollama-local.base_url` > `OLLAMA_BASE_URL` > `http://localhost:11434`. The middle level is what makes YAML the config home: repointing `providers: ollama-local: base_url:` at a new Ollama host moves **chat and embeddings together**, so one setting serves both without restating it. Set `memory.embedder.base_url` only to make them diverge on purpose (a dedicated embedding host). `OLLAMA_BASE_URL=disabled` is the chat side's opt-out marker and is treated as unset here.
- ⚠️ **An embed failure warns but does not fail the write.** By design: the k/v row is kept and the response carries `embedded: false` plus an `embed_warning` (the `Memory` tool logs it and returns the same field). So the corpus silently accumulates unembedded rows for any caller that ignores that field — `recall` stops matching and search 500s while every write still reports 200. **After changing the Ollama host, write one row with `?embed=true` and READ the response** — `embed_warning` names the endpoint AND the error, which is the whole diagnosis in one call:

  ```
  PUT /v1/_memory/scopes/user/<id>/keys/probe?embed=true
  → {"embedded":false,"embed_warning":"ollama /api/embed: Post \"http://<host>:11434/api/embed\": dial tcp: lookup <host>: no such host"}
  ```

  A name the loomcycle **container** cannot resolve is the common one — Tailscale MagicDNS names do not resolve against Docker's embedded DNS (127.0.0.11), so prefer the tailnet IP or a compose service name. Corroborate with `GET /v1/_memory/embed_stats` (the row count must move after a successful embed) and note that a `POST /v1/_memory/backfill_embeddings?...&dry_run=false` reporting `failed` within milliseconds never dialled anything at all.
- `provider: ollama` is the hosted ollama.com sibling: `OLLAMA_CLOUD_BASE_URL` + `OLLAMA_API_KEY`. Prefer `ollama-local` for a self-hosted box — the `-local` suffix is also how the consolidation dispatcher recognises a runtime on your own hardware and throttles fan-out accordingly.

**Any OpenAI-compatible server.** `provider: openai` with a `base_url` reaches vLLM, LocalAI, Text Embeddings Inference, Infinity, an Azure OpenAI deployment, or Ollama's own OpenAI-compat layer — no new driver needed:

```yaml
memory:
  embedder:
    provider: openai
    model: bge-m3
    base_url: http://vllm.internal:8000/v1
    api_key_env: MY_EMBED_KEY   # omit entirely for a keyless endpoint
```

`api_key_env` names an **environment variable**, never a key — the same convention the `providers:` map uses. When set it overrides the provider's default key source; naming a variable that is empty calls the endpoint unauthenticated (and logs that it did).

**Put the credential in `api_key_env`, never in `base_url`.** A transport failure surfaces the URL in the error text (Go wraps it in a `*url.Error`), and while a `user:password@host` password is redacted there, a token in the query string or in the username is not — it would reach logs verbatim.

**DeepSeek has no embeddings API.** It serves chat completions only, so there is no `deepseek` embedder and no amount of configuration produces one. A DeepSeek-for-chat deployment pairs with a local Ollama (above) or any OpenAI-compatible server for the embedding half. If DeepSeek ever ships an OpenAI-compatible embeddings endpoint, `provider: openai` + `base_url` reaches it with no code change.

**`dimensions` and the index ceiling.** Some models (qwen3-embedding) support Matryoshka truncation, and `dimensions:` asks for a narrower vector. Unset (0) keeps the model's native width. It is worth setting when that width exceeds **2000**: pgvector caps HNSW/IVFFlat indexes at 2000 dimensions, and while loomcycle creates no vector index today (sequential scan plus the scope pre-filter — see migration `0017`), a 4096-dim corpus forecloses ever adding one without re-embedding everything. Wide vectors otherwise store and search fine — a 4096-dim vector is 16 KB per row. **Changing `dimensions` on a populated store invalidates the stored vectors**: search compares the stored `dimension` column before the cosine query and refuses with `dimension_mismatch` until `POST /v1/_memory/reembed` migrates them. Only the `ollama-local` / `ollama` and `bedrock` embedders send it today.

### Amazon Bedrock embedders (Cohere Embed)

On AWS, `memory.embedder` can embed through Bedrock with the AWS credentials of a Bedrock provider (PROVIDERS.md → "Amazon Bedrock with AWS credentials"): Cohere Embed v4 or v3, signed per call, no key in any config.

```yaml
models:
  cohere-embed: { provider: bedrock-claude, model: eu.cohere.embed-v4:0, kind: embedder }
memory:
  embedder:
    model: cohere-embed
    api: bedrock
    dimensions: 1024      # v4: 256 | 512 | 1024 | 1536 (0 = 1536); v3: 0 or 1024
```

`api: bedrock` is required on a provider with an `auth:` block, and `base_url` / `api_key_env` are refused with it: the credentials go only to the provider's own `bedrock-runtime` host. Searches are embedded as `search_query` and stored text as `search_document` (above). `eu.cohere.embed-v4:0` may process text in any EU destination region of the profile; `cohere.embed-multilingual-v3` keeps it in the region. Regions, IAM and the dimensions table are in PROVIDERS.md → "Embeddings". Switching to it on a populated store needs `POST /v1/_memory/reembed`, and the similarity bands below need `loomcycle memory-calibrate` again.

### Consolidation similarity bands

The background consolidation pass decides whether a new fact duplicates an existing memory from cosine similarity. **Those thresholds are a property of your embedding model, not of the procedure**, so they are config:

```yaml
memory:
  consolidation:
    merge_threshold: 0.95     # >= this ⇒ the same fact, reworded — merge into the existing row
    related_threshold: 0.85   # this..merge ⇒ overlapping subject, different claim — add
```

Both default to the values shown, and both are validated at load as `0 < related_threshold < merge_threshold <= 1` (checked against the default when you set only one of the pair). **Do not carry these numbers between models** — measure them, with the command below.

The bundled consolidator reads the effective values at runtime from `Context op=capabilities` → `consolidation` — banding is arithmetic once the numbers are known, so it is done in code against the deployment's configured values rather than described to a model, and a band the deployment cannot report is treated as unknown and never fires (the pass adds a new row instead of rewriting a neighbour). The `{{memory:consolidation_bands}}` system-prompt placeholder remains available for any agent that reasons about duplicates in prose.

### Calibrating the bands — `loomcycle memory-calibrate`

```bash
loomcycle memory-calibrate --config loomcycle.yaml
```

The command embeds a labelled corpus with **your** configured embedder, takes every probe-vs-base cosine, and reports where the three classes land:

| class | meaning | must |
|---|---|---|
| DUPLICATE | the same fact, reworded | land **above** `merge_threshold` |
| RELATED | same subject, a **different** claim | land **below** `merge_threshold` |
| UNRELATED | a different fact entirely | land below both |

It prints each class's `n / min / p05 / median / p95 / max`, the two class gaps, a threshold sweep (how many duplicates each candidate merges, and how many non-duplicates it would destroy), and a recommendation: `merge_threshold` at the midpoint of the safe window `(max(non-duplicate), min(duplicate)]`, `related_threshold` at the highest value that still recalls 75% of the related class.

| flag | effect |
|---|---|
| `--config <yaml>` | config to read the embedder + configured bands from (layered exactly as the server loads it: presets → `LOOMCYCLE_CONFIG_DIR` → `--config`). |
| `--dataset <file.json>` | your own corpus instead of the bundled one. Same shape as `internal/memory/eval/calibration.json` — copy it and swap in your facts. UNRELATED pairs are derived, never listed. |
| `--embedder auto\|stub` | `auto` (default) uses the configured embedder. `stub` is a **plumbing check only** — the deterministic stub embedder has no notion of meaning and will always report a model that cannot be calibrated. |
| `--check` | additionally fail when the **currently configured** bands are inert or destructive on the corpus. This is the regression guard against a silently dead setting. |
| `--output <file>` | write the JSON report (including every raw pair, so a run can be re-analysed without re-embedding). |

**Exit codes.** `0` — the duplicate and related classes separate, so a merge threshold exists. `1` — they overlap (no threshold both merges every duplicate and spares every distinct fact: either the model cannot tell these facts apart or a probe is mislabelled), or `--check` found the configured bands inert/destructive. `2` — invocation error.

### Verified writes — spans, a judge, and verbatim answers

Every fact the pass stores also carries **the span of source text it was drawn from**, and a judge can be asked whether that span actually carries the claim. A fact that fails stops being returned by the fact surfaces without being deleted.

```yaml
memory:
  consolidation:
    verify_writes: true   # off by default; costs ~1 model call per 8 facts written
```

Read at runtime from `Context op=capabilities` → `consolidation`, exactly like the bands above, so it takes effect on the next pass. Unset, false, or an older runtime that does not report it all mean **off**, and a deployment that never enables it behaves as it did before.

The verdict sets the fact's `confidence` (`supported` 0.9 / `unclear` 0.5 / `mistyped` 0.4 / `unsupported` 0.0); anything below **0.25** is withheld from `list_facts` and `graph_recall` and readable again with `include_refuted: true`. A fact with **no** verdict has a NULL confidence and stays visible — which is what makes a judge outage degrade verification rather than empty memory.

`Document op=verification_stats` reports how much of a scope is verified — counting CLAIMS only, since the pass writes an entity identity node beside each fact (the subject it is about) and a name can never carry a span; `list_facts` still returns those by default, because document sync reconciles them, so a listing meant for a person to read should pass `claims_only: true` to match the figure; `Document op=verbatim_answer` answers a lookup question with a stored fact quoted next to its span, and refuses — with a reason — whenever the best match is unverified, below the similarity floor, or tied with another fact. `loomcycle memory-eval-judge` scores the judge against a corpus that measures false refusals and false admissions in both directions.

**→ [docs/VERIFIED-WRITES.md](../VERIFIED-WRITES.md)** covers the whole line: what each verdict means, where verification is and is not visible (`Memory.recall` deliberately still returns a refuted claim's text), how to measure your own judge, and the known limits.

**What it measured on `embeddinggemma`.** 768-dim, served by `ollama-local`; the bundled corpus of 12 facts and 24 labelled probes, reading raw cosine (`Memory op=search`'s `score` is raw cosine — an exact self-match returns 1.0):

| class | n | min | p05 | median | p95 | max |
|---|---|---|---|---|---|---|
| DUPLICATE | 12 | 0.7181 | 0.7909 | 0.9035 | 0.9376 | 0.9487 |
| RELATED | 12 | 0.3722 | 0.3884 | 0.5205 | 0.6129 | 0.6775 |
| UNRELATED | 72 | 0.1337 | 0.1460 | 0.2953 | 0.5018 | 0.5858 |

- DUPLICATE vs RELATED separate cleanly: gap **+0.0406**, safe window **(0.6775, 0.7181]**, midpoint **0.6978**.
- Merging at 0.68–0.70 catches **12/12** duplicates with **0** false merges out of the 84 non-duplicate pairs.
- A related band at 0.45 catches 9/12 related with 8/72 (11%) unrelated false positives; at 0.50, 7/12 and 4/72 (6%).

*(That `n=72` is the by-hand measurement, which read each probe's nearest neighbours out of a top-K search. The command scores the **full** pairwise matrix — 264 unrelated pairs for this corpus — so its UNRELATED row has a lower median and a max that can only be greater or equal. That direction is deliberate: `max(UNRELATED)` is what a merge threshold has to clear.)*

**The finding: the shipped default merges nothing on this model.** The highest genuine paraphrase scores **0.9487**, just under the 0.95 default. On the very model these docs recommend for self-hosting, merging never fires and duplicates accumulate forever — silently, with nothing logged.

**Why the defaults are still 0.95 / 0.85.** The risk is asymmetric. A threshold that is too **high** leaves duplicates lying around: untidy, and every one of them is still there to be merged later. A threshold that is too **low** merges two distinct facts into one, which is data loss with no undo. 0.95 fails safe, so it stays the default. The defect was never the value — it was that nothing told an operator their threshold was inert for their model. That is what the command fixes.

**The RELATED/UNRELATED overlap is a property of the model, not a tuning failure.** Their gap is **−0.2136**: the classes cross, and no `related_threshold` separates them. The command says so explicitly and recommends on the stated recall trade-off rather than presenting a clean split that does not exist. Expect false positives in the related band on this model, and treat the number as a dial, not a solution.

**These numbers describe `embeddinggemma` only.** Cosine scale is a property of the embedding model — a genuine paraphrase measured **0.7675** on this 768-dim model and **0.9005** on a 4096-dim `qwen3-embedding`. **Changing `memory.embedder.model` or `dimensions` invalidates your calibration: re-run the command.**

## Failure modes

| Code | When | Recovery |
|---|---|---|
| `vector_unsupported` | Backend has no vector index (SQLite, or Postgres without `LOOMCYCLE_PGVECTOR_ENABLED`). | Install pgvector + set the env var, OR drop `embed: true` / `search` from the agent's flow. |
| `embedder_not_configured` | No `memory.embedder` in yaml. | Add the yaml block, or drop vector ops. |
| `embedder_not_implemented` | Operator picked `provider: anthropic` in v0.9.0. | Switch to `openai` or `gemini`; Voyage proxy ships v0.9.1. |
| `dimension_mismatch` | Stored rows are at one dim; query embedder runs at another (typical mid-migration). | Run `POST /v1/_memory/reembed` to update stored rows. |

`embed: true` failures *after* the k/v row landed (transient embedder network failure, etc.) do NOT roll back. The response carries `embedded: false` + `embed_warning: "..."` so the agent sees the partial outcome. Permanent configuration errors (no embedder, no vector support) refuse UPFRONT — the k/v row is not written.

## Quota accounting

Embedding bytes do NOT count toward `memory_quota_bytes`. Operators don't pay for the vector's storage in their per-scope cap — only the k/v row's key + value bytes count (RFC §8).

## Operator admin endpoints

```
GET  /v1/_memory/embed_stats?scope=
POST /v1/_memory/reembed?scope=&scope_id=&dry_run=true|false
```

**`embed_stats`** returns per-`(provider, model, dimension)` row counts + total embedding bytes for a scope. Operators run this BEFORE a model swap to estimate impact.

**`reembed`** walks rows whose stored `(provider, model)` doesn't match the configured embedder and re-embeds them via the live embedder. `dry_run=true` (the safe default — even without the flag) returns the plan plus sample keys; `dry_run=false` commits and returns `rows_reembedded` + `rows_failed` + `failed_keys`. Partial failures are non-fatal — operators see exactly which rows to retry.

The Web UI's `/ui/memory` page exposes both as a model-distribution badge + a "reembed plan" → confirm-and-commit flow.

## Operator env vars (v0.9.0)

| Env var | Default | Purpose |
|---|---|---|
| `LOOMCYCLE_PGVECTOR_ENABLED` | `0` | Opt in to vector support on Postgres. Boot-time `pg_extension` probe; refuses to start when missing. |
| `LOOMCYCLE_SQLITE_VEC_PATH` | (unset) | **Reserved for v0.9.1.** Path to the sqlite-vec shared library. Currently parsed but unused; SQLite vector ops always refuse in v0.9.0. |

## Snapshot integration

Snapshots round-trip embeddings: `Capture()` packs the float32 vector as base64 little-endian + writes it under each memory row's optional `embedding` field. `Restore()` decodes + writes via `MemoryEmbedSet` on the destination. Destinations without vector support drop the embedding with a warning per row (k/v always lands; operators re-embed after enabling pgvector). The envelope shape is locked at v1.0 — Phase 1 readers (v0.8.x) emit `embedding: null` for every row; Phase 2 readers (v0.9.0+) populate it. No envelope migration is needed.
