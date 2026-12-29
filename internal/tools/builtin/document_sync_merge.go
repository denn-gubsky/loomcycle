package builtin

// document_sync_merge.go — RFC IC P3: a git sync in both directions, and the
// three-way merge a pull shares with it.
//
// Each side's parts are matched against the base (the parts as they were when
// the two last agreed), so each part is unchanged, changed or gone on each side
// since then:
//
//   - changed on one side only: written to the other;
//   - changed on both to the same text: nothing to do;
//   - changed on both differently: a conflict, settled by the binding's rule
//     (RFC IC 3.4, ruling Q2): local (the default) keeps this document's part
//     and writes it out, remote takes the file's, hold writes neither side for
//     that part. Each conflict is kept as a record (document_sync_conflicts.go)
//     until a person resolves it;
//   - added on one side: created on the other;
//   - removed on one side: nothing is deleted (ruling Q6); the part is
//     reported, and the base keeps it, so the next sync reports it again
//     rather than bringing it back.
//
// The document's title and the text before its first section (its "head")
// merge the same way, as one unit. A part the file moved under another parent,
// or a reordering of siblings there, is carried into the document when this
// side did not move them; the file then follows the document's order, so a
// move made here goes out.
//
// A sync in both directions writes the local side first (the pull half), then
// splices the file (document_sync_splice.go) and pushes it in one commit. If
// the push is refused because the file changed meanwhile, the sync starts
// again from a fresh read, a bounded number of times.
//
// The mass-change guard: a sync that has a base and would change more than a
// set share of a document's parts writes nothing and says so, unless the call
// passes allow_mass_change. A first sync (no base) is not guarded: it takes
// the side being read by design.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Conflict record outcomes: which version both sides hold after the sync.
const (
	conflictKeptLocal   = "local"
	conflictKeptRemote  = "remote"
	conflictKeptNeither = "neither"
)

// gitMergeConflict is one part changed on both sides differently.
type gitMergeConflict struct {
	anchor, chunkID string
	baseBody        string
	local, remote   incomingPart
	kept            string
}

func (c gitMergeConflict) note() gitPartNote {
	return gitPartNote{Anchor: c.anchor, Title: c.local.c.title, Reason: "changed on both sides; kept: " + c.kept}
}

// gitMergePlan is what a pull, or the pull half of a sync in both directions,
// writes here, and what it reports.
type gitMergePlan struct {
	updates   [][2]int // {local part, remote part}: take the remote's text
	creates   []int    // remote parts, in document order
	paired    map[int]string
	conflicts []gitMergeConflict
	// notes: conflicts the base cannot record (a part removed on one side and
	// changed on the other), reported like P2 did.
	notes      []gitPartNote
	keepRemote map[string]bool // local chunk ids whose remote version the file keeps
	removedRm  []gitPartNote
	removedLc  []gitPartNote
	// removedRmIDs: local parts the remote removed, which the file does not get
	// back (both, Q6).
	removedRmIDs []string
	unchanged    int
	// outgoing counts the parts the file will take from this side (both only).
	outgoing int
}

