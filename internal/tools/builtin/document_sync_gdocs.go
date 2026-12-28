package builtin

// document_sync_gdocs.go — RFC IC P5: a document kept in step with a Google
// Doc, through the Google Docs MCP server the binding's source names (3.6),
// with its two tools only: read_doc (documents.get) and update_doc
// (documents.batchUpdate).
//
// The doc is read whole and cut into its sections at its headings
// (internal/docremote/gdocs); each section is a part keyed by heading path, as
// a git file's and a Skybits doc's are, so the sync runs the same three-way
// merge against the base. What differs from Skybits (document_sync_skybits.go,
// the template):
//
//   - The write is one batchUpdate under writeControl.requiredRevisionId, the
//     revision read: a doc changed since is refused whole, nothing written,
//     and a sync in both directions reads again and retries (at most
//     gitSyncPushAttempts times). A section is matched to its part across a
//     write by its headingId.
//   - What the writer cannot render (a table, an image, raw HTML, a relative
//     link), and a section holding a table, an embedded object or a pending
//     suggestion, refuses the whole write, naming the parts; nothing is
//     written lossily.
//   - A suggestion is not content: a suggested insertion is not read as text.
//   - There is no change cursor (no history tool among the two), so every sync
//     reads the doc whole.
//   - The doc's title is read and pulled in, never pushed: neither tool can
//     write it (a Drive tool could; the adapter depends on none). The head base
//     keeps the doc's own title as last read, so a title renamed here stays
//     here and is not taken for a rename there; the opening text crosses both
//     ways.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/docremote/gdocs"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// The Google Docs tools a sync calls; no other is reachable (syncMCPCaller).
const (
	gdocsToolRead   = "read_doc"
	gdocsToolUpdate = "update_doc"
)

var gdocsSyncTools = map[string]bool{gdocsToolRead: true, gdocsToolUpdate: true}

var (
	// errGDocsMoved: the doc's revision moved between the read and the write,
	// so the batch was refused whole.
	errGDocsMoved = errors.New("the Google Doc changed while the sync was writing it; nothing was written there")
	// errGDocsNoParts: the doc's sections do not read back as parts.
	errGDocsNoParts = errors.New("the Google Doc's sections do not read back as the same parts (a heading with no text?), so it cannot be synced by part")
)

// errGDocsAnswer is a tool answer the adapter cannot use. It never quotes the
// answer: a Google error can quote the document's text.
type errGDocsAnswer struct{ what string }

func (e *errGDocsAnswer) Error() string { return "Google Docs " + e.what }

// gdocsRead is a Google Doc as one read found it.
type gdocsRead struct {
	exists bool
	doc    gdocs.Doc
}

// gdocsWork is one bound document in one Google Docs sync.
type gdocsWork struct {
	*gitDocWork
	docID string
	read  gdocsRead
}

// canonicalGDocs is a document's parts as a Google Docs sync compares them.
func canonicalGDocs(l gitLocalDoc) gitLocalDoc {
	parts := make([]incomingPart, len(l.parts))
	for i, p := range l.parts {
		p.c.title = gdocs.CanonicalTitle(p.c.title)
		p.c.body = gdocs.Canonical(p.c.body)
		parts[i] = p
	}
	l.parts = parts
	l.headBody = gdocs.Canonical(l.headBody)
	return l
}

