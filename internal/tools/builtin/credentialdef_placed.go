package builtin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC ID part B — a credential placed for a user or an agent.
//
// An operator outside a run names the target with scope_id (and an admin
// another tenant with tenant) on create, delete or list. The row is stored in
// the target's scope, where its runs resolve it as their own, and records the
// placer (placed_by). The engine refuses a placement over a credential the
// target wrote, or another placer placed, under the same lock as the write.
//
// Who may place: the operator plane only (an admin, the legacy token, open
// mode, or substrate:tenant in its own tenant), never from inside a run, and
// `place credential:<scope>:<name>` asked of the caller's rules. A target the
// caller may not name gets the same not-found as one that does not exist.

// placementOps are the ops that take a scope_id.
var placementOps = map[string]bool{"create": true, "delete": true, "list": true, "set_lend_to": true}

// isPlacement reports whether a call names someone else's scope.
func (in credentialDefInput) isPlacement() bool {
	return strings.TrimSpace(in.ScopeID) != "" || strings.TrimSpace(in.Tenant) != ""
}

func (c *CredentialDef) execPlacement(ctx context.Context, in credentialDefInput) (tools.Result, error) {
	op := in.Op
	if callInRun(ctx) {
		return errPermission(op+": a credential is placed for a user or an agent outside a run, never from inside one",
			"Ask an operator to place it from the API, the gRPC RPC or the MCP server; inside a run, scope_id is never taken."), nil
	}
	if in.Scope != "user" && in.Scope != "agent" {
		return errValidation(op+": scope_id names a user or an agent: pass scope \"user\" or \"agent\"",
			"Drop scope_id to act on your own scope."), nil
	}
	if !placementOps[op] {
		return errValidation(fmt.Sprintf("%s: scope_id is taken by create, delete, list and set_lend_to only", op),
			"Place a secret with create; rotate it by creating it again."), nil
	}
	if op == "create" && in.Usage != "" && in.Usage != "secret" {
		return errValidation("create: only a secret is placed for a user or an agent, not a crypto key or an OAuth credential",
			"Drop usage, or drop scope_id to create it in your own scope."), nil
	}
	tenantID, scopeID, res, ok := c.placementTarget(ctx, in)
	if !ok {
		return res, nil
	}
	acl := tools.CallerACL(ctx)
	if op != "list" {
		r := credentialACLResource(in.Scope, scopeID, in.Name)
		if !tools.ACLAllowsInstance(ctx, acl, "place", r) {
			return errPermission(fmt.Sprintf("%s: the caller's access-control rules do not allow place on %s:%s", op, r.Type, r.Name),
				"This credential is outside what the caller may place; do not retry it."), nil
		}
	}
	id := credential.Identity{TenantID: tenantID, Scope: in.Scope, ScopeID: scopeID, Name: in.Name}
	switch op {
	case "create":
		return c.execPlaceCreate(ctx, id, in)
	case "delete":
		return c.execPlaceDelete(ctx, id)
	case "set_lend_to":
		return c.execSetLendTo(ctx, id, in, placerOf(ctx))
	default:
		rows, err := c.Engine.List(ctx, tenantID, in.Scope, scopeID)
		if err != nil {
			return errFrom("list: "+err.Error(), err), nil
		}
		out := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			// The placer sees the placements, never the target's own names; and
			// one a former holder of the agent wrote (former_holder), which is
			// nobody's own and is theirs to delete.
			if (r.PlacedBy == "" && !r.FormerHolder && r.HolderErr == nil) || !tools.ACLFilterAllows(ctx, acl, "place", credentialACLResource(in.Scope, scopeID, r.Name)) {
				continue
			}
			if r.HolderErr != nil {
				// Leaving it out would read as "nothing here to clear". The
				// answer does not name it: it may be the holder's own.
				return errFrom("list: who holds the agent could not be read, so it is not known whether a former holder's credential is among them", r.HolderErr), nil
			}
			out = append(out, credentialMeta(r, ""))
		}
		return jsonResult(map[string]any{"scope": in.Scope, "scope_id": scopeID, "credentials": out})
	}
}

// placementTarget resolves the tenant and the scope id a placement names, or
// the refusal: the same not-found whether the target does not exist or the
// caller may not name it.
func (c *CredentialDef) placementTarget(ctx context.Context, in credentialDefInput) (tenantID, scopeID string, res tools.Result, ok bool) {
	scopeID = strings.TrimSpace(in.ScopeID)
	reqTenant := strings.TrimSpace(in.Tenant)
	what := "user"
	if in.Scope == "agent" {
		what = "agent"
	}
	notFound := errNotFound(fmt.Sprintf("%s: no %s %q to place a credential for", in.Op, what, scopeID),
		"Name a "+what+" of your tenant; an admin names another tenant with tenant.")
	if scopeID == "" {
		return "", "", errValidation(in.Op+": a placement names its target with scope_id", "Pass the "+what+"'s scope_id."), false
	}
	p, hasP := auth.PrincipalFromContext(ctx)
	admin := isOperatorAdmin(ctx)
	operator := admin || (hasP && auth.HasScope(p.Scopes, auth.ScopeTenant))
	if !operator {
		return "", "", notFound, false
	}
	tenantID = tools.RunIdentity(ctx).TenantID
	if reqTenant != "" && reqTenant != tenantID {
		// Only an admin names another tenant; a tenant operator naming one
		// is refused rather than ignored, so a write never lands in its own
		// tenant by accident.
		if !admin {
			return "", "", notFound, false
		}
		tenantID = reqTenant
	}
	if tools.IsOffRunOperatorIdentity(scopeID) {
		return "", "", notFound, false
	}
	if in.Scope == "agent" {
		if c.Agents == nil {
			return "", "", errBusiness(in.Op+": placing a credential for an agent is not available on this deployment", "The operator must run a build that wires the agent lookup."), false
		}
		if !c.Agents(ctx, tenantID, scopeID) {
			return "", "", notFound, false
		}
		return tenantID, scopeID, tools.Result{}, true
	}
	if c.Users == nil {
		return "", "", errBusiness(in.Op+": placing a credential for a user is not available on this deployment", "The operator must run a build with a store."), false
	}
	row, err := c.Users.UserGet(ctx, tenantID, scopeID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return "", "", notFound, false
		}
		return "", "", errFrom(in.Op+": "+err.Error(), err), false
	}
	if !row.ErasedAt.IsZero() {
		return "", "", notFound, false
	}
	return tenantID, scopeID, tools.Result{}, true
}

