# Maintaining the ontology

[Documents](../DOCUMENTS.md)

## Maintaining the ontology: signals, proposals and class merges (RFC GQ P7)

Once an ontology is confirmed, the corpus keeps moving. Four opt-in signals on `ontology_signals` say where the ontology no longer fits it, four proposal shapes carry the fix to a reviewer, and a `class_merge` job folds one class into another.

**The signals.** Ask for them by name: `ontology_signals` with `signals: ["recurring_subjects", "undeclared_fields", "near_duplicates", "unused_entries"]`, any subset. With no `signals` (or `[]`) the answer is exactly as before, and so is every GET `/v1/_ontology`, which runs the plain op. An unknown name is refused. Access is the op's: the operator plane, or a run granted `ontology`. Each list carries ids, counts and entry or field names only, never a title, body, field value or identity value, and the op writes and provisions nothing. Every threshold below is a starting value, not a measured one.

| Signal | Lists | Floor and limits |
|---|---|---|
| `recurring_subjects` | `subjects: [{document_id, root_chunk_id, class, documents, statements}]`: tenant-scope subject documents of a class in force that some non-retired instance already names in `@a`, and that no instance stands for yet. Left out: a subject tagged `ontology-instance`, keyed by an instance's `registry_key` (or the key adoption would derive), named like an instance or its `@alt`, or bound to a user. | Live statements from at least 3 other documents (the ontology's own documents never count); at most 20 |
| `undeclared_fields` | Per class in force with at least 5 tenant-scope chunks, the field names its newest 200 chunks carry that the class neither declares nor inherits, and that the runtime does not write itself; each with an inferred type (`number`, `date` or `text`). | A field on at least 5 chunks, in at least 2 documents and at least 20% of the sample; at most 50 classes, those with the most rows first; `complete: false` when the budget ran out |
| `near_duplicates` | Pairs of leaf classes in force whose names normalise to one word (case, punctuation and a plural `-s`/`-ies` aside) or one is the other's `@alt`, both with tenant-scope rows, and with a field overlap of at least 0.5 or a shared identity value. Each pair is `{retire, merge_into}`: the survivor has more dependents, then is the older entry. Identity collisions are counted. Relation pairs and instance pairs are listed only, never proposed. | At most 20 pairs |
| `unused_entries` | `entries: [{chunk_id, kind, age_days}]`: classes, relations and instances (never concepts) at least 90 days old that nothing uses, counted by retire plans in batches of 50. Left out: locked, seed-named, adopted and retired entries, and those with a child in force. | Listed only when the count is complete and every count is 0; an incomplete walk lists none; at most 20 |

The fields the runtime writes itself (`RuntimeChunkFields`) are never counted as undeclared. They are `classification`, `principal`, `provenance`, `merged_into`, `_remote`, `aliases`, the ontology's proposal marks, `registry_key`, and an image's `kind`, `media_type`, `size` and `filename` (set by `set_asset`, and kept when an image chunk is re-typed to a class).

**The proposal shapes.** Each signal has a proposal an operator rules on like any other, through the plan and the accept.
- A change proposal (`propose_entity` with `change`) may carry `signal` (`undeclared_field` on an edit, `near_duplicate` or `unused` on a retire), up to 5 `evidence` quotes (each must occur in its tenant-scope chunk) and `filed_by`. A change filed without them is stored exactly as before.
- **`add_fields`** on a class edit: `[{name, type}]`, type `text`, `number` or `date`. A field the class already has (its own or inherited), a reserved field or a field named twice is refused (`field_exists` for the first). The accept appends the field lines and keeps the rest of the class. Accepting fields on a class that had none turns on field warnings for it.
- **`merge_into`** on a class retire names the survivor, by chunk id or name. Both classes must be in force, not retired, different and leaves. This is checked when filed and again on accept.
- **An instance add** (`section: instances`) with `meaning`, `evidence` or `signal: recurring_subject` files a structured proposal whose only directive is `@a`, equal to its parent class. On accept the body is `@a <class>` above the meaning, never the evidence. A plain instance add files as before.

A run files at most 10 open proposals, entry and change proposals counted together.

