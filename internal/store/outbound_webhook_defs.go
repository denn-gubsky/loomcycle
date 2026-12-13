package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// The two levels an OutboundWebhookDef is owned at (RFC HX D2). A tenant-level
// definition has an empty ScopeID; a user-level one names the user.
const (
	OutboundWebhookScopeTenant = "tenant"
	OutboundWebhookScopeUser   = "user"
)

// OutboundWebhookKey names one outbound webhook: a lineage of versions with
// one active pointer. The same Name at tenant level and at a user's level are
// two separate keys, each with its own versions.
type OutboundWebhookKey struct {
	TenantID string `json:"tenant_id,omitempty"`
	Scope    string `json:"scope"`
	ScopeID  string `json:"scope_id,omitempty"`
	Name     string `json:"name"`
}

// ValidateOutboundWebhookScope accepts scope "tenant" with an empty scopeID,
// or scope "user" with a non-empty one. Anything else would file a definition
// under a key no resolve ever reads, or a user-level one nobody owns.
func ValidateOutboundWebhookScope(scope, scopeID string) error {
	switch scope {
	case OutboundWebhookScopeTenant:
		if scopeID != "" {
			return fmt.Errorf("outbound_webhook_def: a tenant-level definition takes no scope_id (got %q)", scopeID)
		}
	case OutboundWebhookScopeUser:
		if scopeID == "" {
			return fmt.Errorf("outbound_webhook_def: a user-level definition needs the user's id as scope_id")
		}
	default:
		return fmt.Errorf("outbound_webhook_def: scope must be %q or %q, not %q", OutboundWebhookScopeTenant, OutboundWebhookScopeUser, scope)
	}
	return nil
}

// OutboundWebhookDefStore persists the OutboundWebhookDef substrate (RFC HX
// §3.3): an outbound webhook an agent calls, owned by a tenant or by one user
// of it, versioned per OutboundWebhookKey with an active pointer per key.
//
// Every read takes the tenant and matches it in the query, so no path returns
// another tenant's row, even by def_id. The definitions are authored outside
// a run only (RFC HX D3), so a row records the authoring principal's subject
// (CreatedBy) and no agent or run.
type OutboundWebhookDefStore interface {
	// OutboundWebhookDefCreate appends row as the next version of row.Key():
	// one above the newest, in one transaction, and returns it with Version
	// and CreatedAt set. The scope is checked by
	// ValidateOutboundWebhookScope.
	OutboundWebhookDefCreate(ctx context.Context, row OutboundWebhookDefRow) (OutboundWebhookDefRow, error)
	// OutboundWebhookDefGet returns the version defID of tenantID, at either
	// level; *ErrNotFound when it is missing or another tenant's.
	OutboundWebhookDefGet(ctx context.Context, tenantID, defID string) (OutboundWebhookDefRow, error)
	// OutboundWebhookDefListByName returns key's versions, newest first.
	OutboundWebhookDefListByName(ctx context.Context, key OutboundWebhookKey) ([]OutboundWebhookDefRow, error)
	// OutboundWebhookDefListNames summarises the names at one level of
	// tenantID (scope and scopeID as for a key), by name.
	OutboundWebhookDefListNames(ctx context.Context, tenantID, scope, scopeID string) ([]OutboundWebhookDefNameSummary, error)
	// OutboundWebhookDefSetActive points key at defID. It refuses a defID
	// that is not a live version of that exact key (tenant, level and name).
	// promotedBy is the promoting principal's subject.
	OutboundWebhookDefSetActive(ctx context.Context, key OutboundWebhookKey, defID, promotedBy string) error
	// OutboundWebhookDefGetActive is the version key points at; *ErrNotFound
	// when there is no pointer.
	OutboundWebhookDefGetActive(ctx context.Context, key OutboundWebhookKey) (OutboundWebhookDefRow, error)
	// OutboundWebhookDefListActive is every active version at one level of
	// tenantID, by name.
	OutboundWebhookDefListActive(ctx context.Context, tenantID, scope, scopeID string) ([]OutboundWebhookDefRow, error)
	// OutboundWebhookDefSetRetired sets defID's retired flag. Retiring the
	// active version clears its pointer in the same transaction, so the name
	// resolves to nothing (or falls back to tenant level) rather than to a
	// retired definition. *ErrNotFound when defID is not tenantID's.
	OutboundWebhookDefSetRetired(ctx context.Context, tenantID, defID string, retired bool) error
	// OutboundWebhookDefDelete hard-deletes the one version defID of
	// tenantID. As HookDefDelete does, it never leaves a dangling pointer: a
	// pointer at that version is deleted in the same transaction, so the key
	// then has no active version. Other versions stay. Returns whether a
	// version was deleted (false when defID is missing or another tenant's).
	OutboundWebhookDefDelete(ctx context.Context, tenantID, defID string) (bool, error)
	// OutboundWebhookDefResolve is the run-time lookup (RFC HX D2): the
	// active, non-retired version of name at userID's level when userID is
	// non-empty and one exists there, else at tenant level, else
	// *ErrNotFound. A caller whose run has no user, or must see tenant level
	// only (the _system user), passes userID "".
	OutboundWebhookDefResolve(ctx context.Context, tenantID, userID, name string) (OutboundWebhookDefRow, error)

	// Snapshot capture and restore, across every tenant. A restore inserts
	// what the target lacks and reports false for a row it already holds.
	SnapshotReadOutboundWebhookDefs(ctx context.Context) ([]OutboundWebhookDefRow, error)
	SnapshotReadOutboundWebhookDefActive(ctx context.Context) ([]OutboundWebhookDefActiveEntry, error)
	SnapshotRestoreOutboundWebhookDef(ctx context.Context, row OutboundWebhookDefRow) (bool, error)
	SnapshotRestoreOutboundWebhookDefActive(ctx context.Context, entry OutboundWebhookDefActiveEntry) (bool, error)
}

