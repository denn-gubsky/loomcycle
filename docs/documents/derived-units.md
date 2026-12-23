# Derived search units — memory.unit_generator + derive_units

[Documents](../DOCUMENTS.md)

**Status: optional, no measured benefit yet.**
- On PolicyQA (20 privacy policies, 2,643 questions written by legal experts), units did not beat the header alone on R@5: 0.6065 vs 0.6008, p = 0.39.
- With the rerank on, units did not beat the rerank alone: 0.7075 vs 0.6875, p = 0.29.
- The rerank is the lever that measured: it adds 9–11pp R@5.
- See the research doc `/documents/research/document-units-policyqa` and `bench/results/docs/2026-09-28-policyqa-units/`.
- Nothing is generated unless an operator configures a generator AND marks documents.

**What a unit is.** A short text a model writes about ONE chunk, which is searchable in its place. There are three kinds:
- `description`: one or two sentences on what the section states.
- `claim`: an atomic, self-contained fact from the section.
- `question`: a question the section answers, phrased the way a reader would ask it.

Each unit is stored as a memory row keyed `doc.unit:<chunk>:<kind>:<n>` and embedded under its chunk's index header. Units are not content. They are never returned on their own, and memory's own write ops refuse the `doc.unit:` prefix.

**How a search uses them.**
- Units compete in the same hybrid pool as chunks. After ranking, before dedup, rerank and trimming, a unit hit **resolves to its chunk**: one slot per chunk, carrying `matched_unit {kind, text}` so the caller can see why the chunk matched.
- A search aimed at a chunk prefix also runs a separate unit leg, fused by reciprocal rank.
- Searches over notes or facts never see units, and units do not count toward a scope's memory quota.
- `matched_unit` appears on the in-run search, `Document op=search`, and the operator `POST /v1/_memory/search`.

**Per-agent opt-out.** Set `memory_units: false` on an agent to search without units, even where units exist. This setting is content-identifying and cannot be overridden per run.

**Configuring generation — `memory.unit_generator`.** The block is shaped like `memory.embedder` and `memory.reranker`:
- `provider`/`model` (a `models:` alias works; a `model_pattern` alias does not), `base_url`, `api_key_env`.
- `timeout_ms` (default 120000), `effort`, `context_tokens` (default 16384), `max_output_tokens` (default 2000).
- There is no default model. If `base_url` is overridden without `api_key_env`, the generator uses only `LOOMCYCLE_UNIT_GENERATOR_API_KEY`, so a tenant's key never reaches an operator endpoint.
- `subtrees: [{path, kinds}]` lists the Path subtrees whose documents get units. The deepest covering subtree wins, and `kinds` defaults to all three. A subtree covering `/facts` or `/memory` fails config load.

**Which documents get units.**
- A document's own root-chunk field `index_units` wins: `true` means all kinds, `false` or `[]` means none, and a list means those kinds.
- Otherwise, the deepest marked subtree under ANY of the document's Path names applies.
- Otherwise, the document is never touched.
- Memory trees are always refused, whatever is set: a document named under `/facts` or `/memory`, or one whose chunks carry entity metadata. An opted-in document refused this way is reported in `skipped_by_rule`.

**Running generation — `POST /v1/_document/derive_units`** (operator admin).
- Nothing is generated on write. This is an explicit, bounded, resumable pass modelled on `describe_images`.
- `dry_run` defaults to **true**: it makes no model call, writes nothing, and reports what would happen.
- `limit` is model calls per request (default 25, max 500). `after` is a cursor (`next_cursor` in the report). `scope`/`scope_id`/`tenant` select the store.
- A real run needs the generator and an embedder, and returns a 503 naming whichever is missing. An operator-key-restricted principal gets 403.
- Staleness is judged by the **hash of the chunk body** the units were written from, so editing one body rewrites exactly that chunk's units, and a pass over an unchanged scope makes no model call.
- If a chunk's generation fails, it keeps its old units and is named in the report.
- The report fields are: `documents_examined`, `documents_opted_in`, `skipped_by_rule`, `chunks_examined`, `up_to_date`, `generated`, `rewritten`, `units_written`, `failed`, `failed_chunks`, `first_failure`, `samples`, `next_cursor`, `more`.

**Cost.** Two model calls per chunk: one for the description, and one JSON call for claims and questions. On a local qwen3.6 (`effort: low`) that measured 12.3 s per chunk and 8.6 units per chunk.
