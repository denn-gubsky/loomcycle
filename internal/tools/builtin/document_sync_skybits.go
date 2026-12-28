package builtin

// document_sync_skybits.go — RFC IC P5: a document kept in step with a Skybits
// doc, through the Skybits MCP server the binding's source names (3.6).
//
// The Skybits doc is read whole (read_document, as JSON: its HTML and its
// revision) and cut into its sections (internal/docremote/skybits). Each
// section becomes a part keyed by heading path, as a git file's are, so the
// sync runs the same three-way merge against the base (document_sync_merge.go):
// pull, push and both behave as for git, by the binding's conflict rule. What
// differs is how each side's text is compared and how the remote is written.
//
//   - Both sides are compared in canonical Markdown (skybits.Canonical): the
//     form a text has after a trip to Skybits and back. A spelling Skybits
//     cannot keep (`__bold__` for `**bold**`) is then never an edit, and a push
//     reads back as what it wrote, so a sync never loops.
//   - A push writes section by section, by nodeId, in one atomic edit_document
//     batch. A changed section is an exact `replace` of its own HTML as read,
//     which is at once the write and its precondition: if anyone changed the
//     section since the read, the pattern no longer matches and Skybits rolls
//     the whole batch back. Skybits has no revision check on writes (P0); this
//     is the check. A `replace` of a parent leaves its subsections and their
//     nodeIds alone, where a `write` would replace the whole subtree. A part
//     new here is inserted before the next section it precedes, or at the end.
//     Nothing is ever removed or moved there (ruling Q6; a move made here stays
//     here).
//   - A batch the account's settings block or hold for review is the outcome
//     needs_review, not an error: the binding's state says so and the next
//     sync tries again from a fresh read.
//   - The change cursor is document_history: a sync whose binding is in step,
//     whose Skybits doc is still at the revision recorded and whose document
//     still has the text recorded, writes nothing and reads no more.
//
// The doc's title is not part of its HTML and no tool this adapter calls reads
// it, so the title does not cross (a departure from ruling Q5, recorded in RFC
// IC section 13); neither do tags. The text before the doc's first heading
// crosses as the document's opening text. Skybits docs are never created or
// removed by a sync: a binding names an existing doc, and one gone from Skybits
// sets the binding's state to remote_gone.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/docremote/skybits"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// The Skybits tools a sync calls; no other is reachable (syncMCPCaller).
const (
	skybitsToolRead    = "read_document"
	skybitsToolHistory = "document_history"
	skybitsToolEdit    = "edit_document"
)

var skybitsSyncTools = map[string]bool{skybitsToolRead: true, skybitsToolHistory: true, skybitsToolEdit: true}

// syncStateNeedsReview: the Skybits account's settings blocked the sync's edit
// or held it for review (P0); nothing was written there.
const syncStateNeedsReview = "needs_review"

var (
	// errSkybitsMoved: a section changed between the read and the write, so the
	// batch was rolled back.
	errSkybitsMoved = errors.New("the Skybits doc changed while the sync was writing it; nothing was written there")
	// errSkybitsNoParts: the doc's sections do not read back as parts.
	errSkybitsNoParts = errors.New("the Skybits doc's sections do not read back as the same parts (a heading with no text?), so it cannot be synced by part")
)

// errSkybitsAnswer is a tool answer the adapter cannot use. It never quotes
// the answer: a Skybits error can quote the document's text.
type errSkybitsAnswer struct{ what string }

func (e *errSkybitsAnswer) Error() string { return "Skybits " + e.what }

// skybitsRead is a Skybits doc as one read found it.
type skybitsRead struct {
	exists   bool
	revision string
	doc      skybits.Doc
}

// skybitsWork is one bound document in one Skybits sync.
type skybitsWork struct {
	*gitDocWork
	docID string
	read  skybitsRead
}

// canonicalSkybits is a document's parts as a Skybits sync compares them.
func canonicalSkybits(l gitLocalDoc) gitLocalDoc {
	parts := make([]incomingPart, len(l.parts))
	for i, p := range l.parts {
		p.c.title = skybits.CanonicalTitle(p.c.title)
		p.c.body = skybits.Canonical(p.c.body)
		parts[i] = p
	}
	l.parts = parts
	l.headBody = skybits.Canonical(l.headBody)
	return l
}

// skybitsMarkdown is a Skybits doc as one Markdown text under the document's
// own title: its opening text, then each section, a level below the title.
func skybitsMarkdown(title string, doc skybits.Doc) string {
	var b strings.Builder
	b.WriteString("# " + title + "\n\n")
	if doc.PreBody != "" {
		b.WriteString(doc.PreBody + "\n\n")
	}
	for _, s := range doc.Sections {
		b.WriteString(strings.Repeat("#", min(s.Level+1, 6)) + " " + s.Title + "\n\n")
		if s.Body != "" {
			b.WriteString(s.Body + "\n\n")
		}
	}
	return b.String()
}

