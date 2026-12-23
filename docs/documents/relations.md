# Relations as statements

[Documents](../DOCUMENTS.md)

A relation between two chunks (`link_chunks`, a `[[name]]` link, an import's edges) is a **statement**: a `chunk_edges` row that says not only *that* chunk A relates to chunk B by a kind, but who or what made the claim, from which text, since when, and whether anyone has checked it.

**Why statements, not bare edges.** An edge used to be `(from_id, to_id, kind)` and nothing else. It could not say why it existed, so every consumer that needed an answer (a reviewer, a links pass, a judge) kept its own ledger beside the store and rebuilt edges from it: one fact in two places, with nothing keeping them in step. A statement carries those answers itself, and every reader the runtime owns (`get_edges`, `backlinks`, `graph_recall`, `export_md`, `judge_fact`, `sync`) sees them without a second table. An existing scope is rebuilt into the statement shape on first use: every old edge keeps its endpoints, kind and age, and reads back as an asserted statement with no evidence (`wikilink` for an inline `[[name]]` edge, `manual` otherwise).

The per-op reference is in the tool's own help: `Context op=help topic=Document/<op>` (for example `topic=Document/propose_statement`).

## What a statement is

| field | meaning |
|---|---|
| `id` | the statement's own id, which every review and maintenance op takes |
| `from_id` / `to_id` / `kind` | the relation; direction matters (`backlinks` lists it at `to_id`) |
| `status` | `asserted`, `proposed` or `rejected` (below) |
| `method` | how it was made, stamped by the server (below) |
| `confidence` | the writer's own 0..1. It is recorded and never hides the statement |
| `valid_at` / `invalid_at` | world time: when the relation began and stopped holding (unix ns). Unset `invalid_at` = still holds |
| `attributes` | the relation's qualifiers, a small JSON object (at most 4 KiB) |
| evidence | verbatim quotes that support it (below) |
| verdict | `verdict_confidence`, `judged_at`, `judge_reason`, `judged_by`: what a judge found. Only a verdict withholds |
| `operator_ruled_at` | set when an operator accepted or rejected it |
| `actor`, `run_id`, `created_at`, `verified_at`, `expired_at` | who wrote it, when it was last re-checked, when it was retired |

**One statement per relation.** A statement is identified by `from_id`, `to_id`, `kind`, `valid_at` and, where the tenant's vocabulary declares one for the kind, a discriminating qualifier. Linking the same relation again does not make a second row; it adds any new evidence to the existing one. A statement that differs in `valid_at` (a dated amendment) or in its discriminator coexists with the first.

**Status lifecycle.**

```
propose_statement ──▶ proposed ──accept_statement──▶ asserted ◀── link_chunks, imports, sync
                         │  ▲                           │
         reject_statement│  └──maintain_statement demote┘
                         ▼
                      rejected ──accept_statement (rejected in error)──▶ asserted
```

- **asserted** is live: every reader shows and follows it.
- **proposed** is filed for review. It shows in `get_edges` and the review queue, but `backlinks` and `graph_recall` leave it out unless asked (`include_proposed`).
- **rejected** is kept, never deleted, as the record that the relation was considered and refused. It is withheld from every reader. A person's rejection (`reject_statement`, a bulk ruling) is a tombstone: a proposal of the same relation is refused (`statement_rejected`) at any `valid_at`, and `link_chunks` of it is refused at the same `valid_at` (and discriminator), where only an operator's own `link_chunks` can re-assert it. A `link_chunks` at another `valid_at` writes a separate statement. A review policy's rejection is not: see [review policies](reviewing-relations.md#review-policies).

An asserted statement is never *rejected*. It leaves the live set in one of three ways: `unlink_chunks` deletes it with its evidence; `judge_fact` with the statement's id and `verdict: unsupported` keeps it but withholds it; `maintain_statement action: expire` retires it (readable with `include_retired`). A `[[name]]` relation is removed by editing the link out of the body, because the body re-creates it on every write.

**Methods.** The server stamps every statement's method. None of the fixed ones is accepted from the wire:

| method | written by |
|---|---|
| `manual` | `link_chunks` and `propose_statement` without a method, by a person outside a run. A `manual` row that carries a run id (written by a run before runs were named) is not a person's |
| `agent` | `link_chunks`, and `propose_statement` without a method, from inside a run: a model's (or code's) own link, with the run's agent as `actor`. In the tenant scope it is filed as a proposal unless the agent holds `statement_methods: [link]`, as are the other relations a run chooses there (a fact's `relation`, `import_md` and `import_canvas` edges, statements `copy_documents` / `move_documents` carry in) |
| `wikilink` | a `[[name]]` link in a chunk body |
| `import` | `import_md` (its `<!-- loom-edges -->` block, and the `amends` statements of an edition) |
| `sync` | a link pulled from a peer by `sync` (`attributes.origin_method` `peer:<source>`) |
| `canvas` | `import_canvas` |
| `runtime` | the runtime's own links: `about`, `derived_from` and the like from `upsert_chunk` |
| `consolidator` | the relation a fact states (`upsert_chunk` `relation`), when no method is named |
| `ontology` | a relation declared in the tenant ontology's Instances section |
| `rule:<name>` / `extractor:<name>` | a code agent granted `statement_methods` (see [Reviewing relations](reviewing-relations.md)): code found it, or a model the code drives found it. `<name>` is 1–64 of `a-z 0-9 _ . / -` |

