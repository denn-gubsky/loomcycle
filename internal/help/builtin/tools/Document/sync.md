---
name: Document/sync
description: "Document op=sync — reconcile a bound document with its peer copy, git file, Skybits doc or Google Doc, pulling the other side's changes in (default), pushing yours, or both."
---
`sync` copies changes between a local document and the peer document it was
bound to with `set_remote`. It only works when the operator has configured
that peer as a document source. Run `diff_remote` first to see what it will
change. A document bound to a file in a git repository syncs by part instead:
see "A git binding" below; one bound to a Skybits doc or a Google Doc syncs by
section: see "A Skybits binding" and "A Google Docs binding".

**Only keyed chunks travel** — chunks that carry a `natural_key` (written with
`upsert_chunk`). Chunks are matched across the two servers by that key, never
by id. Chunks made with `create_chunk` or `import_md` have no key and are
skipped (counted in `excluded_unkeyed`).

**Only the bound document is written.** A key is unique across a scope, so a
peer chunk whose key a chunk of ANOTHER document here holds is a conflict: that
chunk is neither changed nor moved, the key is counted in `conflicts` and named
in `conflicting_keys`, and the rest of the sync goes ahead. `diff_remote`
lists the same keys beforehand. On a push, a new key the peer cannot say is
free (it refuses or fails the read that asks) is a conflict too, and the next
push asks again.

For each keyed chunk, the side being written to receives the other side's
title, type, status, body, tags and validity period (`valid_at` /
`invalid_at`; a peer on an older version has none, which reads as undated),
its place in the tree (under the chunk
with the same parent key, at the same position; with no keyed parent, under
the root), and the `link_chunks` links between keyed chunks. Nothing is
deleted: a chunk or link that exists only on the receiving side stays. An
overwritten body is kept in that chunk's `history`. Facts a judge marked
unsupported are not copied.

## Links and their evidence

A link travels with its `confidence`, `valid_at` / `invalid_at` and
`attributes`. Only asserted links travel: a proposal is one side's review
state, and a link a judge refuted or an operator rejected stays where it is.

- **Pull.** A pulled link is written here with method `sync` and
  `attributes.origin_method` `peer:<source>`; what the peer said about it is
  kept beside it: `attributes.peer_method` (the method it was made by there,
  or for a link the peer itself pulled, the method it was first made by) and
  `attributes.peer_status`. It arrives **proposed**, for review here, unless
  the operator declared the source `trust: asserted`; then it stays asserted.
  A link the peer marks as a person's is never a person's here.
- **Evidence** is matched by the cited chunk's `natural_key` and its quote is
  checked again against this side's text, as `link_chunks` checks it. A row
  that cannot be checked here is dropped and counted in `evidence_dropped`: a
  quote from an unkeyed chunk, a chat turn or another scope, a key this side
  does not hold or may not read, or a quote that does not occur in this side's
  text. Evidence already recorded is not added twice.
- **A link that holds here** gains nothing from a source the operator has not
  declared `trust: asserted`: its envelope is kept (counted in
  `edges_envelope_kept`) and the peer's quotes are not added (counted in
  `evidence_dropped`).
- **A link pulled before** from a trusted source is updated in place when the
  peer's copy changed:
  its `confidence`, `invalid_at` and `attributes` follow the peer, a value the
  peer cleared is cleared, and its evidence is kept (counted in
  `edges_updated`). `valid_at` is part of a link's identity, so a peer link
  with another `valid_at` arrives as a second link beside the first. Once an
  operator here accepts a pulled link, it keeps its envelope like a link
  written here, counted in `edges_envelope_kept`.
- **A link written here** (by you, an import or a rule) keeps its own
  confidence, validity and attributes; only evidence it lacks is added. A
  difference is counted in `edges_envelope_kept`.
- **Push** sends the same envelope and the evidence the peer can check: a
  quote from a keyed chunk of this document whose text the peer now holds.
  The peer checks every quote again. A pushed link arrives on the peer with
  the peer's own `manual` method, its method here in
  `attributes.origin_method`. The peer has no way to change an existing
  link's envelope, so a push adds only the evidence a peer link lacks and
  counts an envelope that differs in `edges_envelope_kept`. A peer on an
  older version cannot check a quote of a chunk's title (`part: "title"`);
  when it refuses one, the link is sent again without its title quotes, and
  those are counted in `evidence_dropped`.

## Embeds

A sync never writes an embed's target text to the other side, on any kind of
binding: a `![[target]]` line goes out as that line. A line added in a git file
or on a peer becomes an embed here. A line typed in Skybits or Google Docs comes
in as plain text, except in the text of code, where it comes in as written. One
in a link's URL there comes in with its brackets escaped and is no embed. When a
part is edited there, it keeps the embeds it holds here; an embed line moved
there to another part comes in as plain text.

