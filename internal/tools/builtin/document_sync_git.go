package builtin

// document_sync_git.go — RFC IC P2: a document kept in step with a file in a git
// repository, one direction per sync.
//
// A document crosses as its clean Markdown (export_md include_metadata:false,
// without the provenance line an imported document's export carries) and comes
// back split into parts by heading, keyed by heading path as import_md reimport
// keys them (incomingEditionParts). Both sides are matched against the binding's
// base, the parts as they were when the two last agreed (document_sync_base.go),
// with reimport's matcher: a part is unchanged, moved, changed or new on each
// side since then.
//
//   - pull writes what changed on the remote only into the local part
//     (update_chunk, so history keeps what it replaced), creates a part added
//     there, and leaves every part changed on both sides alone, reporting it
//     as a conflict. A part removed on either side is reported, never deleted
//     (ruling Q6).
//   - push writes the document as the file, in one commit, but only when the
//     remote holds nothing the push would lose: a part changed or added there
//     since the base (a conflict when it changed here too) stops the push, which
//     writes nothing and asks for a pull first. Three-way merge is P3.
//
// With no base yet (a binding's first sync) the side being read wins: a pull
// takes the remote's text part by part, a push writes the document over the
// file, whose history keeps what was there.
//
// After a sync the base holds, per local part, the text both sides now agree on;
// a part they still disagree on keeps its old base, so the next sync sees it as
// changed where it changed. Loomcycle's own write never reads back as a remote
// change: the base is the text as written.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Binding states a git sync leaves (RFC IC 3.2).
const (
	syncStateLocalAhead  = "local_ahead"
	syncStateRemoteAhead = "remote_ahead"
	syncStateConflicts   = "conflicts"
	syncStateRemoteGone  = "remote_gone"
	syncStateNeedsReauth = "needs_reauth"
)

// gitLocalDoc is a document as a git sync sees it: its clean Markdown, and its
// parts keyed as that text's parts are, each naming its chunk.
type gitLocalDoc struct {
	rootID   string
	text     string
	parts    []incomingPart // c.oldID is the chunk's id
	parentID []string       // index-aligned with parts: the chunk's parent
	revision map[string]int
}

// errGitSyncNoRoundTrip: the document's Markdown does not read back as its own
// parts, so no part of it can be matched safely.
var errGitSyncNoRoundTrip = errors.New("the document's Markdown does not read back as the same parts (a body holding a heading line?), so it cannot be synced by part")

// gitLocalSnapshot renders the document's parts in force as clean Markdown and
// keys them. The render is export_md's (embeds expanded, no metadata, no
// provenance line); the parts are that text read back, each paired with the
// chunk it was rendered from.
func (d *Document) gitLocalSnapshot(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string) (gitLocalDoc, error) {
	roots, byParent, err := d.loadChunkTree(ctx, key, docID)
	if err != nil {
		return gitLocalDoc{}, err
	}
	roots, byParent = inForceTree(roots, byParent, time.Now().UnixNano())
	if len(roots) == 0 {
		return gitLocalDoc{}, fmt.Errorf("document %s has no root", docID)
	}
	var b strings.Builder
	if err := d.renderChunkTree(ctx, key, mscope, &b, roots[:1], byParent, 0, false); err != nil {
		return gitLocalDoc{}, err
	}
	type walked struct{ id, parent, title string }
	var order []walked
	rev := map[string]int{}
	if err := d.walkChunkTree(ctx, key, mscope, roots[:1], byParent, 0, false, func(c treeChunk) error {
		order = append(order, walked{id: c.row.ID, parent: c.row.ParentID, title: headingReplacer.Replace(c.row.Title)})
		rev[c.row.ID] = c.row.Revision
		return nil
	}); err != nil {
		return gitLocalDoc{}, err
	}
	text := b.String()
	chunks, _ := parseLoomMarkdown(text)
	if len(chunks) != len(order) {
		return gitLocalDoc{}, errGitSyncNoRoundTrip
	}
	for i := range chunks {
		if strings.TrimSpace(chunks[i].title) != strings.TrimSpace(order[i].title) {
			return gitLocalDoc{}, errGitSyncNoRoundTrip
		}
		chunks[i].oldID = order[i].id
	}
	doc := gitLocalDoc{rootID: order[0].id, text: text, revision: rev}
	doc.parts = d.incomingEditionParts(ctx, key, doc.rootID, chunks[1:])
	for _, w := range order[1:] {
		doc.parentID = append(doc.parentID, w.parent)
	}
	return doc, nil
}