// ---- the source and the caller ----

// skybitsSourceFor resolves a Skybits binding's source in the caller's tenant.
func (d *Document) skybitsSourceFor(ctx context.Context, name string) (config.DocumentSource, *tools.Result) {
	ds, _, ok := lookup.DocumentSource(ctx, d.Store, d.Cfg, tools.RunIdentity(ctx).TenantID, name)
	if !ok {
		r := errBusiness(fmt.Sprintf("unknown document source %q (was it removed from document_sources: / retired?)", name),
			"Rebind the document to a declared source with op=set_remote, or ask an operator to restore the source.")
		return config.DocumentSource{}, &r
	}
	if ds.Kind != config.DocumentSourceKindSkybits {
		r := errBusiness(fmt.Sprintf("document source %q is no longer a skybits source", name), "Bind the document again with op=set_remote.")
		return config.DocumentSource{}, &r
	}
	return ds, nil
}

func (d *Document) skybitsCaller(key sqlmem.ScopeKey, b syncBinding, ds config.DocumentSource, acl *authz.Effective) *syncMCPCaller {
	return &syncMCPCaller{d: d, b: b, server: ds.Config.MCPServer, declared: skybitsSyncTools, acl: acl,
		target: "document:" + key.Scope + ":" + b.DocumentID}
}

// readSkybits reads the whole doc and its revision.
func (c *syncMCPCaller) readSkybits(ctx context.Context, docID string) (skybitsRead, error) {
	res, err := c.call(ctx, skybitsToolRead, map[string]any{"doc_url": docID, "format": "json"})
	if err != nil {
		return skybitsRead{}, err
	}
	if res.IsError {
		if skybitsGone(res.Text) {
			return skybitsRead{}, nil
		}
		return skybitsRead{}, &errSkybitsAnswer{"refused to read the doc"}
	}
	var out struct {
		HTML     *string `json:"html"`
		Revision *int64  `json:"revision"`
	}
	if json.Unmarshal([]byte(res.Text), &out) != nil || out.HTML == nil || out.Revision == nil {
		return skybitsRead{}, &errSkybitsAnswer{"answered read_document without the HTML and revision it documents (is the binding's remote a doc, not a canvas, sheet or file?)"}
	}
	doc, err := skybits.Parse(*out.HTML)
	if err != nil {
		return skybitsRead{}, err
	}
	return skybitsRead{exists: true, revision: strconv.FormatInt(*out.Revision, 10), doc: doc}, nil
}

// skybitsLatestRevision is the doc's newest revision, from its history: the
// change cursor.
func (c *syncMCPCaller) skybitsLatestRevision(ctx context.Context, docID string) (string, error) {
	res, err := c.call(ctx, skybitsToolHistory, map[string]any{"doc_url": docID, "limit": 1, "grouped": false, "format": "json"})
	if err != nil {
		return "", err
	}
	if res.IsError {
		return "", &errSkybitsAnswer{"refused to list the doc's history"}
	}
	var out struct {
		Entries []struct {
			Revision *int64 `json:"revision"`
		} `json:"entries"`
	}
	if json.Unmarshal([]byte(res.Text), &out) != nil || len(out.Entries) == 0 || out.Entries[0].Revision == nil {
		return "", &errSkybitsAnswer{"answered document_history without a revision"}
	}
	return strconv.FormatInt(*out.Entries[0].Revision, 10), nil
}

// editSkybits applies ops as one atomic batch. review: the account's settings
// blocked the edit or hold it for review. errSkybitsMoved: a section's
// precondition failed and nothing was written.
func (c *syncMCPCaller) editSkybits(ctx context.Context, docID string, ops []map[string]any, justification string) (review bool, err error) {
	res, err := c.call(ctx, skybitsToolEdit, map[string]any{"doc_url": docID, "operations": ops, "justification": justification})
	if err != nil {
		return false, err
	}
	low := strings.ToLower(res.Text)
	if res.IsError {
		switch {
		case strings.Contains(low, "no match"):
			// A section's exact pattern is gone: it changed since the read.
			return false, errSkybitsMoved
		case skybitsHeldForReview(low):
			return true, nil
		}
		return false, &errSkybitsAnswer{"refused the edit"}
	}
	return skybitsHeldForReview(low), nil
}

// skybitsHeldForReview reads an answer that says the account's settings
// blocked an action or hold it for review (P0: "Blocked by setting", a pending
// review). Matched loosely and on the lower-cased answer: a missed phrase is an
// error the next sync retries, never a write taken for done.
func skybitsHeldForReview(low string) bool {
	for _, p := range []string{"blocked by setting", "pending review", "pending_review", "held for review", "awaiting review", "needs review"} {
		if strings.Contains(low, p) {
			return true
		}
	}
	return false
}

