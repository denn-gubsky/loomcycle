# The opt-in rerank — memory.reranker + memory_rerank

[Documents](../DOCUMENTS.md)

One model call per search reorders the first N candidates. The model reads the question plus each candidate's **index text** (so every candidate arrives labelled with its document and section), each truncated to a character budget.

**Two kinds** (`memory.reranker.kind`):
- **`listwise`** (the default): a chat model answers with a JSON array of candidate numbers, and the reply is repaired.
- **`decision`**: a decision model (Ollama ≥ 0.35, `/v1/systemone`; e.g. `nimble`) answers one typed choice over the candidates with a probability for each, and the candidates are ordered by probability.
  - There is no reply to parse, so it cannot fail as `unparseable` or name a passage outside the pool.

**Measured.** The rerank is the largest retrieval lever the document work found, on four corpora:
- On QASPER (held out), NQ and PolicyQA, it was tested as a probe stand-in.
- On ConditionalQA, through this feature, with 20 candidates × 1,200 characters (all 2,515 questions):

| kind | model | right section in top 5 (none → reranked) | in top 1 | median rerank time |
|---|---|---|---|---|
| `listwise` | `qwen3.8` (27B) | 86.0% → 93.3% | 58.8% → 81.2% | about 4.4 s |
| `decision` | `nimble` (9B) | 86.0% → 93.3% | 58.8% → 77.0% | **1.45 s** |

- **How the kinds compare:** the decision kind reaches the same top 5 at a third of the latency with a third of the model, and is somewhat worse at rank 1.
- **Answers:** with the listwise kind, a reader's answers improved (F1 +0.047), to within 0.025 F1 of reading the gold sections directly.
- **Memory recall** (LoCoMo): reranking recall lifted recall@5 by about +15 points with either kind. For the listwise kind, a 40-row pool lifted multi-hop recall@5 by a further +7.8 points over 20 (0.517 → 0.595).
  - **It did not change an agent's answers:** with recall reranked over consolidated facts, LoCoMo binary-J went 0.780 → 0.782 over 383 paired questions (p = 1.0).
  - Treat memory reranking as a retrieval improvement, not an answer-quality one.
- See `/documents/research/document-retrieval-conditionalqa`, `/documents/research/document-rerank-decision-models`, `/documents/research/memory-rerank-locomo` and `/documents/research/memory-rerank-answers`.

**The operator declares the model**, shaped like the embedder. There is no default: without this block no search is reranked anywhere.

```yaml
memory:
  reranker:
    kind: listwise                # the default; or decision (below)
    provider: ollama-local        # a provider declared in providers:
    model: qwen3.6:latest
    effort: low                   # thinking off on a hybrid local model (as measured)
    timeout_ms: 30000             # default 30000 — raise it on a shared GPU (see below)
    context_tokens: 16384         # default; Ollama num_ctx (it silently truncates to 4096 otherwise)
    sources: [documents]          # the default; add facts, notes to rerank agents' recall
    # base_url / api_key_env: override the provider's, as for the embedder
```

```yaml
memory:
  reranker:
    kind: decision
    provider: ollama-local        # must be an Ollama provider (/v1/systemone is Ollama's)
    model: nimble                 # `ollama pull nimble`
    timeout_ms: 30000
```

**Rules for the decision kind:**
- **Load-time refusals:** `effort` and `context_tokens` do not apply, and setting them fails config load. So does a non-Ollama provider.
- **At most 26 candidates** are shown, the model's options A–Z. A larger `candidates` is cut to 26, the rest keep their places, and the report's candidate count says 26. This is why its default pool is 20, not the listwise kind's 40.
- **The model never truncates its input.** A prompt over its window (8,192 tokens for `nimble`) is refused, and the call is retried with every candidate cut to half, then a quarter, of its characters. If it still does not fit, the search keeps its order and reports `prompt_too_large`. Measured: no ConditionalQA pool needed a cut at 20 × 1,200 characters.
- **The probabilities stay internal:** they rank well but are overconfident (of the pairs scored above 0.9, only 42% were relevant), so a caller must not threshold on them.

A declared block that cannot be built fails boot. Like the embedder, it is not rebuilt on config reload.

**On a GPU shared with other workloads, `timeout_ms` must cover a model reload, not just the call.**
- When another workload loads its own models, Ollama evicts the reranker's model. Reloading it took about 13 s in the measurement, plus the queue.
- The 30 s default then timed out on every rerank, and every search silently fell back to its unreranked order. `reranked: false` / `timeout` in the response is the tell.
- 120000 held there.
- For the listwise kind, matching `context_tokens` to the num_ctx other callers use for the same model avoids a reload on every switch.