// gitRemoteParts keys a remote text's parts as the local ones are keyed. Any id
// a loom comment in the file names is dropped: a remote text never chooses
// which local part it is matched to.
func (d *Document) gitRemoteParts(ctx context.Context, key sqlmem.ScopeKey, rootID, text string) []incomingPart {
	chunks, _ := parseLoomMarkdown(text)
	if len(chunks) == 0 {
		return nil
	}
	for i := range chunks {
		chunks[i].oldID = ""
	}
	return d.incomingEditionParts(ctx, key, rootID, chunks[1:])
}

// asHeld is the local document's parts as a base: what a first pull reads the
// remote against, so the remote's text wins part by part.
func (l gitLocalDoc) asHeld() []editionPart {
	out := make([]editionPart, 0, len(l.parts))
	for i, p := range l.parts {
		out = append(out, editionPart{id: p.c.oldID, parentID: l.parentID[i], title: p.c.title, anchor: p.anchor, stableID: p.anchor, body: p.c.body})
	}
	return out
}

func sameGitPart(a, b incomingPart) bool {
	return strings.TrimSpace(a.c.title) == strings.TrimSpace(b.c.title) && strings.TrimSpace(a.c.body) == strings.TrimSpace(b.c.body)
}

// gitPartNote names one part in a sync's report.
type gitPartNote struct {
	Anchor string `json:"anchor"`
	Title  string `json:"title"`
	Reason string `json:"reason,omitempty"`
}

func notePart(p incomingPart, reason string) gitPartNote {
	return gitPartNote{Anchor: p.anchor, Title: p.c.title, Reason: reason}
}

func noteHeld(h editionPart, reason string) gitPartNote {
	return gitPartNote{Anchor: h.anchor, Title: h.title, Reason: reason}
}

// gitSidesMatch is both sides matched against one base: for each base part, the
// index of the local and of the remote part that took it (-1 for none), and the
// parts of each side no base part matched (new there).
type gitSidesMatch struct {
	base                 []editionPart
	local, remote        map[string]int
	localAct, remoteAct  map[string]int
	localNew, remoteNew  []int
	localParts, remParts []incomingPart
}

func matchGitSides(base []editionPart, local, remote []incomingPart) gitSidesMatch {
	m := gitSidesMatch{base: base, local: map[string]int{}, remote: map[string]int{}, localAct: map[string]int{}, remoteAct: map[string]int{},
		localParts: local, remParts: remote}
	ls, _ := matchEdition(local, base)
	for i, s := range ls {
		if s.held == nil {
			m.localNew = append(m.localNew, i)
			continue
		}
		m.local[s.held.id], m.localAct[s.held.id] = i, s.act
	}
	rs, _ := matchEdition(remote, base)
	for i, s := range rs {
		if s.held == nil {
			m.remoteNew = append(m.remoteNew, i)
			continue
		}
		m.remote[s.held.id], m.remoteAct[s.held.id] = i, s.act
	}
	return m
}

// gitPullPlan is what a pull will write: local parts to update from a remote
// part, and remote parts to create; and what it reports.
type gitPullPlan struct {
	updates   [][2]int // {local part, remote part}
	creates   []int    // remote parts, in document order
	paired    map[int]string
	conflicts []gitPartNote
	removedRm []gitPartNote
	removedLc []gitPartNote
	unchanged int
}