A run never asserts a statement that waits for review by linking it again: only a caller who may rule on it does, and that link is `accept_statement`'s ruling. The guarantee is per statement — the exact `from_id`, `to_id`, `kind`, `valid_at` and discriminator. A run holding `link` that links the same triple under a different `valid_at` writes a second statement, which it may assert.

A later pass treats a `manual` statement as a person's and never undoes it (see `maintain_statement`).

**Reserved kinds.** `about`, `supersedes`, `references`, `mentions`, `derived_from` and `supported_by` are written only by the runtime, because a caller-made one would be read as the runtime's: a manual `supersedes` would block a real correction, a manual `references` would be mistaken for an inline link. `link_chunks`, `propose_statement` and the import, canvas and sync paths refuse them with `kind_reserved`. The one exception: `link_chunks` still accepts `about` when `from_id` is a fact.

**Vocabulary.** Where the tenant ontology declares relation kinds, each write is checked against them. A person's own `link_chunks` that does not fit is refused. Every other writer is annotated instead: the statement is filed with `ontology_valid: false` and `warnings`, for the reviewer to see. The kinds themselves (inverse names, qualifiers, discriminators, which kinds a walk follows, which a rule may auto-assert) come from the ontology's Relations section; `Document op=describe_ontology` returns them as data, and the ontology has its own documentation.

**Evidence.** Each evidence row has exactly one source:

- `{chunk_id, quote}`: a chunk of this scope;
- `{session_id, event_seq, quote}`: a turn of a chat the caller can read;
- `{scope, natural_key, quote}`: a fact in another scope.

The quote must be verbatim. For a chunk or a chat turn the server finds it in the source at write time, records `char_start` / `char_end`, and refuses a quote that does not occur there (`evidence_quote_not_found`). A reference into another scope is kept as written: this scope cannot read that one to check it, so such a row is not ground for a verdict either.

- **A title.** A `{chunk_id, quote}` row may take `part: "title"` to quote the chunk's title rather than its body (`"body"`, the default); the span is then counted in characters of the title. `part` is refused on a chat-turn or cross-scope row. A body quote that is really the title is refused with a hint to pass `part: "title"`. `get_edge`, `get_edges` and `list_statements` return `"part": "title"` on title rows and omit it on body rows. `find_duplicates` quotes both documents' root titles this way, so each `duplicate_of` pair it proposes carries evidence.
- **Bounds.** A quote is at most 4,000 characters. A statement keeps at most 32 rows; past that, a write reports `evidence_capped: true` and adds no more.
- **Readers.** `get_edges`, `backlinks` and `list_statements` carry the first three rows and `evidence_count`; `get_edge` carries every row.
- **Withheld when unreadable.** A row whose source is a document the caller may not read is left out of every answer, and `evidence_count` counts only what is shown. At write time, citing a chunk the caller may not read answers exactly as a chunk that does not exist, so a quote check cannot reveal text in a document the caller cannot open.
- **Stale.** `stale: true` marks a quote that no longer occurs in its source. A maintainer can mark a row stale or re-point it (`maintain_statement`); re-pointing keeps a row's `part`.

## Writing and reviewing

**`link_chunks`** asserts a relation: method `manual`, optionally with evidence, validity, confidence and attributes. It is a person's act, so it refuses a `method`. Linking a relation that is awaiting review asserts it.

**`propose_statement`** files a relation as `proposed`. Use it when a relation was found in text and should be checked rather than asserted. It cannot change or remove anything that exists:

- proposing a relation that is already proposed adds the new evidence to it;
- a relation that already holds is refused (`statement_asserted`); pass its `id` to propose a correction instead, filed beside it with `attributes.revision_of` naming the original, which stays as it is while the correction waits. Accepting the correction retires the original (it expires, readable with `include_retired`) in the same write, so the relation is never live twice;
- a `rule:` statement of a kind the vocabulary marks auto-asserting, with every quote in a chunk, is asserted directly. A correction proposed with `id` always stays proposed. With a Review section in the ontology, its policy decides instead (see [review policies](reviewing-relations.md#review-policies)).
- `attributes` may not name `judge`, `review_route` or `classified_by` (`attribute_reserved`): those are the runtime's own record of a judge's verdict, the policy's routing and how classify found a statement. `link_chunks` refuses them too, and `import_md` drops them from what it copies.

```json
{"op": "propose_statement", "scope": "tenant",
 "from_id": "e1f3a5b7c9d14e2f8a4b6c8d0e2f4a6b", "to_id": "5f1c9e2a7b3d4e6f8a9b0c1d2e3f4a5b", "kind": "implements",
 "evidence": [{"chunk_id": "e1f3a5b7c9d14e2f8a4b6c8d0e2f4a6b", "quote": "This order implements Directive 2019/1937"}],
 "confidence": 0.8}
```

```json
{"id": "7c2e9a1b3d4f4e6a8b0c2d4e6f8a1b3c", "status": "proposed", "created": true, "evidence_written": 1, "ontology_valid": true}
```

**`accept_statement` / `reject_statement`** are the operator's ruling on a proposal. They are refused inside an agent run, so a model can never accept its own proposals. `reject_statement` needs a `reason`, which is shown to whoever proposes the relation again. `accept_statement` also reverses a rejection made in error, and overrules a judge who found the relation unsupported (recording the operator as the judge). Of two operators ruling at once, the second gets `statement_changed`. A ruling also needs the `link` permission on the documents at both ends.

An acceptance makes the statement live, so it answers to the tenant's [relation characteristics](ontology.md#writing-the-tenant-ontology) exactly as `link_chunks` does: accepting a second target of a `@functional` kind, or the reverse of a live `@asymmetric` statement, is refused with `characteristic_violation` and the statement stays proposed. Retire the existing statement first, or correct it with a revision. Accepting a correction (a proposal filed with `id`, carrying `attributes.revision_of`) expires the statement it revises in the same transaction; an original already retired or removed is left as it is, and one changed while the ruling is made refuses it with `statement_changed`. A reimport's or subject merge's copy also names its source in `revision_of`, but accepting a copy retires nothing.

**Two permissions, `propose` and `link`.** The access-control model has a `propose` action on documents, narrower than `link`, so a principal can be allowed to suggest relations without being allowed to make them live:

| action | ops |
|---|---|
| `link` | `link_chunks`, `unlink_chunks`, `accept_statement`, `reject_statement`; also `maintain_statement` `expire` / `demote` / `merge` (on both ends) |
| `propose` | `propose_statement`, every `maintain_statement` action, `lease`, `release` |
| `read` | `get_edges`, `get_edge`, `list_statements`, `backlinks` |
| `review` | a member's ruling on a tenant statement, single (`accept_statement` / `reject_statement`) or bulk, and a bulk ruling's revert ([below](reviewing-relations.md#reviewing-proposals-in-bulk)), on the statement's from-document. Held only by a rule that names it: no member baseline grants it, and it implies nothing else |

A principal holding only `read` and `propose` can file proposals but cannot add evidence to a relation that already holds: evidence on an asserted statement is live data.

**Reading.**

- `get_edges` takes a `document_id` and lists every statement in or out of the document's chunks, with both endpoints' titles, types and documents.
- `backlinks` takes a chunk `id` and lists what points at it, with `inverse_kind` when the vocabulary names the relation from this end.
- `get_edge` reads one statement with all its evidence.

They differ in what they show by default:

| | proposed | rejected or judged unsupported | retired |
|---|---|---|---|
| `get_edges` | shown (`include_proposed: false` hides) | `include_refuted` | `include_retired` |
| `backlinks` | `include_proposed` | `include_refuted` | `include_retired` |
| `graph_recall` | `include_proposed` | `include_refuted` follows a judged-unsupported relation; an operator-rejected one is never followed | — |

**The review queue: `list_statements`.** It lists statements of one `status` (default `proposed`) across every document of the scope, each with its endpoints' titles and documents, `auto` (made by a `[[name]]` link) and up to three evidence rows, so a reviewer can decide without opening each one. The same filters let a maintainer pick what to re-check:

- `kind` / `kinds`; `document_id` (either end in the document); `evidence_document_id` (an evidence row quotes the document); `method_prefix` (exact, case-sensitive, e.g. `rule:` or `extractor:cite`); `under_path` (either end named under a Path);
- per end: `from_document_id` / `to_document_id`, `from_under_path` / `to_under_path`;
- `actor` (the writer recorded on the statement: the agent for a run's write, else the user); `min_confidence` (the writer's own confidence, at least this; a statement with none is left out); `created_before` / `created_after` (unix nanoseconds, as `created_at` reads);
- `has_judge_verdict` / `judge_verdict`: a judge's verdict recorded on the statement as `attributes.judge.verdict` (`accept`, `reject`, `unsure`; a verdict recorded as `""` counts as none);
- the exact selectors a summary group is selected by: `method_exact` and `kind_exact` (the method and the kind as stored — `method` is a prefix, so `rule:citation` also takes `rule:citation_title`, and `kind` takes the kind's declared sub-kinds), `from_path_prefix` (the from-document's path prefix exactly as the summary computes it: a document filed under two names belongs only to the prefix of its first name in sort order, where `from_under_path` takes it under either) and `from_unfiled: true` (a from-document filed under no name, or gone: the summary's `""` prefix);
- `summarize: true` returns, instead of the rows, `summary` (counts grouped by kind, method, the from-document's path prefix — the first two segments of its Path name, `""` when filed nowhere — and judge verdict, largest first) and `total`; the filters apply, paging does not;
- `include_retired` adds expired relations and ones whose `invalid_at` has passed;
- `order: created` (default) is newest first; `order: verified` is least recently verified first, never-verified ones before any. A cursor from one order is refused under the other.

Filters combine with AND, and never show more than the plain listing would: naming a document the caller may not read selects nothing.

**The review route.** Rulings are made from the off-run operator plane: `POST /v1/_document` with the op in the body (and its twins, the gRPC `Document` RPC, the MCP `document` meta-tool and the adapters' `document()`). The route is tenant-confined: a `substrate:tenant` operator reviews its own tenant's statements.

```bash
# the tenant's proposals awaiting review
curl -sS -X POST localhost:8080/v1/_document -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -d '{"op":"list_statements","scope":"tenant","status":"proposed","limit":50}'
# rule on one
curl -sS -X POST localhost:8080/v1/_document -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -d '{"op":"reject_statement","scope":"tenant","id":"7c2e9a1b3d4f4e6a8b0c2d4e6f8a1b3c","reason":"The quote cites the 2015 act, not this one."}'
```

**The Web UI.** The document viewer's cross-references panel (the `@loomcycle/explorer` package) shows each statement's status, an unusual method, whether it was judged (the reason as a tooltip), its validity and its first evidence quotes, with a quote whose source changed marked as such. The relationship graph draws a proposed statement dotted. A proposed statement gets **Accept** / **Reject** buttons; Reject opens a reason field, and a refusal from the runtime is shown inline. There is no separate review-queue page yet: the queue is `list_statements` and `GET /v1/_statements/review` (below).

## Facts and documents

A fact (a chunk with fact metadata, written by `upsert_chunk`) and the documents it was taken from are joined by statements, so a fact can be checked against its passage and a passage can show what was learned from it.

- **`source_chunk_id`**: the passage the fact was taken from. The fact is linked to it by `derived_from`, with the fact's `source_quote` as evidence and its span (`char_start` / `char_end`, which can also select the quote). The quote must occur in that chunk, and the caller must be allowed to read and link its document. A fact has one source; passing another replaces it. `judge_fact` then checks the fact against the passage as it is now, and `Memory op=recall` returns `source_chunk_id` and `source_document_id` (left out when the caller may not read that document).
- **`about_ids`**: the subject nodes the fact is about, each linked by `about`. The list is the whole set: a subject an earlier upsert named and this one does not is no longer linked. One the caller may not read and link is skipped and counted in `about_skipped`.
- **`mentions`**: a `[[name]]` link in prose that resolves to a subject node is a `mentions` statement, not `references`, with the link's span as evidence. Facts are *about* a subject; passages only *mention* it. `list_facts` with `about` returns the facts and, separately, `mentioned_in`.
- **A fact's `relation`**: with two or more `about_ids`, `relation` names the relation the fact states between the first two (e.g. `works_at`). It is recorded as a statement whose evidence is the fact, with method `consolidator` unless a granted code agent names its own. A kind the tenant has not declared is recorded for review. Another live relation of the same kind from the same subject to a different one is reported in `relation_conflicts`, never removed. A later upsert with `about_ids` replaces the relation the fact stated, and retiring or deleting the fact ends it, unless another fact still states it or an operator accepted it.

```json
{"op": "upsert_chunk", "scope": "tenant", "natural_key": "person:ada|works_at|acme", "document_id": "b4407b522dc11495d3de371311db17f0",
 "title": "Ada works at Acme", "type": "employment", "subject": "Ada",
 "source_chunk_id": "9a3e7c1f2b4d4a6e8c0f1a2b3c4d5e6f", "source_quote": "Ada joined Acme as head of research.",
 "about_ids": ["2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f", "7a6b5c4d3e2f10a9b8c7d6e5f4a3b2c1"], "relation": "works_at"}
```

The answer adds `derived_from: {statement_id, chunk_id, char_start, char_end}`, `about_written` / `about_skipped`, `relation: {statement_id, kind, status}` and any `relation_conflicts`.

**`remember` files what a person said.** `remember` takes one sentence (`text`, at most 1000 characters) and stores it in the scope's entity document as an `evidential` fact whose source span is the sentence itself, so a judge finds it supported and `verbatim_answer` may quote it. That makes it a person's statement, which a model must not forge: a run may call `remember` only when its agent holds `statement_methods: [remember]`, and without it the call is refused and points at `propose_statement` or `upsert_chunk` with a quote from the real source. `upsert_chunk` from such a run is refused the same way for the two shapes only `remember` writes (a key in the remembered namespace, or evidential text citing itself). A person's own call from outside a run (the operator, a member over HTTP or MCP) needs no grant.

## Following relations in retrieval

Search finds chunks by what they say; statements let retrieval also reach what they are *related to*: the article a clause cites, the term it is defined by.

**`graph_recall`** walks statements hop by hop from seed chunks (or a `query`):

- `walk: declared` follows only the kinds the tenant declared for walking, and is the default where any are declared; `walk: all` follows every relation (the default otherwise). `kinds` overrides both, and is the best way to keep a walk on topic.
- `decay` (with `budget_chars`) lets each hop spend at most `decay`^hop of the budget, so far hops cannot crowd out near ones: default 0.7 for a declared walk, else 1.
- `include_proposed` also follows proposals; a row reached over one carries `via_status: proposed`.
- `as_of`: a relation is followed only while its own `valid_at` / `invalid_at` contain the moment asked about (now by default), so a past question walks the relations that held then.
- Each row reached over a relation carries `via_kind`, `via_id` and `via_quote`, the relation's first evidence quote, to cite.

**`search` with `expand`** (`{kinds?, budget_chars?, hops?}`) adds, after ranking, the chunks the top five hits are related to (one hop: `hops` accepts only 1; walk further with `graph_recall`), within `budget_chars` of titles and quotes (default 2000, at most 8000), each with `expanded_via: {kind, from_chunk_id, quote?}`. Without `kinds` it follows the declared walk kinds, or every relation except `about` and `mentions`. The search's filters apply to what it adds. A reader denied part of the scope is searched only over what it may read, so its page is as full as anyone's and `expand` starts from that page.

**`related` with `related_to`** returns a chunk's neighbours by relation (what it cites, what cites it) as `linked`, each with `via_kind` and `via_quote`. `kind` / `kinds` narrow it to those relation kinds; without them it follows the declared walk kinds. It needs no embedder; with `id` too, the by-meaning neighbours come back beside them.

**`concept` / `concept_prefix`** on `search` and `related` keep only chunks about a concept of the tenant's concept schemes (or a narrower one). In the tenant scope, where the concepts live, a chunk matches through a live `subject` statement (or a narrower kind) to the concept; a proposed, rejected, refuted or retired statement does not count, and neither does a tag alone. In a `user` or `agent` scope a statement cannot reach a concept, so a chunk matches by carrying the concept's tag. `filter.applied.concept_matched_by` says which (`statement` or `tag`). The schemes themselves are part of the ontology, documented with it.
