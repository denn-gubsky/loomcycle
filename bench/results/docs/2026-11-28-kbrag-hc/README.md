# RFC HC gate study: the first call against today's kb/ask and passage RAG (2026-11-28)

Pre-registration: `bench/docs/kbrag/PREREG-HC.md`, Amendment 0 (before the scored runs) and
Amendment 1 (post hoc, after them). Harness: `bench/docs/kbrag/hc/`. This file gives counts
and scores only; no question, answer or run file is in the repo.

- **Runtime:** loomcycle 1.172.0 @ `ad14d7d81`, the same version at the first and last run of
  each set (check 9).
- **Models:** every model call that costs money went to Claude Haiku 5.5. The decision model
  and embedder are the deployment's free local ones, as in Amendment 0.
- **Sets:** ConditionalQA, the pre-drawn 800 test questions, 5 arms, one run each, plus two
  more runs on a fixed 100 for spread (5,000 runs). p7: the 21 document-gold walker questions,
  4 arms, 3 runs each (288 runs with the 3 topic-gold questions, reported apart).
- **Dates (UTC, 28 Nov):** ConditionalQA 09:14 → 15:29; p7 15:29 → 16:33; condense 16:35 →
  17:13; analysis 17:15. No scored row failed; both retry passes had nothing to rerun.
- **Spend:** $15.26 ledger increase over both tenants since the 27 Nov baseline, against the
  $19 stop (sweep, smoke, tuning, the scored runs and the condense pass).

## Verdict

**Registered result: all three tests are void, so the gate is closed.** Check 7 failed on
ConditionalQA, which voids T1 and T2. Check 1 failed on p7, which voids T3. That verdict is
not changed after the fact.

**Neither failure is the fault the check guards against** (Amendment 1 has the detail).
Check 7 scored the reader's `ANSWER:` line against short gold answers, but the bundle's
`kb/read` writes a sentence there, so the check could not pass with this reader. Check 1
failed because `rag-lc` cited two tenant documents that were in the corpus snapshot and that
the filter leaves out (the ontology and one memory document). The corpus did not change, and
`rag-lc` is not one of the arms T3 compares.

**Exploratory reading (Amendment 1, post hoc, owner ruling):** with those two checks replaced
by ones that can fail (both pass), **T1, T2 and T3 all hold and the gate would open.** This
is evidence for the P2 decision, not a registered result.

| test | comparison | diff | 98.33% CI | bound | registered | Amendment 1 |
|---|---|---|---|---|---|---|
| T1 | kb-first − rag-lc, condensed F1, CQA 800 | +0.0042 | [−0.0134, +0.0221] | −0.02 | void (check 7) | holds |
| T2 | kb-first − kb-today, condensed F1, CQA 800 | +0.0833 | [+0.0535, +0.1144] | 0 | void (check 7) | holds |
| T3 | kb-first − kb-today, cited-document F1, p7 21 | −0.0452 | [−0.0998, −0.0016] | −0.10 | void (check 1) | holds |

T3 holds by a margin of 0.0002 on its lower bound. Its point estimate (−0.045) is above the
−0.05 stop point, so the gate rule's T3 clause is met either way. Question by question: T1 92
wins / 98 losses; T2 212 / 108; T3 8 / 13.

## ConditionalQA (800 test questions)

| arm | EM | F1 | F1 yes/no (429) | F1 span (371) | cited-page recall | $/question | wall s |
|---|---|---|---|---|---|---|---|
| `kb-today` | 0.471 | 0.594 | 0.729 | 0.437 | 0.943 | 0.0030 | 22.1 |
| `kb-first` | 0.536 | 0.677 | 0.820 | 0.512 | 0.960 | 0.0006 | 25.3 |
| `kb-today+answer-first` | 0.499 | 0.633 | 0.792 | 0.450 | 0.953 | 0.0030 | 18.3 |
| `rag-lc` | 0.534 | 0.673 | 0.814 | 0.509 | 0.954 | 0.0003 | 20.0 |
| oracle | 0.548 | 0.689 | 0.815 | 0.542 | 0.958 | 0.0002 | 1.6 |