## Arguments

- `document_id` (or `id`), or `path` — one is required: the LOCAL document, as
  bound with `set_remote`.
- `direction` — `pull` (default): the peer's chunks are written into your
  document. `push`: your chunks are written to the peer. `both` (a git,
  Skybits or Google Docs binding only): each side's changes go to the other in one call.
  Omitted, the binding's own direction.
- `allow_mass_change` — a git sync the mass-change guard stopped runs anyway
  (see "A git binding").
- `under_path` — instead of a document: a Path folder bound to a git directory.
- `scope` — `user` (default), `agent` or `tenant`: the scope of the local
  document, and the scope read on the peer. See
  `{"op":"help","topic":"scopes"}`.

## Returns

`{direction, source, remote_ref, remote_document_id, local_document_id,
created, updated, unchanged, reparented, edges_added, edges_skipped_rejected,
excluded_unkeyed, excluded_withheld}` — counts of keyed chunks. `excluded_unkeyed`
counts the sending side's chunks that could not be carried.
`edges_skipped_rejected` counts the peer's links a pull left out because an
operator rejected that relation here; a sync never undoes a rejection.
Three more counts appear only when they are not zero: `edges_updated`,
`edges_envelope_kept` and `evidence_dropped` (see Links and their evidence), and
`conflicts` with `conflicting_keys` (at most 100) when a key is held by another
document, and `edges_skipped_conflict`, the links left out because an end is
such a key.

## Errors

