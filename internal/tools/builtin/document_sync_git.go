package builtin

// document_sync_git.go — RFC IC P2: a document kept in step with a file in a git
// repository, one direction per sync.
//
// A document crosses as its clean Markdown (export_md include_metadata:false,
// without the provenance line an imported document's export carries, and with
// every `![[target]]` embed left as that line, never expanded) and comes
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
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/docremote/embed"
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
	// syncStateDiverged: after a sync in both directions the sides still differ,
	// by a part one of them removed that the other keeps (ruling Q6).
	syncStateDiverged = "diverged"
)

// gitLocalDoc is a document as a git sync sees it: its clean Markdown, and its
// parts keyed as that text's parts are, each naming its chunk.
type gitLocalDoc struct {
	rootID   string
	text     string
	parts    []incomingPart // c.oldID is the chunk's id
	parentID []string       // index-aligned with parts: the chunk's parent
	revision map[string]int
	// The head: the root's title and the text before the first section.
	headTitle, headBody string
}

// errGitSyncNoRoundTrip: the document's Markdown does not read back as its own
// parts, so no part of it can be matched safely.
var errGitSyncNoRoundTrip = errors.New("the document's Markdown does not read back as the same parts (a body holding a heading line?), so it cannot be synced by part")

// gitLocalSnapshot renders the document's parts in force as clean Markdown and
// keys them. The render is export_md's without its metadata, its provenance
// line and its embed expansion; the parts are that text read back, each paired
// with the chunk it was rendered from. With omitImages an image's asset is
// rendered as a link to its chunk (RFC IC Amendment 1), so the text, its parts
// and its hash do not move when only the image does.
//
// EMBEDS STAY LITERAL. A remote's writer can add an `![[target]]` line, and the
// person who made the binding may not be the one who runs the sync: expanding
// one would send the remote a document the sync was never about, picked by the
// first or read with the rights of the second. It would also replace the
// author's embed in the remote with a copy of the text. Every sync kind that
// works on text (git, Skybits, Google Docs) reads the document through here.
func (d *Document) gitLocalSnapshot(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, docID string, omitImages bool) (gitLocalDoc, error) {
	roots, byParent, err := d.loadChunkTree(ctx, key, docID)
	if err != nil {
		return gitLocalDoc{}, err
	}
	roots, byParent = inForceTree(roots, byParent, time.Now().UnixNano())
	if len(roots) == 0 {
		return gitLocalDoc{}, fmt.Errorf("document %s has no root", docID)
	}
	var b strings.Builder
	if err := renderChunkTreeWith(d.liveTreeSource(ctx, key, mscope), &b, roots[:1], byParent, 0, treeRender{omitImages: omitImages}); err != nil {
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
	doc := gitLocalDoc{rootID: order[0].id, text: text, revision: rev, headTitle: chunks[0].title, headBody: chunks[0].body}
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

// gitRemoteHead is a remote text's head: its first heading's title and the
// text under it before the first section.
func gitRemoteHead(text string) mdChunk {
	chunks, _ := parseLoomMarkdown(text)
	if len(chunks) == 0 {
		return mdChunk{}
	}
	return mdChunk{title: chunks[0].title, body: chunks[0].body}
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
		act := s.act
		if act == actUnchanged && local[i].redrawn {
			act = actSupersede
		}
		m.local[s.held.id], m.localAct[s.held.id] = i, act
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
		// An image this side holds as a link and the file holds as its bytes,
		// with the same caption, was taken in from the file (a pull, or a
		// document made from the file): the base is the file's text, so the next
		// pull finds the file unchanged and the next push writes the link.
		if ri, ok := byID[id]; ok && gitImageTakenIn(p, remote[ri]) {
			out = append(out, editionPart{id: id, parentID: after.parentID[i], anchor: p.anchor, stableID: p.anchor, body: remote[ri].c.body})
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
	// The remote's head, and the head the base records (RFC IC P3).
	remoteHead  mdChunk
	headBase    mdChunk
	hasHeadBase bool
	// canon, when set, puts the document's parts in the form the remote's text
	// is compared in (a Skybits binding's canonical Markdown, RFC IC P5); nil
	// compares the document's text as it is (git).
	canon func(gitLocalDoc) gitLocalDoc
	// restore, when set, gives a text read from the remote the embeds this
	// document holds, which the remote's reader answers as plain text; nil takes
	// the text as it is (git).
	restore func(string) string
}

// taken is a text of the remote's as this side stores it.
func (w *gitDocWork) taken(body string) string {
	if w.restore == nil {
		return body
	}
	return w.restore(body)
}

// restoreEmbeds is a gitDocWork's restore for a document (as stored, not yet
// canonical) and the canonical form of its remote.
func restoreEmbeds(l gitLocalDoc, canonical func(string) string) func(string) string {
	texts := []string{l.headBody}
	for _, p := range l.parts {
		texts = append(texts, p.c.body)
	}
	embeds := embed.In(texts...)
	return func(body string) string { return embed.Restore(body, embeds, canonical) }
}

// snapshotFor reads the document again for w, in the form w compares in.
func (d *Document) snapshotFor(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, w *gitDocWork) (gitLocalDoc, error) {
	l, err := d.gitLocalSnapshot(ctx, key, mscope, w.b.DocumentID, w.b.omitImages())
	if err != nil || w.canon == nil {
		return l, err
	}
	return w.canon(l), nil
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
	// RFC IC P3: parts moved here from the file's structure, whether the title
	// came from the file, how many parts the file took from this side, the
	// mass-change guard's reading, the conflict records this sync filed or
	// renewed, and whether a gone remote marked the document's source removed.
	Moved        int            `json:"moved,omitempty"`
	TitleUpdated bool           `json:"title_updated,omitempty"`
	Outgoing     int            `json:"outgoing,omitempty"`
	MassChange   *gitMassChange `json:"mass_change,omitempty"`
	ConflictIDs  []string       `json:"conflict_ids,omitempty"`
	SourceMarked bool           `json:"source_marked_removed,omitempty"`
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
	if w.local, err = d.gitLocalSnapshot(ctx, key, mscope, b.DocumentID, b.omitImages()); err != nil {
		return nil, err
	}
	if err = d.markRedrawnImages(ctx, key, &w.local, b); err != nil {
		return nil, err
	}
	if w.remote, w.blob, w.exists, err = s.read(ref.Path); err != nil {
		return nil, err
	}
	if w.base, err = d.loadSyncBase(ctx, key, b.DocumentID); err != nil {
		return nil, err
	}
	if w.headBase, w.hasHeadBase, err = d.loadSyncHead(ctx, key, b.DocumentID); err != nil {
		return nil, err
	}
	w.hasBase = len(w.base) > 0 || w.hasHeadBase || b.RemoteRevision != ""
	if w.exists {
		w.remoteOff = d.gitRemoteParts(ctx, key, w.local.rootID, w.remote)
		w.remoteHead = gitRemoteHead(w.remote)
	}
	return w, nil
}

// massRefused reports a merge the guard stopped.
func (r *gitMergeResult) massRefused(allow bool) bool {
	return r != nil && r.mass != nil && r.mass.Over && !allow
}

// pullGitDoc writes into the document what changed on the remote (and, under
// the rule remote, what changed on both sides), unless dryRun, and saves the
// base.
func (d *Document) pullGitDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, w *gitDocWork, head string, dryRun, allowMass bool) (gitDocReport, *gitMergeResult, error) {
	rep := gitDocReport{DocumentID: w.b.DocumentID, RemoteRef: w.ref.String(), Direction: syncDirectionPull, DryRun: dryRun, Conflicts: []gitPartNote{}}
	if !w.exists {
		// A file that was there at the last sync and is gone: the remote went
		// away (RFC IC 3.4). One that never was: only this side holds it yet.
		rep.State = syncStateLocalAhead
		if w.hasBase {
			rep.State = syncStateRemoteGone
		}
		return rep, nil, nil
	}
	rep.RemoteRevision = gitRemoteRevision(head, w.blob)
	res, err := d.mergeGitDoc(ctx, key, mscope, w, w.b.ConflictRule, false, dryRun, allowMass, &rep)
	if err != nil {
		return rep, res, err
	}
	if dryRun || res.massRefused(allowMass) {
		rep.State = w.b.State
		return rep, res, nil
	}
	after := res.after
	switch {
	case len(rep.Conflicts) > 0:
		rep.State = syncStateConflicts
	case !gitSidesAgree(after, w.remoteOff, res.remoteLocal) || !sameHead(after.headTitle, after.headBody, w.remoteHead.title, w.remoteHead.body):
		rep.State = syncStateLocalAhead
	default:
		rep.State = syncStateInSync
	}
	return rep, res, nil
}

// gitPushMapping is each local part's remote part for a push: by the base
// match, and a part added on both sides with the same text.
func gitPushMapping(w *gitDocWork) map[string]int {
	m := matchGitSides(w.base, w.local.parts, w.remoteOff)
	out := map[string]int{}
	for id, ri := range m.remote {
		if _, here := w.local.revision[id]; here {
			out[id] = ri
		}
	}
	taken := map[int]bool{}
	for _, ri := range m.remoteNew {
		for _, li := range m.localNew {
			if !taken[li] && sameGitPart(m.localParts[li], m.remParts[ri]) {
				taken[li] = true
				out[m.localParts[li].c.oldID] = ri
				break
			}
		}
	}
	return out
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
	// The head: a title changed there since the base is the remote's change.
	if w.hasHeadBase && !sameHead(w.local.headTitle, w.local.headBody, w.remoteHead.title, w.remoteHead.body) &&
		!sameHead(w.remoteHead.title, w.remoteHead.body, w.headBase.title, w.headBase.body) {
		note := gitPartNote{Anchor: "", Title: w.remoteHead.title, Reason: "the title or opening text changed on the remote"}
		if !sameHead(w.local.headTitle, w.local.headBody, w.headBase.title, w.headBase.body) {
			note.Reason = "the title or opening text changed on both sides"
			conflicts = append(conflicts, note)
		} else {
			remoteChanges = append(remoteChanges, note)
		}
	}
	rep.Conflicts, rep.RemoteChanges, rep.RemovedRemote = append(rep.Conflicts, conflicts...), remoteChanges, removedRm
	// A part removed here leaves the file too (P2); its history keeps it.
	// Said, so a reader of the answer knows.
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

// pushText is the file a push writes: the remote spliced with the document
// (the remote's bytes kept for every part it already holds), or the document's
// whole export where there is no file or it cannot be cut into parts. It
// answers whether anything would change, and how many parts.
func pushText(w *gitDocWork) (text string, changed bool, written, dropped int) {
	if !w.exists {
		return w.local.text, true, len(w.local.parts) + 1, 0
	}
	out, err := spliceGitFile(gitSpliceIn{local: w.local, remoteText: w.remote, remoteParts: w.remoteOff,
		remoteHead: w.remoteHead, localToRemote: gitPushMapping(w)})
	if err != nil {
		changed := w.blob != gitBlobID([]byte(w.local.text))
		return w.local.text, changed, len(w.local.parts) + 1, 0
	}
	return out.text, out.changed, out.written, out.dropped
}

// finishGitPush saves the base a pushed document now agrees on.
func (d *Document) finishGitPush(ctx context.Context, key sqlmem.ScopeKey, w *gitDocWork) error {
	all := map[int]string{}
	for i, p := range w.local.parts {
		all[i] = p.c.oldID
	}
	if err := d.saveSyncBase(ctx, key, w.b.DocumentID, gitAgreedBase(w.local, w.local.parts, all, nil)); err != nil {
		return err
	}
	return d.saveSyncHead(ctx, key, w.b.DocumentID, w.local.rootID, mdChunk{title: w.local.headTitle, body: w.local.headBody})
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
// to a git source. A sync in both directions that loses its push to another
// writer of the file starts again from a fresh read, a bounded number of times.
func (d *Document) syncGitDocument(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, b syncBinding, direction string, dryRun, allowMass bool) (tools.Result, error) {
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
	for attempt := 1; ; attempt++ {
		res, retry := d.syncGitDocumentOnce(ctx, key, mscope, op, b, ds, ref, acl, direction, dryRun, allowMass, attempt == gitSyncPushAttempts)
		if !retry {
			return res, nil
		}
		// The base and the binding may have moved with the pull half.
		if nb, ok, err := d.bindingRow(ctx, key, b.DocumentID); err == nil && ok {
			b = nb
		}
	}
}

// syncGitDocumentOnce is one attempt of syncGitDocument. retry asks for another
// attempt (only before the last one, and only when the file moved under a
// push in both directions).
func (d *Document) syncGitDocumentOnce(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, b syncBinding,
	ds config.DocumentSource, ref gitSyncRef, acl *authz.Effective, direction string, dryRun, allowMass, last bool) (tools.Result, bool) {
	s, f := openGitSession(ctx, d.Git, ds, b.actor(), acl, "document:"+key.Scope+":"+b.DocumentID, ref.Branch)
	if f != nil {
		if !dryRun {
			d.recordGitSync(ctx, key, mscope, b, false, gitFailState(f), "", "")
			d.auditGitSync(ctx, key, ds, b, direction, gitFailState(f), "", "", nil)
		}
		return gitFailureResult(op, f), false
	}
	defer s.close()
	w, err := d.prepareGitDoc(ctx, key, mscope, s, b, ref)
	if err != nil {
		if !dryRun {
			d.recordGitSync(ctx, key, mscope, b, false, syncStateError, "", "")
			d.auditGitSync(ctx, key, ds, b, direction, syncStateError, "", "", nil)
		}
		return errBusiness(op+": "+err.Error(), ""), false
	}
	head := s.head()
	var rep gitDocReport
	var merged *gitMergeResult
	fail := func(err error) (tools.Result, bool) {
		d.recordGitSync(ctx, key, mscope, b, false, syncStateError, "", "")
		d.auditGitSync(ctx, key, ds, b, direction, syncStateError, "", "", nil)
		return errFrom(op+": "+err.Error(), err), false
	}
	switch direction {
	case syncDirectionPull:
		if rep, merged, err = d.pullGitDoc(ctx, key, mscope, w, head, dryRun, allowMass); err != nil {
			return fail(err)
		}
	case syncDirectionBoth:
		var retry bool
		if rep, merged, retry, err = d.bothGitDoc(ctx, key, mscope, s, w, head, dryRun, allowMass); err != nil {
			var gf *gitSyncFailure
			if errors.As(err, &gf) {
				d.recordGitSync(ctx, key, mscope, b, false, gitFailState(gf), "", "")
				d.auditGitSync(ctx, key, ds, b, direction, gitFailState(gf), "", "", nil)
				return gitFailureResult(op, gf), false
			}
			if errors.Is(err, errGitSyncNoSplice) {
				d.recordGitSync(ctx, key, mscope, b, false, syncStateError, "", "")
				d.auditGitSync(ctx, key, ds, b, direction, syncStateError, "", "", nil)
				return errBusiness(op+": "+err.Error(), "Sync one way (direction pull or push) to bring the two sides together, then sync both again."), false
			}
			return fail(err)
		}
		if retry && !last {
			return tools.Result{}, true
		}
	default:
		var ok bool
		rep, ok = d.pushGitDoc(w, head)
		rep.DryRun = dryRun
		if ok {
			text, changed, written, dropped := pushText(w)
			rep.Outgoing = written
			if w.hasBase && w.exists {
				rep.MassChange = newGitMassChange(d.Cfg, written+dropped, max(len(w.base), 1))
			}
			switch {
			case rep.MassChange != nil && rep.MassChange.Over && !allowMass:
				if !dryRun {
					return massChangeRefusal(op, rep.MassChange), false
				}
				rep.State = w.b.State
			case dryRun:
				rep.State = w.b.State
			case !changed:
				// The file already holds the document: nothing to push.
				if err := d.finishGitPush(ctx, key, w); err != nil {
					return errFrom(op+": "+err.Error(), err), false
				}
				rep.State = syncStateInSync
			default:
				commit, f, err := s.publish(map[string]string{ref.Path: text}, map[string]string{ref.Path: w.blob}, gitCommitMessage(ref.Path, key.Scope+"/"+b.DocumentID, b.Subject))
				switch {
				case errors.Is(err, errGitSyncRemoteMoved):
					rep.State = syncStateRemoteAhead
					rep.Error = err.Error()
				case err != nil:
					return fail(err)
				case f != nil:
					d.recordGitSync(ctx, key, mscope, b, false, gitFailState(f), "", "")
					d.auditGitSync(ctx, key, ds, b, direction, gitFailState(f), "", "", nil)
					return gitFailureResult(op, f), false
				default:
					if err := d.finishGitPush(ctx, key, w); err != nil {
						return errFrom(op+": "+err.Error(), err), false
					}
					rep.Written, rep.Commit, rep.State = commit != "", commit, syncStateInSync
					if commit != "" {
						rep.RemoteRevision = gitRemoteRevision(commit, gitBlobID([]byte(text)))
					}
				}
			}
		} else if dryRun {
			rep.State = w.b.State
		} else {
			d.recordPushBlockers(ctx, key, w)
		}
	}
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
		if rep.State == syncStateRemoteGone {
			rep.SourceMarked = d.markRemoteGone(ctx, key, mscope, b.DocumentID)
		}
		d.recordGitSync(ctx, key, mscope, b, true, rep.State, rep.RemoteRevision, sha256Hex(w.local.text))
		d.auditGitSync(ctx, key, ds, b, direction, rep.State, rep.RemoteRevision, sha256Hex(w.local.text), map[string]int{
			"updated": rep.Updated, "created": rep.Created, "moved": rep.Moved, "outgoing": rep.Outgoing,
			"conflicts": len(rep.Conflicts), "unchanged": rep.Unchanged,
		})
	}
	res, _ := okJSON(rep)
	return res, false
}

// massChangeRefusal is the answer of a sync the mass-change guard stopped.
func massChangeRefusal(op string, m *gitMassChange) tools.Result {
	return errBusiness(fmt.Sprintf("%s: mass_change: this sync would change %d of %d parts (the limit is %d), so nothing was written", op, m.Changes, m.Parts, m.Limit),
		"Look at what it would do with op=diff_remote; if it is meant, sync again with allow_mass_change: true.")
}

// bothGitDoc is a sync in both directions of one document: the pull half
// writes the local side, then the file is spliced and pushed in one commit.
// retry asks for a fresh attempt: the file changed between the read and the
// push.
func (d *Document) bothGitDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, s *gitSyncSession, w *gitDocWork, head string, dryRun, allowMass bool) (gitDocReport, *gitMergeResult, bool, error) {
	rep := gitDocReport{DocumentID: w.b.DocumentID, RemoteRef: w.ref.String(), Direction: syncDirectionBoth, DryRun: dryRun, Conflicts: []gitPartNote{}}
	rep.RemoteRevision = gitRemoteRevision(head, w.blob)
	msg := gitCommitMessage(w.ref.Path, key.Scope+"/"+w.b.DocumentID, w.b.Subject)
	if !w.exists {
		if w.hasBase {
			rep.State = syncStateRemoteGone
			return rep, nil, false, nil
		}
		// No file yet: the document is written as it.
		rep.Outgoing = len(w.local.parts) + 1
		if dryRun {
			rep.State = w.b.State
			return rep, nil, false, nil
		}
		rep, retry, err := d.publishBoth(ctx, key, s, w, rep, w.local.text, nil, nil, msg)
		return rep, nil, retry, err
	}
	res, err := d.mergeGitDoc(ctx, key, mscope, w, w.b.ConflictRule, true, dryRun, allowMass, &rep)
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
	out, err := spliceGitFile(gitSpliceIn{local: after, remoteText: w.remote, remoteParts: w.remoteOff, remoteHead: w.remoteHead,
		localToRemote: localToRemote, keepRemote: res.plan.keepRemote, skipLocal: skip, keepUnmatched: true,
		headRemote: res.headTake == syncConflictHold})
	if err != nil {
		return rep, res, false, err
	}
	rep.Outgoing = out.written
	if !out.changed {
		rep, err := d.finishBoth(ctx, key, w, res, rep, w.remote, out.partLocal)
		return rep, res, false, err
	}
	rep, retry, err := d.publishBoth(ctx, key, s, w, rep, out.text, res, out.partLocal, msg)
	return rep, res, retry, err
}

// publishBoth pushes text as the file and, when it lands, saves the base the
// two sides then agree on.
func (d *Document) publishBoth(ctx context.Context, key sqlmem.ScopeKey, s *gitSyncSession, w *gitDocWork, rep gitDocReport, text string,
	res *gitMergeResult, partLocal []string, msg string) (gitDocReport, bool, error) {
	commit, f, err := s.publish(map[string]string{w.ref.Path: text}, map[string]string{w.ref.Path: w.blob}, msg)
	switch {
	case errors.Is(err, errGitSyncRemoteMoved):
		rep.State, rep.Error = syncStateRemoteAhead, err.Error()
		return rep, true, nil
	case err != nil:
		return rep, false, err
	case f != nil:
		return rep, false, f
	}
	rep.Written, rep.Commit = rep.Written || commit != "", commit
	if commit != "" {
		rep.RemoteRevision = gitRemoteRevision(commit, gitBlobID([]byte(text)))
	}
	if res == nil {
		// A new file: the document as it is.
		if err := d.finishGitPush(ctx, key, w); err != nil {
			return rep, false, err
		}
		rep.State = syncStateInSync
		return rep, false, nil
	}
	rep, err = d.finishBoth(ctx, key, w, res, rep, text, partLocal)
	return rep, false, err
}

// finishBoth saves the base after a sync in both directions, against the file
// as it now is (text, whose parts partLocal names), and sets the state.
func (d *Document) finishBoth(ctx context.Context, key sqlmem.ScopeKey, w *gitDocWork, res *gitMergeResult, rep gitDocReport, text string, partLocal []string) (gitDocReport, error) {
	after := res.after
	outParts := d.gitRemoteParts(ctx, key, after.rootID, text)
	outHead := gitRemoteHead(text)
	outLocal := map[int]string{}
	for i, id := range partLocal {
		if i < len(outParts) && id != "" {
			outLocal[i] = id
		}
	}
	nb := keepRemovedBase(gitAgreedBase(after, outParts, outLocal, w.base), w.base, after, res.remoteHas)
	if err := d.saveSyncBase(ctx, key, w.b.DocumentID, nb); err != nil {
		return rep, err
	}
	agreeHead := sameHead(after.headTitle, after.headBody, outHead.title, outHead.body)
	if agreeHead {
		if err := d.saveSyncHead(ctx, key, w.b.DocumentID, after.rootID, outHead); err != nil {
			return rep, err
		}
	}
	held := len(res.plan.keepRemote) > 0 || len(res.plan.notes) > 0 || res.headTake == syncConflictHold
	switch {
	case held:
		rep.State = syncStateConflicts
	case agreeHead && gitSidesAgree(after, outParts, outLocal):
		rep.State = syncStateInSync
	default:
		// The sides still differ by a part one of them removed (Q6).
		rep.State = syncStateDiverged
	}
	return rep, nil
}

// recordPushBlockers files the conflicts a refused push found, so they can be
// listed and resolved (the push itself writes nothing).
func (d *Document) recordPushBlockers(ctx context.Context, key sqlmem.ScopeKey, w *gitDocWork) {
	m := matchGitSides(w.base, w.local.parts, w.remoteOff)
	var cs []gitMergeConflict
	for _, b := range m.base {
		li, hasL := m.local[b.id]
		ri, hasR := m.remote[b.id]
		if !hasL || !hasR || m.localAct[b.id] == actUnchanged || m.remoteAct[b.id] == actUnchanged || sameGitPart(m.localParts[li], m.remParts[ri]) {
			continue
		}
		cs = append(cs, gitMergeConflict{anchor: b.anchor, chunkID: m.localParts[li].c.oldID, baseBody: b.body,
			local: m.localParts[li], remote: m.remParts[ri], kept: conflictKeptNeither})
	}
	if len(cs) == 0 {
		return
	}
	if _, err := d.recordGitConflicts(ctx, key, w.b, &gitMergeResult{plan: gitMergePlan{conflicts: cs}}); err != nil {
		slog.WarnContext(ctx, "document sync: a push's conflicts could not be recorded", "document_id", w.b.DocumentID)
	}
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