func planGitPull(m gitSidesMatch) gitPullPlan {
	p := gitPullPlan{paired: map[int]string{}}
	for _, b := range m.base {
		li, hasL := m.local[b.id]
		ri, hasR := m.remote[b.id]
		switch {
		case !hasR && hasL:
			p.removedRm = append(p.removedRm, noteHeld(b, "removed on the remote"))
		case !hasR:
		case m.remoteAct[b.id] == actUnchanged:
			p.unchanged++
		case !hasL:
			p.conflicts = append(p.conflicts, notePart(m.remParts[ri], "changed on the remote, removed here"))
		case sameGitPart(m.localParts[li], m.remParts[ri]):
			p.unchanged++
		case m.localAct[b.id] != actUnchanged:
			p.conflicts = append(p.conflicts, notePart(m.remParts[ri], "changed on both sides"))
		default:
			p.updates = append(p.updates, [2]int{li, ri})
		}
	}
	for _, b := range m.base {
		if _, hasL := m.local[b.id]; !hasL {
			if _, hasR := m.remote[b.id]; hasR && m.remoteAct[b.id] == actUnchanged {
				p.removedLc = append(p.removedLc, noteHeld(b, "removed here"))
			}
		}
	}
	// A part added on both sides with the same text is one part, not two.
	takenLocal := map[int]bool{}
	for _, ri := range m.remoteNew {
		found := false
		for _, li := range m.localNew {
			if !takenLocal[li] && sameGitPart(m.localParts[li], m.remParts[ri]) {
				takenLocal[li], found = true, true
				p.paired[ri] = m.localParts[li].c.oldID
				break
			}
		}
		if !found {
			p.creates = append(p.creates, ri)
		}
	}
	return p
}

// gitPushBlockers is what a push would lose: remote parts changed or added since
// the base that the document does not hold. A part changed on both sides is a
// conflict; one changed or added only there asks for a pull first.
func gitPushBlockers(m gitSidesMatch) (conflicts, remoteChanges, removedRm []gitPartNote) {
	for _, b := range m.base {
		li, hasL := m.local[b.id]
		ri, hasR := m.remote[b.id]
		switch {
		case !hasR:
			if hasL {
				removedRm = append(removedRm, noteHeld(b, "removed on the remote; the push writes it back"))
			}
		case m.remoteAct[b.id] == actUnchanged:
		case hasL && sameGitPart(m.localParts[li], m.remParts[ri]):
		case hasL && m.localAct[b.id] != actUnchanged:
			conflicts = append(conflicts, notePart(m.remParts[ri], "changed on both sides"))
		default:
			remoteChanges = append(remoteChanges, notePart(m.remParts[ri], "changed on the remote"))
		}
	}
	for _, ri := range m.remoteNew {
		held := false
		for _, li := range m.localNew {
			if sameGitPart(m.localParts[li], m.remParts[ri]) {
				held = true
				break
			}
		}
		if !held {
			remoteChanges = append(remoteChanges, notePart(m.remParts[ri], "added on the remote"))
		}
	}
	return conflicts, remoteChanges, removedRm
}

// gitAgreedBase is the base after a sync: each local part whose text the remote
// now holds too, and, for a part the two still disagree on, its old base.
// remoteLocal names, for each remote part, the local chunk it is (by the base
// match, or the part a pull created or paired it with).
func gitAgreedBase(after gitLocalDoc, remote []incomingPart, remoteLocal map[int]string, old []editionPart) []editionPart {
	byID := map[string]int{}
	for ri, id := range remoteLocal {
		if id != "" {
			byID[id] = ri
		}
	}
	oldByID := map[string]editionPart{}
	for _, h := range old {
		oldByID[h.id] = h
	}
	var out []editionPart
	for i, p := range after.parts {
		id := p.c.oldID
		if ri, ok := byID[id]; ok && sameGitPart(p, remote[ri]) {
			out = append(out, editionPart{id: id, parentID: after.parentID[i], anchor: p.anchor, stableID: p.anchor, body: p.c.body})
			continue
		}
		if h, ok := oldByID[id]; ok {
			h.parentID = after.parentID[i]
			out = append(out, h)
		}
	}
	return out
}

// gitSidesAgree reports whether every local part has its remote part with the
// same text and the remote holds no other part: the two sides agree, whatever
// whitespace the file has between them.
func gitSidesAgree(after gitLocalDoc, remote []incomingPart, remoteLocal map[int]string) bool {
	if len(after.parts) != len(remote) {
		return false
	}
	byID := map[string]int{}
	for ri, id := range remoteLocal {
		if id != "" {
			byID[id] = ri
		}
	}
	for _, p := range after.parts {
		ri, ok := byID[p.c.oldID]
		if !ok || !sameGitPart(p, remote[ri]) {
			return false
		}
	}
	return true
}

