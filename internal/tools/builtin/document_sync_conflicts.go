package builtin

// document_sync_conflicts.go — RFC IC P3: conflict records, list_conflicts and
// resolve_conflict.
//
// A part both sides changed differently is settled by the binding's rule
// (document_sync_merge.go) and, whatever the rule did, kept as a record: the
// part, the base text and both versions, and which version the two sides hold
// after the sync (kept: local, remote, or neither for a hold or a one-way
// sync). A record is a row of the scope's document plane, beside the binding it
// belongs to (like P1's tables: no store migration, it travels with the scope,
// and it goes with the binding). It is never searched and is not part of the
// document. One record per part stays open: a sync that finds the same part
// in conflict again renews it; one that finds the two sides agreeing on a part
// it held marks it resolved (sides_agree).
//
// resolve_conflict settles one record: the chosen text (this side's part, the
// remote's, or a text the caller gives) is written to whichever side does not
// hold it, the part alone (the file is spliced, every other part kept byte for
// byte), and the base takes it, so the next sync sees the part agreed. It asks
// what a sync asks: the sync verb and write on the document, the binding's
// subject's rights again (Q11), and in a run the document_sync grant for the
// direction it writes.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/gitsource"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// documentSyncConflictsDDL: one row per conflict a sync found (RFC IC 3.4).
const documentSyncConflictsDDL = `CREATE TABLE IF NOT EXISTS document_sync_conflicts (
		id TEXT PRIMARY KEY, document_id TEXT NOT NULL, anchor TEXT NOT NULL, chunk_id TEXT,
		rule TEXT NOT NULL, kept TEXT NOT NULL, base_body TEXT,
		local_title TEXT, local_body TEXT, remote_title TEXT, remote_body TEXT,
		state TEXT NOT NULL, resolution TEXT,
		created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL, resolved_at BIGINT)`

// documentSyncConflictsDocDDL serves a document's records.
const documentSyncConflictsDocDDL = `CREATE INDEX IF NOT EXISTS document_sync_conflicts_doc
		ON document_sync_conflicts(document_id, state)`

// Conflict record states and how a record was resolved.
const (
	conflictStateOpen     = "open"
	conflictStateResolved = "resolved"

	conflictResolvedSidesAgree = "sides_agree"

	conflictListDefault = 50
	conflictListMax     = 500
)

// syncConflict is one record.
type syncConflict struct {
	ID, DocumentID, Anchor, ChunkID, Rule, Kept, BaseBody string
	LocalTitle, LocalBody, RemoteTitle, RemoteBody        string
	State, Resolution                                     string
	CreatedAt, UpdatedAt                                  int64
	ResolvedAt                                            *int64
}

const syncConflictCols = `id, document_id, anchor, COALESCE(chunk_id, ''), rule, kept, COALESCE(base_body, ''),
	COALESCE(local_title, ''), COALESCE(local_body, ''), COALESCE(remote_title, ''), COALESCE(remote_body, ''),
	state, COALESCE(resolution, ''), created_at, updated_at, resolved_at`

func scanSyncConflict(r []any) syncConflict {
	c := syncConflict{ID: asStr(r[0]), DocumentID: asStr(r[1]), Anchor: asStr(r[2]), ChunkID: asStr(r[3]), Rule: asStr(r[4]),
		Kept: asStr(r[5]), BaseBody: asStr(r[6]), LocalTitle: asStr(r[7]), LocalBody: asStr(r[8]), RemoteTitle: asStr(r[9]),
		RemoteBody: asStr(r[10]), State: asStr(r[11]), Resolution: asStr(r[12])}
	c.CreatedAt, _ = asInt64(r[13])
	c.UpdatedAt, _ = asInt64(r[14])
	if at, ok := asInt64(r[15]); ok {
		c.ResolvedAt = &at
	}
	return c
}