// skybitsGone reads a refused read as a doc that is not there (any more).
func skybitsGone(text string) bool {
	low := strings.ToLower(text)
	for _, p := range []string{"not found", "does not exist", "no such document", "in the trash", "trashed"} {
		if strings.Contains(low, p) {
			return true
		}
	}
	return false
}

// ---- one document ----

// prepareSkybitsDoc reads both sides of one bound document.
func (d *Document) prepareSkybitsDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, b syncBinding, docID string, r skybitsRead) (*skybitsWork, error) {
	w := &skybitsWork{gitDocWork: &gitDocWork{b: b, ref: gitSyncRef{Path: docID}, canon: canonicalSkybits}, docID: docID, read: r}
	local, err := d.gitLocalSnapshot(ctx, key, mscope, b.DocumentID, false)
	if err != nil {
		return nil, err
	}
	w.local = canonicalSkybits(local)
	w.raw, w.readForm = rawParts(local), skybits.Canonical
	if w.base, err = d.loadSyncBase(ctx, key, b.DocumentID); err != nil {
		return nil, err
	}
	if w.headBase, w.hasHeadBase, err = d.loadSyncHead(ctx, key, b.DocumentID); err != nil {
		return nil, err
	}
	// The title does not cross: it is this side's on both sides, in the base too.
	w.headBase.title = w.local.headTitle
	w.hasBase = len(w.base) > 0 || w.hasHeadBase || b.RemoteRevision != ""
	if !r.exists {
		return w, nil
	}
	w.exists, w.blob = true, r.revision
	w.remote = skybitsMarkdown(w.local.headTitle, r.doc)
	w.remoteOff = d.gitRemoteParts(ctx, key, w.local.rootID, w.remote)
	if len(w.remoteOff) != len(r.doc.Sections) {
		return nil, errSkybitsNoParts
	}
	w.remoteHead = mdChunk{title: w.local.headTitle, body: r.doc.PreBody}
	return w, nil
}

// skybitsLevel is the heading level a part new on Skybits gets.
func skybitsLevel(w *skybitsWork, after gitLocalDoc, i int, localToRemote map[string]int) int {
	return newRemotePartLevel(after, i, localToRemote, func(ri int) int { return w.read.doc.Sections[ri].Level })
}

// newRemotePartLevel is the heading level a part new on a remote whose
// sections have levels (a Skybits doc, a Google Doc) gets: a sibling's there,
// else one below its parent's there, else its depth here. levelOf is the
// level of the remote section at an index.
func newRemotePartLevel(after gitLocalDoc, i int, localToRemote map[string]int, levelOf func(int) int) int {
	parent := after.parentID[i]
	for j, p := range after.parts {
		if after.parentID[j] == parent {
			if ri, ok := localToRemote[p.c.oldID]; ok {
				return levelOf(ri)
			}
		}
	}
	if ri, ok := localToRemote[parent]; ok {
		return min(levelOf(ri)+1, 6)
	}
	depth := 1
	byID := map[string]int{}
	for j, p := range after.parts {
		byID[p.c.oldID] = j
	}
	for at := parent; at != after.rootID && depth < 6; {
		j, ok := byID[at]
		if !ok {
			break
		}
		depth++
		at = after.parentID[j]
	}
	return depth
}

// skybitsOps is the edit a push makes: each part whose text the doc does not
// hold yet (localToRemote: its section; keepRemote: a held conflict, left), and
// each part new here (skip: one removed there, not brought back). nodeLocal
// names, for each section a part was matched to, that part.
func skybitsOps(w *skybitsWork, after gitLocalDoc, localToRemote map[string]int, skip, keepRemote map[string]bool, writeHead bool) (ops []map[string]any, nodeLocal map[string]string, written int, err error) {
	secs := w.read.doc.Sections
	nodeLocal = map[string]string{}
	for id, ri := range localToRemote {
		nodeLocal[secs[ri].NodeID] = id
	}
	var inserts []map[string]any
	for i, p := range after.parts {
		id := p.c.oldID
		if ri, ok := localToRemote[id]; ok {
			if keepRemote[id] || sameGitPart(p, w.remoteOff[ri]) {
				continue
			}
			sec := secs[ri]
			content, err := skybits.SectionHTML(sec.Level, p.c.title, p.c.body)
			if err != nil {
				return nil, nil, 0, err
			}
			if content == sec.Raw {
				continue
			}
			ops = append(ops, map[string]any{"op": "replace", "scope": sec.NodeID, "exact": true, "pattern": sec.Raw, "replace": content})
			written++
			continue
		}
		if skip[id] {
			continue
		}
		content, err := skybits.SectionHTML(skybitsLevel(w, after, i, localToRemote), p.c.title, p.c.body)
		if err != nil {
			return nil, nil, 0, err
		}
		op := map[string]any{"op": "insert_after", "content": content}
		for j := i + 1; j < len(after.parts); j++ {
			if rj, ok := localToRemote[after.parts[j].c.oldID]; ok {
				op = map[string]any{"op": "insert_before", "scope": secs[rj].NodeID, "content": content}
				break
			}
		}
		inserts = append(inserts, op)
		written++
	}
	if writeHead && !sameHead(after.headTitle, after.headBody, w.remoteHead.title, w.remoteHead.body) {
		h, err := skybits.ToHTML(after.headBody)
		if err != nil {
			return nil, nil, 0, err
		}
		switch {
		case w.read.doc.Pre != "":
			ops = append(ops, map[string]any{"op": "replace", "exact": true, "pattern": w.read.doc.Pre, "replace": h})
			written++
		case h != "":
			ops = append(ops, map[string]any{"op": "insert_before", "content": h})
			written++
		}
	}
	return append(ops, inserts...), nodeLocal, written, nil
}