// gitDocWork is one bound document in one sync: its binding and reference, and
// what both sides hold.
type gitDocWork struct {
	b         syncBinding
	ref       gitSyncRef
	local     gitLocalDoc
	remote    string
	blob      string
	exists    bool
	base      []editionPart
	hasBase   bool
	remoteOff []incomingPart
}

// gitDocReport is a git sync's answer for one document.
type gitDocReport struct {
	DocumentID     string        `json:"document_id"`
	RemoteRef      string        `json:"remote_ref"`
	Direction      string        `json:"direction"`
	DryRun         bool          `json:"dry_run,omitempty"`
	State          string        `json:"state"`
	RemoteRevision string        `json:"remote_revision,omitempty"`
	Commit         string        `json:"commit,omitempty"`
	Written        bool          `json:"written"`
	Updated        int           `json:"updated"`
	Created        int           `json:"created"`
	Unchanged      int           `json:"unchanged"`
	Conflicts      []gitPartNote `json:"conflicts"`
	RemoteChanges  []gitPartNote `json:"remote_changes,omitempty"`
	RemovedRemote  []gitPartNote `json:"removed_on_remote,omitempty"`
	RemovedLocal   []gitPartNote `json:"removed_here,omitempty"`
	Error          string        `json:"error,omitempty"`
}

// gitRemoteRevision is the binding's record of the remote: the commit read and
// the file's blob ("" when there is no file).
func gitRemoteRevision(commit, blob string) string {
	if blob == "" {
		return commit
	}
	return commit + ":" + blob
}

// prepareGitDoc reads one bound document's two sides from an open session.
func (d *Document) prepareGitDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, s *gitSyncSession, b syncBinding, ref gitSyncRef) (*gitDocWork, error) {
	w := &gitDocWork{b: b, ref: ref}
	var err error
	if w.local, err = d.gitLocalSnapshot(ctx, key, mscope, b.DocumentID); err != nil {
		return nil, err
	}
	if w.remote, w.blob, w.exists, err = s.read(ref.Path); err != nil {
		return nil, err
	}
	if w.base, err = d.loadSyncBase(ctx, key, b.DocumentID); err != nil {
		return nil, err
	}
	w.hasBase = len(w.base) > 0 || b.RemoteRevision != ""
	if w.exists {
		w.remoteOff = d.gitRemoteParts(ctx, key, w.local.rootID, w.remote)
	}
	return w, nil
}

