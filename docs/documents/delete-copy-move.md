# Deleting, copying and moving

[Documents](../DOCUMENTS.md)

## Deleting and restoring (RFC HW)

A delete can be undone for a while (RFC HW). `delete_document` and `delete_chunk` from a caller mark the rows deleted instead of removing them. Every read skips a deleted row. The rows stay restorable for `storage.deleted_retention_days` (default 30), and then a sweep removes them for good.

What a delete does:

- It marks the document and its chunks, or a chunk and the chunks under it. A chunk deleted earlier on its own keeps its own time.
- It removes the document's Path names and records them on the document row, so another document may take a name meanwhile.
- It moves the unique keys of the deleted chunks aside (`natural_key`, `identity_key`, `work_key`), so a new chunk may take a key meanwhile.
- It drops the chunks' embeddings and derived search units, and takes their annotations out of the annotation index.
- A fact derived from the deleted text keeps its quote and is marked source-gone. A relation that no live fact states any more ends. The delete records its time on both, so a restore can undo exactly those.
- Bodies, revisions, tags, side rows and relations stay.

`delete_document` with `purge: true` removes the document at once, as before. Only the operator may purge, and only off-run. The runtime's own removals (a move's source, ontology jobs, the annotation pass) also remove at once.

`list_deleted` lists the deleted documents and the deleted chunk subtrees of live documents, each with `deleted_at`, `deleted_by`, `restorable_until`, and what the delete holds against the scope's quota until swept: `chunk_count`, and `held_bytes` (the bytes of the chunks' titles and stored revisions). The answer also sums `held_bytes`. `under_path` narrows it to documents that were named under a path. A caller whose access-control rules do not let it read every document of the scope is refused the whole list, so it never sees a title or a name it may not read.

`restore_document` brings one delete back:

- by `id`, or by the `path` the document had (with `id`, `path` is a new name to restore under);
- or a chunk subtree by `chunk_id`, when its document is live and its parent is not deleted.

It brings back only the rows that delete marked, and puts the names and keys back. If another document took a name, or another chunk took a key, the restore is refused and the refusal names it. Pass `path` to restore under another name. The bodies are re-embedded and the annotations re-indexed. Derived search units come back on the next `derive_units` pass. The relations the delete ended and the facts it marked source-gone come back, unless something else changed them since.

Who may restore:

- off-run: the scope's owner (the user, for the user scope), the tenant's operator, or the admin;
- in a run: only an agent that holds the scope in `restore_scopes` (an AgentDef field: `agent`, `user`, `tenant`; unset grants none);
- a run that holds `Document` in `read` or `no_delete` mode is refused, whatever its grant.

Subject erasure is not affected: it drops the subject's whole SQL Memory database and user Memory, deleted rows included.

Where to call them. Both ops travel the same Document surface as every other op, so each transport has them with the same rules (no separate restore route):

- HTTP: `POST /v1/_document` with `{"op": "restore_document", ...}` or `{"op": "list_deleted", ...}`; `?scope_id=` and `?tenant=` browse another subject or tenant as for any document op. A refusal is a `422 tool_refused` carrying the tool's text (a taken name is named there).
- gRPC: the `Document` RPC. MCP: the `document` tool.
- TypeScript: `client.restoreDocument()` and `client.listDeletedDocuments()`. Python: `restore_document()` and `list_deleted_documents()`.
- Web UI: **Documents → Recently deleted** lists the user or tenant scope's deletes with the time left and the space held, and restores one, under a new name when its old one was taken.
- An agent registered with MCP `register_agent` takes `restore_scopes` too.

## Copying documents between scopes (`copy_documents`)

A document lives in one scope (agent, user or tenant), and every one of its
rows is keyed by that scope. `copy_documents` copies a set of documents
(`document_ids`, `under_path`, `under_paths`; at most 500) from `scope` into
`to_scope` on the server.

**Why on the server.** `export_md` + `import_md` from the client would mint new
ids, keep only the current bodies, drop every relation between two of the
documents, and pass every body through the caller. Copying the rows keeps all
of it.