// gdocsMarkdown is a Google Doc as one Markdown text under title: its opening
// text, then each section, a level below the title.
func gdocsMarkdown(title string, doc gdocs.Doc) string {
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

// gdocsSourceFor resolves a Google Docs binding's source in the caller's
// tenant.
func (d *Document) gdocsSourceFor(ctx context.Context, name string) (config.DocumentSource, *tools.Result) {
	ds, _, ok := lookup.DocumentSource(ctx, d.Store, d.Cfg, tools.RunIdentity(ctx).TenantID, name)
	if !ok {
		r := errBusiness(fmt.Sprintf("unknown document source %q (was it removed from document_sources: / retired?)", name),
			"Rebind the document to a declared source with op=set_remote, or ask an operator to restore the source.")
		return config.DocumentSource{}, &r
	}
	if ds.Kind != config.DocumentSourceKindGoogleDocs {
		r := errBusiness(fmt.Sprintf("document source %q is no longer a google_docs source", name), "Bind the document again with op=set_remote.")
		return config.DocumentSource{}, &r
	}
	return ds, nil
}

func (d *Document) gdocsCaller(key sqlmem.ScopeKey, b syncBinding, ds config.DocumentSource, acl *authz.Effective) *syncMCPCaller {
	return &syncMCPCaller{d: d, b: b, server: ds.Config.MCPServer, declared: gdocsSyncTools, acl: acl,
		target: "document:" + key.Scope + ":" + b.DocumentID}
}

// readGDocs reads the whole doc (documents.get) and its revision.
func (c *syncMCPCaller) readGDocs(ctx context.Context, docID string) (gdocsRead, error) {
	res, err := c.call(ctx, gdocsToolRead, map[string]any{"documentId": docID})
	if err != nil {
		return gdocsRead{}, err
	}
	if res.IsError {
		if gdocsGone(res.Text) {
			return gdocsRead{}, nil
		}
		return gdocsRead{}, &errGDocsAnswer{"refused to read the doc"}
	}
	if len(res.Text) > gdocs.MaxJSONBytes {
		return gdocsRead{}, &errGDocsAnswer{"answered read_doc with more than the adapter reads"}
	}
	doc, err := gdocs.Parse([]byte(res.Text))
	if err != nil {
		if errors.Is(err, gdocs.ErrSeveralTabs) {
			return gdocsRead{}, err
		}
		return gdocsRead{}, &errGDocsAnswer{"answered read_doc without a Document (is the binding's remote a Google Doc?)"}
	}
	if doc.RevisionID == "" {
		return gdocsRead{}, &errGDocsAnswer{"answered read_doc without a revisionId"}
	}
	return gdocsRead{exists: true, doc: doc}, nil
}

// updateGDocs applies requests as one batch under the revision read.
// errGDocsMoved: the doc moved on since that read, and nothing was written.
func (c *syncMCPCaller) updateGDocs(ctx context.Context, docID, revision string, requests []map[string]any) error {
	res, err := c.call(ctx, gdocsToolUpdate, map[string]any{"documentId": docID, "requests": requests,
		"writeControl": map[string]any{"requiredRevisionId": revision}})
	if err != nil {
		return err
	}
	if res.IsError {
		low := strings.ToLower(res.Text)
		if strings.Contains(low, "does not match the latest revision") || strings.Contains(low, "required revision") {
			return errGDocsMoved
		}
		return &errGDocsAnswer{"refused the update"}
	}
	return nil
}

// gdocsGone reads a refused read as a doc that is not there (any more), or
// that the subject may no longer read: Google answers both "not found".
func gdocsGone(text string) bool {
	low := strings.ToLower(text)
	for _, p := range []string{"not found", "404", "does not exist"} {
		if strings.Contains(low, p) {
			return true
		}
	}
	return false
}

// ---- one document ----

// prepareGDocsDoc reads both sides of one bound document.
//
// The title: the head base holds the doc's title as the last sync left it
// (finishGDocs, saveGDocsHead). While the doc's title is still that, the title
// is out of play: this side's stands for the remote's, so a rename here is no
// change to write. When the doc's title is another (renamed there, or no base
// yet), it is the remote's title and the merge pulls it like any change there.
func (d *Document) prepareGDocsDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, b syncBinding, docID string, r gdocsRead) (*gdocsWork, error) {
	w := &gdocsWork{gitDocWork: &gitDocWork{b: b, ref: gitSyncRef{Path: docID}, canon: canonicalGDocs}, docID: docID, read: r}
	local, err := d.gitLocalSnapshot(ctx, key, mscope, b.DocumentID, false)
	if err != nil {
		return nil, err
	}
	w.local = canonicalGDocs(local)
	w.raw, w.readForm = rawParts(local), gdocs.Canonical
	if w.base, err = d.loadSyncBase(ctx, key, b.DocumentID); err != nil {
		return nil, err
	}
	if w.headBase, w.hasHeadBase, err = d.loadSyncHead(ctx, key, b.DocumentID); err != nil {
		return nil, err
	}
	w.hasBase = len(w.base) > 0 || w.hasHeadBase || b.RemoteRevision != ""
	remoteTitle := w.headBase.title
	if r.exists {
		remoteTitle = r.doc.Title
	}
	if w.hasHeadBase && remoteTitle == w.headBase.title {
		w.headBase.title = w.local.headTitle
		remoteTitle = w.local.headTitle
	}
	if !r.exists {
		return w, nil
	}
	if remoteTitle == "" {
		remoteTitle = w.local.headTitle
	}
	w.exists, w.blob = true, r.doc.RevisionID
	w.remote = gdocsMarkdown(remoteTitle, r.doc)
	w.remoteOff = d.gitRemoteParts(ctx, key, w.local.rootID, w.remote)
	if len(w.remoteOff) != len(r.doc.Sections) {
		return nil, errGDocsNoParts
	}
	w.remoteHead = mdChunk{title: remoteTitle, body: r.doc.PreBody}
	return w, nil
}