- `sync: this run's agent holds no document_sync grant for direction "..."` —
  inside a run, the agent's `document_sync` must list the direction this sync
  runs in (the one passed, else the binding's). A folder sync (`under_path`)
  also needs the folder binding's own direction, since it binds each document
  it meets in that direction. Nothing was sent. Ask an operator to grant it,
  or sync off-run.
- `sync: this document is not bound to a remote (call set_remote first)`.
- `sync: unknown document source ...` — the source was removed from the
  configuration. Ask the operator.
- `sync: fetch remote document: ...` / `sync: remote document not found at ...`
  — the peer is unreachable, refused the call, or has no document at that
  path. Check `remote_ref`; a retry helps only for a network failure.
- `sync: fetch remote document: ... blocked: <host> has no public addresses` —
  the source was authored at runtime and its peer is on a private network the
  operator has not allowed; nothing was sent. A retry will not help: ask the
  operator to add that hostname to `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`.
- `sync: base_url host "<host>" is not in LOOMCYCLE_HTTP_HOST_ALLOWLIST or
  LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST ...` — the source was authored at
  runtime and the operator does not list its host; nothing was sent. A retry
  will not help: ask the operator to list the host, or to declare the source
  in the server config.
- `sync: fetch remote document: api_key_env "$cred:<name>": tenant "<tenant>"
  has no tenant-level credential of that name` — the source names a stored
  credential that the tenant owning the source does not hold; nothing was
  sent. Create it with `CredentialDef` (`scope: tenant`) in that tenant.
- `sync: direction must be "pull" (default), "push" or "both" (git) ...` —
  `up` and `down` belong to `reorder_chunk`.
- `sync: a peer loomcycle binding syncs one direction per call ...` — `both`
  needs a base, which only a git binding keeps.
- `sync: mass_change: this sync would change N of M parts ...` — the guard
  stopped a git sync; nothing was written. Check with `diff_remote`, then pass
  `allow_mass_change: true` if it is meant.
- The sync is not all-or-nothing: if it fails part-way, what was already
  written stays. Running it again continues from where it stands.

## Examples

Pull the peer's latest keyed chunks into the local runbook:

```json
{"op": "sync", "path": "/docs/runbook"}
```

```json result
{"direction": "pull", "source": "hq-docs", "remote_ref": "/docs/runbook",
 "remote_document_id": "0d9c8b7a6f5e4d3c2b1a09f8e7d6c5b4", "local_document_id": "b4407b522dc11495d3de371311db17f0",
 "created": 2, "updated": 1, "unchanged": 14, "reparented": 2, "edges_added": 1, "edges_skipped_rejected": 0, "excluded_unkeyed": 3, "excluded_withheld": 0}
```

Push local edits up to the peer:

```json
{"op": "sync", "id": "b4407b522dc11495d3de371311db17f0", "direction": "push"}
```

## A git binding

A document bound to a git source (`remote_ref` `<branch>:<path>`) crosses as its
clean Markdown (`export_md` without metadata or the provenance line) and comes
back split into parts by heading, as `import_md reimport` keys them. The binding
remembers the parts both sides held at the last sync (the base), so each side's
changes since are known. One direction per call:

- **pull** writes each part changed only in the file into the document
  (`update_chunk`, so the part's `history` keeps what it replaced) and creates a
  part added there. The document's title and the text before its first
  section cross like a part (`title_updated`). A part the file moved under
  another section, or a reordering of a section's parts there, is carried
  here when this side left them as they were (`moved`). A part changed on
  both sides is a **conflict**, settled by the binding's `conflict_rule`:
  `remote` takes the file's; `local` (the default) and `hold` keep this
  side's. A part removed on either side is listed (`removed_on_remote`,
  `removed_here`), never deleted and never brought back.
- **push** writes the document into the file in one commit on the bound branch,
  by the operator's git identity, with a `Loomcycle-Sync:` trailer naming the
  binding and its subject. It writes nothing when the file holds a part changed
  or added there since the base: `remote_changes` and `conflicts` name them and
  the state is `remote_ahead` or `conflicts`; pull first. A part removed from
  the file is written back (`removed_on_remote`), and a part removed here
  leaves the file (`removed_here`; the file's history keeps it). A push to the repository's
  default branch is refused (`default_branch_not_allowed`) unless the source
  allows it. The file is spliced, not rewritten: each part the file already
  holds keeps its own bytes there, and only the parts that changed are
  replaced.
- **both** runs both halves in one call: what changed only in the file is
  written here, what changed only here goes into the file, and a part changed
  on both sides follows the binding's `conflict_rule` — `local` (the default)
  writes this side's into the file, `remote` takes the file's here, and `hold`
  writes neither side for that part (the state is then `conflicts`). A part
  added on one side is created on the other. A part removed on one side stays
  on the other and is not written back; each sync lists it again, and the
  state is `diverged`. The file is written in one commit; if another writer
  changed it in between, the sync starts again from a fresh read.
- **A first sync** (no base yet) takes the side being read: a pull takes the
  file's parts, a push writes the document over the file, whose history keeps
  what was there.

Every request to the repository goes through the same checks as the Git tool:
the operator's git host lists, `fetch` / `push` on `git:<host>/<path>` asked of
the binding's subject, the source's `$cred:` or `$ghapp:` credential resolved
for that subject and that repository only, and a `git_<op>` audit line per
attempt. A rejected push (another writer moved the branch) is tried again over
the new head when the file itself was not changed there; otherwise the sync
stops (`remote_ahead`). A sync also writes one `document_sync` audit line: the
binding, the repository, the direction, the state, the revisions on both sides
and the counts.

**Conflict records.** Every part changed on both sides is kept as a record —
the base text, both versions, and which one both sides hold now (`kept`:
`local`, `remote`, or `neither` for `hold` and a one-way sync) — named in
`conflict_ids`. A later sync renews an open record; one that finds the two
sides agreeing on a held part marks it resolved. Read them with
`list_conflicts`, settle one with `resolve_conflict`.

**The mass-change guard.** A sync that has a base and would change more than
`storage.sync_max_change_percent` (default 30%, never fewer than three) of the
document's parts — or, for a folder, of its documents — writes nothing and
fails with `mass_change`. `diff_remote` shows the reading as `mass_change`
(`changes`, `parts`, `limit`, `over`); pass `allow_mass_change: true` to run it.

**A file gone from the remote** leaves the binding `remote_gone`. A document
that was imported (one a folder pull made) is also marked with its source
removed (`source_marked_removed`, the `source/removed` tag), as
`mark_source` does.

Returns `{document_id, remote_ref, direction, state, remote_revision, commit?,
written, updated, created, unchanged, conflicts, remote_changes?,
removed_on_remote?, removed_here?, moved?, title_updated?, outgoing?,
mass_change?, conflict_ids?, source_marked_removed?}`. `state` is `in_sync`,
`local_ahead`, `remote_ahead`, `conflicts`, `diverged` or `remote_gone` (the
file was there at the last sync and is gone). A refused credential leaves the binding `needs_reauth`.

**A folder.** `sync` with `under_path` (and no document) syncs a folder bound to
a directory: one clone for the folder. Each document under it is bound to its
file and synced as above; a pull makes a document (`source_kind: git`) for each
`.md` file under the directory that no document is named for, a push writes
the folder's documents in one commit, and `both` does both, in one commit. A document bound elsewhere, a file whose
name is not a Path name, and anything the folder's subject may not `sync` and
`write` are listed in `skipped` and left alone.

```json
{"op": "sync", "path": "/docs/runbook", "direction": "pull"}
```

```json
{"op": "sync", "under_path": "/kb/handbook", "direction": "push"}
```

## A Skybits binding

A document bound to a Skybits doc (a source of `kind: skybits`) syncs through
the Skybits MCP server the source names, by section: each heading of the doc
is a part, a level below the document's title, matched against the base as a
git file's parts are. `pull`, `push` and `both`, the conflict rules, conflict
records, the mass-change guard and `diff_remote` behave as for git. What
differs:

- **The text.** The doc's HTML is read as Markdown, and a part's Markdown is
  written as HTML. Both sides are compared in the form a text has after a
  trip to Skybits and back, so a spelling Skybits does not keep
  (`__bold__` for `**bold**`) is never an edit. Formatting Markdown has no
  syntax for (underline, superscript, colour) is not carried; a heading
  crosses as plain text; an image crosses only when its source is an http(s)
  URL (a chunk image crosses as its alt text).
- **What a push writes.** Only the sections whose text differs, each as an
  exact replace of that section's HTML as read, all in one atomic batch: the
  other sections and every section's id stay. A section anyone changed since
  the read makes the whole batch fail and nothing is written; `both` then
  starts again from a fresh read. A part new here is inserted before the
  section it precedes. A sync never removes or moves a section in Skybits,
  and never creates or removes a doc.
- **The title** does not cross (no tool the sync calls reads it); neither do
  tags. The text before the doc's first heading crosses as the document's
  opening text.
- **The account's settings.** An edit the Skybits account blocks or holds for
  review leaves the state `needs_review`; nothing is counted as written, and
  the next sync tries again.
- **Nothing to do.** A sync whose binding is `in_sync`, whose doc is still at
  the revision recorded (from `document_history`) and whose document still
  has the text recorded writes nothing and reads no more.

Every call to the server acts as the binding's subject (its tenant and user,
never the agent), so the server's own credential resolves for that subject.
The server must be one the subject's tenant or the operator mounted; only
`read_document`, `document_history` and `edit_document` are called; each call
is asked of the subject's access-control rules as `invoke` on
`mcp:<server>/<tool>`; and each call writes a `document_sync_mcp` audit line
(server, tool, outcome; never the text), besides the sync's `document_sync`
line. `remote_revision` is the doc's Skybits revision.

```json
{"op": "sync", "path": "/docs/runbook", "direction": "both"}
```

## A Google Docs binding

A document bound to a Google Doc (a source of `kind: google_docs`) syncs
through the Google Docs MCP server the source names, by section, as a Skybits
binding does: each heading of the doc is a part, a level below the document's
title, and `pull`, `push`, `both`, the conflict rules, conflict records, the
mass-change guard and `diff_remote` behave as for git. What differs:

- **The text.** The doc is read as Markdown: headings, paragraphs, bulleted
  and numbered lists, quotes (an indented paragraph), code (Roboto Mono, a
  block at 9pt), bold, italic, strikethrough and links. Both sides are
  compared in the form a text has after a trip to the doc and back, so a
  spelling the doc does not keep is never an edit.
- **A suggestion is not text.** A suggested insertion is not read; a
  suggestion alone changes nothing a sync sees. A section holding a pending
  suggestion is not written over, so a person's suggestion is never lost.
- **What a push writes.** Only the sections whose text differs, each body
  replaced inside its own paragraphs (a heading keeps its style and its id),
  all in one `update_doc` batch under the revision read. A doc anyone changed
  since the read refuses the whole batch and nothing is written; `both` then
  starts again from a fresh read, at most three times, and `push` stops at
  `remote_ahead`. A part new here is inserted before the section it precedes,
  at its siblings' level. A sync never removes or moves a section there, and
  never creates or removes a doc.
- **What a push refuses.** A part holding what a Google Doc would lose — a
  table, an image, raw HTML, a horizontal rule, a relative link, a list that
  nests bulleted and numbered items — and a section of the doc holding a
  table, an embedded object or a pending suggestion, refuse the whole write,
  naming each part; nothing is written there, the binding records
  `last_outcome: failed`, and a pull still reads such a section (a table as a
  Markdown table).
- **The title** is read and comes here like any change there, but is never
  written there (neither tool can). A title changed here stays here. The text
  before the doc's first heading crosses both ways as the document's opening
  text.
- **One tab.** A doc with several tabs is refused.
- **Every sync reads the doc whole**: there is no change cursor.

Every call to the server acts as the binding's subject, as for Skybits; only
`read_doc` and `update_doc` are called, each asked of the subject's
access-control rules as `invoke` on `mcp:<server>/<tool>` and audited on a
`document_sync_mcp` line. `remote_revision` is the doc's `revisionId`.

## Syncs no one calls

A binding made with `auto: true` in direction `push` or `both` is synced when
its document changes here, a while after the last edit (the edit has to be
about ten seconds old; a document edited without pause is still synced every
few minutes). It needs the change feed (`LOOMCYCLE_MEMORY_CHANGES_ENABLED`);
without it, such a binding syncs only when called. The sync acts as the
binding's subject and asks that subject's current `sync` and `write` rights,
as every sync does. One server in a cluster runs these syncs. A sync that
fails is not retried: the next call carries the change. A sync's own writes
here do not start another. A document a folder sync has not bound yet waits
for the folder's next sync.
