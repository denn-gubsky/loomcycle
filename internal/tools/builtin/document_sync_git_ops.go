package builtin

// document_sync_git_ops.go — RFC IC P2: where set_remote, sync, diff_remote,
// get_binding, list_bindings and unbind meet a git binding or a folder binding.
// A peer binding goes the way it always went (document_sync.go); these answer
// first only for what is not one.

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// gitBindingOf is the document's binding when it is of kind git.
func (d *Document) gitBindingOf(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, in docInput) (syncBinding, bool) {
	docID, err := d.docIDFromInput(ctx, key, in)
	if err != nil {
		return syncBinding{}, false
	}
	b, ok, err := d.readBinding(ctx, key, mscope, docID)
	if err != nil || !ok || b.Kind != config.DocumentSourceKindGit {
		return syncBinding{}, false
	}
	return b, true
}

// syncOrDiffGit answers sync (dryRun false) or diff_remote (dryRun true) for a
// folder binding or a document bound to a git source; handled=false leaves the
// call to the peer path.
func (d *Document) syncOrDiffGit(ctx context.Context, key sqlmem.ScopeKey, mscope store.MemoryScope, op string, in docInput, dryRun bool) (tools.Result, bool) {
	direction := in.Direction
	if folder, isFolder, err := syncFolderTarget(in); isFolder {
		if err != nil {
			return errValidation(op+": under_path: "+err.Error(), ""), true
		}
		verbs := []string{"sync", "write"}
		if dryRun {
			verbs = []string{"read"}
		}
		if r := d.folderCallerCheck(ctx, key, op, folder, verbs...); r != nil {
			return *r, true
		}
		f, ok, err := d.folderRow(ctx, key, folder)
		if err != nil {
			return errFrom(op+": "+err.Error(), err), true
		}
		if !ok {
			return errBusiness(op+": no folder binding at "+folder+" (call set_remote with under_path first)", ""), true
		}
		if r := d.recheckFolderSubject(ctx, key, op, f); r != nil {
			return *r, true
		}
		if direction == "" {
			direction = f.Direction
		}
		res, err := d.syncGitFolder(ctx, key, mscope, op, f, direction, dryRun)
		if err != nil {
			return errFrom(op+": "+err.Error(), err), true
		}
		return res, true
	}
	b, ok := d.gitBindingOf(ctx, key, mscope, in)
	if !ok {
		return tools.Result{}, false
	}
	// Who the sync acts as is asked before the remote is reached (Q11).
	if r := d.recheckBindingSubject(ctx, key, op, b); r != nil {
		return *r, true
	}
	if direction == "" {
		direction = b.Direction
	}
	if direction == syncDirectionBoth {
		return errBusiness(op+": this binding's direction is both, which is not built yet (RFC IC P3)",
			"Pass direction pull or push, or bind again with op=set_remote direction pull or push."), true
	}
	res, err := d.syncGitDocument(ctx, key, mscope, op, b, direction, dryRun)
	if err != nil {
		return errFrom(op+": "+err.Error(), err), true
	}
	return res, true
}

// getFolderBinding answers get_binding for a folder.
func (d *Document) getFolderBinding(ctx context.Context, key sqlmem.ScopeKey, folder string) (tools.Result, error) {
	if r := d.folderCallerCheck(ctx, key, "get_binding", folder, "read"); r != nil {
		return *r, nil
	}
	f, ok, err := d.folderRow(ctx, key, folder)
	if err != nil {
		return errFrom("get_binding: "+err.Error(), err), nil
	}
	if !ok {
		return okJSON(map[string]any{"under_path": folder, "bound": false})
	}
	v := f.view()
	v["bound"] = true
	return okJSON(v)
}

// unbindFolder ends a folder binding. The bindings it made for its documents
// stay: each is a document's own, ended with unbind on the document.
func (d *Document) unbindFolder(ctx context.Context, key sqlmem.ScopeKey, folder string) (tools.Result, error) {
	if r := d.folderCallerCheck(ctx, key, "unbind", folder, "sync", "write"); r != nil {
		return *r, nil
	}
	f, ok, err := d.folderRow(ctx, key, folder)
	if err != nil {
		return errFrom("unbind: "+err.Error(), err), nil
	}
	if !ok {
		return okJSON(map[string]any{"under_path": folder, "unbound": false})
	}
	// A run ends only a folder binding of a direction it could have made (Q8).
	if r := syncGrantRefusal(ctx, "unbind", f.Direction); r != nil {
		return *r, nil
	}
	if err := d.exec(ctx, key, `DELETE FROM document_sync_folders WHERE path = ?`, folder); err != nil {
		return errFrom("unbind: "+err.Error(), err), nil
	}
	return okJSON(map[string]any{"under_path": folder, "unbound": true, "source": f.Source, "remote_ref": f.RemoteRef})
}

// listedFolders is the folder bindings list_bindings shows: at or under
// under_path, and only those whose folder the caller may read.
func (d *Document) listedFolders(ctx context.Context, key sqlmem.ScopeKey, under string, limit int) ([]any, bool, error) {
	rows, err := d.folderRows(ctx, key)
	if err != nil {
		return nil, false, err
	}
	a := d.newDocACL(ctx, key)
	out := []any{}
	for _, f := range rows {
		if under != "" && !namedUnder([]string{f.Path}, under) {
			continue
		}
		if a != nil && !tools.ACLFilterAllows(ctx, a.eff, "read", a.resource(f.Path)) {
			continue
		}
		if len(out) == limit {
			return out, true, nil
		}
		out = append(out, f.view())
	}
	return out, false, nil
}
