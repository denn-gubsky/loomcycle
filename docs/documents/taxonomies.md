# Taxonomy trees

[Documents](../DOCUMENTS.md)

## Taxonomy trees — a scheme as a document tree (RFC HU)

A scheme can be read the way a folder is: one level at a time, its narrower concepts with how many documents sit under each, then the documents placed on it. The documents stay where they are filed; a scheme is another tree over the same documents, and a document placed under two concepts appears under both.

**The route.** `GET /v1/_ontology/schemes/tree?scheme=<name>&node=<concept>&after=&limit=&include_proposed=` (MCP `ontology op=tree`, with the same arguments; the gRPC `OntologySchemeTree` RPC; the TS client's `ontologySchemeTree` and the Python client's `ontology_scheme_tree`) reads one level of a scheme of the tenant's confirmed ontology:

- `node` omitted: the scheme's top. `children` are its top concepts, `documents` is empty.
- `node` a concept's chunk id or tag (`topics/money-and-tax`): `children` are its narrower concepts and `documents` the documents placed on it.
- `node=(unplaced)`: the documents of the classes the scheme arranges (its `@projects` and their subclasses, or every document class) that no concept of it holds. An untyped or operational document, and the ontology document itself, are never listed.

The answer is `{tenant, scheme: {name, chunk_id, domain, origin, retired, members, unplaced}, node: {chunk_id, tag, name, members, direct_members, has_children, retired}, children: [the same, per concept, in the scheme's order], documents: [{document_id, title, type, path, brief, placement: {status, method, confidence}, also}], next_cursor}`.

- `members` counts the documents at a node or under it, each once: exactly what `describe_ontology with_counts` counts and what `search` with `concept` returns. `direct_members` counts those placed on the node itself.
- `documents` lists only the direct ones, by document id, `limit` at a time (default 100, at most 500); pass `next_cursor` back as `after` for the next page. The cursor pages `documents` only: `children` is always the node's whole list. A document placed on a narrower concept is counted at the broader one and listed only where it is placed.
- `path` is the document's first Path name, `brief` its document annotation, `placement` the statement placing it on the node (asserted before proposed, then the most confident), and `also` the tags of the scheme's other concepts it is placed on.
- `include_proposed=true` also lists documents placed on the node by a proposal, with `placement.status: proposed`, so a reviewer sees what an `assign` or `classify` pass would add. Counts never include proposals.

**Who may read it.** The HTTP route and the gRPC RPC are open to the same callers as `GET /v1/_ontology`, members included; the MCP op, like the rest of the `ontology` tool, needs `substrate:tenant`. Every count and row is over the documents the caller may read, and the caller must be able to read the ontology document. An admin may name another tenant with `?tenant=` (MCP and gRPC `tenant`).

**Refusals.** `400 invalid_scheme` (no scheme), `invalid_limit`, `invalid_include_proposed`; `403 forbidden` (the ontology document is not readable, or no tenant scope); `404 scheme_not_found` (no scheme of that name in a confirmed ontology), `node_not_found`; `503 ontology_unavailable` (no SQL Memory, or the ontology could not be read completely: retry). Over gRPC each is the ErrorInfo reason, with INVALID_ARGUMENT, PERMISSION_DENIED, NOT_FOUND and UNAVAILABLE for those statuses; there `limit` 0 is the default, as proto3 cannot tell it from an unset one.

**The Path mount.** In the tenant Path tree, `/taxonomies` shows every scheme of the confirmed ontology as folders, so an agent walks a taxonomy with `path op=ls` and `resolve` as it walks folders, on every transport the Path tool has:

```
/taxonomies/<scheme>/                      top concepts, and _unplaced
/taxonomies/<scheme>/<concept>/…/          narrower concepts, then the documents placed on it
/taxonomies/<scheme>/_unplaced/            the documents the scheme arranges that no concept holds
```