**What it carries.** Everything `delete_document` clears:
- the document row, its chunks and their tags, revisions, canvas layout and
  image bytes;
- the document's tags and types;
- each chunk's body (with its import provenance) and derived units, indexed
  again in the target by the deployment's embedder;
- the Path names, rewritten by `path_map` (longest prefix wins);
- the statements between members of the set, with their evidence.

Each table is read with `SELECT *`, so a column a later migration adds travels
without the op naming it.

**What stays behind.**
- A statement with one end, or one evidence quote, outside the set stays in the
  source and is listed under `dangling`.
- The tenant ontology, subject documents and documents holding facts are refused
  by name. Facts and subjects have an identity (their natural key) that a copy
  between scopes would split.
- A target name already taken is refused (`path_collision`), and so is a work
  key or identity key the target already holds (`key_collision`). Each refusal
  names its document, and the rest of the set goes ahead.

**Safety.**
- It is a **dry run unless `dry_run: false`**.
- The target scope goes through the same gate as any call's `scope`: tenant
  needs both grants.
- Under access control, the op needs read on each source document and write on
  each target name. A document the caller may not read is left out of the set
  before anything is checked: under a path it is neither refused, counted nor
  listed, and named by id it is refused as `not_found`, as a missing id is.
- A copy gets new ids, and its root records `copied_from: {scope, document_id}`.
- One document's rows go into the target in one transaction, read in full
  before it opens: a SQLite scope has one connection.
- Each copy is announced on `documents/ingested` with reason `copied`.

## Moving documents between scopes (`move_documents`)

`move_documents` takes the same set and `path_map` as `copy_documents` and
carries the same rows, but **keeps every id** (document, chunks, statements,
evidence) and removes the documents from `scope`. A reference to any of them
still resolves, now in `to_scope`. A move into the same scope is refused; that
is the Path tool's `mv`.

**Relations at the edge of the set.** A relation cannot span two scopes. A
relation between a moved document and one outside the set refuses the move,
and the dry run lists it under `dangling` with `blocked_by:
"dangling_relations"`. `dangling: "drop"` moves the set and deletes those
relations with the source (`dropped` counts them).

**Refusals.** Those of a copy, plus `id_collision` when `to_scope` already holds
the id. A live lease on the source scope (a links-agent pass) refuses the whole
call; retry when it ends. Under access control a move also needs write and
delete on each source document, and `dangling: "drop"` needs link on both ends
of each relation it deletes; a relation into a document the caller may not read
blocks the move (`blocked_by: "forbidden_relations"`) without being listed.

**Confirming.** It is a dry run unless `dry_run: false`, and a real move needs
`expect_count`, the dry run's `counts.documents`. If the set changed, nothing
moves.

**The order, and resuming.** The scopes' SQL rows, bodies and Path names are
separate stores, so a move writes in an order that keeps something whole:
1. Each document's target rows go in one transaction with a row in the target's
   `document_moves` table, the unfinished-move marker. Then its bodies, then the
   relations between members.
2. Each target is checked against its source: chunk, revision and asset counts,
   and no failed body or relation write.
3. The source is removed as `delete_document` removes it, except the change
   feed, which belongs to the id and carries on.
4. The target is named, its marker cleared, and it is announced on
   `documents/ingested` with reason `moved`.

The **same call again resumes** from any step. A target holding this move's own
marker is its unfinished work, not an `id_collision`; a marker whose source is
gone only needs step 4, which every move between the same two scopes finishes
first (a dry run lists them under `to_finish`). A document that could not be
checked or removed is reported under `unfinished` and keeps its source.

**While a move is unfinished** the target's `query_documents` and
`graph_snapshot` leave the document out, and it has no Path name in the target
yet. Memory search is not filtered: for the seconds a move takes, or until an
interrupted one is resumed, a search reading both scopes can find the document
in each.

**Audit.** With `LOOMCYCLE_AUDIT_LOG_PATH` set, each real move writes a
`document_move` record: the caller, both scopes, the ids moved and the counts.