func (c syncConflict) view() map[string]any {
	m := map[string]any{
		"id": c.ID, "document_id": c.DocumentID, "anchor": c.Anchor, "rule": c.Rule, "kept": c.Kept, "state": c.State,
		"base":       map[string]any{"body": c.BaseBody},
		"local":      map[string]any{"title": c.LocalTitle, "body": c.LocalBody},
		"remote":     map[string]any{"title": c.RemoteTitle, "body": c.RemoteBody},
		"created_at": c.CreatedAt, "updated_at": c.UpdatedAt,
	}
	if c.Anchor == syncHeadAnchor {
		m["part"] = "head"
	}
	if c.ChunkID != "" {
		m["chunk_id"] = c.ChunkID
	}
	if c.Resolution != "" {
		m["resolution"] = c.Resolution
	}
	if c.ResolvedAt != nil {
		m["resolved_at"] = *c.ResolvedAt
	}
	return m
}

// recordGitConflicts files (or renews) a record for each conflict a sync found,
// and marks resolved the open records of the document whose part this sync
// found no longer in conflict. It answers the ids of the records it touched.
func (d *Document) recordGitConflicts(ctx context.Context, key sqlmem.ScopeKey, b syncBinding, res *gitMergeResult) ([]string, error) {
	type rec struct {
		anchor, chunk, base, kept string
		local, remote             mdChunk
	}
	var recs []rec
	for _, c := range res.plan.conflicts {
		recs = append(recs, rec{anchor: c.anchor, chunk: c.chunkID, base: c.baseBody, kept: c.kept,
			local: mdChunk{title: c.local.c.title, body: c.local.c.body}, remote: mdChunk{title: c.remote.c.title, body: c.remote.c.body}})
	}
	if res.headClash {
		base := ""
		if res.headBase.title != "" || res.headBase.body != "" {
			base = res.headBase.body
		}
		recs = append(recs, rec{anchor: syncHeadAnchor, chunk: res.after.rootID, base: base, kept: headKept(res.headTake),
			local: res.headLocal, remote: res.headRemote})
	}
	open, err := d.query(ctx, key, `SELECT id, anchor FROM document_sync_conflicts WHERE document_id = ? AND state = ?`, b.DocumentID, conflictStateOpen)
	if err != nil {
		return nil, err
	}
	openByAnchor := map[string]string{}
	for _, r := range open.Rows {
		openByAnchor[asStr(r[1])] = asStr(r[0])
	}
	rule := b.ConflictRule
	if rule == "" {
		rule = syncConflictLocal
	}
	now := time.Now().UnixNano()
	var ids []string
	seen := map[string]bool{}
	err = d.withSqlTxn(ctx, key, func(txnID string) error {
		for _, r := range recs {
			seen[r.anchor] = true
			if id, ok := openByAnchor[r.anchor]; ok {
				ids = append(ids, id)
				if err := d.execTxn(ctx, txnID, `UPDATE document_sync_conflicts SET chunk_id = ?, rule = ?, kept = ?, base_body = ?,
					local_title = ?, local_body = ?, remote_title = ?, remote_body = ?, updated_at = ? WHERE id = ?`,
					nullIfEmpty(r.chunk), rule, r.kept, r.base, r.local.title, r.local.body, r.remote.title, r.remote.body, now, id); err != nil {
					return err
				}
				continue
			}
			id := newDocID()
			ids = append(ids, id)
			if err := d.execTxn(ctx, txnID, `INSERT INTO document_sync_conflicts (id, document_id, anchor, chunk_id, rule, kept, base_body,
				local_title, local_body, remote_title, remote_body, state, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				id, b.DocumentID, r.anchor, nullIfEmpty(r.chunk), rule, r.kept, r.base, r.local.title, r.local.body,
				r.remote.title, r.remote.body, conflictStateOpen, now, now); err != nil {
				return err
			}
		}
		// A part this sync held (or a one-way sync left) that is no longer in
		// conflict: the two sides agree on it now.
		for anchor, id := range openByAnchor {
			if seen[anchor] {
				continue
			}
			if err := d.execTxn(ctx, txnID, `UPDATE document_sync_conflicts SET state = ?, resolution = ?, resolved_at = ?, updated_at = ?
				WHERE id = ? AND kept = ?`, conflictStateResolved, conflictResolvedSidesAgree, now, now, id, conflictKeptNeither); err != nil {
				return err
			}
		}
		return nil
	})
	return ids, err
}

// conflictRow reads one record.
func (d *Document) conflictRow(ctx context.Context, key sqlmem.ScopeKey, id string) (syncConflict, bool, error) {
	res, err := d.query(ctx, key, `SELECT `+syncConflictCols+` FROM document_sync_conflicts WHERE id = ?`, id)
	if err != nil || len(res.Rows) == 0 {
		return syncConflict{}, false, err
	}
	return scanSyncConflict(res.Rows[0]), true, nil
}

// ---- list_conflicts ----

// listConflicts lists conflict records: of one document, of the documents at
// or under under_path, or of the scope; open ones unless status says resolved
// or all. The tool's guard leaves out the records of documents the caller may
// not read (docListConflicts).
func (d *Document) listConflicts(ctx context.Context, key sqlmem.ScopeKey, in docInput) (tools.Result, error) {
	limit := conflictListDefault
	if in.Limit > 0 {
		limit = min(in.Limit, conflictListMax)
	}
	state := in.Status
	switch state {
	case "":
		state = conflictStateOpen
	case conflictStateOpen, conflictStateResolved, "all":
	default:
		return errValidation(fmt.Sprintf("list_conflicts: status must be open (default), resolved or all, got %q", state), ""), nil
	}
	where := []string{"document_id IN (SELECT id FROM documents WHERE documents.deleted_at IS NULL)"}
	var args []any
	if state != "all" {
		where = append(where, "state = ?")
		args = append(args, state)
	}
	if in.ID != "" || in.DocumentID != "" || in.Path != "" {
		docID, err := d.docIDFromInput(ctx, key, in)
		if err != nil {
			return errNotFound("list_conflicts: "+err.Error(), "Pass the document's id or path; find it with op=query_documents."), nil
		}
		where = append(where, "document_id = ?")
		args = append(args, docID)
	}
	res, err := d.query(ctx, key, `SELECT `+syncConflictCols+` FROM document_sync_conflicts WHERE `+strings.Join(where, " AND ")+
		` ORDER BY updated_at DESC, id`, args...)
	if err != nil {
		return errFrom("list_conflicts: "+err.Error(), err), nil
	}
	var under string
	if in.UnderPath != "" {
		p, err := normalizePath(in.UnderPath)
		if err != nil {
			return errValidation("list_conflicts: under_path: "+err.Error(), ""), nil
		}
		under = p
	}
	rows := make([]syncConflict, 0, len(res.Rows))
	ids := []string{}
	for _, r := range res.Rows {
		c := scanSyncConflict(r)
		rows = append(rows, c)
		ids = append(ids, c.DocumentID)
	}
	var names map[string][]string
	if under != "" && len(ids) > 0 {
		if names, err = d.namesOfDocuments(ctx, key, ids); err != nil {
			return errFrom("list_conflicts: "+err.Error(), err), nil
		}
	}
	out := []any{}
	truncated := false
	// A record holds a part's text: one whose part is withheld from this
	// caller (the tenant ontology's Questions, RFC GQ P7.2) is left out before
	// the page is cut, as get_chunk would answer the part as missing. The
	// tool's guard asks read on each record's document (docListConflicts).
	withheld := questionWithholdingOf(ctx)
	for _, c := range rows {
		if under != "" && !namedUnder(names[c.DocumentID], under) {
			continue
		}
		if withheld.withholds(c.ChunkID) {
			continue
		}
		if len(out) == limit {
			truncated = true
			break
		}
		out = append(out, c.view())
	}
	return okJSON(map[string]any{"conflicts": out, "truncated": truncated})
}

// ---- resolve_conflict ----

// Resolutions a caller chooses.
const (
	conflictTakeLocal  = "local"
	conflictTakeRemote = "remote"
	conflictTakeText   = "text"
)

// resolveConflictDirection is the grant direction a resolution writes: the
// remote (push) for this side's text, this side (pull) for the remote's, both
// for a text of the caller's.
func resolveConflictDirection(take string) string {
	switch take {
	case conflictTakeLocal:
		return syncDirectionPush
	case conflictTakeRemote:
		return syncDirectionPull
	}
	return syncDirectionBoth
}

func (d *Document) resolveConflict(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (tools.Result, error) {
	const op = "resolve_conflict"
	if in.ConflictID == "" {
		return errValidation(op+": missing required field: conflict_id", "List the open records with op=list_conflicts."), nil
	}
	switch in.Take {
	case conflictTakeLocal, conflictTakeRemote:
	case conflictTakeText:
		if strings.TrimSpace(in.Body) == "" {
			return errValidation(op+": take text needs body, the text both sides get", ""), nil
		}
	default:
		return errValidation(fmt.Sprintf("%s: take must be local, remote or text, got %q", op, in.Take), ""), nil
	}
	docID, err := d.docIDFromInput(ctx, key, in)
	if err != nil {
		return errNotFound(op+": "+err.Error(), "Pass the document's id or path; find it with op=query_documents."), nil
	}
	c, ok, err := d.conflictRow(ctx, key, in.ConflictID)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	// A record of a withheld part is answered as missing, as list_conflicts
	// leaves it out: resolving it would read and write that part's text.
	if !ok || c.DocumentID != docID || questionWithholdingOf(ctx).withholds(c.ChunkID) {
		return errNotFound(op+": no conflict record "+in.ConflictID+" on this document", "List the document's records with op=list_conflicts."), nil
	}
	if c.State != conflictStateOpen {
		return errBusiness(op+": the record is already resolved ("+c.Resolution+")", ""), nil
	}
	direction := resolveConflictDirection(in.Take)
	if r := syncGrantRefusal(ctx, op, direction); r != nil {
		return *r, nil
	}
	b, ok, err := d.readBinding(ctx, key, mscope, docID)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	if ok && b.Kind == config.DocumentSourceKindSkybits {
		return d.resolveSkybitsConflict(ctx, key, mscope, in, c, b, docID), nil
	}
	if ok && b.Kind == config.DocumentSourceKindGoogleDocs {
		return d.resolveGDocsConflict(ctx, key, mscope, in, c, b, docID), nil
	}
	if !ok || b.Kind != config.DocumentSourceKindGit {
		return errBusiness(op+": the document is no longer bound to a git, skybits or google_docs source", "Bind it again with op=set_remote, or leave the record."), nil
	}
	if r := d.recheckBindingSubject(ctx, key, op, b); r != nil {
		return *r, nil
	}
	ds, r := d.gitSourceFor(ctx, b.Source)
	if r != nil {
		return *r, nil
	}
	ref, err := parseGitSyncRef(b.RemoteRef, ds.Config.BaseURL, false)
	if err != nil {
		return errValidation(op+": "+err.Error(), ""), nil
	}
	acl, err := d.bindingSubjectACL(ctx, b.TenantID, b.Subject, b.SubjectClass, b.SubjectToken)
	if err != nil {
		return errPermission(op+": "+err.Error(), "Bind the document again with op=set_remote, so the binding acts as you."), nil
	}
	unlock, err := d.editions.lock(ctx, key, "document", docID)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	defer unlock()
	s, f := openGitSession(ctx, d.Git, ds, b.actor(), acl, "document:"+key.Scope+":"+docID, ref.Branch)
	if f != nil {
		return gitFailureResult(op, f), nil
	}
	defer s.close()
	w, err := d.prepareGitDoc(ctx, key, mscope, s, b, ref)
	if err != nil {
		return errBusiness(op+": "+err.Error(), ""), nil
	}
	if !w.exists {
		return errBusiness(op+": the file is gone from the remote", "Sync the document to see its state."), nil
	}
	isHead := c.Anchor == syncHeadAnchor
	li, ri, gone := conflictPartIndexes(w, c)
	if gone != "" {
		return errBusiness(op+": "+gone+" no longer holds the part", "Sync the document; the record is renewed or resolved there."), nil
	}
	local := mdChunk{title: w.local.headTitle, body: w.local.headBody}
	remote := w.remoteHead
	localID := w.local.rootID
	if !isHead {
		local = mdChunk{title: w.local.parts[li].c.title, body: w.local.parts[li].c.body}
		remote = mdChunk{title: w.remoteOff[ri].c.title, body: w.remoteOff[ri].c.body}
		localID = c.ChunkID
	}
	chosen := local
	switch in.Take {
	case conflictTakeRemote:
		chosen = remote
	case conflictTakeText:
		chosen = mdChunk{title: local.title, body: in.Body}
		if strings.TrimSpace(in.Title) != "" {
			chosen.title = in.Title
		}
	}
	wroteLocal, wroteRemote, commit := false, false, ""
	imageRefused := ""
	if !sameHead(chosen.title, chosen.body, local.title, local.body) {
		if err := d.writeGitPart(ctx, key, mscope, localID, w.local.revision[localID], chosen.title, chosen.body); err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
		wroteLocal = true
		// Taking the file's version of an image part under omit takes its image
		// too, as a pull does (RFC IC Amendment 1); else the next push writes
		// the link over it. The person chose the file's side here, so a redraw
		// since the last sync does not stop it.
		if !isHead && in.Take == conflictTakeRemote && w.b.omitImages() && w.remoteOff[ri].c.assetData != "" {
			why, err := d.pullGitImage(ctx, key, mscope, localID, w.remoteOff[ri])
			if err != nil {
				return errFrom(op+": image: "+err.Error(), err), nil
			}
			imageRefused = why
		}
		if w.local, err = d.gitLocalSnapshot(ctx, key, mscope, docID, w.b.omitImages()); err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
		if !isHead {
			for i, p := range w.local.parts {
				if p.c.oldID == localID {
					li = i
				}
			}
		}
	}
	if !sameHead(chosen.title, chosen.body, remote.title, remote.body) {
		text, err := spliceOnePart(w, li, ri)
		if err != nil {
			return errBusiness(op+": "+err.Error(), ""), nil
		}
		var gf *gitSyncFailure
		commit, gf, err = s.publish(map[string]string{ref.Path: text}, map[string]string{ref.Path: w.blob},
			gitCommitMessage(ref.Path, key.Scope+"/"+docID, b.Subject))
		switch {
		case errors.Is(err, errGitSyncRemoteMoved):
			return errBusiness(op+": the file changed while the conflict was being resolved; nothing was written there",
				"Sync the document, then resolve the record again."), nil
		case err != nil:
			return errFrom(op+": "+err.Error(), err), nil
		case gf != nil:
			return gitFailureResult(op, gf), nil
		}
		wroteRemote = commit != ""
	}
	// The base takes the chosen text: the next sync sees the part agreed.
	if isHead {
		err = d.saveSyncHead(ctx, key, docID, w.local.rootID, chosen)
	} else {
		err = d.setSyncBasePart(ctx, key, docID, c.Anchor, chosen.body)
	}
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	now := time.Now().UnixNano()
	if err := d.exec(ctx, key, `UPDATE document_sync_conflicts SET state = ?, resolution = ?, resolved_at = ?, updated_at = ? WHERE id = ?`,
		conflictStateResolved, "take_"+in.Take, now, now, c.ID); err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	remoteRev := ""
	if commit != "" {
		remoteRev = gitRemoteRevision(commit, "")
	}
	d.auditGitSync(ctx, key, ds, b, "resolve_"+in.Take, b.State, remoteRev, sha256Hex(w.local.text), map[string]int{"written_local": boolInt(wroteLocal), "written_remote": boolInt(wroteRemote)})
	out := map[string]any{"conflict_id": c.ID, "document_id": docID, "resolved": true, "take": in.Take,
		"written_local": wroteLocal, "written_remote": wroteRemote}
	if commit != "" {
		out["commit"] = commit
	}
	if imageRefused != "" {
		out["image_not_taken"] = imageRefused
	}
	return okJSON(out)
}

// conflictPartIndexes finds a conflict record's part on both sides: its local
// part (li) and its remote part (ri), by the base's match, else by anchor. gone
// names the side that no longer holds it ("this document", "the file"). The
// head's record has neither (-1, -1).
func conflictPartIndexes(w *gitDocWork, c syncConflict) (li, ri int, gone string) {
	li, ri = -1, -1
	if c.Anchor == syncHeadAnchor {
		return li, ri, ""
	}
	for i, p := range w.local.parts {
		if p.c.oldID == c.ChunkID {
			li = i
		}
	}
	m := matchGitSides(w.base, w.local.parts, w.remoteOff)
	for _, bp := range w.base {
		if bp.anchor == c.Anchor {
			if i, ok := m.remote[bp.id]; ok {
				ri = i
			}
		}
	}
	if ri < 0 && li >= 0 {
		for i, p := range w.remoteOff {
			if p.anchor == w.local.parts[li].anchor {
				ri = i
			}
		}
	}
	switch {
	case li < 0:
		return li, ri, "this document"
	case ri < 0:
		return li, ri, "the file"
	}
	return li, ri, ""
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// spliceOnePart is the file with one part (li, ri; the head when ri < 0)
// replaced by the document's own segment for it, at the file's heading level;
// every other byte of the file stays. The text is read back before it is used.
func spliceOnePart(w *gitDocWork, li, ri int) (string, error) {
	pre, rsegs, rok := splitMarkdownSegments(w.remote)
	_, lsegs, lok := splitMarkdownSegments(w.local.text)
	if !rok || !lok || len(rsegs) != len(w.remoteOff)+1 || len(lsegs) != len(w.local.parts)+1 {
		return "", errGitSyncNoSplice
	}
	at, from := 0, lsegs[0]
	want := mdChunk{title: w.local.headTitle, body: w.local.headBody}
	if ri >= 0 {
		at, from = ri+1, lsegs[li+1]
		want = mdChunk{title: w.local.parts[li].c.title, body: w.local.parts[li].c.body}
	}
	var b strings.Builder
	b.WriteString(pre)
	for i, s := range rsegs {
		if i != at {
			b.WriteString(s.raw)
			continue
		}
		raw := strings.TrimRight(from.relevel(s.level), "\n") + "\n"
		if i < len(rsegs)-1 {
			raw += "\n"
		}
		b.WriteString(raw)
	}
	text := b.String()
	chunks, _ := parseLoomMarkdown(text)
	if len(chunks) != len(rsegs) || strings.TrimSpace(chunks[at].title) != strings.TrimSpace(want.title) ||
		strings.TrimSpace(chunks[at].body) != strings.TrimSpace(want.body) {
		return "", errGitSyncNoSplice
	}
	return text, nil
}

// ---- a remote that went away, and the audit line ----

// markRemoteGone marks an imported document's source removed when its file
// went away (RFC IC 3.4), as the runtime: mark_source's caller gate is for a
// person or an agent choosing to mark, and this is the sync's own finding. A
// document born here and pushed out was not imported: it gets only the
// binding's state. A failure is logged, never fatal: the state stands.
func (d *Document) markRemoteGone(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string) bool {
	changed, imported, err := d.setSourceStatus(ctx, key, mscope, docID, "removed")
	if err != nil {
		slog.WarnContext(ctx, "document sync: the remote went away but the document's source could not be marked removed", "document_id", docID)
		return false
	}
	return imported && changed
}

// auditGitSync writes a sync's one audit line (RFC IC 3.8): the binding, the
// source's repository and credential reference, the direction, the state it
// left, the revisions on both sides and the counts. Never a token or a text.
func (d *Document) auditGitSync(ctx context.Context, key sqlmem.ScopeKey, ds config.DocumentSource, b syncBinding, direction, state, remoteRev, localHash string, counts map[string]int) {
	if d.Git == nil {
		return
	}
	target := "document:" + key.Scope + ":" + b.DocumentID
	if b.DocumentID == "" {
		target = "folder:" + key.Scope + ":" + b.RemoteRef
	}
	d.auditSyncEvent(ctx, ds, b, target, direction, state, remoteRev, localHash, counts)
}

// auditSyncEvent records one document_sync line through the Git tool's sink.
func (d *Document) auditSyncEvent(ctx context.Context, ds config.DocumentSource, b syncBinding, target, direction, state, remoteRev, localHash string, counts map[string]int) {
	host, _ := gitsource.ValidateURL(ds.Config.BaseURL)
	d.Git.record(audit.Event{
		TS: time.Now().UTC(), Action: "document_sync", ActorTenant: b.TenantID, ActorSubject: b.Subject,
		TargetTenant: b.TenantID, TargetName: target, GitHost: host, GitRepository: redactURLPath(ds.Config.BaseURL),
		GitCredential: ds.Config.APIKeyEnv, GitRunID: tools.RunID(ctx), GitOutcome: state,
		DocSyncKind: config.DocumentSourceKindGit, DocSyncDirection: direction, DocSyncRemoteRevision: remoteRev,
		DocSyncLocalHash: localHash, DocSyncCounts: counts,
	})
}