// gdocsWrite is what a push writes: each part whose text the doc does not hold
// yet (localToRemote: its section; keepRemote: a held conflict, left), each
// part new here (skip: one removed there, not brought back), and the opening
// text. headingLocal names, for each section a part was matched to, that part.
func gdocsWrite(w *gdocsWork, after gitLocalDoc, localToRemote map[string]int, skip, keepRemote map[string]bool, writeHead bool) (reqs []map[string]any, headingLocal map[string]string, written int, err error) {
	secs := w.read.doc.Sections
	headingLocal = map[string]string{}
	for id, ri := range localToRemote {
		headingLocal[secs[ri].HeadingID] = id
	}
	var changes []gdocs.Change
	var inserts []gdocs.Insert
	for i, p := range after.parts {
		id := p.c.oldID
		if ri, ok := localToRemote[id]; ok {
			if keepRemote[id] || sameGitPart(p, w.remoteOff[ri]) {
				continue
			}
			changes = append(changes, gdocs.Change{Section: ri, Title: p.c.title, Body: p.c.body})
			written++
			continue
		}
		if skip[id] {
			continue
		}
		before := len(secs)
		for j := i + 1; j < len(after.parts); j++ {
			if rj, ok := localToRemote[after.parts[j].c.oldID]; ok {
				before = rj
				break
			}
		}
		part := gdocs.Part{Level: newRemotePartLevel(after, i, localToRemote, func(ri int) int { return secs[ri].Level }), Title: p.c.title, Body: p.c.body}
		if n := len(inserts); n > 0 && inserts[n-1].Before == before {
			inserts[n-1].Parts = append(inserts[n-1].Parts, part)
		} else {
			inserts = append(inserts, gdocs.Insert{Before: before, Parts: []gdocs.Part{part}})
		}
		written++
	}
	// Only the opening text: the title is not written (no declared tool can).
	if writeHead && gdocs.Canonical(after.headBody) != w.read.doc.PreBody {
		changes = append(changes, gdocs.Change{Section: -1, Body: after.headBody})
		written++
	}
	if written == 0 {
		return nil, headingLocal, 0, nil
	}
	reqs, err = w.read.doc.Requests(changes, inserts)
	return reqs, headingLocal, written, err
}