- **Routes.** `kb-first` answered on the first call in 761 of 800 questions and escalated on
  37 (4.6%, all "not found"); 2 went to survey. `kb-today` searched on 786, walked on 13.
- **Cost check:** `kb-first` $0.0006 against `kb-today` $0.0030 per question, inside the 0.5×
  limit. It holds.
- **Spread** (the fixed 100, three runs each), mean per-question F1 range: `kb-today` 0.198,
  `kb-first` 0.097, answer-first 0.113, `rag-lc` 0.119, oracle 0.071.
- **Secondary (reported):** `kb-today+answer-first` − `kb-today` +0.040 [+0.013, +0.067]
  (holds); `kb-today+answer-first` − `kb-first` −0.044 [−0.069, −0.019].

## p7 (21 document-gold questions × 3 runs)

| arm | cited-document F1 | $/run |
|---|---|---|
| `kb-today` | 0.541 | 0.0236 |
| `kb-first` | 0.496 | 0.0216 |
| `kb-today+answer-first` | 0.553 | 0.0236 |
| `rag-lc` | 0.139 | 0.0006 |

- **Cost check:** `kb-first` $0.0216 against `kb-today` $0.0236 per run, inside the 1.1× limit.
  It holds.
- **Secondary (reported):** answer-first − `kb-today` +0.012 [−0.012, +0.041]; `rag-lc` −
  `kb-today` −0.402 [−0.486, −0.312] (21 losses of 21).

## Instrument checks

| check | ConditionalQA | p7 |
|---|---|---|
| 1 same corpus | pass (652 = 652, no hit outside) | **fail**: 2 cited documents outside the filtered corpus (both in the snapshot) |
| 1 under Amendment 1 | pass | pass (no document new since the snapshot) |
| 2 annotated | pass (coverage 1.0, stale 0) | pass (0.991, stale 0.002) |
| 3 first call without annotations | pass (1,598 rows) | pass (89 rows) |
| 4 first call reranked | pass (100%) | pass (100%) |
| 5 rag-lc retrieval > 10× chance | pass (0.954 vs 0.077) | — |
| 6 oracle above rag-lc | pass (0.689 vs 0.673) | — |
| 7 condense faithful | **fail**: condensed 0.689 vs direct 0.246 (bound 0.03) | — |
| 7 under Amendment 1 | pass: 796 of 800 extractive (0.995 ≥ 0.97) | — |
| 8 every run answered | pass | pass |
| 9 one release | pass (1.172.0) | pass (1.172.0) |

## Reproduce

```
python3 -I bench/docs/kbrag/hc/hcanalyze.py --out <work>/study
```

It prints the registered reading first and the Amendment 1 reading after it.

## P3 — the search options (2026-11-30)

Pre-registration: Amendment 2 (the arms and the adoption rule, before any scored P3 run),
Amendment 3 and its Note (one release per question, written mid-run, before any P3 analysis).
Harness: `bench/docs/kbrag/hc/` (`hcarms.py`, `hccondense.py`, `p3analyze.py`, `p3supersede.py`).

- **Arms:** `p3-base` (today's defaults) against five options: `p3-k10` and `p3-k20` (search
  limit), `p3-pool26` (decision pool 20→26), `p3-expand` (one-hop expand, P3c), `p3-mq3`
  (multi-query through `kb/rewrite`, P3d). Tenant-side copies `kbhc/ask-p3-*` →
  `kbhc/answer-p3-*`.
- **Sets:** ConditionalQA, the 800 test questions, 6 arms, one run each (4,800 runs). p7 guard:
  the questions the study's `kb-first` sent to the first call, 6 arms, 3 runs each (144 runs);
  7 of the 8 drawn count for the guard.
