---
name: Document/get_chunk
description: "Document op=get_chunk — one chunk with its Markdown body, fields, tags, current revision and, for a fact, its time and provenance block."
---
`get_chunk` reads one chunk in full: its body, fields, tags, and its current
`revision`, which `update_chunk` requires. For a fact it also returns the
`entity` block (timestamps, natural key, source quote, verdict). Always call it
right before `update_chunk` so the revision you pass is current.

## Arguments

- `id` (required) — the **chunk** id. For a document's top chunk, use the
  `root_chunk_id` from `get_document`; a `document_id` here is "no such chunk".
- `scope` — `user` (default), `agent` or `tenant`.
- `with_summary` — add the nearest annotation at or above this chunk as `summary` (`{level, brief, abstract, stale?, chunk_id?}`; `chunk_id` names the ancestor it came from), and the document's own as `document_summary`. On a taxonomy node's chunk (a concept or a document class, tenant scope) it also adds `series`: the node's latest count, share and trend from the built-in series, as `describe_ontology` `with_stats` gives it.
- `summary_chars` — with `with_summary`, the most abstract characters the answer carries (default 2000, at most 8000).

## Returns

`{id, document_id, position, title, revision, body}` plus, when set:
`parent_id`, `type`, `status`, `fields`, `tags`, and `asset: {media_type,
size}` for an image chunk (the bytes are served separately).

A chunk whose own body is empty and that has children — a section whose text
is all in its sub-sections — also returns `children: [{id, title}]`: its
children one level down, in document order, at most 50, with
`children_truncated: true` when there are more. Read the one you need with
`get_chunk`.

`definitional: true` marks a chunk in a definitions passage: its document's
class (in a confirmed ontology) declares `@definitions`, and the chunk's title
or an ancestor's below the root matches it. Absent otherwise, and never on the
chunk a write op (create_chunk, update_chunk, set_asset) returns — read it back
with get_chunk.

`boilerplate: [[start, end], …]` lists the paragraphs of the body that its
document's class (in a confirmed ontology) marks with `@boilerplate`: amendment
instructions, effective-date clauses and the like, text no relation should be
drawn from. Each pair is a paragraph's span in characters (Unicode code points,
as evidence spans are), without the line breaks around it. Absent when none
match, and never on what a write op returns.

A fact also carries `entity`: `retired` (always present; true once a
`supersede_chunk` retired it), and when set `valid_at`, `invalid_at`,
`observed_at`, `created_at`, `expired_at`, `class`, `origin`, `natural_key`,
`confidence`, `source_quote`, `subject`, `run_id`, `session_id`, and after a
verdict `judged_at`, `withheld`, `judge_reason`, `judged_by`. Times are unix
nanoseconds.

## From a release

With `release` (a release id from `list_releases`), the chunk is read as the
release recorded it, and nothing is written: its body, fields, tags, revision
and image metadata then, even if it has since changed or been deleted, plus
`release` (`{id, name, created_at}`). A release records no fact metadata, so
`entity`, `children`, `definitional` and `boilerplate` are not returned. A chunk
a subject erasure or a purge redacted reads `erased: true`, titled `[erased]`,
with an empty body. `with_summary` is refused with `release`. A release the
caller may not read in full is answered as missing; a chunk it does not hold is
`get_chunk: the release holds no chunk <id>`.

```json
{"op": "get_chunk", "scope": "tenant", "id": "5d8e2f1a0b9c4d3e7f6a5b4c3d2e1f00", "release": "5f0c2a9e4b7d41c88e3a1f6b2d9c0e17"}
```

## Errors

- `get_chunk: missing required field: id`.
- `get_chunk: no such chunk: <id>` — wrong id, a document id, or a chunk from
  another scope. Find the id with `search` or `query_chunks` rather than
  guessing.
- `get_chunk: body: ...` — the body could not be read; retrying is reasonable.

## Examples

Read a chunk before editing it:

```json
{"op": "get_chunk", "id": "5d8e2f1a0b9c4d3e7f6a5b4c3d2e1f00"}
```

```json result
{"id": "5d8e2f1a0b9c4d3e7f6a5b4c3d2e1f00", "document_id": "b4407b522dc11495d3de371311db17f0", "parent_id": "9e1c3a7d2b5f4e6081a2c3d4e5f60718", "position": 0, "title": "Timeline", "type": "section", "revision": 3, "body": "Beta on **1 March**, GA on 1 April.", "tags": ["release"]}
```

Read a fact in the tenant store, with its `entity` block:

```json
{"op": "get_chunk", "id": "0f1e2d3c4b5a69788796a5b4c3d2e1f0", "scope": "tenant"}
```

Read a search hit in full, with the summary of the section above it and of its
document:

```json
{"op": "get_chunk", "id": "c7d2e4f6a8b04c1d9e3f5a7b9c1d3e5f", "scope": "tenant", "with_summary": true}
```
