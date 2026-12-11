package store

import (
	"context"
	"encoding/json"
	"time"
)

// DesignSystemDefStore persists the DesignSystemDef substrate (RFC HM
// Amendment 4 §A4.9): a tenant's own FluidUI design systems, versioned per
// (tenant, name) with an active pointer per (tenant, name), as SkillDef.
//
// Unlike the older SkillDef reads, every read takes the tenant and matches
// it in the query: a design is used only inside its own tenant, and no read
// path returns another tenant's row, even by def_id.
type DesignSystemDefStore interface {
	// DesignSystemDefCreate appends row as the next version of
	// (row.TenantID, row.Name): one above the newest, in one transaction,
	// and returns it with Version and CreatedAt set.
	DesignSystemDefCreate(ctx context.Context, row DesignSystemDefRow) (DesignSystemDefRow, error)
	// DesignSystemDefGet returns the version defID of tenantID; *ErrNotFound
	// when it is missing or another tenant's.
	DesignSystemDefGet(ctx context.Context, tenantID, defID string) (DesignSystemDefRow, error)
	// DesignSystemDefListByName returns tenantID's versions of name, newest
	// first.
	DesignSystemDefListByName(ctx context.Context, tenantID, name string) ([]DesignSystemDefRow, error)
	// DesignSystemDefListNames summarises tenantID's names, by name.
	DesignSystemDefListNames(ctx context.Context, tenantID string) ([]DesignSystemDefNameSummary, error)
	// DesignSystemDefSetActive points (tenantID, name) at defID. It refuses
	// a defID that is not a live version of that tenant and name.
	DesignSystemDefSetActive(ctx context.Context, tenantID, name, defID, promotedByAgentID string) error
	// DesignSystemDefGetActive is the version (tenantID, name) points at;
	// *ErrNotFound when there is no pointer.
	DesignSystemDefGetActive(ctx context.Context, tenantID, name string) (DesignSystemDefRow, error)
	// DesignSystemDefListActive is every active version of tenantID, by
	// name: what a surface of the tenant may name.
	DesignSystemDefListActive(ctx context.Context, tenantID string) ([]DesignSystemDefRow, error)
	// DesignSystemDefSetRetired sets defID's retired flag. Retiring the
	// active version clears its pointer in the same transaction, so the
	// name resolves to nothing rather than to a retired design (the soft
	// reclaim AgentDef and SkillDef follow). *ErrNotFound when defID is not
	// tenantID's.
	DesignSystemDefSetRetired(ctx context.Context, tenantID, defID string, retired bool) error

	// Snapshot capture and restore, across every tenant. A restore inserts
	// what the target lacks and reports false for a row it already holds.
	SnapshotReadDesignSystemDefs(ctx context.Context) ([]DesignSystemDefRow, error)
	SnapshotReadDesignSystemDefActive(ctx context.Context) ([]DesignSystemDefActiveEntry, error)
	SnapshotRestoreDesignSystemDef(ctx context.Context, row DesignSystemDefRow) (bool, error)
	SnapshotRestoreDesignSystemDefActive(ctx context.Context, entry DesignSystemDefActiveEntry) (bool, error)
}

// DesignSystemDefRow is one version of a stored design. Definition is the
// whole design object as fluid.CheckStoredDesign compacted it; the store
// does not read it. ContentSHA256 is over the name and that body; the
// tenant is identity, not content, as on every def.
type DesignSystemDefRow struct {
	DefID            string          `json:"def_id"`
	TenantID         string          `json:"tenant_id,omitempty"`
	Name             string          `json:"name"`
	Version          int             `json:"version"`
	ParentDefID      string          `json:"parent_def_id,omitempty"`
	Definition       json.RawMessage `json:"definition"`
	Description      string          `json:"description,omitempty"`
	ContentSHA256    string          `json:"content_sha256"`
	CreatedAt        time.Time       `json:"created_at"`
	CreatedByAgentID string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID   string          `json:"created_by_run_id,omitempty"`
	Retired          bool            `json:"retired"`
}

// DesignSystemDefNameSummary is one stored design name of a tenant.
type DesignSystemDefNameSummary struct {
	Name             string    `json:"name"`
	VersionCount     int       `json:"version_count"`
	LiveVersionCount int       `json:"live_version_count"`
	LatestVersion    int       `json:"latest_version"`
	ActiveDefID      string    `json:"active_def_id,omitempty"`
	ActiveVersion    int       `json:"active_version,omitempty"`
	LastUpdated      time.Time `json:"last_updated"`
}

// DesignSystemDefActiveEntry is one active pointer.
type DesignSystemDefActiveEntry struct {
	TenantID          string    `json:"tenant_id,omitempty"`
	Name              string    `json:"name"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
}