// planGitMerge decides, per base part, what a sync writes. writeRemote is a
// sync in both directions; without it the plan is a pull's.
func planGitMerge(m gitSidesMatch, rule string, writeRemote bool) gitMergePlan {
	p := gitMergePlan{paired: map[int]string{}, keepRemote: map[string]bool{}}
	for _, b := range m.base {
		li, hasL := m.local[b.id]
		ri, hasR := m.remote[b.id]
		switch {
		case !hasR && hasL:
			reason := "removed on the remote"
			if writeRemote {
				reason += "; kept here and not written back"
			}
			p.removedRm = append(p.removedRm, noteHeld(b, reason))
			p.removedRmIDs = append(p.removedRmIDs, m.localParts[li].c.oldID)
			continue
		case !hasR:
			continue
		case !hasL:
			if m.remoteAct[b.id] != actUnchanged {
				p.notes = append(p.notes, notePart(m.remParts[ri], "changed on the remote, removed here"))
			} else {
				reason := "removed here"
				if writeRemote {
					reason += "; the file keeps it"
				}
				p.removedLc = append(p.removedLc, noteHeld(b, reason))
			}
			continue
		}
		lp, rp := m.localParts[li], m.remParts[ri]
		if sameGitPart(lp, rp) {
			p.unchanged++
			continue
		}
		lc, rc := m.localAct[b.id] != actUnchanged, m.remoteAct[b.id] != actUnchanged
		switch {
		case !rc && !writeRemote:
			// A pull leaves a part the remote did not change as it is here.
			p.unchanged++
		case lc && !rc:
			p.outgoing++
		case rc && !lc:
			p.updates = append(p.updates, [2]int{li, ri})
		default:
			// Changed on both sides, or (under an anchor grammar that ignores
			// titles) on neither that the match can tell: the rule decides.
			c := gitMergeConflict{anchor: b.anchor, chunkID: lp.c.oldID, baseBody: b.body, local: lp, remote: rp}
			switch rule {
			case syncConflictRemote:
				p.updates = append(p.updates, [2]int{li, ri})
				c.kept = conflictKeptRemote
			case syncConflictHold:
				p.keepRemote[lp.c.oldID] = true
				c.kept = conflictKeptNeither
			default:
				c.kept = conflictKeptNeither
				if writeRemote {
					p.outgoing++
					c.kept = conflictKeptLocal
				}
			}
			p.conflicts = append(p.conflicts, c)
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
	if writeRemote {
		for _, li := range m.localNew {
			if !takenLocal[li] {
				p.outgoing++
			}
		}
	}
	return p
}

// gitHeadMerge decides the document's title and opening text: "" when the two
// agree, else which side's they both take ("local", "remote"), or "hold".
// hasBase is whether the base records the head; firstSync whether it records
// nothing at all (the side being read then wins).
func gitHeadMerge(local, remote, base mdChunk, hasBase, firstSync bool, rule string, writeRemote bool) (take string, conflict bool) {
	if sameHead(local.title, local.body, remote.title, remote.body) {
		return "", false
	}
	if firstSync {
		return conflictKeptRemote, false
	}
	lc := !hasBase || !sameHead(local.title, local.body, base.title, base.body)
	rc := !hasBase || !sameHead(remote.title, remote.body, base.title, base.body)
	switch {
	case lc && !rc:
		if writeRemote {
			return conflictKeptLocal, false
		}
		return "", false
	case rc && !lc:
		return conflictKeptRemote, false
	}
	switch rule {
	case syncConflictRemote:
		return conflictKeptRemote, true
	case syncConflictHold:
		return syncConflictHold, true
	}
	if writeRemote {
		return conflictKeptLocal, true
	}
	return "", true
}

// massChangeLimit is the most parts a sync with a base may change before the
// guard stops it: a share of the base's parts (storage.sync_max_change_percent,
// default 30%), and never fewer than three.
func massChangeLimit(cfg *config.Config, parts int) int {
	pct := config.DefaultSyncMaxChangePercent
	if cfg != nil {
		pct = cfg.Storage.SyncMaxChangePercent()
	}
	limit := int(math.Ceil(float64(parts) * float64(pct) / 100))
	return max(limit, 3)
}

// gitMassChange is the guard's reading of one sync.
type gitMassChange struct {
	Changes int  `json:"changes"`
	Parts   int  `json:"parts"`
	Limit   int  `json:"limit"`
	Over    bool `json:"over"`
}

func newGitMassChange(cfg *config.Config, changes, parts int) *gitMassChange {
	limit := massChangeLimit(cfg, parts)
	return &gitMassChange{Changes: changes, Parts: parts, Limit: limit, Over: changes > limit}
}

// gitFirstBothBase is the base of a first sync in both directions: the local
// parts the file holds too (by reimport's matcher), so each of those takes the
// file's text as a first pull does, while a part only this side holds is new
// here (and goes out) and a part only the file holds is new there (and comes
// in).
func gitFirstBothBase(local gitLocalDoc, remote []incomingPart) []editionPart {
	held := local.asHeld()
	_, matched := matchEdition(remote, held)
	var out []editionPart
	for _, h := range held {
		if matched[h.id] {
			out = append(out, h)
		}
	}
	return out
}

// gitMove is a part the file moved under another parent, carried here.
type gitMove struct {
	id, parent string
}

// planGitMoves finds the parts the file put under another parent since the
// base while this side left them where the base had them. remoteLocal names
// each remote part's local chunk; local is the document now.
func planGitMoves(local gitLocalDoc, base []editionPart, m gitSidesMatch, remoteLocal map[int]string) []gitMove {
	baseByAnchor := map[string]editionPart{}
	for _, b := range base {
		baseByAnchor[b.anchor] = b
	}
	parentOf := map[string]string{}
	for i, p := range local.parts {
		parentOf[p.c.oldID] = local.parentID[i]
	}
	remoteByAnchor := map[string]int{}
	for i, p := range m.remParts {
		remoteByAnchor[p.anchor] = i
	}
	var out []gitMove
	for _, b := range base {
		ri, hasR := m.remote[b.id]
		lp, hasL := parentOf[b.id]
		if !hasR || !hasL {
			continue
		}
		baseParent := local.rootID
		if b.parentID != "" {
			bp, ok := baseByAnchor[b.parentID]
			if !ok {
				continue
			}
			baseParent = bp.id
		}
		remoteParent := local.rootID
		if pa := m.remParts[ri].parentAn; pa != "" {
			pi, ok := remoteByAnchor[pa]
			if !ok || remoteLocal[pi] == "" {
				continue
			}
			remoteParent = remoteLocal[pi]
		}
		if remoteParent != baseParent && lp == baseParent && remoteParent != b.id {
			out = append(out, gitMove{id: b.id, parent: remoteParent})
		}
	}
	return out
}

// applyGitOrder puts the children of each local parent in the file's order
// where the file reordered them since the base and this side did not, and
// places each part moved in this sync after its remote sibling. It answers how
// many parts it moved.
func (d *Document) applyGitOrder(ctx context.Context, key sqlmem.ScopeKey, local gitLocalDoc, base []editionPart, remote []incomingPart,
	remoteLocal map[int]string, movedIn map[string]bool) (int, error) {
	remoteIdx := map[string]int{}
	for ri, id := range remoteLocal {
		if id != "" {
			remoteIdx[id] = ri
		}
	}
	baseIdx := map[string]int{}
	for i, b := range base {
		baseIdx[b.id] = i
	}
	children := map[string][]string{}
	var parents []string
	for i, p := range local.parts {
		par := local.parentID[i]
		if _, ok := children[par]; !ok {
			parents = append(parents, par)
		}
		children[par] = append(children[par], p.c.oldID)
	}
	moved := 0
	for _, par := range parents {
		kids := children[par]
		var common []string
		anyMovedIn := false
		for _, id := range kids {
			if _, ok := remoteIdx[id]; ok {
				common = append(common, id)
				anyMovedIn = anyMovedIn || movedIn[id]
			}
		}
		if len(common) < 2 {
			continue
		}
		byRemote := append([]string(nil), common...)
		sort.SliceStable(byRemote, func(i, j int) bool { return remoteIdx[byRemote[i]] < remoteIdx[byRemote[j]] })
		if !anyMovedIn {
			var inBase []string
			for _, id := range common {
				if _, ok := baseIdx[id]; ok {
					inBase = append(inBase, id)
				}
			}
			byBase := append([]string(nil), inBase...)
			sort.SliceStable(byBase, func(i, j int) bool { return baseIdx[byBase[i]] < baseIdx[byBase[j]] })
			remoteOfBase := make([]string, 0, len(inBase))
			for _, id := range byRemote {
				if _, ok := baseIdx[id]; ok {
					remoteOfBase = append(remoteOfBase, id)
				}
			}
			// This side reordered them, or the file did not: leave the order.
			if !slicesEqual(inBase, byBase) || slicesEqual(remoteOfBase, byBase) {
				continue
			}
		}
		order := make([]string, 0, len(kids))
		next := 0
		for _, id := range kids {
			if _, ok := remoteIdx[id]; ok {
				order = append(order, byRemote[next])
				next++
			} else {
				order = append(order, id)
			}
		}
		if slicesEqual(order, kids) {
			continue
		}
		for pos, id := range order {
			p := pos
			res, err := d.moveChunk(ctx, key, docInput{ID: id, NewParentID: par, Position: &p})
			if err != nil {
				return moved, err
			}
			if res.IsError {
				return moved, fmt.Errorf("place part %s: %s", id, res.Text)
			}
		}
		moved += len(order)
	}
	return moved, nil
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// gitMergeResult is the pull half's outcome, which the push half and the base
// it saves build on.
type gitMergeResult struct {
	after       gitLocalDoc
	remoteLocal map[int]string
	// remoteHas: the base parts the file held as read, by base id.
	remoteHas map[string]bool
	plan      gitMergePlan
	headTake  string
	headClash bool
	// The head on each side as read, and in the base: a head conflict's record.
	headLocal, headRemote, headBase mdChunk
	moved                           int
	mass                            *gitMassChange
}

// mergeGitDoc runs a pull (writeRemote false) or the pull half of a sync in
// both directions on one document: it plans, guards, and (unless dryRun) writes
// the local side. The report is filled in; w.local is the document after.
func (d *Document) mergeGitDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, w *gitDocWork, rule string,
	writeRemote, dryRun, allowMass bool, rep *gitDocReport) (*gitMergeResult, error) {
	firstSync := !w.hasBase
	base := w.base
	if firstSync {
		if writeRemote {
			base = gitFirstBothBase(w.local, w.remoteOff)
		} else {
			base = w.local.asHeld()
		}
	}
	m := matchGitSides(base, w.local.parts, w.remoteOff)
	plan := planGitMerge(m, rule, writeRemote)
	headBase, hasHeadBase := w.headBase, w.hasHeadBase
	headTake, headClash := gitHeadMerge(mdChunk{title: w.local.headTitle, body: w.local.headBody}, w.remoteHead, headBase, hasHeadBase, firstSync && !hasHeadBase, rule, writeRemote)

	rep.Unchanged = plan.unchanged
	rep.RemovedRemote, rep.RemovedLocal = plan.removedRm, plan.removedLc
	rep.Updated, rep.Created = len(plan.updates), len(plan.creates)
	for _, c := range plan.conflicts {
		rep.Conflicts = append(rep.Conflicts, c.note())
	}
	rep.Conflicts = append(rep.Conflicts, plan.notes...)
	if headClash {
		rep.Conflicts = append(rep.Conflicts, gitPartNote{Anchor: "", Title: w.local.headTitle, Reason: "the title or opening text changed on both sides; kept: " + headKept(headTake)})
	}
	if headTake == conflictKeptRemote {
		rep.TitleUpdated = true
	}
	// A record shows, and a person may copy back, an embed as it is written here.
	for i := range plan.conflicts {
		c := &plan.conflicts[i]
		c.baseBody, c.local.c.body, c.remote.c.body = w.taken(c.chunkID, c.baseBody), w.taken(c.chunkID, c.local.c.body), w.taken(c.chunkID, c.remote.c.body)
	}
	res := &gitMergeResult{after: w.local, plan: plan, headTake: headTake, headClash: headClash,
		headLocal:  mdChunk{title: w.local.headTitle, body: w.taken(w.local.rootID, w.local.headBody)},
		headRemote: mdChunk{title: w.remoteHead.title, body: w.taken(w.local.rootID, w.remoteHead.body)},
		headBase:   mdChunk{title: headBase.title, body: w.taken(w.local.rootID, headBase.body)}}

	// The guard: a sync with a base that would change too much of the document.
	remoteLocal := map[int]string{}
	for id, ri := range m.remote {
		if _, here := w.local.revision[id]; here {
			remoteLocal[ri] = id
		}
	}
	for ri, id := range plan.paired {
		remoteLocal[ri] = id
	}
	res.remoteLocal = remoteLocal
	res.remoteHas = map[string]bool{}
	for id := range m.remote {
		res.remoteHas[id] = true
	}
	moves := planGitMoves(w.local, base, m, remoteLocal)
	rep.Moved = len(moves)
	if !firstSync {
		changes := len(plan.updates) + len(plan.creates) + len(moves) + plan.outgoing
		if headTake != "" && headTake != syncConflictHold {
			changes++
		}
		res.mass = newGitMassChange(d.Cfg, changes, max(len(base), 1))
		rep.MassChange = res.mass
		if res.mass.Over && !allowMass {
			return res, nil
		}
	}
	if dryRun {
		return res, nil
	}

	for _, u := range plan.updates {
		lp, rp := w.local.parts[u[0]], w.remoteOff[u[1]]
		if err := d.writeGitPart(ctx, key, mscope, lp.c.oldID, w.local.revision[lp.c.oldID], rp.c.title, w.taken(lp.c.oldID, rp.c.body)); err != nil {
			return res, fmt.Errorf("update part %q: %w", lp.anchor, err)
		}
		rep.Written = true
		// An image put in git over its link is pulled as the chunk's asset
		// (RFC IC Amendment 1). One the asset store refuses is reported, and
		// the stored image stays.
		if w.b.omitImages() && rp.c.assetData != "" {
			why, err := d.pullGitImage(ctx, key, mscope, lp.c.oldID, rp)
			if err != nil {
				return res, fmt.Errorf("update part %q: image: %w", lp.anchor, err)
			}
			if why != "" {
				rep.Conflicts = append(rep.Conflicts, notePart(rp, "the image in the file was not taken: "+why))
			}
		}
	}
	if headTake == conflictKeptRemote {
		if err := d.writeGitPart(ctx, key, mscope, w.local.rootID, w.local.revision[w.local.rootID], w.remoteHead.title, w.taken(w.local.rootID, w.remoteHead.body)); err != nil {
			return res, fmt.Errorf("update the title: %w", err)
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
		cres, err := d.createChunk(ctx, key, mscope, in)
		if err != nil {
			return res, err
		}
		if cres.IsError {
			return res, fmt.Errorf("create part %q: %s", rp.anchor, cres.Text)
		}
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(cres.Text), &out)
		remoteLocal[ri] = out.ID
		rep.Written = true
	}
	// Moves the file made: under the new parent first, then each parent's
	// children in the file's order where only the file reordered them.
	movedIn := map[string]bool{}
	for _, mv := range moves {
		pos := 0
		r, err := d.moveChunk(ctx, key, docInput{ID: mv.id, NewParentID: mv.parent, Position: &pos})
		if err != nil {
			return res, err
		}
		if r.IsError {
			rep.Conflicts = append(rep.Conflicts, gitPartNote{Anchor: mv.id, Reason: "moved on the remote, not carried here: " + r.Text})
			continue
		}
		movedIn[mv.id] = true
		rep.Written = true
	}
	after := w.local
	if rep.Written {
		var err error
		if after, err = d.snapshotFor(ctx, key, mscope, w); err != nil {
			return res, err
		}
	}
	n, err := d.applyGitOrder(ctx, key, after, base, w.remoteOff, remoteLocal, movedIn)
	if err != nil {
		return res, err
	}
	if n > 0 {
		rep.Written = true
		if after, err = d.snapshotFor(ctx, key, mscope, w); err != nil {
			return res, err
		}
	}
	res.after, res.remoteLocal = after, remoteLocal
	// The base as the two sides now agree, keeping what one side removed (Q6)
	// so the next sync reports it again instead of bringing it back.
	nb := gitAgreedBase(after, w.remoteOff, remoteLocal, w.base)
	if err := d.saveSyncBase(ctx, key, w.b.DocumentID, keepRemovedBase(nb, w.base, after, res.remoteHas)); err != nil {
		return res, err
	}
	head := mdChunk{title: after.headTitle, body: after.headBody}
	if sameHead(head.title, head.body, w.remoteHead.title, w.remoteHead.body) {
		if err := d.saveSyncHead(ctx, key, w.b.DocumentID, after.rootID, head); err != nil {
			return res, err
		}
	}
	w.local = after
	return res, nil
}

// headKept is a head conflict's outcome as a report names it.
func headKept(take string) string {
	switch take {
	case conflictKeptLocal, conflictKeptRemote:
		return take
	}
	return conflictKeptNeither
}

// keepRemovedBase adds to a new base the old base's parts this document no
// longer holds and the file still does (remoteHas, by base id), with their old
// text, so a removal made here keeps being reported and is never undone by the
// next sync (Q6). A part both sides removed leaves the base.
func keepRemovedBase(next, old []editionPart, after gitLocalDoc, remoteHas map[string]bool) []editionPart {
	have := map[string]bool{}
	for _, p := range next {
		have[p.id] = true
	}
	for _, p := range after.parts {
		have[p.c.oldID] = true
	}
	for _, h := range old {
		if !have[h.id] && remoteHas[h.id] {
			next = append(next, h)
			have[h.id] = true
		}
	}
	return next
}

// writeGitPart sets a part's (or the root's) title and text, through
// update_chunk so history keeps what it replaced.
func (d *Document) writeGitPart(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, id string, rev int, title, body string) error {
	// A part that is this chunk's image link writes only its caption: the
	// chunk keeps its asset (RFC IC Amendment 1).
	body = unwrapGitImagePlaceholder(body, id)
	raw, _ := json.Marshal(map[string]any{"id": id, "revision": rev, "title": title, "body": body})
	res, err := d.updateChunk(ctx, key, mscope, docInput{ID: id, Revision: &rev, Title: title, Body: body}, raw)
	if err != nil {
		return err
	}
	if res.IsError {
		return fmt.Errorf("%s", strings.TrimSpace(res.Text))
	}
	return nil
}