// finishSkybits saves the base after a write (or none), against the doc as
// read back (r), and sets the state. res is the merge of a sync in both
// directions; nil for a one-way push.
func (d *Document) finishSkybits(ctx context.Context, key sqlmem.ScopeKey, w *skybitsWork, after gitLocalDoc, r skybitsRead,
	res *gitMergeResult, nodeLocal map[string]string, rep gitDocReport) (gitDocReport, error) {
	outParts := d.gitRemoteParts(ctx, key, after.rootID, skybitsMarkdown(after.headTitle, r.doc))
	if len(outParts) != len(r.doc.Sections) {
		return rep, errSkybitsNoParts
	}
	outLocal := map[int]string{}
	used := map[string]bool{}
	for i, s := range r.doc.Sections {
		if id, ok := nodeLocal[s.NodeID]; ok {
			outLocal[i], used[id] = id, true
		}
	}
	// A section the write made has a nodeId this sync did not know: it is the
	// part of the same text that no section held.
	for i := range outParts {
		if _, ok := outLocal[i]; ok {
			continue
		}
		for _, p := range after.parts {
			if !used[p.c.oldID] && sameGitPart(p, outParts[i]) {
				outLocal[i], used[p.c.oldID] = p.c.oldID, true
				break
			}
		}
	}
	remoteHas := map[string]bool{}
	if res != nil {
		remoteHas = res.remoteHas
	} else {
		for id := range matchGitSides(w.base, w.local.parts, w.remoteOff).remote {
			remoteHas[id] = true
		}
	}
	nb := keepRemovedBase(gitAgreedBase(after, outParts, outLocal, w.base), w.base, after, remoteHas)
	if err := d.saveSyncBase(ctx, key, w.b.DocumentID, nb); err != nil {
		return rep, err
	}
	agreeHead := sameHead(after.headTitle, after.headBody, after.headTitle, r.doc.PreBody)
	if agreeHead {
		if err := d.saveSyncHead(ctx, key, w.b.DocumentID, after.rootID, mdChunk{title: after.headTitle, body: r.doc.PreBody}); err != nil {
			return rep, err
		}
	}
	held := res != nil && (len(res.plan.keepRemote) > 0 || len(res.plan.notes) > 0 || res.headTake == syncConflictHold)
	rep.RemoteRevision = r.revision
	switch {
	case held:
		rep.State = syncStateConflicts
	case agreeHead && gitSidesAgree(after, outParts, outLocal):
		rep.State = syncStateInSync
	default:
		// The sides differ by a part one of them removed (Q6).
		rep.State = syncStateDiverged
	}
	return rep, nil
}

// publishSkybits writes ops, then reads the doc back and saves the base. retry:
// a section moved under the write (nothing was written).
func (d *Document) publishSkybits(ctx context.Context, key sqlmem.ScopeKey, c *syncMCPCaller, w *skybitsWork, after gitLocalDoc,
	res *gitMergeResult, ops []map[string]any, nodeLocal map[string]string, rep gitDocReport) (gitDocReport, bool, error) {
	r := w.read
	if len(ops) > 0 {
		review, err := c.editSkybits(ctx, w.docID, ops, "loomcycle document sync of "+key.Scope+"/"+w.b.DocumentID)
		switch {
		case errors.Is(err, errSkybitsMoved):
			rep.State, rep.Error = syncStateRemoteAhead, err.Error()
			return rep, true, nil
		case err != nil:
			return rep, false, err
		case review:
			// Nothing is taken for written: the base stays, so the next sync
			// sees the same differences and tries again.
			rep.State, rep.Error = syncStateNeedsReview, "the Skybits account's settings blocked this edit or hold it for review; nothing is counted as written"
			return rep, false, nil
		}
		rep.Written = true
		if r, err = c.readSkybits(ctx, w.docID); err != nil {
			return rep, false, err
		}
		if !r.exists {
			rep.State = syncStateRemoteGone
			return rep, false, nil
		}
	}
	rep, err := d.finishSkybits(ctx, key, w, after, r, res, nodeLocal, rep)
	return rep, false, err
}