**Merging two classes.** Accepting a retire with `merge_into` merges the class into its survivor; it never just retires it. The plan shows it as `{"op": "merge", "entry": B, "into": A}` with a `class_merge` job block: the rows per step and the identity collisions in every scope. A merge is never risk `none`. Plan it directly on any transport (`into` on HTTP and MCP changes, gRPC `OntologyChange.into`, TS `OntologyMergeChange`, a Python change dict). A relation or instance merge is refused `listed_only`; merge two subjects with `merge_subjects` instead. Two concepts of one scheme merge too, with a `concept_merge` job (see "Merging two concepts of a scheme" below).

The accept, under the plan's fingerprint:
1. plans the merge again, and refuses it on any collision or an incomplete count (`rename_job_pending`). Merge the colliding subjects first.
2. retires B. From then on no new row may be typed B, in any scope (`entry_retired`).
3. runs the job, which moves every stored row from B (and B's former name) to A exactly as a class rename does: types, identity and subject keys (with aliases), ontology mentions, annotations, statistics and classification records. It runs in slices under the `ontology-rename` lease and is resumed like a rename (`GET /v1/_ontology/job`, `POST /v1/_ontology/job/resume`).
4. finishes. If A has no `@renamed_from`, B's entry is deleted and `@renamed_from B` is written on A, so writes under B resolve to A (`alias: written` on the job). Otherwise B stays as a retired tombstone (`alias: not_written`). Either way the job takes an `apply` release.

### Merging two concepts of a scheme (RFC HU P3)

Two concepts of one scheme that mean the same thing can be merged: A folds into B. The plan op is the class merge's, `{"op": "merge", "entry": A, "into": B}`, with two concepts' chunk ids. It is planned on any transport, like any other change.

**What a merge does.**
- A's own placements (its `subject` statements, asserted or proposed) move to B. Each is copied to B, with `attributes.revision_of` naming the original, and the original is expired with reason `merged`. The copy keeps the status, method and ruling. A document already placed on B gets no copy: its statement to A is only expired.
- A's narrower concepts move under B. They keep their own placements.
- Every tag at A or under it becomes B's, with the same rest, in the tenant scope and in every user and agent scope (`topics/risk/credit-risk` becomes `topics/reporting/credit-risk`). Classification records' proposed tags move too.
- A is retired, with `@merged_into <B's chunk id>`. It is never deleted.

A placement whose copy would take a key an expired or rejected statement already holds stays on A. The merge does not overrule a ruling. The plan counts these as `placements_left`.

**What is checked,** when it is planned and again when it is applied. Both are concepts in force of the same scheme, and they differ. B is not under A. Neither A, anything under A, nor B carries `@locked`, and the scheme is neither `@locked` nor `@origin adopted` (refused `entry_locked`). No narrower concept of A has the name of one already under B. A retired concept is refused `entry_retired`.

**The plan.** Besides the usual counts, a concept merge counts `placements` (by status), `placements_already_on_into` (those only expired), `placements_left` and `narrower_concepts`. Its `job` block has kind `concept_merge`, the tag move, and the rows per step: `narrower`, `placements`, then the tag steps per scope. A merge is never risk `none`, so applying one always needs the plan's fingerprint. Run with `run_questions`, the plan treats A as going out of force, as a retire does.

**Applying it.** The operator sends `update_chunk` on A with `merge_into` (B's chunk id) and `plan_fingerprint`, and nothing else to write: `POST /v1/_document`, or the MCP `document` tool. A missing fingerprint is refused `plan_required`, an old one `plan_stale`. It is the operator's only: an agent cannot merge concepts. The answer carries `merge_job`, the job's state.

**The job.** It runs like a class merge's: one ontology job at a time per tenant, resumable, and reported by the job status route. It retires A first, then moves the narrower concepts, re-points the placements, and moves the tags. When it is done it takes an `apply` release. The audit log records `ontology_change_applied` with op `merge`.

**Finding what a merge did.** The job row (kind `concept_merge`, entry A), A's `@merged_into`, the statements expired with `judge_reason` `merged` and `judged_by` the job's id, and the copies, each naming its original in `attributes.revision_of`.

**Rolling a merge back.** A release rollback to a release taken before the merge undoes the merge, placements included. The rollback unretires A, drops its `@merged_into`, and moves A's narrower concepts back under it; their tags follow by the ordinary re-tag job. Its plan also carries one fixed change of op `unmerge` for each concept merge recorded since the release, newest first, with a `concept_unmerge` job block. The unmerge finds what the merge did by the markers above, never by guessing. For each statement the merge expired:
- If its document or chunk was deleted since the merge, it is never re-lived, and its copy is left as it is. These are counted as `placements_deleted`.
- If its copy on B is still live, with the status the original had, the original is re-lived with the judge fields the copy kept. The copy is expired with reason `unmerged`, `judged_by` the unmerge job.
- If no copy was made (the document was already on B) and the document is still on B, the original is re-lived. B's placement stays.
- If anything changed since the merge, both stay as they are. That covers a copy that was removed, expired, rejected, accepted or deleted, and a document that left B. The later ruling on B is the newest word on that placement. These are counted as `placements_changed_since` and sampled.

The plan counts `placements_restored` (by status), `placements_on_into_expired`, `placements_changed_since`, `placements_deleted`, `tags_restored` (tenant scope) and `tags_not_restored` (user and agent scopes).

**Tags after a rollback.** In the tenant scope, a restored document's tag of B goes back to A's. While the document is still on B, it keeps B's tag and gets A's as well. The merge recorded no tag row in user and agent scopes, so a document there tagged B cannot be told from one that was on B all along: those tags stay on B. The plan counts the rows tagged B there as `tags_not_restored`, those that were on B all along included, and its note says so. Re-tag them by hand.

**When the rollback is refused.** The plan is refused (`invalid`), and nothing is written, in three cases:
- the merge job, or an unmerge of it, is unfinished: finish it first with the job resume;
- a concept the rollback unretires carries `@merged_into`, and no finished merge of it into that concept is recorded since the release. The placements could not be found, so the rollback would strand them on B;
- A was deleted after the merge: restore it first, since its placements would otherwise be put back on a deleted chunk.

**An interrupted rollback.** The unmerge job runs like the merge's: one ontology job at a time, under the same lease, resumable from where it stopped (`POST /v1/_ontology/job/resume`). Running it again changes nothing. If the job cannot start after the rollback's other writes, the rollback answers `partially_applied`. Plan the rollback again: the new plan holds the unmerge alone. If that one cannot start either, nothing is written and the answer is `unavailable`: try again. The rollback's answer lists the unmerge job under `rename_jobs`.

## Maintain signals on the Health tab (RFC GQ P7.13)

**Health tab: maintain signals.** Besides what the corpus uses and the ontology does not declare, the Health tab can show the four signals kb/ontologist uses to maintain an ontology in force. They are read on request: press **Check**. The read walks a plan per old entry, so the page never runs it on load. The tab is always shown to an operator, with no count or warning when nothing is found.

- *Recurring subjects* are tenant-scope subjects of a class that already has instances, which at least three other documents point at and no instance stands for. They are candidates for an instance.
- *Undeclared fields* lists, per class, the fields its newest tenant-scope chunks carry that the class does not declare, with the type their values suggest.
- *Near duplicates* pairs classes whose names normalise to one word or match an `@alt`. Each pair is shown as a retire of one class merged into the other, with each side's rows and dependents. Relation and instance pairs are only listed.
- *Unused entries* are entries at least 90 days old on which a plan of their retirement finds nothing resting. When the count could not cover every scope, none is listed, and the card says why.

Every card shows ids, names and counts only. A proposal kb/ontologist files from one of these signals shows its signal, the quotes it rests on, the fields a class edit would add or the class a retire would merge into, and the run that filed it.

**API.** `GET /v1/_ontology?signals=all` (operator only) adds `recurring_subjects`, `undeclared_fields`, `near_duplicates` and `unused_entries` to `signals`, exactly as Document `op=ontology_signals` answers them when `signals` names all four. Without the parameter the answer is unchanged. Any other value is refused with `400 invalid_signals` before the read. A member's answer carries no `signals`.
