package builtin

// document_sync_git_folder_both.go — RFC IC P3 for a folder binding: the
// mass-change guard over the folder's documents, a folder synced in both
// directions (one commit for every file it writes), and what each document's
// sync leaves (its conflict records, a gone file's mark).

import (
	"context"
	"errors"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// folderMassChange reads, without writing, how many of the folder's documents
// that have a base a sync in direction would change, against the folder
// guard's limit. nil when no member has a base yet (a first sync is not
// guarded).
func (d *Document) folderMassChange(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, works []*gitDocWork, direction, head string) *gitMassChange {
	based, changing := 0, 0
	for _, w := range works {
		if !w.hasBase || !w.exists {
			continue
		}
		based++
		var dr gitDocReport
		switch direction {
		case syncDirectionPush:
			if _, ok := d.pushGitDoc(w, head); ok {
				if _, changed, _, _ := pushText(w); changed {
					changing++
				}
			}
			continue
		default:
			res, err := d.mergeGitDoc(ctx, key, mscope, w, w.b.ConflictRule, direction == syncDirectionBoth, true, true, &dr)
			if err != nil || res == nil {
				continue
			}
			if dr.Updated+dr.Created+dr.Moved > 0 || dr.TitleUpdated || (direction == syncDirectionBoth && (res.plan.outgoing > 0 || res.headTake == conflictKeptLocal)) {
				changing++
			}
		}
	}
	if based == 0 {
		return nil
	}
	return newGitMassChange(d.Cfg, changing, based)
}

// finishFolderDoc records what one document's sync in a folder left: its
// conflict records, a gone file's mark, and the binding's outcome. A document
// the guard stopped records nothing.
func (d *Document) finishFolderDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, w *gitDocWork, dr *gitDocReport, merged *gitMergeResult, allowMass bool) error {
	if merged.massRefused(allowMass) {
		dr.Error = massChangeRefusal("sync", merged.mass).Text
		return nil
	}
	if merged != nil {
		ids, err := d.recordGitConflicts(ctx, key, w.b, merged)
		if err != nil {
			return err
		}
		dr.ConflictIDs = ids
	}
	if dr.State == syncStateRemoteGone {
		dr.SourceMarked = d.markRemoteGone(ctx, key, mscope, w.b.DocumentID)
	}
	d.recordGitSync(ctx, key, mscope, w.b, dr.Error == "", dr.State, dr.RemoteRevision, sha256Hex(w.local.text))
	return nil
}

// folderBothDoc is one document's pending push in a folder synced both ways.
type folderBothDoc struct {
	w         *gitDocWork
	res       *gitMergeResult
	text      string
	partLocal []string
	report    int // its index in the folder report
}