// syncOrDiffSkybits answers sync (dryRun false) or diff_remote (dryRun true)
// for a document bound to a skybits source; handled=false leaves the call to
// the other kinds.
func (d *Document) syncOrDiffSkybits(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, in docInput, dryRun bool) (tools.Result, bool) {
	if _, isFolder, _ := syncFolderTarget(in); isFolder {
		return tools.Result{}, false
	}
	docID, err := d.docIDFromInput(ctx, key, in)
	if err != nil {
		return tools.Result{}, false
	}
	b, ok, err := d.readBinding(ctx, key, mscope, docID)
	if err != nil || !ok || b.Kind != config.DocumentSourceKindSkybits {
		return tools.Result{}, false
	}
	// Who the sync acts as is asked before the remote is reached (Q11).
	if r := d.recheckBindingSubject(ctx, key, op, b); r != nil {
		return *r, true
	}
	direction := in.Direction
	if direction == "" {
		direction = b.Direction
	}
	return d.syncSkybitsDocument(ctx, key, mscope, op, b, direction, dryRun, in.AllowMassChange), true
}

// syncSkybitsDocument runs a sync (or a diff_remote, dryRun) of one document
// bound to a Skybits doc. A sync in both directions whose write loses to
// another writer starts again from a fresh read, a bounded number of times.
func (d *Document) syncSkybitsDocument(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, b syncBinding, direction string, dryRun, allowMass bool) tools.Result {
	ds, r := d.skybitsSourceFor(ctx, b.Source)
	if r != nil {
		return *r
	}
	docID, err := skybits.DocID(b.RemoteRef)
	if err != nil {
		return errValidation(op+": "+err.Error(), "Bind the document again with op=set_remote remote_ref <Skybits doc id or URL>.")
	}
	acl, err := d.bindingSubjectACL(ctx, b.TenantID, b.Subject, b.SubjectClass, b.SubjectToken)
	if err != nil {
		return errPermission(op+": "+err.Error(), "Bind the document again with op=set_remote, so the binding acts as you.")
	}
	unlock, err := d.editions.lock(ctx, key, "document", b.DocumentID)
	if err != nil {
		return errFrom(op+": "+err.Error(), err)
	}
	defer unlock()
	for attempt := 1; ; attempt++ {
		res, retry := d.syncSkybitsOnce(ctx, key, mscope, op, b, ds, docID, acl, direction, dryRun, allowMass, attempt == gitSyncPushAttempts)
		if !retry {
			return res
		}
		if nb, ok, err := d.bindingRow(ctx, key, b.DocumentID); err == nil && ok {
			b = nb
		}
	}
}

// skybitsFailure is a failed step as the sync's answer, and the state it
// leaves on the binding.
func skybitsFailure(op string, err error) (tools.Result, string) {
	msg := op + ": skybits: " + err.Error()
	switch {
	case errors.Is(err, tools.ErrRunCredentialUnavailable):
		return errPermission(msg, "Give the binding's subject a working credential for the Skybits MCP server (its $oauth: or $cred: header), then sync again."), syncStateNeedsReauth
	case errors.Is(err, errSyncMCPRefused):
		return errPermission(msg, "Ask an operator to let the binding's subject invoke the Skybits MCP server's tools (mcp:<server>/<tool>)."), syncStateError
	case errors.Is(err, mcp.ErrSyncServerUnavailable), errors.Is(err, errSyncMCPUnavailable):
		return errBusiness(msg, "Ask an operator to mount the MCP server the source names for this tenant (config.mcp_server), with read_document, document_history and edit_document."), syncStateError
	case errors.Is(err, context.DeadlineExceeded):
		return errTransient(msg, "Try the sync again."), syncStateError
	}
	return errBusiness(msg, ""), syncStateError
}

