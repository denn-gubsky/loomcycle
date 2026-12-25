package builtin

// document_sync_git_folder.go — RFC IC P2, ruling Q7: a folder of documents kept
// in step with a directory of a git repository.
//
// A folder binding names a Path folder and a directory on one branch. Each
// document named under the folder is bound to the file its name gives
// (<dir>/<name below the folder>.md) by a binding of its own, made by the folder
// binding with the folder's identity, so a document that appears later is bound
// at the next sync. One sync of the folder is one clone: a pull reads every
// file, and makes a document (source_kind git) for each .md file under the
// directory that no document is named for; a push writes every document that
// may be pushed in one commit. A document bound elsewhere, a file whose name is
// not a Path name, and a document named at the folder itself are reported and
// left alone.
//
// Every document is asked separately: the folder's subject must hold sync and
// write on it (on a new document's name, write), so a folder binding never
// reaches past what its subject may do with each document.

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// gitSyncFolderMax bounds the documents and files one folder sync handles; the
// rest wait for the next sync and the answer says the listing was cut.
const gitSyncFolderMax = 200

// documentSyncFoldersDDL: one row per folder binding (RFC IC Q7). It names a
// Path folder, never a document, so deleting a document leaves it (that
// document's own binding goes with it).
const documentSyncFoldersDDL = `CREATE TABLE IF NOT EXISTS document_sync_folders (
		path TEXT PRIMARY KEY, source TEXT NOT NULL, remote_ref TEXT NOT NULL,
		kind TEXT NOT NULL, direction TEXT NOT NULL, conflict_rule TEXT NOT NULL,
		auto INTEGER NOT NULL, tenant_id TEXT NOT NULL, subject TEXT NOT NULL,
		subject_class TEXT, subject_token TEXT, agent TEXT,
		last_sync_at BIGINT, last_outcome TEXT,
		state TEXT NOT NULL, created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL)`

const syncFolderCols = `path, source, remote_ref, kind, direction, conflict_rule, auto, tenant_id, subject,
	COALESCE(subject_class, ''), COALESCE(subject_token, ''), COALESCE(agent, ''), last_sync_at,
	COALESCE(last_outcome, ''), state, created_at, updated_at`

// syncFolderColsImages is syncFolderCols with the images setting, for the reads
// that provision the scope first (see syncBindingColsImages).
const syncFolderColsImages = syncFolderCols + `, COALESCE(images, '')`

// syncFolder is a folder binding: the fields of a document's binding, keyed by
// the folder's path (Path), with no revision or hash of its own.
type syncFolder struct {
	syncBinding
	Path string
}

func scanSyncFolder(r []any) syncFolder {
	auto, _ := asInt64(r[6])
	f := syncFolder{Path: asStr(r[0]), syncBinding: syncBinding{
		Source: asStr(r[1]), RemoteRef: asStr(r[2]), Kind: asStr(r[3]), Direction: asStr(r[4]), ConflictRule: asStr(r[5]),
		Auto: auto != 0, TenantID: asStr(r[7]), Subject: asStr(r[8]), SubjectClass: asStr(r[9]), SubjectToken: asStr(r[10]),
		Agent: asStr(r[11]), LastOutcome: asStr(r[13]), State: asStr(r[14]),
	}}
	if at, ok := asInt64(r[12]); ok {
		f.LastSyncAt = &at
	}
	f.CreatedAt, _ = asInt64(r[15])
	f.UpdatedAt, _ = asInt64(r[16])
	if len(r) > 17 {
		f.Images = asStr(r[17])
	}
	return f
}

func (f syncFolder) view() map[string]any {
	m := f.syncBinding.view()
	delete(m, "document_id")
	delete(m, "legacy")
	m["under_path"] = f.Path
	m["folder"] = true
	return m
}

func (d *Document) folderRow(ctx context.Context, key sqlmem.ScopeKey, p string) (syncFolder, bool, error) {
	res, err := d.query(ctx, key, `SELECT `+syncFolderColsImages+` FROM document_sync_folders WHERE path = ?`, p)
	if err != nil || len(res.Rows) == 0 {
		return syncFolder{}, false, err
	}
	return scanSyncFolder(res.Rows[0]), true, nil
}

