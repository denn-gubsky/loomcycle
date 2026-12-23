# Reviewing relations

[Documents](../DOCUMENTS.md)

## Reviewing proposals in bulk

One pass over a corpus can propose a thousand relations, and ruling on them one `accept_statement` at a time does not scale. The review queue has its own routes for ruling on a set at once, dry run first, as one recorded and undoable unit.

**The queue.** `GET /v1/_statements/review` is `list_statements` over the tenant scope (`scope=user` for your own), with every filter above as a query parameter (`method` is the method prefix; `kinds` may repeat or be comma-separated; `created_before` / `created_after` take unix nanoseconds or an RFC 3339 timestamp) plus `summarize`, `limit`, `after` and `order`. Start with the summary to see what is there:

```bash
curl -sS "localhost:8080/v1/_statements/review?summarize=true" -H "Authorization: Bearer $TOKEN"
```

```json
{"tenant": "acme", "scope": "tenant", "statements": [], "total": 1393,
 "summary": [{"kind": "cites", "method": "rule:citation", "from_path_prefix": "/board/regulatory-external", "judge_verdict": "", "count": 1118}, …]}
```

**A bulk ruling.** `POST /v1/_statements/rule` takes `{action: accept | reject | demote, ids: [...] | filter: {...the queue's filters...}, reason, dry_run, expect_count, max}`. Name the statements by `ids` or by `filter`, not both; an empty filter is the whole queue (proposals, unless `filter.status` names another status).