// syncSkybitsOnce is one attempt of syncSkybitsDocument.
func (d *Document) syncSkybitsOnce(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, b syncBinding,
	ds config.DocumentSource, docID string, acl *authz.Effective, direction string, dryRun, allowMass, last bool) (tools.Result, bool) {
	c := d.skybitsCaller(key, b, ds, acl)
	fail := func(err error) (tools.Result, bool) {
		res, state := skybitsFailure(op, err)
		if !dryRun {
			d.recordGitSync(ctx, key, mscope, b, false, state, "", "")
			d.auditSkybitsSync(ctx, key, ds, b, direction, state, "", "", nil)
		}
		return res, false
	}
	// The change cursor: nothing moved on either side since a sync left them in
	// step, so there is nothing to read or write.
	if !dryRun && b.State == syncStateInSync && b.RemoteRevision != "" {
		// A history the server will not give is no answer either way: the full
		// read below tells a gone doc from a refused call.
		if rev, err := c.skybitsLatestRevision(ctx, docID); err == nil && rev == b.RemoteRevision {
			local, err := d.gitLocalSnapshot(ctx, key, mscope, b.DocumentID, false)
			if err == nil && sha256Hex(local.text) == b.LocalHash {
				rep := gitDocReport{DocumentID: b.DocumentID, RemoteRef: b.RemoteRef, Direction: direction, State: syncStateInSync,
					RemoteRevision: rev, Unchanged: len(local.parts), Conflicts: []gitPartNote{}}
				d.recordGitSync(ctx, key, mscope, b, true, syncStateInSync, rev, b.LocalHash)
				d.auditSkybitsSync(ctx, key, ds, b, direction, syncStateInSync, rev, b.LocalHash, map[string]int{"unchanged": rep.Unchanged})
				res, _ := okJSON(rep)
				return res, false
			}
		}
	}
	read, err := c.readSkybits(ctx, docID)
	if err != nil {
		return fail(err)
	}
	w, err := d.prepareSkybitsDoc(ctx, key, mscope, b, docID, read)
	if err != nil {
		return fail(err)
	}
	if !read.exists && !w.hasBase {
		return errBusiness(op+": no Skybits doc "+docID+" can be read as the binding's subject (a sync never creates one)",
			"Bind the document to an existing Skybits doc with op=set_remote."), false
	}
	var rep gitDocReport
	var merged *gitMergeResult
	switch direction {
	case syncDirectionPull:
		if rep, merged, err = d.pullGitDoc(ctx, key, mscope, w.gitDocWork, "", dryRun, allowMass); err != nil {
			return fail(err)
		}
		if read.exists {
			rep.RemoteRevision = read.revision
		}
	case syncDirectionBoth:
		var retry bool
		if rep, merged, retry, err = d.bothSkybitsDoc(ctx, key, mscope, c, w, dryRun, allowMass); err != nil {
			return fail(err)
		}
		if retry && !last {
			return tools.Result{}, true
		}
	default:
		if rep, err = d.pushSkybitsDoc(ctx, key, c, w, dryRun, allowMass); err != nil {
			return fail(err)
		}
		if rep.MassChange != nil && rep.MassChange.Over && !allowMass && !dryRun {
			return massChangeRefusal(op, rep.MassChange), false
		}
	}
	rep.RemoteRef = b.RemoteRef
	if merged.massRefused(allowMass) && !dryRun {
		return massChangeRefusal(op, merged.mass), false
	}
	if !dryRun {
		if merged != nil {
			ids, err := d.recordGitConflicts(ctx, key, w.b, merged)
			if err != nil {
				return errFrom(op+": "+err.Error(), err), false
			}
			rep.ConflictIDs = ids
		}
		// A doc gone from Skybits sets remote_gone only. Unlike a git file's
		// absence, the server's "not found" cannot be told apart from a lost
		// right to read it, so an imported document's source is not marked
		// removed (mark_source stays a person's call here).
		d.recordGitSync(ctx, key, mscope, b, rep.State != syncStateNeedsReview, rep.State, rep.RemoteRevision, sha256Hex(w.local.text))
		d.auditSkybitsSync(ctx, key, ds, b, direction, rep.State, rep.RemoteRevision, sha256Hex(w.local.text), map[string]int{
			"updated": rep.Updated, "created": rep.Created, "moved": rep.Moved, "outgoing": rep.Outgoing,
			"conflicts": len(rep.Conflicts), "unchanged": rep.Unchanged,
		})
	}
	res, _ := okJSON(rep)
	return res, false
}

// pushSkybitsDoc writes the document's changes to the doc, section by section,
// unless the doc holds changes the push would lose (as a git push: pull
// first).
func (d *Document) pushSkybitsDoc(ctx context.Context, key sqlmem.ScopeKey, c *syncMCPCaller, w *skybitsWork, dryRun, allowMass bool) (gitDocReport, error) {
	rep, ok := d.pushGitDoc(w.gitDocWork, "")
	rep.DryRun, rep.RemoteRevision = dryRun, w.read.revision
	for i := range rep.RemovedLocal {
		rep.RemovedLocal[i].Reason = "removed here; the Skybits doc keeps it (a sync never removes a section there)"
	}
	if !w.exists {
		return rep, nil
	}
	if !ok {
		if dryRun {
			rep.State = w.b.State
		} else {
			d.recordPushBlockers(ctx, key, w.gitDocWork)
		}
		return rep, nil
	}
	// A first push (no base) writes over the sections whose heading path is a
	// part's here, as a first sync in both directions pairs them; the rest of
	// the doc stays (a sync removes nothing there).
	mw := *w.gitDocWork
	if !w.hasBase {
		mw.base = gitFirstBothBase(w.local, w.remoteOff)
	}
	ops, nodeLocal, written, err := skybitsOps(w, w.local, gitPushMapping(&mw), nil, nil, true)
	if err != nil {
		return rep, err
	}
	rep.Outgoing = written
	if w.hasBase {
		rep.MassChange = newGitMassChange(d.Cfg, written, max(len(w.base), 1))
	}
	if dryRun || (rep.MassChange != nil && rep.MassChange.Over && !allowMass) {
		rep.State = w.b.State
		return rep, nil
	}
	rep, _, err = d.publishSkybits(ctx, key, c, w, w.local, nil, ops, nodeLocal, rep)
	return rep, err
}