- A folder is named from its concept's tag segment, cut to the characters a Path segment takes (lower-case letters, digits, `-`, `_`). When two siblings come out alike, or a name comes out empty (a name in another alphabet), both carry `_` and their chunk id's first eight characters.
- A document entry names the real document (`resource_ref.document_id`, never a copy). Its name is its own Path name's last segment, or its title cut the same way, then `.` and its id's first twelve characters (`/taxonomies/topics/risk/note.3f9a2c1b7d4e`). A document placed on two concepts is listed in both folders, under one id.
- Each entry carries `taxonomy`: a folder its scheme, chunk id, tag, name, `members` and `direct_members` (as the tree route counts them); a document its title, type, own `path`, `placement` and `also`. `with_counts` puts `members` in `documents`; `with_summary` adds documents' briefs.
- A folder lists its concept folders by name on the first page, then its documents in id order, `limit` at a time (at most 500); `next_cursor` carries on with the documents. `ls` is one level at a time: `recursive` is refused under `/taxonomies`, and a recursive listing elsewhere does not descend into the mount. The listing filters (`name_contains`, `type`, `status`) are not taken there.
- Nothing is stored: every answer is computed from the ontology and the live placements, with the tree route's rules on what the caller may read. A caller that may not read the ontology document sees no `/taxonomies`.
- **Read-only.** `mkdir`, `mv`, `rm`, and naming a document there (`create_document`, `import_md` or `set_path` with a `path`, `copy_documents` / `move_documents` into it, Memory `set` with a `path`) are refused with `read_only_mount`. To change what is under a concept, change the placements or the scheme. A name directly under `/taxonomies` starting with a dot is ordinary: the taxonomy studio keeps its drafts at `/taxonomies/.drafts/`.
- The mount is the tenant scope's only: in a user's or an agent's own tree `/taxonomies` is an ordinary name.

## Walking the taxonomy — topic chains, `place`, topic search and baselines

Once documents are placed under concepts, an agent can move through the taxonomy as it moves through folders: up from a hit to its topics, across to a topic's other members, and over a set of hits to the topic they share. Each move below is a read, behind an option or op that leaves every other answer unchanged.

**Up: a hit's topic chain.** `lineage` with `with_memberships: true` adds `memberships {classes, concepts, issues?}` to the usual sections, document and folders:

- `classes` — the document's class chain, its own type first, then each broader class to the root.
- `concepts` — per taxonomy, one chain per live placement: the placed concept first, then each broader concept to the top of the scheme, each with its `brief`. Proposals make no chain. A concept that is only above another placement is part of that chain.

`{"op": "lineage", "scope": "tenant", "id": "<chunk id>", "with_memberships": true}`. To step sideways to a concept's other members, `search` with `concept` set to its tag. `memberships` is the same question for one document by id; `get_document with_memberships` adds it to a document read.

**Over a set: `place`.** `place` answers "what are these about, together?" for a handful of documents, usually the hits of a search. Pass `document_ids` (at most 50) or `query` (the documents of the top `limit` hits, default 10, at most 50) — exactly one of the two. For each taxonomy it names the lowest concept that covers at least `min_share` of the set (default 0.6, above 0 and at most 1, not strict: 0.6 of five is three); when no concept does but the taxonomy as a whole does, the scheme itself (`level: "scheme"`); when not even that, no `node` — the set is spread, so say so. `class` is the lowest class covering the share. A document counts under a concept when `search` with `concept` would return it; proposals count nowhere. Lowest means deepest; ties go to the node covering more documents, then the name.

`{"op": "place", "scope": "tenant", "query": "outsourcing of critical functions", "limit": 10}` returns `{documents, min_share, class?, taxonomies: [{scheme, members, share, node?}], not_found?, issues?}`. Errors: `place: pass document_ids or query, not both`, `place: min_share must be above 0 and at most 1`, `place: at most 50 documents`.

**Ranking the topics themselves.** Every scheme, concept and declared document class has an annotation in the ontology document. `search` with `annotations: "only"` and `annotation_levels: ["concept"]` (or `scheme`, `class`) ranks those nodes for a question about an area, so "what do we hold on X" can find the topic, not only passages. The default levels stay `branch`, `document` and `path`: a node is ranked only when its level is named. A node with no member never ranks. A node annotation written before this release gets a search row the next time it is written.

**The trend beside a summary.** With `with_summary: true`, a row that is a concept or a declared document class in the tenant scope (from `get_chunk`, `search` and the other summary reads) also carries `series`: the node's latest count, share and trend, as `describe_ontology with_stats` gives it. It is never written into the annotation text, and an answer without a node row is unchanged.

**What the matches are about: facet baselines.** `search` with `facets` and `baseline: true` weighs each facet value against the whole corpus. Each value gains `corpus` (the documents you may read in the scope that have it), `share` (`count` / `documents_counted`), `corpus_share` (`corpus` / `corpus_documents`) and `log_ratio` (ln of `share` over `corpus_share`, smoothed, capped at ±3). A large positive `log_ratio` names what the matches are about — a topic holding 2% of the corpus and 60% of the matches; a large count with `log_ratio` near 0 is only a large value. `corpus` is counted by each facet's own rule (a concept: documents placed on it directly) over the whole scope, not the search's filters, as of now. `baseline` without `facets` is refused: `search: baseline is taken with facets`.