func (c *CredentialDef) execPlaceCreate(ctx context.Context, id credential.Identity, in credentialDefInput) (tools.Result, error) {
	if !credNameRe.MatchString(in.Name) {
		return errValidation("create: name must match ^[A-Za-z0-9_-]{1,128}$", ""), nil
	}
	if in.Backend != "" && in.Backend != credential.BackendInline {
		return errValidation(fmt.Sprintf("create: backend %q is not supported for a placement (use inline)", in.Backend), ""), nil
	}
	if in.Value == "" {
		return errValidation("create: value is required (the plaintext secret to encrypt)", ""), nil
	}
	if in.AllowedURLs == nil {
		return errValidation("create: allowed_urls is required on a credential placed for a user or an agent",
			"Name the URLs it may be sent to (https, or http on a host of LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST), e.g. the repositories it is for."), nil
	}
	allowed, uerr := c.Engine.NormalizeAllowedURLs(in.AllowedURLs)
	if uerr != nil {
		return errValidation("create: "+uerr.Error(), ""), nil
	}
	if in.Username != nil {
		if err := credential.ValidUsername(*in.Username); err != nil {
			return errValidation("create: "+err.Error(), ""), nil
		}
	}
	lendTo, lerr := credential.NormalizeLendTo(id.Scope, in.LendTo)
	if lerr != nil {
		return errValidation("create: "+lerr.Error(), "lend_to is taken only by a credential placed for an agent."), nil
	}
	var expires *time.Time
	if in.ExpiresAt != "" {
		t, perr := time.Parse(time.RFC3339, in.ExpiresAt)
		if perr != nil {
			return errValidation("create: expires_at must be RFC3339 (e.g. 2026-12-31T00:00:00Z)", ""), nil
		}
		expires = &t
	}
	if !c.Engine.InlineEnabled() {
		return errBusiness("create: inline credential storage is disabled", "The operator must set LOOMCYCLE_SECRET_KEY."), nil
	}
	placer := placerOf(ctx)
	row, err := c.recorded(ctx, func(m credential.Meta) audit.Event {
		reason := "placed"
		switch {
		case m.Replaced && m.ReplacedPlacement == "":
			// The engine lets a placement replace no other value of a member's.
			reason = "replaced_former_holder"
		case m.Replaced:
			reason = "rotated"
		}
		return withDroppedLend(credentialEvent(ctx, "credential_placed", id, placer, reason), m)
	}, nil, func(ctx context.Context) (credential.Meta, error) {
		return c.Engine.PlaceInlineLendTo(ctx, id, in.Value, expires, allowed, in.Username, placer, lendTo)
	})
	switch {
	case errors.Is(err, credential.ErrPlacementConflict):
		return errBusiness(fmt.Sprintf("create: conflict: %q in that %s scope was not placed by you", in.Name, id.Scope),
			"It is the "+id.Scope+"'s own credential, or another operator's placement; choose another name, or ask whoever placed it."), nil
	case err != nil:
		return credentialWriteFailure("create", err), nil
	}
	return jsonResult(storedMeta(row))
}

func (c *CredentialDef) execPlaceDelete(ctx context.Context, id credential.Identity) (tools.Result, error) {
	if id.Name == "" {
		return errValidation("delete: name is required", ""), nil
	}
	var found bool
	_, err := c.recorded(ctx, func(m credential.Meta) audit.Event {
		if m.PlacedBy == "" {
			return credentialEvent(ctx, "credential_deleted", id, "", "deleted_former_holder")
		}
		return credentialEvent(ctx, "credential_place_deleted", id, m.PlacedBy, "deleted_by_placer")
	}, nil, func(ctx context.Context) (m credential.Meta, err error) {
		if found, _, err = c.Engine.DeletePlaced(ctx, id); err == nil && !found {
			err = errNothingDeleted
		}
		return m, err
	})
	if errors.Is(err, errNothingDeleted) {
		err = nil
	}
	switch {
	case errors.Is(err, credential.ErrPlacementConflict):
		return errBusiness(fmt.Sprintf("delete: conflict: %q in that %s scope was not placed for it", id.Name, id.Scope),
			"Only a placed credential, or one a former holder of the agent stored, is deleted this way; its owner deletes its own."), nil
	case err != nil:
		return credentialWriteFailure("delete", err), nil
	}
	return jsonResult(map[string]any{"name": id.Name, "scope": id.Scope, "scope_id": id.ScopeID, "deleted": found})
}

// placerOf names the caller placing a credential: its principal's subject,
// else the plane's own identity (open mode, the stdio MCP).
func placerOf(ctx context.Context) string {
	if p, ok := auth.PrincipalFromContext(ctx); ok && p.Subject != "" {
		return p.Subject
	}
	if uid := tools.RunIdentity(ctx).UserID; uid != "" {
		return uid
	}
	return "operator"
}