// pullGitDoc writes into the document what changed on the remote only, unless
// dryRun, and saves the base.
func (d *Document) pullGitDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, w *gitDocWork, head string, dryRun bool) (gitDocReport, error) {
	rep := gitDocReport{DocumentID: w.b.DocumentID, RemoteRef: w.ref.String(), Direction: syncDirectionPull, DryRun: dryRun, Conflicts: []gitPartNote{}}
	if !w.exists {
		// A file that was there at the last sync and is gone: the remote went
		// away (RFC IC 3.4). One that never was: only this side holds it yet.
		rep.State = syncStateLocalAhead
		if w.hasBase {
			rep.State = syncStateRemoteGone
		}
		return rep, nil
	}
	rep.RemoteRevision = gitRemoteRevision(head, w.blob)
	base := w.base
	if !w.hasBase {
		base = w.local.asHeld()
	}
	m := matchGitSides(base, w.local.parts, w.remoteOff)
	plan := planGitPull(m)
	rep.Unchanged, rep.Conflicts, rep.RemovedRemote, rep.RemovedLocal = plan.unchanged, append(rep.Conflicts, plan.conflicts...), plan.removedRm, plan.removedLc
	rep.Updated, rep.Created = len(plan.updates), len(plan.creates)
	if dryRun {
		rep.State = w.b.State
		return rep, nil
	}
	// Each remote part's local chunk: by the base, when that chunk is still
	// here (a part deleted here since is no parent to place a new one under).
	remoteLocal := map[int]string{}
	for id, ri := range m.remote {
		if _, here := w.local.revision[id]; here {
			remoteLocal[ri] = id
		}
	}
	for ri, id := range plan.paired {
		remoteLocal[ri] = id
	}
	for _, u := range plan.updates {
		lp, rp := w.local.parts[u[0]], w.remoteOff[u[1]]
		id := lp.c.oldID
		rev := w.local.revision[id]
		raw, _ := json.Marshal(map[string]any{"id": id, "revision": rev, "title": rp.c.title, "body": rp.c.body})
		res, err := d.updateChunk(ctx, key, mscope, docInput{ID: id, Revision: &rev, Title: rp.c.title, Body: rp.c.body}, raw)
		if err != nil {
			return rep, err
		}
		if res.IsError {
			return rep, fmt.Errorf("update part %q: %s", lp.anchor, res.Text)
		}
		rep.Written = true
	}
	// A new remote part lands under the local part its remote parent is, right
	// after the local part its previous remote sibling is.
	anchorIdx := map[string]int{}
	for i, p := range w.remoteOff {
		anchorIdx[p.anchor] = i
	}
	for _, ri := range plan.creates {
		rp := w.remoteOff[ri]
		parent := w.local.rootID
		if pi, ok := anchorIdx[rp.parentAn]; ok && rp.parentAn != "" && remoteLocal[pi] != "" {
			parent = remoteLocal[pi]
		}
		after := ""
		for j := ri - 1; j >= 0; j-- {
			if w.remoteOff[j].parentAn == rp.parentAn && remoteLocal[j] != "" {
				after = remoteLocal[j]
				break
			}
		}
		in := docInput{DocumentID: w.b.DocumentID, ParentID: parent, AfterID: after, Title: rp.c.title, Body: rp.c.body}
		if after == "" {
			zero := 0
			in.Position = &zero
		}
		res, err := d.createChunk(ctx, key, mscope, in)
		if err != nil {
			return rep, err
		}
		if res.IsError {
			return rep, fmt.Errorf("create part %q: %s", rp.anchor, res.Text)
		}
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(res.Text), &out)
		remoteLocal[ri] = out.ID
		rep.Written = true
	}
	after := w.local
	if rep.Written {
		var err error
		if after, err = d.gitLocalSnapshot(ctx, key, mscope, w.b.DocumentID); err != nil {
			return rep, err
		}
	}
	if err := d.saveSyncBase(ctx, key, w.b.DocumentID, gitAgreedBase(after, w.remoteOff, remoteLocal, w.base)); err != nil {
		return rep, err
	}
	w.local = after
	switch {
	case len(rep.Conflicts) > 0:
		rep.State = syncStateConflicts
	case !gitSidesAgree(after, w.remoteOff, remoteLocal):
		rep.State = syncStateLocalAhead
	default:
		rep.State = syncStateInSync
	}
	return rep, nil
}

// pushGitDoc checks that a push would lose nothing on the remote. It answers
// the report so far and whether the document's text may be written.
func (d *Document) pushGitDoc(w *gitDocWork, head string) (gitDocReport, bool) {
	rep := gitDocReport{DocumentID: w.b.DocumentID, RemoteRef: w.ref.String(), Direction: syncDirectionPush, Conflicts: []gitPartNote{}}
	rep.RemoteRevision = gitRemoteRevision(head, w.blob)
	if !w.exists && w.hasBase {
		// The file was there at the last sync and is gone: a remote that went
		// away stops the binding (RFC IC 3.4), and nothing is written back.
		rep.State = syncStateRemoteGone
		return rep, false
	}
	if !w.exists || !w.hasBase {
		return rep, true
	}
	m := matchGitSides(w.base, w.local.parts, w.remoteOff)
	conflicts, remoteChanges, removedRm := gitPushBlockers(m)
	rep.Conflicts, rep.RemoteChanges, rep.RemovedRemote = append(rep.Conflicts, conflicts...), remoteChanges, removedRm
	// The file is written whole, so a part removed here leaves it too; its
	// history keeps it. Said, so a reader of the answer knows.
	for _, b := range m.base {
		if _, hasL := m.local[b.id]; !hasL {
			if _, hasR := m.remote[b.id]; hasR {
				rep.RemovedLocal = append(rep.RemovedLocal, noteHeld(b, "removed here; the push removes it from the file"))
			}
		}
	}
	if len(conflicts) > 0 {
		rep.State = syncStateConflicts
		return rep, false
	}
	if len(remoteChanges) > 0 {
		rep.State = syncStateRemoteAhead
		return rep, false
	}
	return rep, true
}