// bothSkybitsDoc is a sync in both directions: the pull half writes this side,
// then the doc takes this side's changes in one batch. retry: the doc changed
// between the read and the write.
func (d *Document) bothSkybitsDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, c *syncMCPCaller, w *skybitsWork, dryRun, allowMass bool) (gitDocReport, *gitMergeResult, bool, error) {
	rep := gitDocReport{DocumentID: w.b.DocumentID, Direction: syncDirectionBoth, DryRun: dryRun, Conflicts: []gitPartNote{}, RemoteRevision: w.read.revision}
	if !w.exists {
		rep.State = syncStateRemoteGone
		return rep, nil, false, nil
	}
	res, err := d.mergeGitDoc(ctx, key, mscope, w.gitDocWork, w.b.ConflictRule, true, dryRun, allowMass, &rep)
	if err != nil {
		return rep, res, false, err
	}
	if dryRun || res.massRefused(allowMass) {
		rep.Outgoing = res.plan.outgoing
		if res.headTake == conflictKeptLocal {
			rep.Outgoing++
		}
		rep.State = w.b.State
		return rep, res, false, nil
	}
	after := res.after
	localToRemote := map[string]int{}
	for ri, id := range res.remoteLocal {
		if _, here := after.revision[id]; here && id != "" {
			localToRemote[id] = ri
		}
	}
	skip := map[string]bool{}
	for _, id := range res.plan.removedRmIDs {
		skip[id] = true
	}
	ops, nodeLocal, written, err := skybitsOps(w, after, localToRemote, skip, res.plan.keepRemote, res.headTake == conflictKeptLocal)
	if err != nil {
		return rep, res, false, err
	}
	rep.Outgoing = written
	rep, retry, err := d.publishSkybits(ctx, key, c, w, after, res, ops, nodeLocal, rep)
	return rep, res, retry, err
}

// auditSkybitsSync writes a Skybits sync's one document_sync line (RFC IC 3.8):
// the binding, the MCP server, the direction, the state it left, the revisions
// on both sides and the counts. Never a text.
func (d *Document) auditSkybitsSync(ctx context.Context, key sqlmem.ScopeKey, ds config.DocumentSource, b syncBinding, direction, state, remoteRev, localHash string, counts map[string]int) {
	if d.Audit == nil {
		return
	}
	ev := audit.Event{
		TS: time.Now().UTC(), Action: "document_sync", ActorTenant: b.TenantID, ActorSubject: b.Subject,
		TargetTenant: b.TenantID, TargetName: "document:" + key.Scope + ":" + b.DocumentID, GitOutcome: state,
		DocSyncKind: config.DocumentSourceKindSkybits, DocSyncDirection: direction, DocSyncRemoteRevision: remoteRev,
		DocSyncLocalHash: localHash, DocSyncCounts: counts, DocSyncMCPServer: ds.Config.MCPServer,
	}
	if err := d.Audit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "document sync: audit record failed", "err", err)
	}
}