func (d *Document) folderRows(ctx context.Context, key sqlmem.ScopeKey) ([]syncFolder, error) {
	res, err := d.query(ctx, key, `SELECT `+syncFolderColsImages+` FROM document_sync_folders ORDER BY path`)
	if err != nil {
		return nil, err
	}
	out := make([]syncFolder, 0, len(res.Rows))
	for _, r := range res.Rows {
		out = append(out, scanSyncFolder(r))
	}
	return out, nil
}

func (d *Document) saveFolder(ctx context.Context, key sqlmem.ScopeKey, f syncFolder) error {
	auto := 0
	if f.Auto {
		auto = 1
	}
	var lastSync any
	if f.LastSyncAt != nil {
		lastSync = *f.LastSyncAt
	}
	return d.withSqlTxn(ctx, key, func(txnID string) error {
		if err := d.execTxn(ctx, txnID, `DELETE FROM document_sync_folders WHERE path = ?`, f.Path); err != nil {
			return err
		}
		return d.execTxn(ctx, txnID, `INSERT INTO document_sync_folders (path, source, remote_ref, kind, direction,
			conflict_rule, auto, tenant_id, subject, subject_class, subject_token, agent, last_sync_at, last_outcome,
			state, created_at, updated_at, images) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			f.Path, f.Source, f.RemoteRef, f.Kind, f.Direction, f.ConflictRule, auto, f.TenantID, f.Subject,
			nullIfEmpty(f.SubjectClass), nullIfEmpty(f.SubjectToken), nullIfEmpty(f.Agent), lastSync,
			nullIfEmpty(f.LastOutcome), f.State, f.CreatedAt, f.UpdatedAt, nullIfEmpty(f.Images))
	})
}

// folderTarget is the folder a call names by under_path with no document: the
// folder ops' target. ok=false when the call names a document.
func syncFolderTarget(in docInput) (string, bool, error) {
	if in.UnderPath == "" || in.ID != "" || in.DocumentID != "" || in.Path != "" {
		return "", false, nil
	}
	p, err := normalizePath(in.UnderPath)
	if err != nil {
		return "", true, err
	}
	if p == "/" {
		return "", true, fmt.Errorf("a folder binding names a folder below the top, not /")
	}
	return p, true, nil
}

// folderCallerCheck asks the caller's rules for verb (and write, for a write op)
// on the folder's path: an op that names no document is asked here, not by the
// tool's guard.
func (d *Document) folderCallerCheck(ctx context.Context, key sqlmem.ScopeKey, op, folder string, verbs ...string) *tools.Result {
	a := d.newDocACL(ctx, key)
	if a == nil {
		return nil
	}
	for _, v := range verbs {
		if r := a.path(ctx, op, v, folder); r != nil {
			return r
		}
	}
	return nil
}

// setRemoteFolder binds a folder to a repository directory (git sources only).
func (d *Document) setRemoteFolder(ctx context.Context, key sqlmem.ScopeKey, folder string, in docInput, ds config.DocumentSource, direction, rule, images string) (tools.Result, error) {
	if ds.Kind != config.DocumentSourceKindGit {
		return errValidation("set_remote: a folder (under_path) is bound to a git source only (RFC IC Q7)", "Bind each document with op=set_remote id=<document>, or name a git source."), nil
	}
	if r := d.folderCallerCheck(ctx, key, "set_remote", folder, "sync", "write"); r != nil {
		return *r, nil
	}
	if _, err := parseGitSyncRef(in.RemoteRef, ds.Config.BaseURL, true); err != nil {
		return errValidation("set_remote: "+err.Error(), "Pass remote_ref as <branch>:<directory>, e.g. main:docs."), nil
	}
	// Binding the folder again ends its old binding: a run must hold the old
	// direction too, as unbind asks (RFC IC Q8).
	old, bound, err := d.folderRow(ctx, key, folder)
	if err != nil {
		return errFrom("set_remote: "+err.Error(), err), nil
	}
	if bound && !tools.IsOffRunPlane(ctx) {
		if r := syncGrantRefusal(ctx, "set_remote", old.Direction); r != nil {
			return *r, nil
		}
	}
	if r := heldBindingRefusal(ctx, "set_remote"); r != nil {
		return *r, nil
	}
	images = keptImages(in, images, old.syncBinding, bound)
	now := time.Now().UnixNano()
	f := syncFolder{Path: folder, syncBinding: syncBinding{Source: in.Source, RemoteRef: in.RemoteRef, Kind: config.DocumentSourceKindGit,
		Direction: direction, ConflictRule: rule, Auto: in.Auto != nil && *in.Auto, Images: images, State: syncStateNeverSynced, CreatedAt: now, UpdatedAt: now}}
	f.TenantID, f.Subject, f.SubjectClass, f.SubjectToken, f.Agent = bindingIdentity(ctx)
	if bound && imagesSwitched(old.syncBinding, f.syncBinding) {
		f.State = syncStateLocalAhead
	}
	if err := d.saveFolder(ctx, key, f); err != nil {
		return errFrom("set_remote: "+err.Error(), err), nil
	}
	return okJSON(map[string]any{"under_path": folder, "source": in.Source, "remote_ref": in.RemoteRef, "bound": true})
}

// gitFolderReport is a folder sync's answer.
type gitFolderReport struct {
	UnderPath string         `json:"under_path"`
	RemoteRef string         `json:"remote_ref"`
	Direction string         `json:"direction"`
	DryRun    bool           `json:"dry_run,omitempty"`
	State     string         `json:"state"`
	Commit    string         `json:"commit,omitempty"`
	Documents []gitDocReport `json:"documents"`
	// Created: documents a pull made from new files.
	Created []map[string]string `json:"created"`
	// Skipped: documents and files the folder binding leaves alone, and why.
	Skipped   []map[string]string `json:"skipped"`
	Truncated bool                `json:"truncated"`
	// MassChange: the guard's reading over the folder's documents (RFC IC P3).
	MassChange *gitMassChange `json:"mass_change,omitempty"`
}

// folderMember is one document under the folder and its file.
type folderMember struct {
	docID, name, file string
}

// syncGitFolder runs a sync (or a dry run) of a folder binding.
func (d *Document) syncGitFolder(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, f syncFolder, direction string, dryRun, allowMass bool) (tools.Result, error) {
	ds, r := d.gitSourceFor(ctx, f.Source)
	if r != nil {
		return *r, nil
	}
	ref, err := parseGitSyncRef(f.RemoteRef, ds.Config.BaseURL, true)
	if err != nil {
		return errValidation(op+": "+err.Error(), "Bind the folder again with op=set_remote under_path remote_ref <branch>:<directory>."), nil
	}
	eff, err := d.bindingSubjectACL(ctx, f.TenantID, f.Subject, f.SubjectClass, f.SubjectToken)
	if err != nil {
		return errPermission(op+": "+err.Error(), "Bind the folder again with op=set_remote, so the binding acts as you."), nil
	}
	var subj *docACL
	if eff != nil {
		subj = &docACL{d: d, eff: eff, key: key, pathSensitive: eff.HasInstanceRules("document", key.Scope)}
	}
	// One sync of a folder at a time.
	unlockFolder, err := d.editions.lock(ctx, key, "sync_folder", f.Path)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	defer unlockFolder()
	rep := gitFolderReport{UnderPath: f.Path, RemoteRef: f.RemoteRef, Direction: direction, DryRun: dryRun,
		Documents: []gitDocReport{}, Created: []map[string]string{}, Skipped: []map[string]string{}}
	skip := func(kind, name, why string) {
		rep.Skipped = append(rep.Skipped, map[string]string{kind: name, "reason": why})
	}

	members, truncated, err := d.folderMembers(ctx, key, f.Path, ref.Path)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), nil
	}
	rep.Truncated = truncated

	s, fail := openGitSession(ctx, d.Git, ds, f.actor(), eff, "folder:"+key.Scope+":"+f.Path, ref.Branch)
	if fail != nil {
		if !dryRun {
			d.recordFolderSync(ctx, key, f, false, gitFailState(fail))
		}
		return gitFailureResult(op, fail), nil
	}
	defer s.close()
	head := s.head()

	// Each member's binding: its own, made by the folder when it has none.
	var works []*gitDocWork
	claimed := map[string]bool{}
	for _, m := range members {
		claimed[m.file] = true
		if denied := subjectDeniesDocument(ctx, subj, op, m.docID); denied != "" {
			skip("document_id", m.docID, denied)
			continue
		}
		b, bound, err := d.bindingRow(ctx, key, m.docID)
		if err != nil {
			return errFrom(op+": "+err.Error(), err), nil
		}
		want := ref.Branch + ":" + m.file
		if bound && (b.Source != f.Source || b.RemoteRef != want) {
			skip("document_id", m.docID, "bound elsewhere ("+b.Source+" "+b.RemoteRef+")")
			continue
		}
		if !bound {
			now := time.Now().UnixNano()
			b = syncBinding{DocumentID: m.docID, Source: f.Source, RemoteRef: want, Kind: config.DocumentSourceKindGit,
				Direction: f.Direction, ConflictRule: f.ConflictRule, Auto: f.Auto, Images: f.Images, TenantID: f.TenantID, Subject: f.Subject,
				SubjectClass: f.SubjectClass, SubjectToken: f.SubjectToken, Agent: f.Agent, State: syncStateNeverSynced,
				CreatedAt: now, UpdatedAt: now}
			if !dryRun {
				if err := d.saveBinding(ctx, key, b); err != nil {
					return errFrom(op+": "+err.Error(), err), nil
				}
			}
		} else if b.Images != f.Images {
			// The folder's images setting wins over its documents' (RFC IC
			// Amendment 1): a change to the folder reaches each document here,
			// at the folder's next sync, and stays on its row for the
			// document's own syncs.
			b.Images = f.Images
			if !dryRun {
				if err := d.saveBinding(ctx, key, b); err != nil {
					return errFrom(op+": "+err.Error(), err), nil
				}
			}
		}
		w, err := d.prepareGitDoc(ctx, key, mscope, s, b, gitSyncRef{Branch: ref.Branch, Path: m.file})
		if err != nil {
			skip("document_id", m.docID, err.Error())
			continue
		}
		works = append(works, w)
	}

	// The mass-change guard over the folder (RFC IC 3.8): a sync that would
	// change more than the set share of its documents that have a base writes
	// nothing. Each document is also guarded on its own below.
	if mass := d.folderMassChange(ctx, key, mscope, works, direction, head); mass != nil {
		rep.MassChange = mass
		if mass.Over && !allowMass && !dryRun {
			return massChangeRefusal(op, mass), nil
		}
	}
	switch direction {
	case syncDirectionPush:
		d.pushGitFolder(ctx, key, mscope, s, f, works, head, dryRun, allowMass, &rep)
	case syncDirectionBoth:
		if err := d.bothGitFolder(ctx, key, mscope, s, f, ds, ref, subj, works, claimed, head, dryRun, allowMass, &rep, skip); err != nil {
			if !dryRun {
				d.recordFolderSync(ctx, key, f, false, syncStateError)
			}
			return errFrom(op+": "+err.Error(), err), nil
		}
	default:
		if err := d.pullGitFolder(ctx, key, mscope, s, f, ds, ref, subj, works, claimed, head, dryRun, allowMass, &rep, skip); err != nil {
			if !dryRun {
				d.recordFolderSync(ctx, key, f, false, syncStateError)
			}
			return errFrom(op+": "+err.Error(), err), nil
		}
	}
	rep.State = folderState(rep.Documents)
	if !dryRun {
		d.recordFolderSync(ctx, key, f, true, rep.State)
		d.auditSyncEvent(ctx, ds, f.syncBinding, "folder:"+key.Scope+":"+f.Path, direction, rep.State, head, "", map[string]int{
			"documents": len(rep.Documents), "created": len(rep.Created), "skipped": len(rep.Skipped)})
	}
	return okJSON(rep)
}

// subjectDeniesDocument is why the folder's subject may not sync a document, or
// "" when it may.
func subjectDeniesDocument(ctx context.Context, a *docACL, op, docID string) string {
	if a == nil {
		return ""
	}
	for _, v := range []string{"sync", "write"} {
		r, err := a.document(ctx, op, v, docID)
		if err != nil {
			return "its rights could not be checked"
		}
		if r != nil {
			return "the folder binding's subject may not " + v + " it"
		}
	}
	return ""
}

// folderMembers lists the documents named under the folder with the file each
// maps to, by each document's first name below the folder.
func (d *Document) folderMembers(ctx context.Context, key sqlmem.ScopeKey, folder, dir string) ([]folderMember, bool, error) {
	ids, err := d.documentsUnderPath(ctx, key, folder)
	if err != nil {
		return nil, false, err
	}
	if len(ids) == 0 {
		return nil, false, nil
	}
	names, err := d.namesOfDocuments(ctx, key, ids)
	if err != nil {
		return nil, false, err
	}
	seen := map[string]bool{}
	var out []folderMember
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		ns := append([]string(nil), names[id]...)
		sort.Strings(ns)
		for _, n := range ns {
			rel := strings.TrimPrefix(n, folder+"/")
			if rel == n || rel == "" {
				continue
			}
			out = append(out, folderMember{docID: id, name: n, file: path.Join(dir, rel) + ".md"})
			break
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].file < out[j].file })
	if len(out) > gitSyncFolderMax {
		return out[:gitSyncFolderMax], true, nil
	}
	return out, false, nil
}

// pullGitFolder pulls each member, then makes a document for each new file.
func (d *Document) pullGitFolder(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, s *gitSyncSession, f syncFolder, ds config.DocumentSource,
	ref gitSyncRef, subj *docACL, works []*gitDocWork, claimed map[string]bool, head string, dryRun, allowMass bool, rep *gitFolderReport, skip func(kind, name, why string)) error {
	for _, w := range works {
		unlock, err := d.editions.lock(ctx, key, "document", w.b.DocumentID)
		if err != nil {
			return err
		}
		dr, merged, err := d.pullGitDoc(ctx, key, mscope, w, head, dryRun, allowMass)
		if err == nil && !dryRun {
			err = d.finishFolderDoc(ctx, key, mscope, w, &dr, merged, allowMass)
		}
		unlock()
		if err != nil {
			return err
		}
		rep.Documents = append(rep.Documents, dr)
	}
	return d.createFolderFiles(ctx, key, mscope, s, f, ds, ref, subj, len(works), claimed, head, dryRun, rep, skip)
}

// createFolderFiles makes a document for each .md file under the folder's
// directory that no document is named for (a pull's, and both directions').
func (d *Document) createFolderFiles(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, s *gitSyncSession, f syncFolder, ds config.DocumentSource,
	ref gitSyncRef, subj *docACL, members int, claimed map[string]bool, head string, dryRun bool, rep *gitFolderReport, skip func(kind, name, why string)) error {
	files, err := s.listMarkdown(ref.Path)
	if err != nil {
		return err
	}
	made := 0
	for _, file := range files {
		if claimed[file] {
			continue
		}
		if members+made >= gitSyncFolderMax {
			rep.Truncated = true
			break
		}
		rel := strings.TrimSuffix(strings.TrimPrefix(file, ref.Path+"/"), ".md")
		if ref.Path == "" {
			rel = strings.TrimSuffix(file, ".md")
		}
		name, err := normalizePath(f.Path + "/" + rel)
		if err != nil || name == f.Path {
			skip("file", file, "its name is not a Path name (letters, digits, . _ - only)")
			continue
		}
		if subj != nil {
			if r := subj.path(ctx, "sync", "write", name); r != nil {
				skip("file", file, "the folder binding's subject may not write "+name)
				continue
			}
		}
		if taken, err := d.docIDFromInput(ctx, key, docInput{Path: name}); err == nil && taken != "" {
			skip("file", file, name+" names a document already")
			continue
		}
		if dryRun {
			rep.Created = append(rep.Created, map[string]string{"file": file, "path": name})
			made++
			continue
		}
		docID, err := d.createFromGitFile(ctx, key, mscope, s, f, ds, ref, file, name, head)
		if err != nil {
			skip("file", file, err.Error())
			continue
		}
		rep.Created = append(rep.Created, map[string]string{"file": file, "path": name, "document_id": docID})
		made++
	}
	return nil
}

// createFromGitFile imports one file as a new document named name, binds it to
// the file and records the text both now hold as its base.
func (d *Document) createFromGitFile(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, s *gitSyncSession, f syncFolder, ds config.DocumentSource,
	ref gitSyncRef, file, name, head string) (string, error) {
	text, blob, ok, err := s.read(file)
	if err != nil || !ok {
		return "", fmt.Errorf("could not read the file: %v", err)
	}
	if strings.TrimSpace(text) == "" || !strings.Contains(text, "#") {
		return "", fmt.Errorf("the file has no heading to make a document of")
	}
	res, err := d.importMD(ctx, key, mscope, docInput{Markdown: text, Path: name,
		SourceURL: ds.Config.BaseURL, SourceKind: "git", SourceTitle: ref.Branch + ":" + file, SourceRevision: "blob:" + blob})
	if err != nil {
		return "", err
	}
	if res.IsError {
		return "", fmt.Errorf("import: %s", res.Text)
	}
	docID := resultField(res, "document_id")
	now := time.Now().UnixNano()
	b := syncBinding{DocumentID: docID, Source: f.Source, RemoteRef: ref.Branch + ":" + file, Kind: config.DocumentSourceKindGit,
		Direction: f.Direction, ConflictRule: f.ConflictRule, Auto: f.Auto, Images: f.Images, TenantID: f.TenantID, Subject: f.Subject,
		SubjectClass: f.SubjectClass, SubjectToken: f.SubjectToken, Agent: f.Agent, State: syncStateNeverSynced, CreatedAt: now, UpdatedAt: now}
	if err := d.saveBinding(ctx, key, b); err != nil {
		return docID, err
	}
	local, err := d.gitLocalSnapshot(ctx, key, mscope, docID, b.omitImages())
	if err != nil {
		return docID, err
	}
	remote := d.gitRemoteParts(ctx, key, local.rootID, text)
	m := matchGitSides(local.asHeld(), local.parts, remote)
	remoteLocal := map[int]string{}
	for id, ri := range m.remote {
		remoteLocal[ri] = id
	}
	if err := d.saveSyncBase(ctx, key, docID, gitAgreedBase(local, remote, remoteLocal, nil)); err != nil {
		return docID, err
	}
	state := syncStateInSync
	if !gitSidesAgree(local, remote, remoteLocal) {
		state = syncStateLocalAhead
	}
	d.recordGitSync(ctx, key, mscope, b, true, state, gitRemoteRevision(head, blob), sha256Hex(local.text))
	return docID, nil
}

// pushGitFolder writes every member a push may write in one commit.
func (d *Document) pushGitFolder(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, s *gitSyncSession, f syncFolder, works []*gitDocWork, head string, dryRun, allowMass bool, rep *gitFolderReport) {
	files, expect := map[string]string{}, map[string]string{}
	var ready []int
	for _, w := range works {
		dr, ok := d.pushGitDoc(w, head)
		dr.DryRun = dryRun
		text, changed, written, dropped := "", false, 0, 0
		if ok {
			text, changed, written, dropped = pushText(w)
			dr.Outgoing = written
			if w.hasBase && w.exists {
				dr.MassChange = newGitMassChange(d.Cfg, written+dropped, max(len(w.base), 1))
			}
		}
		switch {
		case ok && dr.MassChange != nil && dr.MassChange.Over && !allowMass:
			dr.State = w.b.State
			if !dryRun {
				dr.Error = massChangeRefusal("sync", dr.MassChange).Text
			}
		case ok && !changed:
			dr.State = syncStateInSync
			if !dryRun {
				_ = d.finishGitPush(ctx, key, w)
			}
		case ok:
			files[w.ref.Path], expect[w.ref.Path] = text, w.blob
			ready = append(ready, len(rep.Documents))
			dr.State = w.b.State
		case !dryRun:
			d.recordPushBlockers(ctx, key, w)
		}
		rep.Documents = append(rep.Documents, dr)
	}
	if !dryRun && len(files) > 0 {
		commit, fail, err := s.publish(files, expect, gitCommitMessage(f.Path, key.Scope+":"+f.Path, f.Subject))
		for _, i := range ready {
			dr := &rep.Documents[i]
			switch {
			case err != nil:
				dr.State, dr.Error = syncStateRemoteAhead, err.Error()
			case fail != nil:
				dr.State, dr.Error = gitFailState(fail), fail.Error()
			default:
				dr.State, dr.Written, dr.Commit = syncStateInSync, commit != "", commit
				if commit != "" {
					dr.RemoteRevision = gitRemoteRevision(commit, gitBlobID([]byte(files[works[i].ref.Path])))
				}
			}
		}
		if err == nil && fail == nil {
			rep.Commit = commit
		}
	}
	if !dryRun {
		for i, w := range works {
			dr := rep.Documents[i]
			if dr.MassChange != nil && dr.MassChange.Over && !allowMass {
				continue // the guard stopped it: nothing ran, nothing to record
			}
			ok := dr.Error == ""
			if ok && dr.State == syncStateInSync && dr.Written {
				_ = d.finishGitPush(ctx, key, w)
			}
			d.recordGitSync(ctx, key, mscope, w.b, ok, dr.State, dr.RemoteRevision, sha256Hex(w.local.text))
		}
	}
}

// folderState is the worst of its documents' states.
func folderState(docs []gitDocReport) string {
	rank := map[string]int{syncStateInSync: 0, syncStateNeverSynced: 0, syncStateLocalAhead: 1, syncStateRemoteAhead: 2,
		syncStateDiverged: 2, syncStateRemoteGone: 3, syncStateConflicts: 4, syncStateNeedsReauth: 5, syncStateError: 6}
	state := syncStateInSync
	for _, dr := range docs {
		if rank[dr.State] > rank[state] {
			state = dr.State
		}
	}
	return state
}

func (d *Document) recordFolderSync(ctx context.Context, key sqlmem.ScopeKey, f syncFolder, ok bool, state string) {
	now := time.Now().UnixNano()
	f.LastSyncAt, f.UpdatedAt, f.State = &now, now, state
	f.LastOutcome = syncOutcomeOK
	if !ok {
		f.LastOutcome = syncOutcomeFailed
	}
	_ = d.saveFolder(ctx, key, f)
}

// recheckFolderSubject is the folder's subject's current right to sync and write
// the folder (Q11), asked before the remote is reached.
func (d *Document) recheckFolderSubject(ctx context.Context, key sqlmem.ScopeKey, op string, f syncFolder) *tools.Result {
	eff, err := d.bindingSubjectACL(ctx, f.TenantID, f.Subject, f.SubjectClass, f.SubjectToken)
	if err != nil {
		r := errPermission(op+": binding_subject_unverifiable: this folder's binding acts as "+f.Subject+", whose rights cannot be checked",
			"Bind the folder again with op=set_remote, so the binding acts as you.")
		return &r
	}
	if eff == nil {
		return nil
	}
	a := &docACL{d: d, eff: eff, key: key, pathSensitive: eff.HasInstanceRules("document", key.Scope)}
	for _, v := range []string{"sync", "write"} {
		if r := a.path(ctx, op, v, f.Path); r != nil {
			refused := errPermission(op+": the folder binding's subject "+f.Subject+" may no longer "+v+" "+f.Path+", so it is not synced",
				"Bind the folder again with op=set_remote as someone who may, or remove the binding with op=unbind.")
			return &refused
		}
	}
	return nil
}