**What changed.** `measure` with `measure: share`, `from`/`to` (the range looked at) and `compare: {from, to}` (the baseline range) orders the concepts by the log-ratio of their share in the two ranges (smoothed by half a member, capped at ±3), largest move first. It reads the series `node_stats compute` stored; nothing is listed before a compute.

**What is withheld.** Every count in these moves is over documents the caller may read. In `place`, an id you may not read is answered exactly as a missing one, in `not_found`. Classes above a document's own type, concept chains, taxonomies and node ids are the ontology's text: a caller who may not read the ontology document gets the own type alone and an issue saying why. Node briefs need the `tenant` scope, and a node hit or brief is shown only where `get_annotation` would show it.

The knowledge-base bundle's `kb/walker` uses none of these taxonomy moves. A measurement (2026-11-20) found its topic, `place` and baseline moves lowered overview recall while most documents were still unplaced, so they were taken out of its prompt. Its last one, `measure` with `compare` for "what changed in X", went too: in a later measurement (2026-11-26) the walker never called it, and listed the period's documents by date with `query_documents` instead. The ops themselves stay for any agent to call.

## Placing documents in bulk (RFC HU)

The tree shows where documents are placed; the placements route changes it, many documents at once. A placement is a `subject` statement from a document to a concept, the statement the tree, the counts and `search` with `concept` all read. The route writes the same statements `link_chunks`, the expiry and the review rulings write, so nothing new is stored and the review queue sees what it always saw.

**The route.** `POST /v1/_ontology/placements` with `{scheme, changes: [{document_id, add?, remove?}], dry_run?}` (MCP `ontology op=placements`, with the change list as `placements`; the gRPC `OntologyPlacements` RPC; the TS client's `ontologyPlacements` and the Python client's `ontology_placements`) changes the placements of one scheme of the tenant's confirmed ontology:

- `changes` holds 1 to 500 changes. Each names a tenant document and a concept to `add` it under, one to `remove` it from, or both, which is a move. A concept is its chunk id or its tag (`topics/money-and-tax`).
- **add.** An asserted `subject` statement from the document's root to the concept, method `manual`. If the document already holds a proposed placement on that concept, that proposal is accepted instead, by the ordinary ruling, and no second row is written. If it already holds an asserted one, the outcome is `exists` and nothing is written. A placement removed earlier comes back as the same statement.
- **remove.** A live asserted placement is expired with reason `removed`, judged by the caller. A proposed one is rejected. If there is none, the outcome is `absent`.
- **move.** The add is made first, then the remove. The outcome is `moved` when the remove took a placement away, and the two halves are reported in `add_outcome` and `remove_outcome`.
- `dry_run: true` reads the same state and answers the same outcomes, writing nothing.

The answer is `{tenant, scheme, dry_run, results: [{index, document_id, add, remove, outcome, reason, detail, add_outcome, remove_outcome, statement_id}], counts}`, one result per change in the request's order, and `counts` by outcome. It carries ids, tags and outcomes, never a title or a body.

**Each change stands alone.** A change that cannot be made is `refused` with a `reason`, and the others go on:

- `invalid`: no `document_id`, neither `add` nor `remove`, or the same concept for both.
- `not_found`: no such tenant document, or no concept of that scheme by that id or tag.
- `forbidden`: the caller's access-control rules do not let it read the document, or write the statement (`link` on the document and on the concept's document; `propose` for a run).
- `not_projected`: the scheme names the classes it arranges (`@projects`), and the document is not of one of them or their subclasses. A scheme with no `@projects` takes any document.
- `retired`: an `add` to a concept that is retired, or whose scheme is. A remove, and the remove half of a move, are made there: taking documents off a retired concept is cleanup.
- `run_plane`: a remove or a move from inside a run (below).
- `statement_rejected`: a run proposing a placement an operator rejected.
- `write_refused`: the statement write refused it for another reason, named in `detail`.

**Who may call it.** An admin or a tenant operator (`substrate:tenant`), off the run plane. The HTTP route asks `write` on documents and is not on the member path, and the MCP op and the gRPC RPC are gated the same way. A member is refused the whole call. An admin may name another tenant with `?tenant=` (MCP and gRPC `tenant`). A token held to the run plane is refused too. The shared code also holds the rule for a call made inside a run, though no transport carries one there today: only an agent granted `statement_methods: [rule]` may place documents, and only by proposal. Each add is filed as a proposed placement with method `rule:placements`, for an operator to rule on, and a remove or a move is refused `run_plane`. Any other run is refused the whole call.

**Audit.** A call that wrote leaves one `placement_changed` record: the scheme and the counts by outcome, never a title or a document id. Each removal also names the caller in its statement's `judged_by`.

