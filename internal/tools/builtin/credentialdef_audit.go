package builtin

import (
	"context"
	"errors"
	"log/slog"
	"reflect"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// errAuditUnavailable refuses a change whose audit record could not be written.
var errAuditUnavailable = errors.New("the audit record of this change could not be written")

// errNothingDeleted settles a delete that was recorded and then found another
// had made it first. The caller is answered with deleted false, no error.
var errNothingDeleted = errors.New("nothing was deleted")

// recorded makes one change to a credential with its audit record written
// ahead: event is what the record says of the change the engine is about to
// make (credential.WithRecordAhead), written with change_status "intent". A
// record that cannot be written refuses the change (errAuditUnavailable). A
// change that then does not happen, or finds nothing left to do, leaves a
// second record, "failed", so the trail never claims one that was not made; an
// intent alone is a change that was. One that stopped after the authorization
// server revoked the grant is "partial", with grants_revoked.
//
// A change tried again as a different one gets an intent of its own once the
// first is settled; when that cannot be written the change is refused, and the
// first is settled again as the operation ends.
//
// refused is the one record of a change the engine refused before it came to
// an intent; nil, or an answer of false, for a kind whose refusals are not
// recorded. It is given what change returned.
func (c *CredentialDef) recorded(ctx context.Context, event func(credential.Meta) audit.Event, refused func(credential.Meta) (audit.Event, bool),
	change func(context.Context) (credential.Meta, error)) (credential.Meta, error) {
	return c.recordedRevoking(ctx, event, refused, new(bool), change)
}

// recordedRevoking is recorded for a change that may revoke an OAuth grant
// and then go on: it sets *revoked as soon as the server did, so that the
// record of what is then given up says so even when the change goes on as
// another one.
func (c *CredentialDef) recordedRevoking(ctx context.Context, event func(credential.Meta) audit.Event, refused func(credential.Meta) (audit.Event, bool),
	revoked *bool, change func(context.Context) (credential.Meta, error)) (credential.Meta, error) {
	if c.Audit == nil {
		return change(ctx)
	}
	var intent *audit.Event
	told := false // the revocation is in the trail already
	settle := func(why error) error {
		ev := *intent
		ev.ChangeStatus = audit.ChangeFailed
		// Of the OAuth credential only: what a change went on with after it
		// was replaced had no grant, or one that was not revoked.
		if ev.OAuthScope != "" && !told && (*revoked || errors.Is(why, credential.ErrGrantRevoked)) {
			ev.ChangeStatus, ev.ChangeCounts = audit.ChangePartial, map[string]int{"grants_revoked": 1}
		}
		if ev.CryptoScope != "" {
			ev.CryptoOutcome = "failed"
		}
		if ev.OAuthScope != "" {
			ev.OAuthOutcome = "failed"
		}
		err := c.Audit.Record(ev)
		if err != nil {
			slog.ErrorContext(ctx, "audit: a credential change that was not made, or not all of it, stands in the audit trail as made",
				"action", ev.Action, "status", ev.ChangeStatus, "tenant", ev.TargetTenant, "name", ev.TargetName, "err", err)
		}
		return err
	}
	m, err := change(credential.WithRecordAhead(ctx, func(m credential.Meta) error {
		ev := event(m)
		ev.ChangeStatus = audit.ChangeIntent
		if intent != nil {
			if reflect.DeepEqual(*intent, ev) {
				return nil // the same change, tried again
			}
			if settle(nil) != nil {
				return errAuditUnavailable
			}
			told = *revoked
		}
		intent = &ev
		if err := c.Audit.Record(ev); err != nil {
			slog.ErrorContext(ctx, "audit: a credential change was refused because its audit record could not be written",
				"action", ev.Action, "tenant", ev.TargetTenant, "name", ev.TargetName, "err", err)
			return errAuditUnavailable
		}
		return nil
	}))
	switch {
	case err == nil && !m.Unchanged:
	case intent != nil:
		// Also when the intent's own write answered an error: one of several
		// sinks, or a store that answered too late, may still hold it.
		_ = settle(err) // logged there
	case err != nil && refused != nil:
		if ev, ok := refused(m); ok {
			c.writeAudit(ctx, ev)
		}
	}
	return m, err
}

// setEvent is the audit record of a stored secret. Taking over a placed one
// has its own record, which names the placer; there is one per change.
func setEvent(ctx context.Context, id credential.Identity, m credential.Meta) audit.Event {
	switch {
	case m.ReplacedPlacement != "":
		// The owner's own write took over a placed credential (RFC ID part B).
		return withDroppedLend(credentialEvent(ctx, "credential_place_deleted", id, m.ReplacedPlacement, "replaced_by_owner"), m)
	case m.Replaced:
		return withDroppedLend(credentialEvent(ctx, "credential_set", id, "", "replaced"), m)
	}
	return credentialEvent(ctx, "credential_set", id, "", "created")
}

// withDroppedLend is ev, of a stored secret, naming the lend the write ended:
// the caller may not have said so, and the children it named lose the
// credential.
func withDroppedLend(ev audit.Event, m credential.Meta) audit.Event {
	ev.CredentialLendDropped = m.DroppedLend
	if m.DroppedLender != nil {
		ev.CredentialLendDroppedBy = m.DroppedLender.Subject
	}
	return ev
}

// storedMeta is the answer to a stored secret: its metadata, and the lend the
// write ended.
func storedMeta(m credential.Meta) map[string]any {
	out := credentialMeta(m, "stored")
	if len(m.DroppedLend) > 0 {
		out["lend_to_dropped"] = m.DroppedLend
	}
	return out
}

// deleteEvent is the audit record of a delete, under the action family of what
// is deleted. m is the row the delete itself read.
func deleteEvent(ctx context.Context, id credential.Identity, m credential.Meta) audit.Event {
	switch {
	case m.Usage == credential.UsageCrypto:
		return keyEvent(ctx, "crypto_key_delete", id, m.KeyType, m.CurrentVersion)
	case m.Usage == credential.UsageOAuth:
		return oauthEvent(ctx, "oauth_delete", id, "", "")
	case m.PlacedBy != "":
		// The owner removed a credential placed for it (RFC ID part B).
		return credentialEvent(ctx, "credential_place_deleted", id, m.PlacedBy, "deleted_by_owner")
	}
	return credentialEvent(ctx, "credential_deleted", id, "", "deleted")
}

// deleteRefused is the record of a refused delete: of a key and an OAuth
// credential, whose other changes record their refusals too, and not of a
// secret, whose do not.
func deleteRefused(ctx context.Context, id credential.Identity) func(credential.Meta) (audit.Event, bool) {
	return func(m credential.Meta) (audit.Event, bool) {
		return refusedEvent(deleteEvent(ctx, id, m)), m.Usage == credential.UsageCrypto || m.Usage == credential.UsageOAuth
	}
}

// refusedEvent is ev, a key's or an OAuth credential's, for a change refused.
func refusedEvent(ev audit.Event) audit.Event {
	if ev.CryptoScope != "" {
		ev.CryptoOutcome = "refused"
	} else {
		ev.OAuthOutcome = "refused"
	}
	return ev
}

// credentialEvent is the audit record of one change to a secret: who, from
// which run, and which credential. Never its value, a hash of it, or where it
// may be sent. placedBy is "" for one its owner wrote.
func credentialEvent(ctx context.Context, action string, id credential.Identity, placedBy, reason string) audit.Event {
	ev := changeEvent(ctx, action, id)
	ev.CredentialScope, ev.CredentialPlacedBy, ev.CredentialReason = id.Scope, placedBy, reason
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
	return ev
}

// changeEvent is what the record of every credential, key and OAuth change
// says: the action, who makes it and as what, and the credential's name.
func changeEvent(ctx context.Context, action string, id credential.Identity) audit.Event {
	tenant, subject, suffix := auditActor(ctx)
	return audit.Event{Action: action, ActorTenant: tenant, ActorSubject: subject, ActorTokenSuffix: suffix, ActorClass: actorClass(ctx),
		TargetTenant: id.TenantID, TargetName: id.Name}
}

// actorClass is the caller's class as a definition's promoter is recorded
// (tools.AuthorDefPromoter), with an admin told from a tenant's operator: the
// record is also read by the tenant whose credential an admin changed.
func actorClass(ctx context.Context) string {
	class := tools.AuthorDefPromoter(ctx).Class
	if class == store.DefPromoterOperator && isOperatorAdmin(ctx) {
		return "admin"
	}
	return class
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

// writeAudit records a refusal, best-effort: a miss is logged, not returned.
func (c *CredentialDef) writeAudit(ctx context.Context, ev audit.Event) {
	if err := c.Audit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "audit: a refused credential change could not be recorded",
			"action", ev.Action, "tenant", ev.TargetTenant, "name", ev.TargetName, "err", err)
	}
}
