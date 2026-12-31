package builtin

import (
	"context"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// document_user_root.go — the User Profile before its owner has saved one.
//
// It is not written when the user is created: a document gives the user a scope
// of their own, which on postgres is two schemas, two login roles and some forty
// tables, for a template nobody has edited (RFC JM §2). Until the first save, a
// reader gets the text that document would hold.

// absentUserRoot answers export_md of the User Profile's path in a user scope that
// has no document there: the template, marked `provisioned: false`, with no
// document_id. handled is false for any other call, and for an export that needs a
// real document (a file, a checkout, a style).
func (d *Document) absentUserRoot(ctx context.Context, key sqlmem.ScopeKey, in docInput) (res tools.Result, handled bool) {
	if key.Scope != string(store.MemoryScopeUser) || in.render != nil || in.checkout != nil || in.styleRead != nil ||
		in.ID != "" || in.DocumentID != "" {
		return tools.Result{}, false
	}
	if p, err := normalizePath(in.Path); err != nil || p != memrank.UserRootPath {
		return tools.Result{}, false
	}
	// Asked again rather than read off the failure: a store fault must not pass for
	// a profile that does not exist.
	parent, name, _ := splitPath(memrank.UserRootPath)
	if _, err := d.Store.DirentGet(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), parent, name); !isNotFound(err) {
		return tools.Result{}, false
	}
	// The call's own gate asks about the document a path names, and here there is
	// none yet: ask about the name, as creating it would.
	if acl := d.newDocACL(ctx, key); acl != nil {
		if refused := acl.path(ctx, "export_md", "read", memrank.UserRootPath); refused != nil {
			return *refused, true
		}
	}
	res, err := jsonResult(map[string]any{
		"markdown":    userRootTemplateOf(ctx, d.Store, direntTenant(ctx), direntScopeID(key)),
		"title":       memrank.UserRootTitle,
		"provisioned": false,
	})
	return res, err == nil
}

// userRootTemplateOf is the User Profile subject starts from: the template, its
// Public section holding the display name the user's row already shows to the
// tenant. A subject with no row gets the plain template.
func userRootTemplateOf(ctx context.Context, st store.Store, tenant, subject string) string {
	name := ""
	if row, err := st.UserGet(ctx, tenant, subject); err == nil {
		name = row.DisplayName
	}
	return memrank.UserRootTemplateFor(name)
}