// bothGitFolder syncs every member both ways: each document's pull half is
// written, each file spliced, and every changed file goes out in one commit;
// then the folder's new files become documents, as a pull makes them.
func (d *Document) bothGitFolder(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, s *gitSyncSession, f syncFolder, ds config.DocumentSource,
	ref gitSyncRef, subj *docACL, works []*gitDocWork, claimed map[string]bool, head string, dryRun, allowMass bool, rep *gitFolderReport, skip func(kind, name, why string)) error {
	var pending []folderBothDoc
	merged := map[*gitDocWork]*gitMergeResult{}
	files, expect := map[string]string{}, map[string]string{}
	for _, w := range works {
		unlock, err := d.editions.lock(ctx, key, "document", w.b.DocumentID)
		if err != nil {
			return err
		}
		dr := gitDocReport{DocumentID: w.b.DocumentID, RemoteRef: w.ref.String(), Direction: syncDirectionBoth, DryRun: dryRun, Conflicts: []gitPartNote{}}
		p, res, perr := d.prepareBothFolderDoc(ctx, key, mscope, w, head, dryRun, allowMass, &dr)
		merged[w] = res
		unlock()
		if perr != nil {
			if !errors.Is(perr, errGitSyncNoSplice) {
				return perr
			}
			dr.State, dr.Error = syncStateError, perr.Error()
		}
		if p != nil {
			p.report = len(rep.Documents)
			pending = append(pending, *p)
			files[w.ref.Path], expect[w.ref.Path] = p.text, w.blob
		}
		rep.Documents = append(rep.Documents, dr)
	}
	if !dryRun && len(files) > 0 {
		commit, fail, err := s.publish(files, expect, gitCommitMessage(f.Path, key.Scope+":"+f.Path, f.Subject))
		for _, p := range pending {
			dr := &rep.Documents[p.report]
			switch {
			case err != nil:
				dr.State, dr.Error = syncStateRemoteAhead, err.Error()
			case fail != nil:
				dr.State, dr.Error = gitFailState(fail), fail.Error()
			default:
				dr.Written, dr.Commit = dr.Written || commit != "", commit
				if commit != "" {
					dr.RemoteRevision = gitRemoteRevision(commit, gitBlobID([]byte(p.text)))
				}
				if p.res == nil {
					if ferr := d.finishGitPush(ctx, key, p.w); ferr != nil {
						return ferr
					}
					dr.State = syncStateInSync
				} else if done, ferr := d.finishBoth(ctx, key, p.w, p.res, *dr, p.text, p.partLocal); ferr != nil {
					return ferr
				} else {
					*dr = done
				}
			}
		}
		if err == nil && fail == nil {
			rep.Commit = commit
		}
	}
	if !dryRun {
		for i, w := range works {
			dr := &rep.Documents[i]
			if dr.MassChange != nil && dr.MassChange.Over && !allowMass {
				dr.Error = massChangeRefusal("sync", dr.MassChange).Text
				continue
			}
			if m := merged[w]; m != nil {
				ids, err := d.recordGitConflicts(ctx, key, w.b, m)
				if err != nil {
					return err
				}
				dr.ConflictIDs = ids
			}
			if dr.State == syncStateRemoteGone {
				dr.SourceMarked = d.markRemoteGone(ctx, key, mscope, w.b.DocumentID)
			}
			d.recordGitSync(ctx, key, mscope, w.b, dr.Error == "", dr.State, dr.RemoteRevision, sha256Hex(w.local.text))
		}
	}
	return d.createFolderFiles(ctx, key, mscope, s, f, ds, ref, subj, len(works), claimed, head, dryRun, rep, skip)
}

// prepareBothFolderDoc runs one document's pull half and splices its file. It
// answers the file to push (nil when there is nothing to push), having set
// the report's state for a document that pushes nothing.
func (d *Document) prepareBothFolderDoc(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, w *gitDocWork, head string, dryRun, allowMass bool, dr *gitDocReport) (*folderBothDoc, *gitMergeResult, error) {
	dr.RemoteRevision = gitRemoteRevision(head, w.blob)
	if !w.exists {
		if w.hasBase {
			dr.State = syncStateRemoteGone
			return nil, nil, nil
		}
		dr.Outgoing = len(w.local.parts) + 1
		dr.State = w.b.State
		if dryRun {
			return nil, nil, nil
		}
		return &folderBothDoc{w: w, text: w.local.text}, nil, nil
	}
	res, err := d.mergeGitDoc(ctx, key, mscope, w, w.b.ConflictRule, true, dryRun, allowMass, dr)
	if err != nil {
		return nil, res, err
	}
	if dryRun || res.massRefused(allowMass) {
		dr.Outgoing = res.plan.outgoing
		dr.State = w.b.State
		return nil, res, nil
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
		return nil, res, err
	}
	dr.Outgoing = out.written
	if !out.changed {
		done, err := d.finishBoth(ctx, key, w, res, *dr, w.remote, out.partLocal)
		if err != nil {
			return nil, res, err
		}
		*dr = done
		return nil, res, nil
	}
	return &folderBothDoc{w: w, res: res, text: out.text, partLocal: out.partLocal}, res, nil
}