- **Dry run by default.** It returns `matched` (what the selection matches that you may read), `selected` (the part this call considers: at most `max`, default and ceiling 1000, the first in the queue's order, newest first), `skipped` (of those, the ones you may not rule on: counted, never named), `to_rule`, a `sample` of 20 as the queue renders them, and the `breakdown` by kind and method. A statement the real call will refuse — a rejected one named in a bulk accept by `ids` — is left out of `to_rule`, the sample and the breakdown and reported as the real call reports it, in `items` (`not_a_proposal`) and `failed`; `matched` still counts it. Nothing changes.
- **The real call** is `dry_run: false` with `expect_count` equal to the dry run's `matched`. If the queue changed in between it is refused with `queue_changed` (409) and nothing is ruled: run the dry run again. Over 1000 matches, each call rules the next 1000.
- **Each statement is ruled exactly as `accept_statement` / `reject_statement` rules it**, with the same checks, and with a result per statement in `items` (`status`, or `error`: `not_a_proposal`, `statement_changed`, `characteristic_violation`, `not_found`, `failed`). One failure does not stop the rest. Each is ruled from the status the selection read it in: one ruled on since — another operator rejected the proposal a bulk accept selected — is left as it is and reported `statement_changed`. A bulk accept by `ids` never reverses a rejection: a named statement that is rejected (the real call selects again, so a rejection made after the dry run counts) is left rejected and reported `not_a_proposal`; to reverse rejections in bulk, select them with `filter.status: rejected`. A bulk reject by `ids` is unchanged. `reason` is required to reject, and is recorded on each statement as its `judge_reason`.
- **Provenance.** Each statement a bulk ruling rules records `ruled_by: bulk:<ruling_id>`; a single `accept_statement` / `reject_statement` records `ruled_by: operator:<subject>` (the bare `operator` with no principal). `judged_by` still reads `operator`. The result carries `ruling_id`.
- **Audit.** Each real ruling writes one record to the audit log (`LOOMCYCLE_AUDIT_LOG_PATH`): action `statement_ruling`, who (from the token), the tenant, the ruling id, accept or reject, the filter or the ids, the reason and the counts. The scope also keeps the ruling itself (`statement_rulings`), which is what an undo reads. A dry run is not audited.

```bash
curl -sS -X POST localhost:8080/v1/_statements/rule -H "Authorization: Bearer $TOKEN" \
  -d '{"action":"accept","filter":{"method":"rule:citation","kind":"cites"}}'
# {"matched": 1118, "selected": 1000, "skipped": 0, "to_rule": 1000, "sample": [...], "breakdown": [...], "dry_run": true, ...}
curl -sS -X POST localhost:8080/v1/_statements/rule -H "Authorization: Bearer $TOKEN" \
  -d '{"action":"accept","filter":{"method":"rule:citation","kind":"cites"},"dry_run":false,"expect_count":1118}'
# {"ruling_id": "6f2c…", "ruled": 1000, "failed": 0, "items": [...], ...}
```

**A bulk demote.** `action: demote` takes live asserted statements back to `proposed`, so a whole set a rule or a policy put in force — every placement of one method under one path, say — goes back to review together. It takes the same `ids` or `filter` (whose `status` is `asserted`, and may be nothing else; an empty `status` reads as `asserted`), the same dry run, `expect_count` and `max` (1000), and needs `reason`, which is recorded on each statement as `maintain_statement` `demote` records it (`judge_reason`, `judged_at`, `judged_by: operator`). A statement a person wrote is left and reported `statement_manual`, one an operator ruled on `statement_operator_ruled`, and one that is not live and asserted `not_asserted`. It is an admin's or a tenant operator's alone (`forbidden` for a member, even holding `review`) and is audited like any ruling (`statement_ruling`, action `demote`). A demote is not reverted: to undo it, accept its statements again.

**Undo.** `POST /v1/_statements/revert {ruling_id}` (a bulk ruling's, or a [review policy's](#review-policies)) returns each statement that ruling ruled to the status it had before (a proposal goes back to `proposed`, with its earlier ruling fields), but only while nothing has changed it since: no new or moved evidence, no maintenance (`maintain_statement`), no judge, no later ruling. A rejected statement's tombstone goes with it, so the relation can be proposed again. An accepted correction that retired its original brings the original back with it, in one write, only while the original is still exactly as the acceptance left it; otherwise neither changes and the correction is reported `changed`. Statements that changed are listed with `error: changed` and left as they are. Each revert writes a `statement_ruling_revert` audit record. An unknown ruling is `ruling_not_found` (404).

**Finding a ruling again.** `GET /v1/_statements/rulings` lists the scope's bulk rulings and their reverts, newest first (`limit`, default 20, at most 100; `after` is the previous page's `next_cursor`), so an undo does not depend on keeping the ruling's answer. Each entry: `id`, `action` (`accept`, `reject`, `policy` for a review policy's application, `judge` for a judge run's rulings — `selector.judge` `{run_id, agent}` — or `revert` for a revert), `ruled_by`, `actor` (the subject that made the call), `reason`, `selector` (the `filter`, or `ids_count` — never the ids, so no statement is named; `reverts` on a revert), `matched` / `ruled` / `failed` / `skipped` (on a revert, `ruled` is what it reverted and `failed` what had changed), `created_at`, and `reverted` with `reverted_at` and `reverted_by` (the latest revert's id, itself an entry). An operator sees every ruling of the scope; a member only the ones it made. A revert answers its own `revert_id`, and is not itself undone.

Each summary group carries `filter`: the summary's own filter narrowed by the group's `kind_exact`, `method_exact`, `from_path_prefix` (or `from_unfiled`) and judge verdict (or `has_judge_verdict: false`). It selects exactly the group's `count`; pass it to a ruling as it is, or back to the queue as query parameters.

