package store

import (
	"context"
	"time"
)

// Whose model configuration a layer is (ModelConfigRow.Scope). The scope is a
// column of its own because "" is a tenant (the shared one), so an empty
// tenant id cannot stand for the deployment.
const (
	ModelConfigDeployment = "deployment"
	ModelConfigTenant     = "tenant"
)

// ModelConfigKeep is how many revisions of one layer are kept.
const ModelConfigKeep = 50

// ModelConfigRow is one revision of a stored model configuration layer (RFC
// IU). Revisions of a layer count up from 1 and the highest is the one in
// force. Taking a layer away is a revision too, with the empty document as its
// body, so it can be undone like any other change.
type ModelConfigRow struct {
	Scope    string
	TenantID string // "" for the deployment's
	Revision int64
	// Body is the layer document (internal/modelconfig.Layer) as JSON.
	Body string
	// Action says what made it: "update", "delete", "restore" or "snapshot".
	Action    string
	CreatedBy string
	CreatedAt time.Time
}

// ModelConfigPolicyRow is what the operator lets one tenant change, where it
// differs from the deployment's defaults. Body is JSON holding only the fields
// set for this tenant.
type ModelConfigPolicyRow struct {
	TenantID  string
	Body      string
	UpdatedBy string
	UpdatedAt time.Time
}

// ModelConfigStore persists the model configuration layers and policies.
type ModelConfigStore interface {
	// ModelConfigAppend writes row as the revision after base, which must be
	// the layer's current one (0 for a layer with none), and returns it as
	// stored. *ErrConflict{Kind:"model_config"} when it is not: somebody else
	// changed the layer meanwhile. Revisions older than the last
	// ModelConfigKeep are dropped.
	ModelConfigAppend(ctx context.Context, row ModelConfigRow, base int64) (ModelConfigRow, error)
	// ModelConfigGet returns one revision, or the current one for revision 0.
	// *ErrNotFound{Kind:"model_config"} when there is none.
	ModelConfigGet(ctx context.Context, scope, tenantID string, revision int64) (ModelConfigRow, error)
	// ModelConfigCurrent returns the current revision of every layer, ordered
	// by scope and tenant.
	ModelConfigCurrent(ctx context.Context) ([]ModelConfigRow, error)
	// ModelConfigRevisions returns a layer's kept revisions, newest first.
	ModelConfigRevisions(ctx context.Context, scope, tenantID string) ([]ModelConfigRow, error)

	// ModelConfigPolicyList returns every tenant's policy, ordered by tenant.
	ModelConfigPolicyList(ctx context.Context) ([]ModelConfigPolicyRow, error)
	// ModelConfigPolicyGet returns *ErrNotFound{Kind:"model_config_policy"}
	// for a tenant with none.
	ModelConfigPolicyGet(ctx context.Context, tenantID string) (ModelConfigPolicyRow, error)
	// ModelConfigPolicyPut inserts or replaces the tenant's policy.
	ModelConfigPolicyPut(ctx context.Context, row ModelConfigPolicyRow) error
	// ModelConfigPolicyDelete reports whether there was one.
	ModelConfigPolicyDelete(ctx context.Context, tenantID string) (bool, error)
}