// finishGDocs saves the base after a write (or none), against the doc as read
// back (r), and sets the state. res is the merge of a sync in both directions;
// nil for a one-way push.
func (d *Document) finishGDocs(ctx context.Context, key sqlmem.ScopeKey, w *gdocsWork, after gitLocalDoc, r gdocsRead,
	res *gitMergeResult, headingLocal map[string]string, rep gitDocReport) (gitDocReport, error) {
	outParts := d.gitRemoteParts(ctx, key, after.rootID, gdocsMarkdown(after.headTitle, r.doc))
	if len(outParts) != len(r.doc.Sections) {
		return rep, errGDocsNoParts
	}
	outLocal := map[int]string{}
	used := map[string]bool{}
	for i, s := range r.doc.Sections {
		if id, ok := headingLocal[s.HeadingID]; ok {
			outLocal[i], used[id] = id, true
		}
	}
	// A section the write made has a headingId this sync did not know: it is
	// the part of the same text that no section held.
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
	// The title is pulled, never pushed: the sides agree on the opening text,
	// and the head base keeps the doc's own title.
	agreeHead := gdocs.Canonical(after.headBody) == r.doc.PreBody
	if agreeHead {
		if err := d.saveSyncHead(ctx, key, w.b.DocumentID, after.rootID, mdChunk{title: r.doc.Title, body: r.doc.PreBody}); err != nil {
			return rep, err
		}
	}
	held := res != nil && (len(res.plan.keepRemote) > 0 || len(res.plan.notes) > 0 || res.headTake == syncConflictHold)
	rep.RemoteRevision = r.doc.RevisionID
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

// publishGDocs writes requests, then reads the doc back and saves the base.
// retry: the doc moved under the write (nothing was written).
func (d *Document) publishGDocs(ctx context.Context, key sqlmem.ScopeKey, c *syncMCPCaller, w *gdocsWork, after gitLocalDoc,
	res *gitMergeResult, reqs []map[string]any, headingLocal map[string]string, rep gitDocReport) (gitDocReport, bool, error) {
	r := w.read
	if len(reqs) > 0 {
		err := c.updateGDocs(ctx, w.docID, r.doc.RevisionID, reqs)
		switch {
		case errors.Is(err, errGDocsMoved):
			rep.State, rep.Error = syncStateRemoteAhead, err.Error()
			return rep, true, nil
		case err != nil:
			return rep, false, err
		}
		rep.Written = true
		if r, err = c.readGDocs(ctx, w.docID); err != nil {
			return rep, false, err
		}
		if !r.exists {
			rep.State = syncStateRemoteGone
			return rep, false, nil
		}
	}
	rep, err := d.finishGDocs(ctx, key, w, after, r, res, headingLocal, rep)
	return rep, false, err
}

// saveGDocsHead keeps the doc's own title in the head base after a pull or a
// merge whose shared code saved the head under this side's title: a rename
// here must not read as a rename there at the next sync. Only when the sync
// left the heads agreed.
func (d *Document) saveGDocsHead(ctx context.Context, key sqlmem.ScopeKey, w *gdocsWork, res *gitMergeResult) error {
	if !w.read.exists || res == nil {
		return nil
	}
	after := res.after
	if gdocs.Canonical(after.headBody) != w.read.doc.PreBody || after.headTitle != w.remoteHead.title {
		return nil
	}
	return d.saveSyncHead(ctx, key, w.b.DocumentID, after.rootID, mdChunk{title: w.read.doc.Title, body: w.read.doc.PreBody})
}

// syncOrDiffGDocs answers sync (dryRun false) or diff_remote (dryRun true) for
// a document bound to a google_docs source; handled=false leaves the call to
// the other kinds.
func (d *Document) syncOrDiffGDocs(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, in docInput, dryRun bool) (tools.Result, bool) {
	if _, isFolder, _ := syncFolderTarget(in); isFolder {
		return tools.Result{}, false
	}
	docID, err := d.docIDFromInput(ctx, key, in)
	if err != nil {
		return tools.Result{}, false
	}
	b, ok, err := d.readBinding(ctx, key, mscope, docID)
	if err != nil || !ok || b.Kind != config.DocumentSourceKindGoogleDocs {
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
	return d.syncGDocsDocument(ctx, key, mscope, op, b, direction, dryRun, in.AllowMassChange), true
}

// syncGDocsDocument runs a sync (or a diff_remote, dryRun) of one document
// bound to a Google Doc. A write refused for a stale revision starts again
// from a fresh read, a bounded number of times.
func (d *Document) syncGDocsDocument(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, b syncBinding, direction string, dryRun, allowMass bool) tools.Result {
	ds, r := d.gdocsSourceFor(ctx, b.Source)
	if r != nil {
		return *r
	}
	docID, err := gdocs.DocID(b.RemoteRef)
	if err != nil {
		return errValidation(op+": "+err.Error(), "Bind the document again with op=set_remote remote_ref <Google Doc id or docs.google.com URL>.")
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
		res, retry := d.syncGDocsOnce(ctx, key, mscope, op, b, ds, docID, acl, direction, dryRun, allowMass, attempt == gitSyncPushAttempts)
		if !retry {
			return res
		}
		if nb, ok, err := d.bindingRow(ctx, key, b.DocumentID); err == nil && ok {
			b = nb
		}
	}
}

// gdocsFailure is a failed step as the sync's answer, and the state it leaves
// on the binding.
func gdocsFailure(op string, err error) (tools.Result, string) {
	msg := op + ": google_docs: " + err.Error()
	switch {
	case errors.Is(err, tools.ErrRunCredentialUnavailable):
		return errPermission(msg, "Give the binding's subject a working credential for the Google Docs MCP server (its $oauth: or $cred: header), then sync again."), syncStateNeedsReauth
	case errors.Is(err, errSyncMCPRefused):
		return errPermission(msg, "Ask an operator to let the binding's subject invoke the Google Docs MCP server's tools (mcp:<server>/<tool>)."), syncStateError
	case errors.Is(err, mcp.ErrSyncServerUnavailable), errors.Is(err, errSyncMCPUnavailable):
		return errBusiness(msg, "Ask an operator to mount the MCP server the source names for this tenant (config.mcp_server), with read_doc and update_doc."), syncStateError
	case errors.Is(err, gdocs.ErrUnrenderable):
		return errBusiness(msg, "Write those parts in plain Markdown (paragraphs, lists, quotes, code, bold, italic, links), or edit them in the Google Doc; then sync again."), syncStateError
	case errors.Is(err, gdocs.ErrSeveralTabs):
		return errBusiness(msg, "Bind a Google Doc with one tab."), syncStateError
	case errors.Is(err, context.DeadlineExceeded):
		return errTransient(msg, "Try the sync again."), syncStateError
	}
	return errBusiness(msg, ""), syncStateError
}

// syncGDocsOnce is one attempt of syncGDocsDocument.
func (d *Document) syncGDocsOnce(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, b syncBinding,
	ds config.DocumentSource, docID string, acl *authz.Effective, direction string, dryRun, allowMass, last bool) (tools.Result, bool) {
	c := d.gdocsCaller(key, b, ds, acl)
	fail := func(err error) (tools.Result, bool) {
		res, state := gdocsFailure(op, err)
		if !dryRun {
			d.recordGitSync(ctx, key, mscope, b, false, state, "", "")
			d.auditGDocsSync(ctx, key, ds, b, direction, state, "", "", nil)
		}
		return res, false
	}
	read, err := c.readGDocs(ctx, docID)
	if err != nil {
		return fail(err)
	}
	w, err := d.prepareGDocsDoc(ctx, key, mscope, b, docID, read)
	if err != nil {
		return fail(err)
	}
	if !read.exists && !w.hasBase {
		return errBusiness(op+": no Google Doc "+docID+" can be read as the binding's subject (a sync never creates one)",
			"Bind the document to an existing Google Doc with op=set_remote."), false
	}
	var rep gitDocReport
	var merged *gitMergeResult
	switch direction {
	case syncDirectionPull:
		if rep, merged, err = d.pullGitDoc(ctx, key, mscope, w.gitDocWork, "", dryRun, allowMass); err != nil {
			return fail(err)
		}
		if read.exists {
			rep.RemoteRevision = read.doc.RevisionID
		}
		if !dryRun && !merged.massRefused(allowMass) {
			if err := d.saveGDocsHead(ctx, key, w, merged); err != nil {
				return fail(err)
			}
		}
	case syncDirectionBoth:
		var retry bool
		if rep, merged, retry, err = d.bothGDocsDoc(ctx, key, mscope, c, w, dryRun, allowMass); err != nil {
			return fail(err)
		}
		if retry && !last {
			return tools.Result{}, true
		}
	default:
		var retry bool
		if rep, retry, err = d.pushGDocsDoc(ctx, key, c, w, dryRun, allowMass); err != nil {
			return fail(err)
		}
		if retry && !last {
			return tools.Result{}, true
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
		// A doc gone sets remote_gone only: Google answers "not found" for a doc
		// removed and for one the subject lost the right to read, so an imported
		// document's source is not marked removed (mark_source stays a person's
		// call here).
		d.recordGitSync(ctx, key, mscope, b, true, rep.State, rep.RemoteRevision, sha256Hex(w.local.text))
		d.auditGDocsSync(ctx, key, ds, b, direction, rep.State, rep.RemoteRevision, sha256Hex(w.local.text), map[string]int{
			"updated": rep.Updated, "created": rep.Created, "moved": rep.Moved, "outgoing": rep.Outgoing,
			"conflicts": len(rep.Conflicts), "unchanged": rep.Unchanged,
		})
	}
	res, _ := okJSON(rep)
	return res, false
}

// pushGDocsDoc writes the document's changes to the doc, section by section,
// unless the doc holds changes the push would lose (as a git push: pull
// first). retry: the doc moved under the write.
func (d *Document) pushGDocsDoc(ctx context.Context, key sqlmem.ScopeKey, c *syncMCPCaller, w *gdocsWork, dryRun, allowMass bool) (gitDocReport, bool, error) {
	rep, ok := d.pushGitDoc(w.gitDocWork, "")
	rep.DryRun = dryRun
	if w.read.exists {
		rep.RemoteRevision = w.read.doc.RevisionID
	}
	for i := range rep.RemovedLocal {
		rep.RemovedLocal[i].Reason = "removed here; the Google Doc keeps it (a sync never removes a section there)"
	}
	if !w.exists {
		return rep, false, nil
	}
	if !ok {
		if dryRun {
			rep.State = w.b.State
		} else {
			d.recordPushBlockers(ctx, key, w.gitDocWork)
		}
		return rep, false, nil
	}
	// A first push (no base) writes over the sections whose heading path is a
	// part's here, as a first sync in both directions pairs them; the rest of
	// the doc stays (a sync removes nothing there).
	mw := *w.gitDocWork
	if !w.hasBase {
		mw.base = gitFirstBothBase(w.local, w.remoteOff)
	}
	reqs, headingLocal, written, err := gdocsWrite(w, w.local, gitPushMapping(&mw), nil, nil, true)
	if err != nil {
		return rep, false, err
	}
	rep.Outgoing = written
	if w.hasBase {
		rep.MassChange = newGitMassChange(d.Cfg, written, max(len(w.base), 1))
	}
	if dryRun || (rep.MassChange != nil && rep.MassChange.Over && !allowMass) {
		rep.State = w.b.State
		return rep, false, nil
	}
	return d.publishGDocs(ctx, key, c, w, w.local, nil, reqs, headingLocal, rep)
}

// bothGDocsDoc is a sync in both directions: the pull half writes this side,
// then the doc takes this side's changes in one batch. retry: the doc changed
// between the read and the write.
func (d *Document) bothGDocsDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, c *syncMCPCaller, w *gdocsWork, dryRun, allowMass bool) (gitDocReport, *gitMergeResult, bool, error) {
	rep := gitDocReport{DocumentID: w.b.DocumentID, Direction: syncDirectionBoth, DryRun: dryRun, Conflicts: []gitPartNote{}}
	if !w.exists {
		rep.State = syncStateRemoteGone
		return rep, nil, false, nil
	}
	rep.RemoteRevision = w.read.doc.RevisionID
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
	reqs, headingLocal, written, err := gdocsWrite(w, after, localToRemote, skip, res.plan.keepRemote, res.headTake == conflictKeptLocal)
	if err != nil {
		return rep, res, false, err
	}
	rep.Outgoing = written
	rep, retry, err := d.publishGDocs(ctx, key, c, w, after, res, reqs, headingLocal, rep)
	return rep, res, retry, err
}

// auditGDocsSync writes a Google Docs sync's one document_sync line (RFC IC
// 3.8): the binding, the MCP server, the direction, the state it left, the
// revisions on both sides and the counts. Never a text.
func (d *Document) auditGDocsSync(ctx context.Context, key sqlmem.ScopeKey, ds config.DocumentSource, b syncBinding, direction, state, remoteRev, localHash string, counts map[string]int) {
	if d.Audit == nil {
		return
	}
	ev := audit.Event{
		TS: time.Now().UTC(), Action: "document_sync", ActorTenant: b.TenantID, ActorSubject: b.Subject,
		TargetTenant: b.TenantID, TargetName: "document:" + key.Scope + ":" + b.DocumentID, GitOutcome: state,
		DocSyncKind: config.DocumentSourceKindGoogleDocs, DocSyncDirection: direction, DocSyncRemoteRevision: remoteRev,
		DocSyncLocalHash: localHash, DocSyncCounts: counts, DocSyncMCPServer: ds.Config.MCPServer,
	}
	if err := d.Audit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "document sync: audit record failed", "err", err)
	}
}