**Who may rule.**
- An admin (any tenant, with `?tenant=` or the body's `tenant`) or a tenant operator in its own tenant. Each statement also needs `write` on its from-document and `link` on both ends (the single ruling's question).
- A member holding the access-control action `review` on the from-document's path, e.g. `{"effect":"allow","actions":["review"],"resources":["document:tenant:/board/**"]}`. `review` is in no member baseline and implies nothing else: the member also needs `read` to see the queue rows. A member with no `review` grant anywhere is refused (`forbidden`, 403); one ruling across paths rules where it holds `review` and only counts the rest. A member's single `accept_statement` / `reject_statement` on a tenant statement asks the same grant. The console's Review page is shown only to an operator or a member holding `review` somewhere.
- An isolated user and a token limited to certain agents are refused, and no ruling is reachable from inside a run.
- A member's single `accept_statement` / `reject_statement`, `accept_classification`, `maintain_statement` and `lease` work in its own user scope; another subject's, the `agent` scope and (without a `review` grant for the two rulings) the tenant scope are an operator's, as is a tenant-scope `define_type`. Confirming the ontology, adopting a standard type into it and accepting or rejecting a proposal (`POST /v1/_ontology`, `/adopt`, `/proposals`) are refused a member (`403`); it reads the ontology and proposes with `propose_entity` / `propose_subject`.

**Another subject's user documents.** With `scope=user`, every review route (queue, rule, revert, rulings) takes `scope_id`, the subject whose user documents to act on — the subject picker's choice. Only an admin, or a tenant operator within its own tenant, may name another subject; a member naming anyone but itself is refused `forbidden`, and so is a tenant operator that also names another `tenant`. The ruling is recorded as the caller's own (`actor`, `ruled_by`), and its audit record names the scope's subject (`ruling_scope_id`). `scope_id` with the tenant scope is `invalid_request`.

The same operations, over the same rules: the gRPC `ListReviewQueue`, `RuleStatements`, `RevertRuling` and `ListRulings` RPCs (a statement travels as its JSON; see [GRPC.md](../GRPC.md)), the MCP `review` tool (ops `queue`, `rule`, `revert`, `rulings`; see [MCP_SERVER.md](../MCP_SERVER.md)), and the clients' `listReviewQueue()` / `ruleStatements()` / `revertRuling()` / `listRulings()` (TypeScript) and `list_review_queue()` / `rule_statements()` / `revert_ruling()` / `list_rulings()` (Python). Refusals carry the same code everywhere: `invalid_request`, `forbidden`, `queue_changed`, `ruling_not_found`, `unavailable`.

## Review policies

Most proposals follow rules an operator would apply by hand: a citation a rule matched, with its quote found in the text, is right. A review policy writes those rules down, in the tenant ontology, so they version and confirm with the vocabulary they rule on. It is a root chunk of the ontology document whose first line is `@section review` (conventionally titled Review); each list item in its body is one rule. Only an operator (an admin, or a tenant operator in its own tenant, outside a run) writes it: a member, like an agent, may only add a proposed chunk to the ontology document, and a proposed or rejected chunk is never read as a section, whatever its first line says.

```markdown
## Review
@section review
judge_floor: 0.85

- accept kind:cites,repeals method:rule:citation when quotes:resolved self:false target:held|placeholder
- accept kind:subject method:classify when rule:matched
- reject kind:elaborates method:extractor:relate when confidence<0.6
- judge  kind:elaborates,uses_term floor:0.9 mode:recommend
- human  *
```

This is a first policy as one production tenant wrote it, plus two illustrative rules: the rule-made citations and repeals between two documents, with their quotes found, need no person; classify's rule-matched subject tags neither; everything else waits for a person.

