package builtin

// document_sync_trigger.go — RFC IC P4: a sync no person asked for in a call.
//
// Three things start one: a local change to a document bound with auto
// (document_sync_push.go), a schedule tick and an inbound webhook (a `sync`
// delivery). None of them has a principal on its ctx, so SyncFromTrigger builds
// the identity the sync acts as and then runs op=sync through the same gates a
// caller's op=sync passes (executeInput): the document's access check, the
// binding subject's re-check (Q11), the mass-change guard and the audit line.
//
// WHO IT ACTS AS. A schedule or a webhook acts as its author (the def's
// acl_owner), as if the author had called sync: the author's set is asked for
// sync and write on the document, and the binding's subject is asked again as
// on every sync. A change-driven push, and a def with no recorded author (an
// operator's yaml), act as the binding's own subject. Either way the identity
// is a member's off-run call, never the operator plane: a trigger has no
// operator behind it.
//
// FAILS CLOSED. Access control in force (a resolver wired) and an identity
// whose token class was never recorded (a binding made in open mode, or a
// legacy `_remote` one) cannot be compiled, so nothing syncs; the person binds
// the document again. Agent scope is not served: an agent's documents belong to
// a definition, not to the subject a trigger acts as.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// SyncTarget is what a trigger syncs: one bound document or one bound folder,
// in a tenant's tenant scope or a user's user scope.
type SyncTarget struct {
	TenantID string
	// Scope is "tenant" or "user".
	Scope string
	// ScopeID is the user whose user scope holds the binding, read only when
	// Actor is nil (with an actor, a user-scope sync reaches the actor's own
	// user scope, as the actor's own call would).
	ScopeID string
	// DocumentID or UnderPath (a folder binding), exactly one.
	DocumentID string
	UnderPath  string
	// Direction is pull, push or both; "" runs the binding's.
	Direction string
	// Actor is who asked for the sync: a schedule's or a webhook's author. nil
	// acts as the binding's subject.
	Actor *authz.SubjectRef
}

// Trigger sync refusals a caller branches on.
var (
	// ErrSyncTargetNotBound: no binding of the named document or folder.
	ErrSyncTargetNotBound = errors.New("document sync: the target is not bound")
	// ErrSyncTargetInvalid: the target names no document or folder, both, or a
	// scope a trigger does not serve.
	ErrSyncTargetInvalid = errors.New("document sync: invalid sync target")
	// ErrSyncIdentityUnverifiable: the identity the sync would act as cannot be
	// compiled while access control is in force.
	ErrSyncIdentityUnverifiable = errors.New("document sync: the identity the sync acts as cannot be checked")
)

// SyncFromTrigger runs op=sync on t, acting as t.Actor or the binding's
// subject. The result is op=sync's own (a refusal is an error result); err is
// one of the Err* above, or a store fault, when nothing was attempted.
func (d *Document) SyncFromTrigger(ctx context.Context, t SyncTarget) (tools.Result, error) {
	if d == nil || d.Store == nil || d.SqlMem == nil {
		return tools.Result{}, errors.New("document sync: the Document tool is not configured (SQL Memory off)")
	}
	if (t.DocumentID == "") == (t.UnderPath == "") {
		return tools.Result{}, fmt.Errorf("%w: name a document_id or an under_path, not both", ErrSyncTargetInvalid)
	}
	mscope := store.MemoryScope(t.Scope)
	if mscope != store.MemoryScopeTenant && mscope != store.MemoryScopeUser {
		return tools.Result{}, fmt.Errorf("%w: scope must be tenant or user, got %q", ErrSyncTargetInvalid, t.Scope)
	}
	var id syncIdentity
	if t.Actor != nil {
		id = syncIdentity{TenantID: t.Actor.TenantID, Subject: t.Actor.Subject, Class: t.Actor.Class, Token: t.Actor.TokenDefID}
		if id.TenantID != t.TenantID {
			return tools.Result{}, fmt.Errorf("%w: the author's tenant is not the target's", ErrSyncTargetInvalid)
		}
		if mscope == store.MemoryScopeUser {
			t.ScopeID = id.Subject
		}
	}
	scopeID := t.ScopeID
	if mscope == store.MemoryScopeTenant {
		scopeID = ""
	} else if scopeID == "" {
		return tools.Result{}, fmt.Errorf("%w: a user-scope sync names the user", ErrSyncTargetInvalid)
	}
	key, ok := docScopeKeyFor(t.TenantID, mscope, scopeID)
	if !ok {
		return tools.Result{}, fmt.Errorf("%w: scope cannot be keyed", ErrSyncTargetInvalid)
	}
	if t.Actor == nil {
		b, bound, err := d.triggerBinding(ctx, key, t)
		if err != nil {
			return tools.Result{}, err
		}
		if !bound {
			return tools.Result{}, ErrSyncTargetNotBound
		}
		id = syncIdentity{TenantID: b.TenantID, Subject: b.Subject, Class: b.SubjectClass, Token: b.SubjectToken}
		// A user scope is its user's: a binding there acts as that user, and
		// a trigger never reaches another user's scope in someone else's name.
		if mscope == store.MemoryScopeUser && id.Subject != scopeID {
			return tools.Result{}, fmt.Errorf("%w: the binding's subject is not the scope's user", ErrSyncIdentityUnverifiable)
		}
	}
	actCtx, err := d.triggerCtx(ctx, id, t.Scope)
	if err != nil {
		return tools.Result{}, err
	}
	in := docInput{Op: "sync", Scope: t.Scope, DocumentID: t.DocumentID, UnderPath: t.UnderPath, Direction: t.Direction}
	raw, err := json.Marshal(map[string]any{"op": in.Op, "scope": in.Scope, "document_id": in.DocumentID, "under_path": in.UnderPath, "direction": in.Direction})
	if err != nil {
		return tools.Result{}, err
	}
	return d.executeInput(actCtx, in, raw)
}