// resolveSkybitsConflict is resolve_conflict on a document bound to a Skybits
// doc: the chosen text goes to whichever side lacks it, each side's current
// version read first (as for git). The doc's section is written by an exact
// replace of its HTML as read, so a section changed meanwhile writes nothing.
func (d *Document) resolveSkybitsConflict(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput, c syncConflict, b syncBinding, docID string) tools.Result {
	const op = "resolve_conflict"
	if r := d.recheckBindingSubject(ctx, key, op, b); r != nil {
		return *r
	}
	ds, r := d.skybitsSourceFor(ctx, b.Source)
	if r != nil {
		return *r
	}
	sbID, err := skybits.DocID(b.RemoteRef)
	if err != nil {
		return errValidation(op+": "+err.Error(), "")
	}
	acl, err := d.bindingSubjectACL(ctx, b.TenantID, b.Subject, b.SubjectClass, b.SubjectToken)
	if err != nil {
		return errPermission(op+": "+err.Error(), "Bind the document again with op=set_remote, so the binding acts as you.")
	}
	unlock, err := d.editions.lock(ctx, key, "document", docID)
	if err != nil {
		return errFrom(op+": "+err.Error(), err)
	}
	defer unlock()
	caller := d.skybitsCaller(key, b, ds, acl)
	read, err := caller.readSkybits(ctx, sbID)
	if err != nil {
		res, _ := skybitsFailure(op, err)
		return res
	}
	if !read.exists {
		return errBusiness(op+": the Skybits doc is gone", "Sync the document to see its state.")
	}
	w, err := d.prepareSkybitsDoc(ctx, key, mscope, b, sbID, read)
	if err != nil {
		res, _ := skybitsFailure(op, err)
		return res
	}
	isHead := c.Anchor == syncHeadAnchor
	li, ri, gone := conflictPartIndexes(w.gitDocWork, c)
	if gone == "the file" {
		gone = "the Skybits doc"
	}
	if gone != "" {
		return errBusiness(op+": "+gone+" no longer holds the part", "Sync the document; the record is renewed or resolved there.")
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
		chosen = mdChunk{title: remote.title, body: w.taken(localID, remote.body)}
	case conflictTakeText:
		chosen = mdChunk{title: local.title, body: in.Body}
		if strings.TrimSpace(in.Title) != "" {
			chosen.title = in.Title
		}
	}
	// What both sides will hold, as the sync compares it.
	agreed := mdChunk{title: skybits.CanonicalTitle(chosen.title), body: skybits.Canonical(chosen.body)}
	if isHead {
		agreed.title = local.title
	}
	wroteLocal, wroteRemote, review := false, false, false
	if !sameHead(agreed.title, agreed.body, local.title, local.body) {
		if err := d.writeGitPart(ctx, key, mscope, localID, w.local.revision[localID], chosen.title, chosen.body); err != nil {
			return errFrom(op+": "+err.Error(), err)
		}
		wroteLocal = true
	}
	if !sameHead(agreed.title, agreed.body, remote.title, remote.body) {
		var opn map[string]any
		if isHead {
			h, err := skybits.ToHTML(chosen.body)
			if err != nil {
				return errFrom(op+": "+err.Error(), err)
			}
			opn = map[string]any{"op": "insert_before", "content": h}
			if read.doc.Pre != "" {
				opn = map[string]any{"op": "replace", "exact": true, "pattern": read.doc.Pre, "replace": h}
			}
		} else {
			sec := read.doc.Sections[ri]
			content, err := skybits.SectionHTML(sec.Level, chosen.title, chosen.body)
			if err != nil {
				return errFrom(op+": "+err.Error(), err)
			}
			opn = map[string]any{"op": "replace", "scope": sec.NodeID, "exact": true, "pattern": sec.Raw, "replace": content}
		}
		review, err = caller.editSkybits(ctx, sbID, []map[string]any{opn}, "loomcycle document sync: resolve a conflict of "+key.Scope+"/"+docID)
		switch {
		case errors.Is(err, errSkybitsMoved):
			return errBusiness(op+": the Skybits doc changed while the conflict was being resolved; nothing was written there",
				"Sync the document, then resolve the record again.")
		case err != nil:
			res, _ := skybitsFailure(op, err)
			return res
		case review:
			msg := op + ": the Skybits account's settings blocked the edit or hold it for review, so the record stays open"
			if wroteLocal {
				msg += " (this side already took the chosen text)"
			}
			return errBusiness(msg, "Approve the edit in Skybits, then sync the document; or ask the account's owner to allow direct edits.")
		}
		wroteRemote = true
	}
	// The base takes the agreed text: the next sync sees the part agreed.
	if isHead {
		err = d.saveSyncHead(ctx, key, docID, w.local.rootID, agreed)
	} else {
		err = d.setSyncBasePart(ctx, key, docID, c.Anchor, agreed.body)
	}
	if err != nil {
		return errFrom(op+": "+err.Error(), err)
	}
	now := time.Now().UnixNano()
	if err := d.exec(ctx, key, `UPDATE document_sync_conflicts SET state = ?, resolution = ?, resolved_at = ?, updated_at = ? WHERE id = ?`,
		conflictStateResolved, "take_"+in.Take, now, now, c.ID); err != nil {
		return errFrom(op+": "+err.Error(), err)
	}
	d.auditSkybitsSync(ctx, key, ds, b, "resolve_"+in.Take, b.State, read.revision, sha256Hex(w.local.text),
		map[string]int{"written_local": boolInt(wroteLocal), "written_remote": boolInt(wroteRemote)})
	res, _ := okJSON(map[string]any{"conflict_id": c.ID, "document_id": docID, "resolved": true, "take": in.Take,
		"written_local": wroteLocal, "written_remote": wroteRemote})
	return res
}