**Grammar.** `<action> <selectors> [when <conditions>] [options]`.
- **Actions:** `accept`, `reject`, `judge` (leave it for the judge agent, marking it `attributes.review_route: judge`), `human` (leave it for a person).
- **Selectors:** `kind:a,b` (the kinds, exactly: a sub-kind is not included, so name it), `method:<m>` (exact, or a prefix ending in `*`, as `rule:*`), or `*` (every proposal). A rule names at least one.
- **Conditions**, all of which must hold: `quotes:resolved` (it has evidence, and every quote is in a chunk and not stale); `self:true|false` (both ends in one document, or not); `target:held|placeholder|subject|concept` (the to-end is a document the scope holds, a placeholder filed for a cited work not yet held, a subject node, or a concept of the ontology's schemes); `rule:matched` (a rule made it, not a model: a `rule:` method, or classify's class rules or instance patterns, recorded as `attributes.classified_by: rules`; a tag the neighbours' vote decided is not rule-matched); `confidence<x`, `<=x`, `>x`, `>=x` (the writer's own confidence). A fact that cannot be known (an end whose chunk is gone, no confidence) meets no condition that asks it.
- **Options** of `judge`: `floor:<0..1>` (the verdict confidence the judge needs to rule; the section's `judge_floor`, default 0.85, otherwise) and `mode:rule|recommend`.
- `judge_audit: <x>` (0 < x <= 1, default 0.1) is the share of each judge run's acceptances marked for a person's audit; at least one per run is marked. `0` is an issue of the section: the audit cannot be turned off while the judge rules (write `mode:recommend` instead).
- `# comment` ends a line; prose, the `@section` line and examples in a code block are not read.

**Order and failure.** The first rule that matches decides; a proposal no rule matches waits for a person. A rule the runtime cannot read, an empty section, a bad `judge_floor` or `judge_audit`, or a chunk under the section leaves the **whole** policy unapplied — every proposal waits for a person — and is reported by `describe_ontology` in `issues`, beside the parsed policy (`review`). A draft ontology governs nothing.

**`@auto_assert`.** Without a Review section a kind's `@auto_assert` works as it always has, and is shorthand for `accept kind:<kind> method:rule:* when quotes:resolved`; `describe_ontology` shows that implied policy. With a Review section, the section is the whole policy and `@auto_assert` does not apply (reported as an issue): write the rule there.

**When it runs.**
- **As a proposal is filed** (`propose_statement`, `classify`): `accept` and `reject` rule it as an operator's accept or reject would, with the rule as the reason, and the statement records `ruled_by: policy:<rule>@<ontology version>` (`judged_by: policy`); `judge` and `human` leave it proposed. The answer carries `ruled_by`, `ruling_id` or `review_route`. A correction (`id`) is never ruled by the policy.
- **On demand over the queue**: `POST /v1/_statements/apply_policy`, below.

**A policy's ruling is not a person's.** It sets no `operator_ruled_at`, so a statement the policy accepted stays a code agent's to maintain, as an auto-asserted one is. **A policy rejection is a verdict on that proposal, not a tombstone on the relation:** a later proposal or link of the same relation reopens it as a proposal, and the policy evaluates it again — rejected again if it still matches, decided anew if its facts changed. Only a person's rejection refuses the relation.

**Undo.** The policy's rulings at filing are recorded as one ruling per run (and per ontology version and action), so `revert_ruling` with that ruling id undoes what the policy ruled on a run's proposals together; `get_edge` names the ruling (`ruling_id`) of a policy-ruled statement, and the rulings listing (`GET /v1/_statements/rulings`) shows it with `selector.policy` `{version, run_id}`. As for a bulk ruling, only statements nothing changed since are restored. Revert after changing the policy: a proposal filed again is ruled again.

**Applying it to the queue.** `POST /v1/_statements/apply_policy` takes `{filter?, dry_run?, expect_count?, max?, scope?, scope_id?}` (the queue's filters, exact selectors included; `filter.status`, if set, must be `proposed`; `scope_id` with `scope: "user"` names another subject's user scope, as for the other review requests). An application lists among the rulings as action `policy`, with `selector.policy` `{version, source}`.
- **Dry run by default:** `matched` (the proposals the filter selects that you may read), `skipped`, what the policy would do (`accept`, `reject`, `judge`, `human`), the count per rule in `rules` (rule `0` is no rule matched), `to_rule`, `deferred` and a `sample` of 20 with each one's `review_rule` and `review_action`. Nothing changes.
- **The real call** is `dry_run: false` with `expect_count` equal to the dry run's `matched` (`queue_changed` otherwise). It rules at most `max` (default and ceiling 1000) accepts and rejects in the queue's order, newest first, as ONE ruling (`ruling_id`, undone by `POST /v1/_statements/revert`), and sets or clears the judge routing of the rest (`marked`). One call evaluates at most 10,000 proposals; narrow a larger selection with the filter.
- **Who:** an admin or a tenant operator, holding `write` on each statement's from-document and `link` on both ends. A member is refused (`forbidden`) even holding `review`: the policy is the operator's decision. Each real call writes one `statement_policy_ruling` audit record.
- `invalid_request` when no policy is in force (no confirmed ontology) or the Review section has issues.

```bash
curl -sS -X POST localhost:8080/v1/_statements/apply_policy -H "Authorization: Bearer $TOKEN" -d '{"filter":{"from_under_path":"/board"}}'
# {"source": "review", "version": 14, "matched": 1393, "accept": 1393, "to_rule": 1000, "deferred": 393, "rules": [...], "dry_run": true, ...}
curl -sS -X POST localhost:8080/v1/_statements/apply_policy -H "Authorization: Bearer $TOKEN" \
  -d '{"filter":{"from_under_path":"/board"},"dry_run":false,"expect_count":1393}'
# {"ruling_id": "9d1e…", "ruled": 1000, "deferred": 393, ...}
```

The same operation: the gRPC `ApplyReviewPolicy` RPC, the MCP `review` tool's `op: apply_policy`, `applyReviewPolicy()` (TypeScript) and `apply_review_policy()` (Python).

## The judge agent

A `judge` rule hands a proposal to a judge instead of a person. The judge is `kb/judge` in the [knowledge-base bundle](../../bundles/knowledge-base/README.md): a code agent that reads what a reviewer would see — both ends' documents and passages with their titles and types, the evidence quotes **read back from the chunks they cite** (never the proposal's own copy), and the kind's meaning, domain and range — asks a model (`kb/judge-verdict`, tier `middle`) for `accept`, `reject` or `unsure` with a confidence and one sentence of rationale, and hands the verdicts to the Document op `judge_statements`. The op, not the agent, decides what a verdict may do. A `subject` proposal with no quotes (a classifier model's, from `classify`), or whose only quote is the document's title (`node_stats` assign and misfits, methods `rule:assign` and `rule:centroid`), is judged on the document's opening instead: its root and first sections, about 2,000 characters, beside what the topic means. Any other proposal without evidence is skipped (`no_evidence`).