// OutboundWebhookDefRow is one version of an outbound webhook. Definition is
// the canonical JSON the authoring tool wrote; the store does not read it.
// ContentSHA256 is computed by the tool over the stored bytes, so the store
// keeps them byte for byte. Credentials appear in it by reference only
// ($cred:<name>, RFC HX D6), never as values.
type OutboundWebhookDefRow struct {
	DefID         string          `json:"def_id"`
	TenantID      string          `json:"tenant_id,omitempty"`
	Scope         string          `json:"scope"`
	ScopeID       string          `json:"scope_id,omitempty"`
	Name          string          `json:"name"`
	Version       int             `json:"version"`
	ParentDefID   string          `json:"parent_def_id,omitempty"`
	Definition    json.RawMessage `json:"definition"`
	Description   string          `json:"description,omitempty"`
	ContentSHA256 string          `json:"content_sha256"`
	CreatedAt     time.Time       `json:"created_at"`
	CreatedBy     string          `json:"created_by,omitempty"`
	Retired       bool            `json:"retired"`
}

// Key is the lineage the row is a version of.
func (r OutboundWebhookDefRow) Key() OutboundWebhookKey {
	return OutboundWebhookKey{TenantID: r.TenantID, Scope: r.Scope, ScopeID: r.ScopeID, Name: r.Name}
}

// OutboundWebhookDefNameSummary is one name at one level of a tenant.
type OutboundWebhookDefNameSummary struct {
	Name             string    `json:"name"`
	VersionCount     int       `json:"version_count"`
	LiveVersionCount int       `json:"live_version_count"`
	LatestVersion    int       `json:"latest_version"`
	ActiveDefID      string    `json:"active_def_id,omitempty"`
	LastUpdated      time.Time `json:"last_updated"`
}

// OutboundWebhookDefActiveEntry is one active pointer.
type OutboundWebhookDefActiveEntry struct {
	TenantID   string    `json:"tenant_id,omitempty"`
	Scope      string    `json:"scope"`
	ScopeID    string    `json:"scope_id,omitempty"`
	Name       string    `json:"name"`
	DefID      string    `json:"def_id"`
	PromotedAt time.Time `json:"promoted_at"`
	PromotedBy string    `json:"promoted_by,omitempty"`
}