- **Runtime:** ConditionalQA started on 1.174.0 @ `d2a40693b` and finished on 1.175.0 @
  `f15c172f0` (the owner's dev upgrade; the release does not touch the KB code). Under
  Amendment 3 each question ran whole on one release: 240 questions on 1.174.0, 560 on
  1.175.0. p7 ran on 1.175.0 only.
- **Dates (UTC):** ConditionalQA 29 Nov 10:15 → 30 Nov 10:52 (a dev 502 outage, a client
  memory reap and the release pause in between); p7 30 Nov 10:52 → 11:40; condense and
  analysis after.
- **Rows set aside:** 29 rows of unfinished questions moved to `runs/superseded/` by
  `p3supersede.py`; 3 questions (train-1127, train-448, train-1781) re-ran after the replay fix
  (#3093) gave them fresh run keys.
- **Models and spend:** Claude Haiku 5.5 for every paid call. About $5.4 ledger increase for
  P3, against the $19 stop.

### Verdict

**No option is adopted; today's defaults stay.** No option showed a ConditionalQA gain over
`p3-base`; every point estimate is below it. Multi-query (`p3-mq3`) is significantly worse
(−0.027, Holm p 0.015). `p3-k20`, `p3-expand` and `p3-mq3` also lost more than 0.02 on the
p7 guard. No default-change PR follows, and P3e (which waited on `p3-mq3`) is not built.

| option | CQA F1 diff | 95% CI | p | p (Holm) | wins / losses | p7 guard diff | adopted |
|---|---|---|---|---|---|---|---|
| `p3-k10` | −0.0104 | [−0.0268, +0.0058] | 0.216 | 0.854 | 112 / 108 | −0.016 | no: no CQA gain |
| `p3-k20` | −0.0083 | [−0.0235, +0.0072] | 0.298 | 0.854 | 106 / 112 | −0.037 | no: no CQA gain; guard lost > 0.02 |
| `p3-pool26` | −0.0088 | [−0.0255, +0.0075] | 0.304 | 0.854 | 93 / 115 | +0.049 | no: no CQA gain |
| `p3-expand` | −0.0106 | [−0.0267, +0.0059] | 0.214 | 0.854 | 108 / 126 | −0.022 | no: no CQA gain; guard lost > 0.02 |
| `p3-mq3` | −0.0269 | [−0.0450, −0.0095] | 0.003 | 0.015 | 106 / 121 | −0.034 | no: significantly worse; guard lost > 0.02 |

`p3-pool26` is the only option ahead on the p7 guard (+0.049 on 7 questions). The rule decides
on ConditionalQA, so it is not adopted; it is a candidate for a later, document-gold test.

### P3 arms

| arm | CQA F1 | F1 span (371) | F1 yes/no (429) | $/question | first call reranked | p7 guard F1 | $/run |
|---|---|---|---|---|---|---|---|
| `p3-base` | 0.6925 | 0.5118 | 0.8487 | 0.0006 | 1.000 | 0.4313 | 0.0195 |
| `p3-k10` | 0.6821 | 0.5104 | 0.8306 | 0.0006 | 0.999 | 0.4157 | 0.0155 |
| `p3-k20` | 0.6842 | 0.5050 | 0.8392 | 0.0008 | 0.998 | 0.3941 | 0.0148 |
| `p3-pool26` | 0.6837 | 0.4977 | 0.8445 | 0.0005 | 0.999 | 0.4802 | 0.0207 |
| `p3-expand` | 0.6819 | 0.4959 | 0.8427 | 0.0007 | 1.000 | 0.4095 | 0.0158 |
| `p3-mq3` | 0.6655 | 0.4944 | 0.8135 | 0.0007 | 0.998 | 0.3972 | 0.0160 |

`p3-base` matches the gate study's `kb-first` (CQA F1 0.6925 against 0.677 there, EM 0.555,
cited-page recall 0.956); it answered on the first call in 765 of 800.

**By release (descriptive only, Amendment 3):** the CQA diff on the 240 questions run on
1.174.0 and the 560 on 1.175.0 — `p3-k10` −0.012 / −0.010, `p3-k20` −0.005 / −0.010,
`p3-pool26` −0.009 / −0.009, `p3-expand` −0.036 / +0.000, `p3-mq3` −0.037 / −0.023.

### P3 instrument checks

| check | ConditionalQA | p7 guard |
|---|---|---|
| 2 annotated | pass (coverage 1.0, stale 0) | pass (0.991, stale 0.002) |
| 3 first call reranked | pass (0.998–1.0 per arm) | — |
| 9 one release per question (Amendment 3) | pass (240 on 1.174.0, 560 on 1.175.0, 0 mixed) | pass (8 on 1.175.0) |
| coverage | 4,800 of 4,800 ok | 144 of 144 ok |

### P3 reproduce

```
python3 -I bench/docs/kbrag/hc/p3analyze.py --out <work>/p3
```

## P4 — the fate of `kb/search` (2026-11-30)

Pre-registration: Amendment 4 (committed before any scored P4 run, PR #3113). Harness:
`p4copies.py`, `hcarms.py`, `hccondense.py`, `p4analyze.py`.

- **Question:** D2. Does `kb/search` stay the escalation step after the first call, or is it
  retired for `kb/walker`? The rule is RFC §2.8 as written: retire it when the walker's mean
  condensed F1 on the escalated questions is at least `kb/search`'s, at no more cost per
  question.
- **Questions:** the 43 ConditionalQA test questions the production setting escalated
  (`hcconfig.P4_QIDS`), three runs per arm, both loops answering directly (no first call).
  Walker set: p7-q01 and p7-q20, three runs each, reported apart.
- **Runtime:** 1.175.0 @ `f15c172f0` for every row. Claude Haiku 5.5 for every paid call.
- **Dates (UTC, 30 Nov):** ConditionalQA 15:30 → 15:46; p7 15:46 → 15:47; then condense and
  analysis. 270 runs, none failed.
- **Spend:** P3 and P4 together about $6.9 over the P3 baseline, against the $19 stop.

### P4 verdict

**`kb/search` stays the escalation step (D2's first option).** The walker scores below it and
costs more per question, so both parts of the rule fail. Nothing in the bundle changes: today's
routing already escalates to `kb/search`.

| walker − search, CQA F1 (43 questions × 3 runs) | 95% CI | p | wins / losses | retire `kb/search` |
|---|---|---|---|---|
| −0.065 | [−0.122, −0.010] | 0.019 | 7 / 15 | no: the walker scores lower and costs more |

| arm | questions | CQA F1 (mean of 3 runs) | cited-page recall | $/question | wall s | p7 F1 | p7 $/run |
|---|---|---|---|---|---|---|---|
| `p4-search` | 43 | 0.320 | 0.830 | 0.0035 | 13.1 | 0.274 | 0.0057 |
| `p4-walker` | 43 | 0.255 | 0.814 | 0.0042 | 14.3 | 0.429 | 0.0035 |

- **Routes:** `p4-search` stayed with `kb/search` in 126 of 129 runs and went on to the walker on
  partial coverage in 3. `p4-walker` walked in all 129.
- **Walker set (reported only):** only p7-q01 has document gold, so its p7 F1 is a single
  question. The walker is ahead on it, which fits what the walker is built for: listing and
  corpus questions over the document tree. The walker stays reachable through the dated and
  listing rules, `kb/survey`, partial coverage after a search, and `depth: deep`.
- **These are hard questions:** about 0.32 F1 against 0.69 for the first call on all 800. They
  are the ones the first call could not answer.

### P4 instrument checks

| check | result |
|---|---|
| 2 annotated (re-run before P4) | pass (coverage 1.0, stale 0) |
| 9 one release per question | pass (43 on 1.175.0, 0 mixed) |
| coverage | 258 of 258 CQA and 12 of 12 p7 runs ok; 129 + 129 condensed |
| spend stop, provider violation, tenant-state change | none |

### P4 reproduce

```
python3 -I bench/docs/kbrag/hc/p4analyze.py --out <work>/p4
```