**Who may record verdicts.** Only a run whose agent definition lists `judge` in `statement_methods` (code-js only, so no model calls the op itself). `judge` stamps no method: it does not make the agent a statement maintainer (`maintain_statement`, the document lease). An operator rules from the review queue, never through this op.

**What a verdict does.** Every verdict is recorded on its statement as `attributes.judge` — `{verdict, confidence, rationale, outcome, run_id, judged_at, floor?, agent?, model?, verdict_run_id?}` (`model` and `verdict_run_id` only when the verdict came from a run the judge run spawned). Then:
- **It rules** when the policy routes the proposal to the judge now (it carries `review_route: judge` AND a `judge` rule decides it), in `rule` mode, at or above that rule's floor (`floor:`, else `judge_floor`, default 0.85), and where the run may rule as an operator would (`write` on the from-document, `link` on both ends). `accept` asserts it and `reject` rejects it, as `ruled_by: judge:<run id>`, `judged_by: judge`, with **no operator mark**: like a policy's, a judge's rejection is a verdict on that proposal, not a tombstone, and its acceptance stays a code agent's to maintain. A floor in the call does not exist: the policy's is the only one.
- **It is only recorded** — the proposal waits for a person, its verdict shown — when the confidence is under the floor (`below_floor`), the verdict is `unsure`, the run may not rule there (`not_permitted`), the call or the rule says recommend (`recommend`, from `write: recommend` or `mode:recommend`), or the policy does not route it to the judge (`not_routed`: an on-demand pass over another filter only ever recommends; an operator turns recommendations into rulings with a bulk ruling filtered by `judge_verdict`).
- **It is refused**, with nothing recorded: a statement an operator ruled (`operator_ruled`), one that is not a proposal, one that already carries a verdict (`already_judged`: a statement is judged once, so a run cannot ask again until a verdict clears the floor, and a reverted ruling is not ruled again), and one that does not exist or that the run may not read (`not_found`).