// finishGitPush saves the base a pushed document now agrees on.
func (d *Document) finishGitPush(ctx context.Context, key sqlmem.ScopeKey, w *gitDocWork) error {
	all := map[int]string{}
	for i, p := range w.local.parts {
		all[i] = p.c.oldID
	}
	return d.saveSyncBase(ctx, key, w.b.DocumentID, gitAgreedBase(w.local, w.local.parts, all, nil))
}

// gitCommitMessage is a sync's commit message: what it writes, and a trailer
// naming the binding and the subject whose sync it is (RFC IC 3.5).
func gitCommitMessage(what, binding, subject string) string {
	return "docs: sync " + what + " from loomcycle\n\n" + gitSyncTrailer + ": " + binding + " as " + subject + "\n"
}

// ---- the binding and who it acts as ----

// gitSourceFor resolves a git binding's source in the caller's tenant.
func (d *Document) gitSourceFor(ctx context.Context, name string) (config.DocumentSource, *tools.Result) {
	ds, _, ok := lookup.DocumentSource(ctx, d.Store, d.Cfg, tools.RunIdentity(ctx).TenantID, name)
	if !ok {
		r := errBusiness(fmt.Sprintf("unknown document source %q (was it removed from document_sources: / retired?)", name),
			"Rebind the document to a declared source with op=set_remote, or ask an operator to restore the source.")
		return config.DocumentSource{}, &r
	}
	if ds.Kind != config.DocumentSourceKindGit {
		r := errBusiness(fmt.Sprintf("document source %q is no longer a git source", name), "Bind the document again with op=set_remote.")
		return config.DocumentSource{}, &r
	}
	return ds, nil
}

// bindingSubjectACL is the rule set a binding's sync is asked under (Q11): the
// caller's own when the caller is the binding's subject, else the subject's,
// compiled again. nil when no access control is in force.
func (d *Document) bindingSubjectACL(ctx context.Context, tenant, subject, class, token string) (*authz.Effective, error) {
	caller := tools.CallerACL(ctx)
	if caller == nil {
		return nil, nil
	}
	if caller.Subject.ID == subject && caller.Subject.TenantID == tenant {
		return caller, nil
	}
	if d.SubjectACL == nil || subject == "" || class == "" {
		return nil, errors.New("the binding's subject's rights cannot be checked")
	}
	eff, err := d.SubjectACL(ctx, authz.Subject{TenantID: tenant, ID: subject, TokenDefID: token, Class: class})
	if err != nil {
		return nil, err
	}
	if eff == nil {
		return nil, errors.New("the binding's subject's rights could not be read")
	}
	return eff, nil
}

// gitFailureResult is a git step's failure as the sync's answer.
func gitFailureResult(op string, f *gitSyncFailure) tools.Result {
	msg := op + ": git: " + f.Error()
	switch {
	case f.Reauth:
		return errPermission(msg, "The binding's credential was refused or cannot be resolved: give the binding's subject a working credential for the repository (CredentialDef, with allowed_urls covering it), then sync again.")
	case f.Class == "acl_denied":
		return errPermission(msg, "Ask an operator to let the binding's subject fetch or push the repository (git:<host>/<path>).")
	case f.Class == "host_not_allowed" || f.Class == "git_network_disabled" || f.Class == "git_push_disabled":
		return errPermission(msg, "Ask an operator to list the repository's host in LOOMCYCLE_GIT_SOURCE_HOSTS (and LOOMCYCLE_GIT_PUSH_HOSTS to push).")
	case f.Class == "default_branch_not_allowed":
		return errPermission(msg, "Bind the document to another branch, or ask an operator to set config.allow_default_branch on the source.")
	case f.Class == "timeout" || f.Class == "fetch_failed":
		return errTransient(msg, "Try the sync again.")
	case f.Class == "invalid_revision":
		return errBusiness(msg, "The bound branch does not exist on the remote: create it there, or bind another branch with op=set_remote.")
	}
	return errBusiness(msg, "")
}

