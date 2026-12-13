---
name: Document/release_snapshot
description: "Document op=release_snapshot — one document release read in graph_snapshot's shape: its documents, chunk trees, relations and Path names as recorded, paged by whole documents."
---
`release_snapshot` reads a release `take_release` made and answers in
`graph_snapshot`'s shape, so a viewer draws a release as it draws the live
scope. Each section is what `graph_snapshot` gave under the release's root path
when the release was taken: the same columns, codes and cursor. It writes
nothing.

A release the caller may not read in full (a document it recorded is
unreadable at one of its recorded Path names) is answered as missing, as
`get_release` answers it. A relation leaving the release is shown only when its
far end still exists and the caller may read its document now, as
`graph_snapshot` asks of an end off the page. A document a subject erasure or a
purge redacted reads `[erased]`, with no Path name.

## Arguments

- `id` — the release. Or:
- `name` with `under_path` — the release by name under its root path (`/` when
  `under_path` is left out).
- `include` — any of `documents`, `chunks`, `edges`, `dirents` (the default is
  all four). A release records no fact metadata and no map positions, so
  `facts` and `projection` are refused.
- `page_documents` — documents per page (default 200, at most 1000).
- `after` — `page.next_cursor` from the previous page.
- `edge_budget` — the most relations one page returns (default 50000, at most
  200000).
- `include_proposed` — also show relations proposed for review (default
  `false`).
- `scope` — `user` (default), `agent` or `tenant`.

The release is read whole: `document_ids`, `chunk_ids`, `type(s)`,
`status(es)`, `tag`, `tag_prefix` and `as_of` are refused.

## Returns

`{release, page, documents, chunks, edges, dirents, codes}`, each section as
`graph_snapshot` returns it (see `Document/graph_snapshot`), and `release` the
release's header. `dirents` rides the first page only.

## Examples

```json
{"op": "release_snapshot", "scope": "tenant", "name": "approved", "under_path": "/projects/alpha", "page_documents": 100}
```

```json result
{"release": {"id": "5f0c2a9e4b7d41c88e3a1f6b2d9c0e17", "name": "approved", "root_path": "/projects/alpha", "documents": 4}, "page": {"documents": 4}, "documents": {"ids": ["…"], "titles": ["Plan"], "paths": [["/projects/alpha/plan"]]}, "chunks": {"ids": ["…"], "document_idx": [0], "parent_idx": [-1]}, "edges": {"ids": [], "external": [], "truncated": false}, "dirents": {"paths": ["/projects/alpha/plan"], "kinds": ["document"]}, "codes": {"types": [], "statuses": [], "kinds": []}}
```