**One ruling per run.** Every ruling of one judge run, over all its calls, is one ruling (action `judge`), listed by `GET /v1/_statements/rulings` with `selector.judge` `{run_id, agent}` and undone together by `revert_ruling`. The verdicts stay on the statements after a revert. A later proposal of a judge-rejected relation reopens it with its verdict cleared, to be judged afresh.

**The audit sample.** Because the judge rules by default, each run marks a random share of its acceptances (`judge_audit`, default 0.1, at least one) with `attributes.judge.audited: pending`. List them with `status: asserted` and `judge_audit: pending` (the queue's filters, on every transport). A person settles each with the ordinary rulings: `accept_statement` (or a bulk accept) **confirms** it — it stays asserted and becomes a person's ruling — and `reject_statement` (or a bulk reject, with a reason) **overturns** it — a person's rejection, a tombstone. Either records `audited: confirmed | overturned` with `audited_by` and `audited_at` on the verdict, so the agreement between judge and person can be counted. Any judge acceptance, sampled or not, can be confirmed or overturned this way; no other asserted statement can, and no machine ruling settles one. Reverting a bulk confirmation restores the pending sample.

**The agreement report.** `GET /v1/_statements/agreement` (`?scope`, `?scope_id`, `?tenant`, as the queue) counts, per kind and in `total`: `accepted` (every judge acceptance, still the judge's or settled by a person), `sampled` (of them, marked for audit), `pending`, `confirmed`, `overturned`, and `agreement` = confirmed ÷ (confirmed + overturned), absent until one is settled. **Only the sample counts toward the rate:** an acceptance a person settled unprompted was picked because someone doubted it, so it is counted as accepted and nothing more. Settling a sampled acceptance records `sampled: true` on the verdict, so it stays counted after the ruling re-attributes the statement. The report is an operator's (a member is refused, `forbidden`): its counts span documents a member may not read. The console's Review page shows it under "Judge agreement", offers a link to the pending sample, and gives each sampled acceptance **Confirm** and **Overturn** buttons; its "judge audit" filter selects the sample by state.

**The queue's judge filters.** `review_route: judge` selects the proposals routed to the judge; `judge_audit: pending | confirmed | overturned` a judge's acceptances by their audit state (pair it with `status`). Both are list_statements filters and review-queue filters on HTTP (query parameters), gRPC (`ReviewQueueFilter.review_route` / `judge_audit`), the MCP `review` tool and the clients.

**Prompt injection.** Quotes are document text, so the judge's prompt carries them as data blocks whose delimiters are broken inside the text, and the model's reply is only read as `{verdict, confidence, rationale}`. The judge can only accept or reject proposals that already exist, never create, edit or re-point one; a hostile document can at worst get a proposal accepted, which the floor, the policy's choice of kinds, the one-ruling undo and the audit sample bound.

## Code agents that maintain relations

A links pass (find citations in imported text, propose the relations, keep them true as the documents change) is deterministic work, so it runs as a `provider: code-js` agent. Three pieces make that safe.

**`statement_methods`** (an agent definition field; see `docs/CONFIGURATION.md` §7) lists the method kinds the agent's runs may stamp: `rule`, `extractor`, or both. A run then names its method per write: `method: "rule:citations"`. A third value, `judge`, stamps nothing: it lets the agent's runs record verdicts through `judge_statements` ([the judge agent](#the-judge-agent)), and alone does not grant `maintain_statement` or the lease. Two more values, `link` and `remember`, are for any provider and stamp nothing either: `link` lets the run's relations in the tenant scope be asserted rather than filed for review ([What a statement is](relations.md#what-a-statement-is), its **Methods** table), and `remember` lets it call `remember` ([Facts and documents](relations.md#facts-and-documents)).

- **code-js only** (`rule`, `extractor`, `judge`). A `rule:` method claims that code made the relation, and only a code-js body is code. The field is refused at config load and at AgentDef create/fork for any other provider, and a model-driven definition that reached a run some other way holds no grant.
- **Fork narrows, never widens.** A new definition authored from a run may list only methods its author may stamp; a fork may list only what the version it forks already holds, even when the author holds more. The grant is what lets a rule's writes skip review (auto-assert), so the operator chooses which bodies hold it.
- Not per-run overridable, and a sub-agent holds only its own definition's grant. Authority, not content: not part of `content_sha256`.
- `method` is taken by `propose_statement`, `maintain_statement` and `upsert_chunk` (for its `relation`). A malformed method, or one outside the grant, is refused with `method_not_granted`; `link_chunks` refuses a method outright. Without the grant, every relation an agent writes is `manual`.

**`maintain_statement`** is the upkeep of a relation that already exists. It never asserts one (acceptance is an operator's) and never deletes one or an evidence row. It is open to a code agent holding statement methods and to an operator session.

| action | effect |
|---|---|
| `verify` | stamp `verified_at`; nothing else changes |
| `expire` | retire it; `reason` required, recorded with the method as why and by what |
| `demote` | an asserted relation goes back to `proposed`; `reason` required |
| `merge` | move its evidence onto `survivor_id` (a live statement of the same relation and status), then retire it as `merged`. Rows the survivor already holds stay put |
| `stale_evidence` | mark the row `evidence_id` stale: its quote is no longer where it points |
| `relocate_evidence` | re-point the row `evidence_id` to `chunk_id`, where its quote must occur; the span is recomputed and the stale mark cleared |
| `flag` | set `attributes.needs_review` (and the reason) for a person |

- A relation a person wrote takes only `verify` and `flag`, from anyone (`statement_manual`). That is a `manual` one, and a `sync` one unless its `attributes.origin_method` names a peer (`peer:<source>`) or a machine method (`rule:` / `extractor:`, `import`, `canvas`, `wikilink`, `runtime`, `consolidator`, `ontology`, `agent`): a link pulled from a peer is the peer's claim, not a person's here, and a sync one from before peers were named, whose origin is unknown, is treated as a person's. A relation an operator ruled on takes only the same two from inside a run (`statement_operator_ruled`): flag it and let a person decide.
- Every action needs `propose` on the relation's documents; `expire`, `demote` and `merge` change what readers see as live, so they also need `link` on both ends.
- A relation that changed while the pass looked at it is refused with `statement_changed`: reload it (`get_edge`) and decide again.

**`lease` / `release`** make a pass exclusive on a scope. A lease is named (`linker`, `citations`, …): a second pass of the same name finds it held and stops before writing, while leases of different names never block each other, so a links pass does not stall memory consolidation of the same scope. It expires after `ttl_ms` (default 60 s, at most one hour), so a pass that dies never wedges the scope; the holder renews by calling `lease` again and ends it with `release`, on every exit path. The holder is the run that took it — outside a run, the principal that called (`principal:<subject>`), so one caller cannot extend or release another's lease — never a name the caller supplies. Only the operator plane and a code agent holding statement methods may take one; a member may lease its own user scope.

A citation pass, end to end:

1. subscribe to the scope's `documents/ingested` channel (below), or run on a schedule;
2. `lease` `{"name": "citations", "ttl_ms": 300000}`; stop if `acquired` is false;
3. `extract_citations` on the new or changed document: the class's citation grammar finds each citation with its span and resolves it to a work and part (read-only);
4. `resolve_anchor` with `create_placeholder: true` for a work the scope does not hold yet;
5. `propose_statement` with `method: "rule:citations"` and the citation as evidence `{chunk_id, quote}`; later passes `maintain_statement` what they find stale;
6. `release`.
