# RFC HC gate study: the first call against today's kb/ask and passage RAG (pre-registration)

> **In force from Amendment 0 (2026-11-28, at the end of this file).** Amendment 0 records the model
> profile, every tenant fork with its `content_sha256`, the state of both tenants, and the
> confirmation of the points marked "to be confirmed". It is written after the tuning on the
> dev split and committed before the first scored run. Nothing scored runs before it.
> After that, every change is a dated amendment committed before the run it affects.

This restates RFC HC §6 (`/loomcycle/rfcs/rfc-hc-kb-rag`, confirmed 2026-11-27) as binding.
It also restates the P0–P1 plan §3–§5 (`/loomcycle/docs/rfc-hc-p0-p1-plan`). The benchmark's
pre-registration (`PREREG.md`, Amendments 0–5) is not changed by this file. The harness is
`bench/docs/kbrag/hc/`.

## Question

Does `kb/ask` with the first call (`kb/answer`: one reranked passage search, K sections read
by code, one `kb/read` call that answers first and cites) do three things?

- Answer passage-level questions at least as well as passage RAG.
- Answer them better than `kb/ask` does today.
- Keep corpus-level answers, at no more than the stated cost.

The result gates RFC HC phase P2: the first call becomes the default.

## Splits (RFC HC §6.1)

| set | used for | never used for |
|---|---|---|
| ConditionalQA dev: the 1,715 answerable questions outside the 800 (`hc/splits.json`, `dev`) | the `kb/read` prompt, the answer-first `kb/search` prompt, the option defaults | any test |
| ConditionalQA test: the 800 of `bench/docs/measure/reader_subset.json` (`hc/splits.json`, `test`) | T1, T2 | any tuning |
| the operator's 12 question waves | corpus-level development (already tuned on) | any test |
| the walker set p7: 24 questions, 21 with document gold (`scripts/measure/walker/questions.yaml` + a gold file outside the repo) | T3 | any tuning |

- **Frozen split.** `hc/splits.json` was built by `hc/splits.py` from
  `bench/docs/measure/prepare.py`'s 2,515 answerable questions over the public ConditionalQA
  v1.0 files: test = 800, dev = 1,715.
- **Split guard.** The runner refuses to mix sides: a test question in a dev invocation, or a
  dev question in a scored one, stops it before any run.
- **Past looks at p7.** It has been looked at three times:
  1. 2026-11-20, the RFC GM walker comparison.
  2. 2026-11-23, the kb-vs-RAG benchmark.
  3. `gm-p7/set-2026-11-26`.

  Amendment 0 lists any further look. Every look at the dev split is logged; none at the 800
  or at p7 before the scored runs.

## Tenants, models and setup

- **Two tenants of one deployment.** The ConditionalQA tenant (the benchmark's, already
  ingested) and the development tenant (p7). No host or tenant name is recorded here. The
  harness reads them from environment variables (`hc/hcconfig.py`).
- **Agents come from the merged P1 bundle text, not a deploy.** `kb/answer`, `kb/read` and
  the flagged `kb/ask` are created as tenant AgentDefs in both tenants, copied byte for byte
  from the merged bundle. Amendment 0 records:
  - the commit;
  - each def's `content_sha256`;
  - the state of every watched agent (`hc/tenant_state.py --record`).

  The runner re-reads that state before each invocation and every 20 runs. A changed or
  retired def stops it.
- **Model profile.** Every model-backed agent runs on Claude Haiku 5.5 (`anthropic` /
  `claude-haiku-5-5`), through single-field tenant forks (provider and model only):
  - `kb/classify`, `kb/search`, `kb/screen`, `kb/walker`;
  - `kb/read`;
  - the answer-first search.

  The decision model and the reranker stay the deployment's local models. A model-backed
  `kb/*` or `kbhc/*` run served by anything else stops the runner (provider violation).
- **The answer-first arm runs under its own names.** A tenant fork of `kb/search` would
  shadow it for every arm. So `kb-today+answer-first` runs:
  - a copy of `kb/ask` under its own name (default `kbhc/ask-af`), which spawns
  - the answer-first `kb/search` under its own name (default `kbhc/search-af`).

  Both are tenant-side setup, recorded in Amendment 0. This keeps the four arms interleaved
  on one tenant (interpretation; to be confirmed in Amendment 0).

## Arms (RFC HC §6.2 with §11; plan §3.3)