// syncGitDocument runs a sync (or a diff_remote, dryRun) of one document bound
// to a git source.
func (d *Document) syncGitDocument(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, b syncBinding, direction string, dryRun bool) (tools.Result, error) {
	ds, r := d.gitSourceFor(ctx, b.Source)
	if r != nil {
		return *r, nil
	}
	ref, err := parseGitSyncRef(b.RemoteRef, ds.Config.BaseURL, false)
	if err != nil {
		return errValidation(op+": "+err.Error(), "Bind the document again with op=set_remote remote_ref <branch>:<path>."), nil
	}
	acl, err := d.bindingSubjectACL(ctx, b.TenantID, b.Subject, b.SubjectClass, b.SubjectToken)
	if err != nil {
		return errPermission(op+": "+err.Error(), "Bind the document again with op=set_remote, so the binding acts as you."), nil
	}
	// One sync, reimport or folder sync of a document at a time: each reads
	// the parts and then writes them.
	unlock, err := d.editions.lock(ctx, key, "document", b.DocumentID)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	defer unlock()
	s, f := openGitSession(ctx, d.Git, ds, b.actor(), acl, "document:"+key.Scope+":"+b.DocumentID, ref.Branch)
	if f != nil {
		if !dryRun {
			d.recordGitSync(ctx, key, mscope, b, false, gitFailState(f), "", "")
		}
		return gitFailureResult(op, f), nil
	}
	defer s.close()
	w, err := d.prepareGitDoc(ctx, key, mscope, s, b, ref)
	if err != nil {
		if !dryRun {
			d.recordGitSync(ctx, key, mscope, b, false, syncStateError, "", "")
		}
		return errBusiness(op+": "+err.Error(), ""), nil
	}
	head := s.head()
	var rep gitDocReport
	if direction == syncDirectionPull || dryRun && direction != syncDirectionPush {
		if rep, err = d.pullGitDoc(ctx, key, mscope, w, head, dryRun); err != nil {
			d.recordGitSync(ctx, key, mscope, b, false, syncStateError, "", "")
			return errFrom(op+": "+err.Error(), err), nil
		}
	} else {
		var ok bool
		rep, ok = d.pushGitDoc(w, head)
		rep.DryRun = dryRun
		if ok && !dryRun && w.exists && w.blob == gitBlobID([]byte(w.local.text)) {
			// The file already holds the document: nothing to push.
			if err := d.finishGitPush(ctx, key, w); err != nil {
				return errFrom(op+": "+err.Error(), err), nil
			}
			rep.State = syncStateInSync
		} else if ok && !dryRun {
			commit, f, err := s.publish(map[string]string{ref.Path: w.local.text}, map[string]string{ref.Path: w.blob}, gitCommitMessage(ref.Path, key.Scope+"/"+b.DocumentID, b.Subject))
			switch {
			case errors.Is(err, errGitSyncRemoteMoved):
				rep.State = syncStateRemoteAhead
				rep.Error = err.Error()
			case err != nil:
				d.recordGitSync(ctx, key, mscope, b, false, syncStateError, "", "")
				return errFrom(op+": "+err.Error(), err), nil
			case f != nil:
				d.recordGitSync(ctx, key, mscope, b, false, gitFailState(f), "", "")
				return gitFailureResult(op, f), nil
			default:
				if err := d.finishGitPush(ctx, key, w); err != nil {
					return errFrom(op+": "+err.Error(), err), nil
				}
				rep.Written, rep.Commit, rep.State = commit != "", commit, syncStateInSync
				if commit != "" {
					rep.RemoteRevision = gitRemoteRevision(commit, gitBlobID([]byte(w.local.text)))
				}
			}
		} else if ok {
			rep.State = w.b.State
		}
	}
	if !dryRun {
		d.recordGitSync(ctx, key, mscope, b, true, rep.State, rep.RemoteRevision, sha256Hex(w.local.text))
	}
	return okJSON(rep)
}

// gitFailState is the binding state a failed git step leaves.
func gitFailState(f *gitSyncFailure) string {
	if f.Reauth {
		return syncStateNeedsReauth
	}
	return syncStateError
}

// recordGitSync stores a git sync's outcome on the binding. A failure to record
// is logged without its error (a store error can quote bound values); the sync
// itself stands.
func (d *Document) recordGitSync(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, b syncBinding, ok bool, state, remoteRev, localHash string) {
	if err := d.recordSyncResult(ctx, key, mscope, b, syncRecord{OK: ok, State: state, RemoteRevision: remoteRev, LocalHash: localHash}); err != nil {
		slog.WarnContext(ctx, "document sync: the git sync ran but its binding could not record it", "document_id", b.DocumentID)
	}
}