// syncIdentity is who a trigger's sync acts as.
type syncIdentity struct {
	TenantID, Subject, Class, Token string
}

// triggerBinding reads the target's binding without provisioning anything: a
// scope with no sync tables binds nothing.
func (d *Document) triggerBinding(ctx context.Context, key sqlmem.ScopeKey, t SyncTarget) (syncBinding, bool, error) {
	ctx = noWrites(ctx)
	if t.UnderPath != "" {
		p, err := normalizePath(t.UnderPath)
		if err != nil {
			return syncBinding{}, false, fmt.Errorf("%w: under_path: %v", ErrSyncTargetInvalid, err)
		}
		res, err := d.sqlRead(ctx, key, `SELECT `+syncFolderCols+` FROM document_sync_folders WHERE path = ?`, []any{p})
		if schemaMissing(err) || (err == nil && len(res.Rows) == 0) {
			return syncBinding{}, false, nil
		}
		if err != nil {
			return syncBinding{}, false, err
		}
		return scanSyncFolder(res.Rows[0]).syncBinding, true, nil
	}
	res, err := d.sqlRead(ctx, key, `SELECT `+syncBindingCols+` FROM document_sync_bindings WHERE document_id = ?`, []any{t.DocumentID})
	if schemaMissing(err) || (err == nil && len(res.Rows) == 0) {
		return syncBinding{}, false, nil
	}
	if err != nil {
		return syncBinding{}, false, err
	}
	return scanSyncBinding(res.Rows[0]), true, nil
}

// triggerCtx is ctx acting as id, off a run: its run identity (the user scope
// it reaches is the subject's own), a member's tier (an isolated member's for
// an isolated class), the one scope the sync touches on both planes, and the
// subject's CURRENT access-control set as the caller's set. With no resolver
// wired (a unit test) no set is stamped, and the Document checks ask nothing,
// as for any caller with no set.
func (d *Document) triggerCtx(ctx context.Context, id syncIdentity, scope string) (context.Context, error) {
	if id.Subject == "" {
		return nil, fmt.Errorf("%w: no subject is recorded", ErrSyncIdentityUnverifiable)
	}
	var eff *authz.Effective
	if d.SubjectACL != nil {
		if id.Class == "" {
			return nil, fmt.Errorf("%w: %q has no recorded token class (bind the document again as an authenticated caller)", ErrSyncIdentityUnverifiable, id.Subject)
		}
		var err error
		eff, err = d.SubjectACL(ctx, authz.Subject{TenantID: id.TenantID, ID: id.Subject, TokenDefID: id.Token, Class: id.Class})
		if err != nil || eff == nil {
			return nil, fmt.Errorf("%w: %q's rights could not be read", ErrSyncIdentityUnverifiable, id.Subject)
		}
	}
	tier := tools.TierMember
	// A class key starts with its baseline class (aclres.ClassKey).
	if strings.HasPrefix(id.Class, "isolated") {
		tier = tools.TierIsolated
	}
	mode := authz.ModeCompat
	if d.ACLMode != nil {
		mode = d.ACLMode(id.TenantID)
	}
	ctx = authz.WithMode(ctx, mode)
	ctx = tools.WithCallerTier(ctx, tier)
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: id.TenantID, UserID: id.Subject})
	return tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		p.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{scope}}
		p.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{scope}}
		p.ACL = eff
	}), nil
}

// triggerSyncGrantRefusal is the run's document_sync grant (RFC IC Q8) asked
// when a run writes a schedule or a webhook that syncs: the definition fires
// later as its author, off any run, so the grant is asked now, for the
// direction it names ("" runs the binding's, which may be either: both).
func triggerSyncGrantRefusal(ctx context.Context, tool, delivery string, t *config.TriggerDocumentSync) *tools.Result {
	if delivery != "sync" || t == nil {
		return nil
	}
	direction := t.Direction
	if direction == "" {
		direction = syncDirectionBoth
	}
	return syncGrantRefusal(ctx, tool+" delivery=sync", direction)
}

// SyncDocument is SyncFromTrigger as a trigger's seam (runner.DocumentSyncer):
// a schedule's or a webhook's delivery=sync.
func (d *Document) SyncDocument(ctx context.Context, in runner.DocumentSyncInput) (runner.DocumentSyncOutcome, error) {
	res, err := d.SyncFromTrigger(ctx, SyncTarget{
		TenantID: in.TenantID, Scope: in.Scope, ScopeID: in.UserID,
		DocumentID: in.DocumentID, UnderPath: in.UnderPath, Direction: in.Direction,
		Actor: in.ACLOwner,
	})
	if err != nil {
		return runner.DocumentSyncOutcome{}, err
	}
	return runner.DocumentSyncOutcome{OK: !res.IsError, Message: truncateForLog(res.Text)}, nil
}

var _ runner.DocumentSyncer = (*Document)(nil)