**Refusals of the whole call.** `400 invalid_body`, or `invalid_request` (no scheme, or not 1 to 500 changes); `403 forbidden` (not an operator, the ontology document is not readable, or no tenant scope); `404 scheme_not_found` (no scheme of that name in a confirmed ontology); `503 ontology_unavailable` (no SQL Memory, or the ontology could not be read completely: retry); `500 ontology_write_failed`. Over gRPC each is the ErrorInfo reason, with INVALID_ARGUMENT, PERMISSION_DENIED, NOT_FOUND, UNAVAILABLE and INTERNAL. A store fault partway through leaves the changes before it made: read the tree again before retrying.

## Editing a taxonomy on the Ontology page (RFC HU P3)

A scheme's entry on the Ontology page has two tabs, **Details** and **Tree**. The Tree tab shows the scheme as the taxonomy tree above: one level at a time, each concept with the documents at it or under it, proposed placements listed and marked. Selecting a concept lists the documents placed on it, each with the scheme's other concepts it is also in. A member sees the tree; only an operator sees the gestures.

**Gestures.**

| gesture | how | what is sent |
|---|---|---|
| rename | **Rename** | a plan of `rename`, then `update_chunk` with the new title and the plan's fingerprint |
| move | drag the concept onto another, or onto the scheme's row for the top; or **Move to…** | a plan of `move`, then `move_chunk` with the fingerprint |
| merge | drag with **Alt** held; or **Merge into…** | a plan of `merge`, then `update_chunk` with `merge_into` and the fingerprint (see [Merging two concepts of a scheme](ontology-maintenance.md#merging-two-concepts-of-a-scheme-rfc-hu-p3)) |
| retire | **Retire** | a plan of `retire`, then the retire with the fingerprint |
| add | **Add concept** | `create_chunk` under the selected concept, or at the scheme's top |
| split | **Split…** | new concepts under the split one, then one placements call moving the chosen documents |

Before a planned gesture is applied, the page shows the plan: the risk, the counts of what rests on the concept, the server's notes and any competency question that would stop passing. Declining sends nothing. A plan gone stale before the apply is planned again once, and shown again. A concept added is a new entry nothing rests on, so it needs no plan. A plan the runtime refuses is shown with its reason, and nothing is applied.

**Keyboard.** Every drag has a picker: **Move to…** lists the top of the scheme and every concept outside the concept's own subtree; **Merge into…** lists the same concepts less any locked one. The tree itself moves with the arrow keys, as the other trees do.

**Split.** Name the new narrower concepts, then choose, for each document placed on the concept, the new concept it goes to, or leave it where it is. **Suggest groups** fills the names and the choices from `node_stats` mode `split`, the recurring groups of the concept's documents. The split is not one change: the new concepts are added first, then the documents are moved in one placements call. If that call fails, the new concepts stay, empty, and the page says so; move the documents again.

**Placements.** The documents listed under the selected concept are edited in place:

| gesture | how | what is sent |
|---|---|---|
| add | drag a document onto another concept; or pick documents and **Add to…** | one placements call, each change `add` |
| move | drag with **Alt** held; or pick documents and **Move to…** | one placements call, each change `add` and `remove` (the selected concept) |
| remove | **Remove** on a document, or on the picked ones | one placements call, each change `remove` |
| accept | **Accept** on a proposed placement | `/v1/_statements/rule` with the statement's id, action `accept` |
| reject | **Reject** on a proposed placement, with the reason the ruling asks for | `/v1/_statements/rule` with the statement's id, action `reject` and the reason |

Dragging a picked document carries every picked one. **Pick all** picks the documents shown (one page). **Add to…** and **Move to…** list every concept of the scheme in force but the selected one: a document may sit on a concept and on a broader or narrower one. A placements call is sent first as a dry run, and the page shows what each change would come to. Declining sends nothing, and a dry run with nothing to write (every change refused, already there or not there) is not sent again. Each change is made or refused on its own: a refused one is shown on its document with the runtime's reason and detail, and the others are made. Removing a proposed placement rejects it, so a proposed placement offers **Accept** and **Reject** instead of **Remove**. An accept or reject is a ruling of the review queue, the same as on the Review page: its dry run must find the statement, and a ruling the runtime refuses is shown on the document.

**What is offered.** A concept that is locked (`@locked`, on it or on a broader concept), retired, or in a scheme that is locked or adopted (`@origin adopted`) shows rename, move, merge, split and retire disabled, with the reason. A concept may still be added under an adopted scheme's concepts. The runtime checks every gesture again; the page's rules only spare a refusal.