| arm | ConditionalQA 800 | p7 | what |
|---|---|---|---|
| `kb-today` | yes | yes | `kb/ask` as on main at the start of the study (with #3018 and #3019) |
| `kb-first` | yes | yes | `kb/ask` with run metadata `first_call: true` (P1 flag), defaults |
| `kb-today+answer-first` | yes | yes | `kb/ask` as shipped, with `kb/search`'s prompt putting the answer first on its own line (§11 added arm); secondary only |
| `rag-lc` | yes | yes | the reference: `kb/answer` spawned directly (its own search and reader) |
| `oracle` | yes | no | `kb/read` on the question's readable gold sections (at most 5), for checks 6 and 7 |

**Not run:**

- `rag-ext`. T1 is against `rag-lc` only; the benchmark's `rag-ext` numbers stay a
  descriptive reference.
- The `low`-reader arm. On this deployment it is the same model.
- The K = 10 / 20 arms. Those are P3a.

**How the oracle sees its sections.** Exactly as kb/answer hands them to kb/read, so the
oracle measures the reader alone. The prompt is kb/answer's `ASK + "\n\nQUESTION: " +
question`, as trusted text. The sections go in as one untrusted `tool_output` block built as
kb/answer's `block()`: its `HEAD` line, then one row per section,
`S<n> | <chunk id> | <document title> > <section title> | <text>`, rows joined by a newline,
each field passed through kb/answer's `neutral()` (so the text is one line), the text clipped
at `CONFIG.section_chars`, and the block held to `CONFIG.context_chars` with the `MIN_TEXT`
rule for the last row. The harness reads `HEAD`, `ASK`, `CONFIG` and `MIN_TEXT` from the
kb/answer agent in `bundles/knowledge-base/loomcycle.yaml` at run time and refuses to start the
oracle when they are missing. Amendment 0 confirms that this matches the merged `kb/answer`.

## Runs

- **ConditionalQA 800.** One run per arm. A fixed 100 (`random.Random(20261122).sample`,
  the benchmark's sample) get two more runs per arm; they are for run-to-run spread only and
  enter no test.
- **p7.** The 21 document-gold questions (and the 3 topic-gold ones, reported apart), 3 runs
  per question per arm.
- **Order and workers.**
  - Rep-major, with questions in an order seeded by 20261127.
  - Per (question, run), the arms run back to back in an order rotated by a seeded RNG.
  - 4 workers.
- **Resumable.** A failed run is retried once.
- **Idempotency keys.** Each key carries the output root, the split, the arm, the question
  and the run, so a tuning root never hands its runs to the study root.

## What is scored

- **ConditionalQA.**
  - **EM and SQuAD token F1** on the condensed answer, the max over the gold answers. The
    condense step is the benchmark's: one fixed Haiku call that sees only the question and
    the raw answer (accounting lines removed) and returns the shortest span, or `NO ANSWER`.
  - **Cited-page recall:** the question's page is among the documents cited. A
    `loom:chunk/` link counts for its page.
- **p7.** Per run, the cited-document set's precision (`gold` and `also` correct), recall
  (`gold`) and F1. A question's score is the mean over its runs.
- **Cost.** USD at the price model below, summed over each row's run tree: the root and
  every child. Also tokens, model calls and wall time.

## Hypotheses (RFC HC §6.3)

Three co-primary tests, each two-sided at α = 0.05/3 = 0.0167. Each uses a paired bootstrap
over questions, 10,000 resamples, seed 1. The interval is the **98.33% CI**; a test holds iff
its lower bound lies above its bound.

- **T1 (ConditionalQA 800):** `kb-first` − `rag-lc`, mean condensed F1. Lower bound
  **above −0.02** (non-inferiority).
- **T2 (ConditionalQA 800):** `kb-first` − `kb-today`, mean condensed F1. Lower bound
  **above 0** (superiority).
- **T3 (p7, 21 document-gold questions, 3 runs each):** `kb-first` − `kb-today`, mean
  cited-document F1. Lower bound **above −0.10** (non-inferiority).

A test that does not hold is "not shown".

**Cost checks** (thresholds, not tests), at this profile:

- ConditionalQA: `kb-first` mean USD per question ≤ 0.5 × `kb-today`'s.
- p7: `kb-first` mean USD per run ≤ 1.10 × `kb-today`'s.

**Secondary, reported with their cost.** All are paired, with 98.33% CIs.

- `kb-today+answer-first` against `kb-today` and against `kb-first` (condensed F1 on the 800,
  cited-document F1 on p7).
- `rag-lc` against `kb-today` on p7.

None of these gates anything; the answer-first arm ships only on a later decision.

**Reported, not tested:**

- per route and per answer shape (yes/no against span);
- the first call's outcomes (`FIRST`);
- the escalation rate and what escalated questions scored;
- `not_found` on questions whose gold section was among the K read;
- run-to-run spread on the fixed 100;
- cited-page recall per arm.

The judge is not run: it separated the arms little in the benchmark and graded its own model.

## Instrument checks (each can fail; a failed check voids the tests named)

The benchmark's nine checks stand, with the three changes of RFC HC §6.4 (checks 1, 2 and 4
below) and the owner's rulings of 2026-11-27 (checks 5, 6 and 7). Each has a unit test in
`hc/tests/` where it fails.

1. **Same corpus.**
   - **The filter (§6.4 fix 1).** The tenant's documents are listed with `graph_snapshot`.
     The filter drops:
     - the operational types (`SourceStub`, `SyncReport`, `Annotation`);
     - **every untyped document with a Path name under `/memory`**;
     - **the tenant ontology document** (by id, else by the name `/memory/ontology`).

     The same filtered list is check 2's denominator.
   - **ConditionalQA.** The filtered list must equal the ingested pages (less any page with
     no readable section).
   - **Both sets.** No document cited by a `rag-lc` row may lie outside it. `kb/ask` cannot
     be restricted, so a kb citation outside the corpus counts as a wrong citation, not a
     corpus failure.

   Voids that set's tests.
2. **Annotated before the run (§6.4 fix 2).**
   - **Sweep first.** An annotator sweep (`kb/annotator`, `mode: sweep`, `write: annotate`;
     `hc/sweep.py`) runs on each tenant before the first scored run. A tenant that cannot be
     annotated before the study is not used.
   - **Then the check.** Taken over check 1's list: document annotations on ≥ 99% of the
     corpus, and ≤ 1% stale.
   - **Sample size.** The full listing checks staleness on every row. The server's
     `summarize` sample size (`stale_checked`) is recorded beside it.

   Voids that set's tests.
3. **The first call used no annotation.** No `kb/answer` search (read from the run's
   replayed events) carries `annotations` or `with_summary`. Voids T1, T2 (ConditionalQA) or
   T3 (p7).
4. **The first call reranked (§6.4 fix 3).** `RERANKED: true` on ≥ 95% of the rows where
   `kb/answer` ran (every `rag-lc` row, and every `kb-first` row whose route starts with the
   first call), read from the trailer. Voids T1, T2 or T3.
5. **Retrieval works.** `rag-lc`'s cited-page recall on the 800 exceeds 10 × chance. Chance
   per question is `min(1, 5 × readable sections of the gold page / readable sections of the
   corpus)` (owner ruling; the benchmark used R@5, which a `kb/answer` row does not expose).
   Voids T1.
6. **The reader reads.** The oracle's condensed F1 is above `rag-lc`'s. Voids T1, T2.
7. **The condense step is faithful.** On the oracle's answers, condensed F1 is within
   **0.03** of the F1 of their own `ANSWER:` line scored directly. This is the owner's ruling
   (the benchmark used 0.02), **to be confirmed in Amendment 0**. Voids T1, T2.
8. **Every run answered.** No (arm, question, run) a test needs is left failed after one
   retry. A kb run without `ROUTE:`, or a `rag-lc` run without `FIRST:`, counts as failed.
   Voids that set's tests.
9. **One release.** The deployment reports the same version at the first and last run of
   each set. Voids that set's tests.

A test is computed only on a complete set: every arm it compares holds an ok row (condensed,
for F1) for every question and run it needs, with no spend-cap stop and no provider
violation. Anything less is reported as not tested; it is never scored on the part that ran.
Rows run under more than one recorded tenant state make the set incomplete.

## What would stop each piece (RFC HC §6.5; plan §5)

- **P2 opens** iff all of these hold:
  - T1 holds and T2 holds;
  - T3 does not fail with a point estimate below −0.05;
  - both cost checks hold.
- **Otherwise** the first call stays opt-in. The shortfall is read by hand before any
  tuning, and the result is reported as it is.
- **The routing changes** (#3018, #3019, already merged) stop if any dated or listing
  question of the existing tests changes route, or if the share of p7 overview runs reaching
  the survey drops below today's.
- **`kb-today+answer-first`** is reported against `kb-today` and `kb-first` with its cost.

## Price model and spend

- **Price model.** The measurement price model of the set-11 runs (`hc/cost.py`):
  - Haiku 5.5 at $0.10 per million input tokens and $0.50 per million output tokens;
  - cache read $0.01 per million, cache write $0.125 per million;
  - local models $0.

  The server's `cache_read_tokens` / `cache_creation_tokens` are mapped onto those names.
- **Spend cap: $20.**
  - **Baseline.** Both tenants' ledgers are recorded once, before the dev tuning and the
    sweeps (`hc/spendguard.py --record`).
  - **Stop rule.** Every runner stops before a step that could take the summed ledger
    increase past **$19**. That covers the runs, the condense pass and the sweep.
  - **Estimate.** About $15 (plan §3.5).

## Seeds

| what | seed |
|---|---|
| bootstrap | 1 |
| the spread sample | 20261122 |
| question order and arm rotation | 20261127 (and `order:<qid>:<rep>`) |
| the test set | RFC DM's `random.Random(20260929)` draw, unchanged |

## Amendment 0 — 2026-11-28 (committed before the first scored run)

**In force from this commit.** Every point below was settled after the dev tuning and before
any scored run. No test question and no p7 question has been run.

### Deployment and agents

- **One deployment, both tenants:** loomcycle **1.172.0**, commit `ad14d7d81`. The scored
  runs of each set run on this release only (check 9). The deployment upgraded from 1.171.0
  during the dev tuning (below); no scored row exists from before it.
- **The P1 agents are served by the deployed bundle, not by tenant copies.** The build with
  P1 (#3030, `0b0230c70`) is deployed, so `kb/answer`, `kb/ask` (with its `first_call` flag)
  and `kb/survey` are the bundle's static agents on both tenants, with no tenant def. This
  replaces "created as tenant AgentDefs ... copied byte for byte" in *Tenants, models and
  setup*. The repo's `bundles/knowledge-base/loomcycle.yaml` and the embedded bundle hold
  the same `kb/answer`, `kb/read`, `kb/ask` and `kb/search`.
- **Tenant defs, identical on both tenants** (`content_sha256`):

  | agent | what | content_sha256 |
  |---|---|---|
  | `kb/classify` | Haiku fork of the static def | `2aa44e04…aeb970` |
  | `kb/search` | Haiku fork | `f96dc990…db3fdb` |
  | `kb/screen` | Haiku fork | `2391e650…97022d` |
  | `kb/walker` | Haiku fork | `efc32fed…1a7026` |
  | `kb/read` | Haiku fork; prompt = the bundle's, untuned | `2ef94dc2…a29f62` |
  | `kbhc/search-af` | `kb/search` + Haiku + the answer-first sentence | `0c86a041…d9408b`¹ |
  | `kbhc/ask-af` | `kb/ask`'s code, search route → `kbhc/search-af` | `3881294d…af8dcb` |

  ¹ `kbhc/search-af`: `sha256:0c86a0414175e215f44b6e1cf4c9a3543220d7a7ddb329437b6004f817d9408b`;
  `kbhc/ask-af`: `sha256:3881294d7e24f5ea8718c11103b0a276922f219408c0a211f9e99a4a93af8dcb`.
  Full hashes of every row are in each tenant's `tenant_state.json` (work dir).

  Each Haiku fork differs from the 1.172.0 static def in provider and model only (the
  static `tier` cleared), checked field by field after the upgrade. `kbhc/ask-af`'s code is
  the static `kb/ask` code with that one replacement; `kbhc/search-af`'s prompt is the static
  `kb/search` prompt with "Search, read what you need, then answer in a few sentences."
  replaced by "Search, read what you need, then answer. The first line of your reply is the
  answer itself, on its own line: yes or no, a number, a date, a name or a short phrase when
  the question allows one, with no preamble and no hedge. Then explain in a few sentences."
  A `kb/annotate` Haiku fork also exists on both tenants, for the sweep only.
- **Recorded tenant state** (`hc/tenant_state.py --record`, on 1.172.0): ConditionalQA
  tenant digest `d83d52c125454d63`, development tenant digest `20b14f9ec7285285`.

### Model profile

- Every model-backed agent a scored run can reach is pinned to `anthropic` /
  `claude-haiku-5-5` by the defs above; the code agents (`kb/ask`, `kbhc/ask-af`,
  `kb/answer`, `kb/survey`) call no model. The decision model and the reranker are the
  deployment's local models.
- **Changed since the plan:** the deployment's tier routing now sends the `low` and `middle`
  tiers to local models (Haiku stays only in two user tiers). The plan's "the low tier is
  Haiku" no longer holds. It does not touch the study, since every reachable model agent is
  pinned and the runner stops on a model run served by anything else.

### Tenant state at the start

- **ConditionalQA tenant:** the RFC GM ontology (gov.uk taxonomy) stays. The walker arms
  `kb/walker-shipped` and `kb/walker-p7full` were retired on 2026-11-27 by another session
  before this amendment; the Haiku `kb/walker` fork above is the one walker.
- **Sweep** (`hc/sweep.py`, write annotate, Haiku, code agents): ConditionalQA tenant 27
  passes, development tenant 2 passes (442 calls); $1.93 together, more than the plan's
  $0.5 because the ConditionalQA tenant held about 4,800 stale annotations.
- **Checks 1 and 2** (after the sweep):

  | | ConditionalQA tenant | development tenant |
  |---|---|---|
  | documents listed / in the corpus / left out | 656 / 652 / 4 | 452 / 429 / 23 |
  | annotation coverage (pass ≥ 0.99) | 1.0 | 0.9907 |
  | stale annotations (pass ≤ 0.01) | 0.0 | 0.0024 |

  The ConditionalQA corpus is exactly the 652 mapped pages. The 4 left out are 2 annotation
  documents, the ontology and one untyped memory document.
- **Ingest maps rebuilt.** The benchmark's `docmap.json` / `chunks.json` were not reachable,
  so they were rebuilt read-only from the tenant with the benchmark ingest's own slug and
  tree-order rules: 652 of 652 pages mapped, every title checked, no page imported.

### Smoke test (4 dev questions × 5 arms, not scored)

20 of 20 runs ok, all on Haiku; $0.032. Per question: `kb-today` $0.0034, `kb-first`
$0.0011 (1 of 4 escalated "answer -> search"), `kb-today+answer-first` $0.0031, `rag-lc`
$0.0003, oracle $0.0002. Every first call reranked.

### Dev-split tuning log (every look)

A fixed sample of 100 dev questions, `random.Random(20261128).sample` of the 1,715, the
same 100 for every version; output roots `<work>/tune/v0`, `<work>/tune/v1`.

| look (UTC, 2026-11-28) | version | arm | n scored | F1 | F1 yes/no | F1 span |
|---|---|---|---|---|---|---|
| 06:27 | v0 (bundle `kb/read`) | `rag-lc` | 91² | 0.630 | 0.745 (47) | 0.508 (44) |
| 06:33 | v0 (answer-first as above) | `kb-today+answer-first` | 100 | 0.647 | 0.774 (53) | 0.504 (47) |
| 06:52 | v1 (`kb/read` + "never Possibly, Maybe or It depends") | `rag-lc` | 91² | 0.628 | 0.723 | 0.525 |
| 06:58 | v1 (answer-first + "no Probably, no label such as Answer:, no markdown") | `kb-today+answer-first` | 100 | 0.644 | 0.774 | 0.497 |

² 9 `rag-lc` v0 rows were cut by the server restarts (below) and are left out of both
versions' comparison. v1 had no cut row; on all 100 its `rag-lc` F1 is 0.634.

v1 removed the hedge words but moved no score: question by question 14 wins / 15 losses
(`rag-lc`) and 18 / 21 (answer-first), within the run-to-run noise of a 100-question
sample. **v0 is kept for both prompts**: `kb/read` runs the bundle's prompt unchanged, and
`kbhc/search-af` the answer-first sentence above. The v1 defs were retired and the v0 defs
promoted again. Most reader misses were ConditionalQA yes/no calls that turn on the
situation, which a prompt change would only overfit. Tuning cost $0.68.

### Harness change

- **A server restart fails the row.** The 1.171.0 → 1.172.0 upgrade restarted the server
  twice during the tuning. Each in-flight Document search was cut ("interrupted: the runtime
  shut down") and `kb/answer` reported `no_sections` as a normal answer, so the runner wrote
  9 ok rows with no answer. The runner now reads the server's uptime after each run; a
  process younger than the row fails it, and the one retry reruns it (check 8). A test
  covers it.
- The deployment is not upgraded or restarted on purpose while a set's scored runs are in
  progress.

### Confirmations

- **Check 7:** the bound is **0.03** (owner ruling), confirmed.
- **The oracle's block shape** matches the merged `kb/answer`: the harness reads `HEAD`,
  `ASK`, `CONFIG` and `MIN_TEXT` from the bundle at run time (#3028), and the repo bundle
  equals the deployed one for `kb/answer`.
- **The answer-first arm under its own names** (`kbhc/ask-af` → `kbhc/search-af`),
  confirmed (owner ruling 2026-11-27).
- **Dropped arms** as in *Arms*: `rag-ext`, the `low`-reader arm, K = 10/20.
- **Seeds** as in *Seeds*, unchanged.
- **p7:** no look since the three listed in *Splits*.

### Environment, output roots, spend

- Env variable names: `KBRAG_HC_WORK`, `KBRAG_HC_CQA_BASE`, `KBRAG_HC_CQA_TOKEN`,
  `KBRAG_HC_CQA_TENANT`, `KBRAG_HC_DEV_BASE`, `KBRAG_HC_DEV_TOKEN`, `KBRAG_HC_DEV_TENANT`,
  `KBRAG_P7_GOLD`. Values live in a file outside the repo and are never printed.
- Output roots: `<work>/study` for the scored runs; `<work>/tune` (tuning) and
  `<work>/smoke` (smoke test) hold no scored row.
- **Spend baseline** recorded 2026-11-27T14:00:08Z (both ledgers). Increase at this
  amendment: **$2.66** (sweep $1.93, smoke $0.03, tuning $0.68, and about $0.01–0.09 of
  another session's 50 Haiku runs on the development tenant). The $19 stop is unchanged and
  still counts from the baseline; the remaining estimate is about $12.5, so about $15 in all.

## Amendment 1 — 2026-11-28 (post hoc: written AFTER the scored runs and their analysis)

> **This amendment does not change the registered result.** Under the rules above, all three
> tests are void and the gate is closed; that stays the study's verdict. Amendment 1 is the
> owner's ruling (2026-11-28) to replace two checks that could not fail for the reason they
> guard, and to report T1–T3 under the replacements as **exploratory** evidence, labelled as
> such wherever they appear. `hcanalyze.py` prints both readings; the registered one first.

### Why the two registered checks failed

- **Check 7 (condense faithful) could not pass with this reader.** The check was carried over
  from the benchmark, whose reader was told to write `ANSWER: <short answer>`. The oracle here
  runs the bundle's `kb/read` unchanged (Amendment 0), and that prompt writes a sentence on the
  `ANSWER:` line ("No, student accommodation such as halls of residence is exempt…"). Scored
  directly against the short gold answers, those sentences give F1 0.2456, against 0.6885 once
  condensed: a 0.44 gap that measures the answer's length, not the condenser. Neither the
  smoke test nor the tuning computed check 7, so Amendment 0 missed it.
- **Check 1 (same corpus) failed on p7 for two documents that were in the snapshot.**
  `rag-lc` searches the whole tenant, and it cited the tenant's ontology document (35 of 72
  runs, 12 questions) and one untyped memory document (3 runs, 1 question). Both were in the
  tenant at the corpus snapshot and were left out by the filter on purpose. The corpus did not
  change; `rag-lc` made wrong citations. `rag-lc` is not an arm of T3 (kb-first − kb-today).

### The replacements (each shown to fail on a corrupted input in `tests/test_hc_analyze.py`)

- **A1 check 7 — the condense is extractive.** On the oracle's scored rows, a condense passes
  when every word of the condensed answer occurs in the reader's own `ANSWER:` line (after the
  SQuAD normalisation), or when it is empty (`NO ANSWER` / `NOT FOUND`) exactly when that line
  is. The check passes when at least **0.97** of the rows pass (the registered 0.03 bound, read
  as a share). On the study's rows, shuffling the condensed answers between questions gives
  0.164 and flipping every Yes/No gives 0.484, so the check can fail.
- **A1 check 1 — the corpus did not change under the runs.** A cited document fails the set
  only when it was not in the tenant at the snapshot (neither kept nor dropped by the filter).
  Citations of snapshot documents the filter left out are reported, not failed. The rest of
  check 1 (the listing equals the expected set, for ConditionalQA) is unchanged.

Every other check, bound, test, seed and the gate rule are unchanged.

## Amendment 2 — 2026-11-29 (RFC HC P3: the search options; committed before any scored P3 run)

The owner opened P3 on 2026-11-29 and made three rulings that day. They narrow RFC HC §6.3's
secondary tests:

- **Target set.** Every option of P3 changes only `kb/answer`, the first call. On the walker
  set the first call ran in only 17 of the gate study's 72 `kb-first` runs, so an option's
  effect there would be noise. ConditionalQA is therefore the **target set for every option**
  (RFC §6.3 had named the walker set for the wider context and section expansion). The walker
  set is only a **guard**: its questions on which the gate study's `kb-first` arm took the
  first call in at least one of three runs (`study/p7/runs/kb-first.jsonl`, route starting with
  `answer`): p7-q01, q02, q04, q06, q12, q17, q20 and q21. This selection reads routes only,
  never scores.
- **The rerank pool (P3b)** is measured with the decision reranker alone, at 26 candidates
  (its maximum; the default is 20). A listwise arm would change the operator-wide reranker
  kind for every agent on the deployment, so it is not run.
- **Spend:** a new $20 cap, stopping at a $19 increase summed over both tenants' ledgers over
  the P3 baseline (`baseline.json`, 2026-11-29T06:51:32Z: cqa $20.3124, p7 $51.3432).

### Arms

Each arm runs its own tenant-side copy of `kb/ask` (`kbhc/ask-<arm>`, the server's `kb/ask`
with its `kb/answer` spawn renamed), which spawns its own copy of `kb/answer`
(`kbhc/answer-<arm>`). So the six arms run interleaved by question on one tenant and differ
only in what the table says. Every copy of `kb/answer` takes its code from the P3d branch
(`feature-kb-hc-p3d-multiquery` at `f8eff26d9`, PRs #3074 and #3075). That code holds every
switch and ships with all of them off. `p3-base` is that code at its defaults, which behave as
the released `kb/answer` does. `p3copies.py` builds the copies and checks each one after
writing it.

| arm | change in the copy | content_sha256 of `kbhc/answer-<arm>` (both tenants) |
|---|---|---|
| `p3-base` | none | `4b819433…5d73` |
| `p3-k10` (P3a) | `k: 10, context_chars: 60000` | `d9996aec…12c5` |
| `p3-k20` (P3a) | `k: 20, context_chars: 120000` | `afb06aa7…251b` |
| `p3-pool26` (P3b) | `memory_rerank.candidates: 26` | `98917a23…5de` |
| `p3-expand` (P3c) | `expand: true` | `4076acbc…5f9b` |
| `p3-mq3` (P3d) | `rewrites: 3` (spawns `kbhc/rewrite-p3`) | `c43576df…8a59` |

`kbhc/rewrite-p3` is the bundle's `kb/rewrite` prompt on `kb/read`'s definition, pinned to
Haiku (`387084c4…1947`). P3a's context budget is K × 6,000 characters, so the arm widens K and
not the cut per section.

**Not run:**

- D4's `low`-tier reader arm. Under the study's model policy every model agent is Haiku, so
  a `low` reader and a `middle` reader would be the same model.
- P3e (`queries` on `Document op=search`). It is built only if `p3-mq3` is adopted (D3).

### Runs

- **ConditionalQA:** the 800 test questions, one run each (rep 0), every arm, interleaved as
  in the gate study (seeded order, arm order rotated per question). Output root `<work>/p3`,
  a new work directory, so no key is shared with the gate study.
- **Walker set:** the eight guard questions, three runs each, every arm.
- Same tenants and the same model profile as the gate study (Haiku; the decision model and
  reranker are the deployment's local models). The server is v1.174.0. The Haiku pins of
  `kb/classify`, `kb/search`, `kb/screen`, `kb/walker`, `kb/read` and `kb/annotate` were
  checked against the v1.174.0 static definitions and are unchanged. The tenant state is
  recorded with `KBRAG_HC_STUDY=p3`, which watches the P3 copies.

### Tests (`p3analyze.py`)

For each option, against `p3-base`:

- **ConditionalQA:** condensed F1, option − base, paired over the 800 questions. Bootstrap:
  10,000 resamples, seed 1. The two-sided p is twice the smaller tail share of the bootstrap
  means at or beyond 0, and never below 1/10,000. Holm runs across the five options at a
  family α of 0.05. A test holds when its Holm-adjusted p is below 0.05 and the mean is above 0.
- **Walker guard:** mean cited-document F1 per guard question that has document gold (three
  runs each), option − base. The guard holds when its point estimate is at least −0.02 (the
  RFC's "does not lose more than 0.02 F1 on the other set").
- **Adoption:** an option is adopted only when its test holds, its guard holds, its arm passes
  check 3, both sets are complete for it, and the shared checks pass. "Adopted" means a
  default change goes to the owner as its own PR. Nothing changes the default by itself.
- **Cost:** USD per question beside each option. It is reported, never a gate.

### Instrument checks

- **1. Same corpus (ConditionalQA):** the listing equals the expected set (`precheck.py
  --expected`), taken before the first scored run.
- **2. Annotated before the run:** on both tenants after this amendment's annotator sweep.
  Document coverage must be at least 99% and stale at most 1%. Before the sweep, p7 read
  coverage 0.9885 and stale 0.0093, which fails.
- **3. The first call reranked:** at least 95% of each arm's first-call rows report
  `RERANKED: true`. An arm that fails cannot be adopted.
- **7. Condense extractive:** carried over from the gate study (Amendment 1: share 0.995 on
  800 oracle rows). The condenser, its prompt and its model are unchanged, and P3 runs no
  oracle.
- **8. Retries:** a failed row is retried once (`--retry-failed`). An option missing a row on
  either set is not tested.
- **9. One release:** every row runs on one server version and commit.

A spend stop, a provider violation, or a tenant-state change during the runs fails every
option.

### Smoke test (not scored)

Two development questions (dev-0, dev-1) × six arms ran on 2026-11-29: 12 of 12 ok, every
route `answer`, `FIRST: found`, reranked. SECTIONS was 5, or 10 / 20 for the K arms.
`p3-expand` read 15–17 chunks against `p3-base`'s 5. `p3-mq3`'s tree held
`kbhc/rewrite-p3` on Haiku. Each row cost $0.0002–0.0005.

## Amendment 3 — 2026-11-29 (RFC HC P3: one release per question; written mid-run, before any P3 analysis)

The ConditionalQA runs of Amendment 2 were paused on 2026-11-29 at 1,447 ok rows of 4,800, all
on 1.174.0 (commit d2a40693b), so the owner could move the dev server to 1.175.0. No P3 row had
been scored, condensed or analysed. The owner chose to go on under 1.175.0 rather than start
again, and judged that the release leaves the knowledge-base path alone. The diff agrees: no
change to search, the reranker, the Anthropic driver or code-js. Document gains declared
measures and a scheme-document ACL rule. The arm copies are tenant defs and do not move.

### The change

- **Check 9 is per question.** It passes when every scored question ran all six arms on one
  release (version and commit). Rows may span releases. The paired difference is taken inside
  a question, so a release-wide shift common to all arms cancels. Each option's ConditionalQA
  difference is also reported per release, descriptively. The test still pools the questions.
- **Each row records its release.** `hcarms.py` writes `release` on every row, read at the
  launch's start. It reads the version again every 20 runs and stops (`RELEASE CHANGED`) if the
  server moved. A row written before the field existed takes the release the server reported
  at the start of the launch that wrote it (`versions.jsonl`). All three earlier launches
  started on 1.174.0@d2a40693b.
- **Unfinished questions run again whole.** Before the first launch on the new release,
  `p3supersede.py --apply` moves every row of a question that is not finished on one release
  (some arm lacks an ok row) to `runs/superseded/<arm>.jsonl`. The next launch then runs the
  whole question on the new release. The dry run on 2026-11-29 found 2 such questions
  (train-1127, train-448). Superseded rows are kept, never scored.
- The p7 guard has not started. All of it runs on one release.

Nothing else in Amendment 2 changes: arms, copies, tests, the guard, the budget and the other
checks stand. Tests: `tests/test_hc_p3.py` `TestRelease` (stamping, the stop, a split question
failing check 9 and blocking adoption, two releases passing when each question is on one, the
launch-window fallback) and `TestSupersede`.

### Note to Amendment 3 — 2026-11-29 (a replayed run)

The first launch on 1.175.0 re-ran train-1127 and train-448 under attempt 1. The attempt is part
of each run's idempotency key, so the server returned the runs it already held for those keys:
the 1.174.0 runs cut short at 12:43 came back failed, and `p3-base` train-1127 came back as its
1.174.0 run in a row stamped 1.175.0. Nothing else was affected; every other question kept keys
it had never used.

- `hcarms.py` now counts superseded rows in the attempt number, so a re-run gets a key not used
  before.
- A question whose live row holds a run a superseded row already held is now unfinished for
  `p3supersede.py` and mixed for check 9, so a replay is caught and cannot pass.

After the current launch, `p3supersede.py --apply` sets both questions aside again, and a last
launch runs them under new keys. Tests: `TestReplay` (a re-run gets attempt 2; a replayed run
fails check 9 and is superseded again); each fails without its fix.

## Amendment 4 — 2026-11-30 (RFC HC P4: the fate of `kb/search`; committed before any scored P4 run)

P3 ended on 2026-11-30 with no option adopted (results in the store: `rfc-hc-results`, section
"P3 — the search options"). The owner then opened P4, RFC HC §7: decide D2, whether `kb/search`
stays the escalation step after the first call or is retired in favour of `kb/walker`. RFC
§2.8 and §6.5 make the decision on the escalated questions alone: `kb/search` is retired when
the walker answers them at least as well, at no more cost. The owner made three rulings on
2026-11-30:

- **Questions.** The 43 ConditionalQA test questions that the production setting escalated: an
  ok row with a route starting `answer ->` in the gate study's `kb-first` arm
  (`study/cqa/runs/kb-first.jsonl`, any rep) or in P3's `p3-base` arm
  (`p3/cqa/runs/p3-base.jsonl`, live rows). The selection reads routes only, never scores. The
  list is frozen in `hcconfig.P4_QIDS`. The walker-set questions the same arms escalated
  (p7-q01, p7-q20) run too and are reported apart; they are never part of the rule.
- **Mechanics.** Both loops answer every question directly, three runs each. Re-running the
  first call would often answer the question itself, which leaves nothing to compare. The
  arms therefore skip the first call, and neither gets the ids the first call read.
- **Rule: RFC §2.8 as written.** `kb/search` is retired when the walker's mean condensed F1
  over the 43 questions is at least `kb/search`'s (point estimate, difference ≥ 0), and the
  walker's mean USD per question is no higher. Otherwise `kb/search` stays the escalation
  step (D2's first option). The CI and p are reported but decide nothing.

### Arms

Each arm runs its own tenant-side copy of `kb/ask`: the server's `kb/ask` (v1.175.0) with its
route line fixed (`p4copies.py`). The arms run with `first_call: false`, so the copies differ
only in that line.

| arm | route | what runs | content_sha256 (both tenants) |
|---|---|---|---|
| `p4-search` | `search` | `kb/search`, then `kb/walker` on partial coverage, as an escalated question goes today | `f663bdfb…e257` |
| `p4-walker` | `walker` | `kb/walker` alone | `d56591a6…a66f` |

The classifier still runs in both arms. Its result only feeds the search path's
partial-coverage rule, as it does today.

### Runs

- **ConditionalQA:** the 43 questions, three runs each, both arms, interleaved (seeded order, arm
  order rotated per question). Output root `<work>/p4`.
- **Walker set:** p7-q01 and p7-q20, three runs each, both arms.
- **Work directory and spend:** P3's work directory and P3's spend baseline. The $19 stop
  therefore counts P3 and P4 together (P3 used about $5.4).
- **Tenant state:** recorded with `KBRAG_HC_STUDY=p4`, which watches the copies, `kb/classify`,
  `kb/search`, `kb/screen` and `kb/walker`, in its own file (`tenant_state-p4.json`).
- **Release:** Amendment 3 holds. Every row carries its release, a release change stops the
  runner, and `p3supersede`'s rule applies per question.
- **Smoke test (not scored):** dev-0 and dev-1, one run per arm, under `<work>/p4-smoke`. Both
  routes ran as named.

### Analysis (`p4analyze.py`)

- **Per arm:** each question's score is its mean condensed F1 over its three runs. The arm also
  reports cited-page recall, USD per question, wall time and routes.
- **Difference:** walker − search per question, with a paired bootstrap 95% CI and a two-sided
  p (10,000 resamples, seed 1).
- **The rule needs:** both arms complete (every question, every run ok and condensed); check 2
  (annotated); check 9 (each question's runs of both arms on one release); and no spend stop,
  provider violation or tenant-state change.
- **Walker set:** mean cited-document F1 per arm on the escalated walker questions that have
  document gold. Reported apart.