**Each agent opts in** (in yaml, agent frontmatter, or the AgentDef create/fork overlay, which merges per field):

```yaml
agents:
  researcher:
    memory_rerank: { enabled: true, candidates: 40, max_chars: 1200 }
    # candidates: default 40 for listwise, 20 for decision [2-50]; max_chars: default 1200 [200-20000]
```

- **The `candidates` default follows the reranker's kind:**
  - **40 for listwise**, the measured gain above. At 1,200 characters this is about 12,000 prompt tokens, which the 16,384-token `context_tokens` default holds.
  - **20 for decision**, which can show at most 26.
  - An agent that sets `candidates` gets exactly that, whatever the kind.
- There is **no tool parameter and no per-run override**. The model cannot request a rerank, change its budget or switch it off.
- The setting is content-identifying: it is part of `content_sha256`. The kind-dependent default is resolved at search time, so leaving `candidates` unset does not change an agent's hash.
- By operator decision, there is no operator-level ceiling on an agent's `candidates` / `max_chars`. Local models cost nothing, and cloud reranks are covered by the run ledger and token budgets.

**Where it applies — `memory.reranker.sources`** (operator-wide; values `documents`, `facts`, `notes`, `traces`):
- **The default `[documents]`:** `Memory op=search`, `Document op=search`, and `recall` when its `sources` include `documents`. Only a search that can return chunk bodies is reranked. A facts/notes-only selector, or a `prefix` outside `doc.chunk:`, reports `not_a_document_search`.
- **With `facts` and `notes` added:** an agent's default `Memory op=recall` is reranked too. A search that can return none of the listed kinds reports `source_not_enabled`.
- The trace reach-through and the run-start memory injection are never reranked.
- The rerank runs on the fused pool **before** the top-k cut. Its value is promoting a candidate from below `top_k`, so the pool always holds `candidates` rows whatever `top_k` is (at most 51).

**What the response says** (only for an agent that enabled it; every other response keeps its shape): `reranked: true`, or `reranked: false` with a `rerank_reason`. The reasons are:

| reason | meaning |
|---|---|
| `not_configured` | no `memory.reranker` |
| `not_a_document_search` | the search could not return chunk bodies (default `sources`) |
| `source_not_enabled` | the search could return none of the kinds in `memory.reranker.sources` |
| `too_few_candidates` | fewer than two candidates |
| `timeout` | no answer within `timeout_ms` |
| `call_failed` | a transport, provider or key failure |
| `unparseable` | listwise only: the reply held no usable ranking |
| `prompt_too_large` | decision only: the candidates did not fit the model's window even cut to a quarter |
| `not_supported_by_memory_backend` | the agent's memory backend does not rerank |

**It fails open.** Every fault returns the search's own order, never an error. A listwise reply is repaired, not trusted:
- unknown or repeated numbers are dropped;
- candidates the model left out keep their relative order after the ranked ones;
- of several bracketed arrays, the one naming the most candidates is the answer;
- an unfinished reply (cut off by the timeout, or unclosed reasoning) counts as no answer.

A decision answer needs no repair: candidates are ordered by probability, and ties keep the search's order.

**Cost and keys:**
- Each rerank is booked as a `token_usage` row on the **run that searched** and counts against its token budget.
  - Measured for listwise: about 250 prompt tokens for a handful of short sections, up to about 6,000 for 20 × 1,200 characters (about 12,000 at the default 40).
  - Measured for decision: about 2,650 input tokens and 1 output token for 20 sections.
- A rerank is counted against its provider like any other call: a listwise rerank is a chat call (`providers.<id>.max_concurrent` / `lanes.chat`), a decision rerank a decision call (`lanes.decision`). One that waits for a slot past `timeout_ms` keeps search's own order.
- `memory.reranker.max_concurrent` was removed (it defaulted to 4), and a config that still sets it fails to load, naming the lane key that replaces it. Its bound stays as a floor: while the reranker's provider has no lane for the call (chat for a listwise rerank, decision for a decision rerank), reranks are held to 4 in flight. A lane on that provider replaces the floor.
- A tenant's own provider key pays for its reranks when the reranker uses the provider's own endpoint.
- With `base_url` overridden and no `api_key_env`, only a credential named `LOOMCYCLE_RERANKER_API_KEY` can override, so a tenant's vendor key never travels to an operator endpoint.
- The operator-key restriction holds for both kinds: a restricted run with no key of its own gets `call_failed` and search's order, and no request leaves. A keyless local Ollama endpoint has no operator key to protect, so it is never restricted.

**Trust:** stored document text reaches the reranker. The worst a document author can do is reorder candidates the searcher could already see: a listwise reply is read only as in-range numbers, a decision answer only as a probability per known option, and neither reaches the model or the logs.
