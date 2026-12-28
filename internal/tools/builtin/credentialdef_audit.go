package builtin

import (
	"context"
	"log/slog"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// recordSet writes the audit record of a stored secret. Taking over a placed
// one has its own record, which names the placer; there is one per change.
func (c *CredentialDef) recordSet(ctx context.Context, id credential.Identity, m credential.Meta) {
	switch {
	case m.ReplacedPlacement != "":
		// The owner's own write took over a placed credential (RFC ID part B).
		c.recordPlacementBy(ctx, "credential_place_deleted", id, m.ReplacedPlacement, "replaced_by_owner")
	case m.Replaced:
		c.recordCredential(ctx, "credential_set", id, "", "replaced")
	default:
		c.recordCredential(ctx, "credential_set", id, "", "created")
	}
}

// recordDelete writes the audit record of a delete, under the action family of
// what was deleted. m is the row the delete itself read. A refused delete
// is recorded for a key and an OAuth credential, whose other changes record
// their refusals too, and not for a secret, whose do not.
func (c *CredentialDef) recordDelete(ctx context.Context, id credential.Identity, m credential.Meta, found bool, err error) {
	if !found && err == nil {
		return
	}
	switch {
	case m.Usage == credential.UsageCrypto:
		c.recordKey(ctx, "crypto_key_delete", id, m.KeyType, m.CurrentVersion, err)
	case m.Usage == credential.UsageOAuth:
		c.recordOAuth(ctx, "oauth_delete", id, "", "", err)
	case err != nil:
	case m.PlacedBy != "":
		// The owner removed a credential placed for it (RFC ID part B).
		c.recordPlacementBy(ctx, "credential_place_deleted", id, m.PlacedBy, "deleted_by_owner")
	default:
		c.recordCredential(ctx, "credential_deleted", id, "", "deleted")
	}
}

// recordCredential writes the audit record of one change to a secret: who,
// from which run, and which credential. Never its value, a hash of it, or
// where it may be sent. placedBy is "" for one its owner wrote.
func (c *CredentialDef) recordCredential(ctx context.Context, action string, id credential.Identity, placedBy, reason string) {
	if c.Audit == nil {
		return
	}
	tenant, subject, suffix := auditActor(ctx)
	ev := audit.Event{
		Action: action, ActorTenant: tenant, ActorSubject: subject, ActorTokenSuffix: suffix,
		TargetTenant: id.TenantID, TargetName: id.Name,
		CredentialScope: id.Scope, CredentialPlacedBy: placedBy, CredentialReason: reason,
	}
	// In a run, the run and the agent that made the call.
	if run := tools.RunID(ctx); run != "" {
		ev.CredentialRunID, ev.CredentialAgent = run, tools.AgentName(ctx)
	}
	switch id.Scope {
	case "user":
		ev.TargetSubject = id.ScopeID
	case "agent":
		ev.CredentialAgent = id.ScopeID
	}
	c.writeAudit(ctx, ev)
}

// auditActor is who a credential, key or OAuth change is recorded as made by:
// the principal, else whoever started the run, else, outside a run, the
// caller's own identity. In a run that records nobody the subject is left
// empty. The user a run runs as is not the actor: a webhook's or an A2A
// peer's delivery names it, and nothing has checked the name.
func auditActor(ctx context.Context) (tenant, subject, tokenSuffix string) {
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		return p.TenantID, p.Subject, p.TokenSuffix
	}
	if owner := tools.AuthorACLOwner(ctx); owner != nil {
		return owner.TenantID, owner.Subject, ""
	}
	ident := tools.RunIdentity(ctx)
	if callInRun(ctx) {
		return ident.TenantID, "", ""
	}
	return ident.TenantID, ident.UserID, ""
}

// writeAudit records ev. The change it describes is already made, so a record
// that could not be written is logged, not returned.
func (c *CredentialDef) writeAudit(ctx context.Context, ev audit.Event) {
	if err := c.Audit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "credential change is not in the audit trail",
			"action", ev.Action, "tenant", ev.TargetTenant, "name", ev.TargetName, "err", err)
	}
}