// resolveGDocsConflict is resolve_conflict on a document bound to a Google
// Doc: the chosen text goes to whichever side lacks it, each side's current
// version read first (as for git). The doc's section is written under the
// revision read, so a doc changed meanwhile writes nothing there. On the head
// only the opening text is written to the doc; a chosen title is taken here.
func (d *Document) resolveGDocsConflict(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput, c syncConflict, b syncBinding, docID string) tools.Result {
	const op = "resolve_conflict"
	if r := d.recheckBindingSubject(ctx, key, op, b); r != nil {
		return *r
	}
	ds, r := d.gdocsSourceFor(ctx, b.Source)
	if r != nil {
		return *r
	}
	gID, err := gdocs.DocID(b.RemoteRef)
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
	caller := d.gdocsCaller(key, b, ds, acl)
	read, err := caller.readGDocs(ctx, gID)
	if err != nil {
		res, _ := gdocsFailure(op, err)
		return res
	}
	if !read.exists {
		return errBusiness(op+": the Google Doc is gone", "Sync the document to see its state.")
	}
	w, err := d.prepareGDocsDoc(ctx, key, mscope, b, gID, read)
	if err != nil {
		res, _ := gdocsFailure(op, err)
		return res
	}
	isHead := c.Anchor == syncHeadAnchor
	li, ri, gone := conflictPartIndexes(w.gitDocWork, c)
	if gone == "the file" {
		gone = "the Google Doc"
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
	agreed := mdChunk{title: gdocs.CanonicalTitle(chosen.title), body: gdocs.Canonical(chosen.body)}
	wroteLocal, wroteRemote := false, false
	if !sameHead(agreed.title, agreed.body, local.title, local.body) {
		if err := d.writeGitPart(ctx, key, mscope, localID, w.local.revision[localID], chosen.title, chosen.body); err != nil {
			return errFrom(op+": "+err.Error(), err)
		}
		wroteLocal = true
	}
	remoteTitle := remote.title
	if isHead {
		// The doc's title is not written: only the opening text is compared.
		remoteTitle = agreed.title
	}
	if !sameHead(agreed.title, agreed.body, remoteTitle, remote.body) {
		change := gdocs.Change{Section: -1, Body: chosen.body}
		if !isHead {
			change = gdocs.Change{Section: ri, Title: chosen.title, Body: chosen.body}
		}
		reqs, err := read.doc.Requests([]gdocs.Change{change}, nil)
		if err != nil {
			res, _ := gdocsFailure(op, err)
			return res
		}
		err = caller.updateGDocs(ctx, gID, read.doc.RevisionID, reqs)
		switch {
		case errors.Is(err, errGDocsMoved):
			return errBusiness(op+": the Google Doc changed while the conflict was being resolved; nothing was written there",
				"Sync the document, then resolve the record again.")
		case err != nil:
			res, _ := gdocsFailure(op, err)
			return res
		}
		wroteRemote = true
	}
	// The base takes the agreed text: the next sync sees the part agreed. The
	// head base keeps the doc's own title.
	if isHead {
		err = d.saveSyncHead(ctx, key, docID, w.local.rootID, mdChunk{title: read.doc.Title, body: agreed.body})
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
	d.auditGDocsSync(ctx, key, ds, b, "resolve_"+in.Take, b.State, read.doc.RevisionID, sha256Hex(w.local.text),
		map[string]int{"written_local": boolInt(wroteLocal), "written_remote": boolInt(wroteRemote)})
	res, _ := okJSON(map[string]any{"conflict_id": c.ID, "document_id": docID, "resolved": true, "take": in.Take,
		"written_local": wroteLocal, "written_remote": wroteRemote})
	return res
}
