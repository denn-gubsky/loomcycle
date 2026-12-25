package connector

import "encoding/json"

// The ops of a ModelConfigRequest.
const (
	ModelConfigOpGet            = "get"
	ModelConfigOpUpdate         = "update"
	ModelConfigOpDelete         = "delete"
	ModelConfigOpRevisions      = "revisions"
	ModelConfigOpRestore        = "restore"
	ModelConfigOpTest           = "test"
	ModelConfigOpProviderModels = "provider_models"
	ModelConfigOpSetPolicy      = "set_policy"
)

// ModelConfigRequest is one call of Connector.ModelConfig.
type ModelConfigRequest struct {
	Op string `json:"op"`
	// Scope is whose layer: "tenant" (the default) or "deployment", which is an
	// admin's.
	Scope string `json:"scope,omitempty"`
	// Tenant is an admin's choice of tenant; for anyone else it is the caller's
	// own, and naming another is refused.
	Tenant string `json:"tenant,omitempty"`
	// BaseRevision is the revision the change was made from (update, delete,
	// restore). An update that is not a dry run must name it; anywhere it is
	// named, one that is no longer current is a conflict.
	BaseRevision *int64 `json:"base_revision,omitempty"`
	// Patch is a JSON merge patch (RFC 7396) of the layer (update). null takes
	// an entry out of the layer, back to what it inherits.
	Patch json.RawMessage `json:"patch,omitempty"`
	// DryRun answers what the change would do and stores nothing.
	DryRun bool `json:"dry_run,omitempty"`
	// Revision is the one to restore, or (revisions) the one to read in full.
	Revision int64 `json:"revision,omitempty"`
	// Provider and Model are what to test; without a provider, Model is an
	// alias. provider_models reads Provider only.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// Policy is what the tenant may change (set_policy, an admin's); null takes
	// the tenant's own policy away, and none at all is refused.
	Policy json.RawMessage `json:"policy,omitempty"`
}

// ModelConfigResult answers a ModelConfigRequest. Every op names the layer it
// was about; the rest is what the op returns.
type ModelConfigResult struct {
	Scope  string `json:"scope"`
	Tenant string `json:"tenant,omitempty"`
	// Revision is the layer's current revision, 0 when it was never set.
	Revision  int64  `json:"revision"`
	UpdatedAt string `json:"updated_at,omitempty"` // RFC 3339
	UpdatedBy string `json:"updated_by,omitempty"`
	// Layer is the stored document: what this layer changes, and nothing else.
	Layer json.RawMessage `json:"layer,omitempty"`
	// Effective is the configuration runs resolve against, each entry with the
	// layer that set it; Inherited is the same without this layer. Absent while
	// the stored configuration cannot be read (see Problems).
	Effective *ModelConfigView `json:"effective,omitempty"`
	Inherited *ModelConfigView `json:"inherited,omitempty"`
	// Providers are the ones a layer may name, and whose key each would use.
	Providers []ModelConfigProvider `json:"providers,omitempty"`
	// Agents are where the agents the tenant can run are routed under the
	// default user tier. AgentsTruncated: there are more than are listed.
	Agents          []ModelConfigAgent `json:"agents,omitempty"`
	AgentsTruncated bool               `json:"agents_truncated,omitempty"`
	// Policy is what the tenant may change; StoredPolicy the part of it an
	// admin set for this tenant alone.
	Policy       *ModelConfigPolicy `json:"policy,omitempty"`
	StoredPolicy json.RawMessage    `json:"stored_policy,omitempty"`
	// CanEdit: this caller may change the layer.
	CanEdit bool `json:"can_edit"`
	// Problems are the entries that cannot work now. Runs that need one are
	// refused with its message.
	Problems []ModelConfigIssue `json:"problems,omitempty"`

	// DryRun: nothing was stored. Changed: the change differs from what is
	// stored.
	DryRun  bool `json:"dry_run,omitempty"`
	Changed bool `json:"changed,omitempty"`
	// Warnings are what a change that is allowed may still get wrong.
	Warnings []ModelConfigIssue `json:"warnings,omitempty"`
	// Moves are the agents a change sends to another model, grouped.
	Moves []ModelConfigMove `json:"moves,omitempty"`

	Revisions []ModelConfigRevision `json:"revisions,omitempty"`
	Test      *ModelConfigTest      `json:"test,omitempty"`
	// Models are a provider's models that this layer may name.
	Models []string `json:"models,omitempty"`
}

// ModelConfigIssue is one entry, by its path in the document, and what is wrong
// with it. Tenant is set when a change of the deployment's breaks a tenant's.
type ModelConfigIssue struct {
	Path    string `json:"path"`
	Message string `json:"message"`
	Tenant  string `json:"tenant,omitempty"`
}

// ModelConfigView is one merged configuration. Source is yaml, deployment or
// tenant everywhere.
type ModelConfigView struct {
	Models    map[string]ModelConfigAlias    `json:"models"`
	Tiers     map[string]ModelConfigList     `json:"tiers"`
	UserTiers map[string]ModelConfigUserTier `json:"user_tiers"`

	ProviderPriority       []string           `json:"provider_priority"`
	ProviderPrioritySource string             `json:"provider_priority_source"`
	Defaults               ModelConfigDefault `json:"defaults"`
	Pricing                ModelConfigPricing `json:"pricing"`
}

// ModelConfigAlias is one model alias.
type ModelConfigAlias struct {
	Provider     string `json:"provider"`
	Model        string `json:"model,omitempty"`
	ModelPattern string `json:"model_pattern,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Source       string `json:"source"`
	Problem      string `json:"problem,omitempty"`
}

// ModelConfigList is the models of one tier.
type ModelConfigList struct {
	Candidates []ModelConfigCandidate `json:"candidates"`
	// ListOrder: they run in this order. Otherwise provider_priority orders
	// them, and one on a provider it leaves out never runs.
	ListOrder bool   `json:"list_order"`
	Source    string `json:"source"`
	Problem   string `json:"problem,omitempty"`
}

// ModelConfigCandidate is one model of a tier: Alias when the entry names one,
// and the provider and model it is now.
type ModelConfigCandidate struct {
	Alias    string `json:"alias,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// ModelOnly: the entry names its provider beside the alias, which gives it
	// the model alone. Only the YAML's aliases do that, so a layer that changes
	// the alias leaves the entry as it is.
	ModelOnly bool `json:"model_only,omitempty"`
}

// ModelConfigUserTier is one user tier. A tier it does not list runs the
// library's.
type ModelConfigUserTier struct {
	Tiers               map[string]ModelConfigList `json:"tiers"`
	ProviderPriority    []string                   `json:"provider_priority,omitempty"`
	FallbackOnError     bool                       `json:"fallback_on_error"`
	MaxFallbackAttempts int                        `json:"max_fallback_attempts,omitempty"`
	RetryAttempts       int                        `json:"retry_attempts,omitempty"`
	RateLimitCooldownMs int                        `json:"rate_limit_cooldown_ms,omitempty"`
	Source              string                     `json:"source"`
}

// ModelConfigDefault is the model of an agent that names none.
type ModelConfigDefault struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Source   string `json:"source"`
	Problem  string `json:"problem,omitempty"`
}

// ModelConfigPricing is the prices by provider/model. A tenant's own apply to
// the calls its own key paid for; the rest are the operator's.
type ModelConfigPricing struct {
	Currency string                      `json:"currency,omitempty"`
	Models   map[string]ModelConfigPrice `json:"models"`
}

// ModelConfigPrice is one price, per million tokens unless the field says
// otherwise.
type ModelConfigPrice struct {
	Input           float64 `json:"input,omitempty"`
	Output          float64 `json:"output,omitempty"`
	CacheWrite      float64 `json:"cache_write,omitempty"`
	CacheWriteLong  float64 `json:"cache_write_long,omitempty"`
	CacheRead       float64 `json:"cache_read,omitempty"`
	PerMinute       float64 `json:"per_minute,omitempty"`
	PerMillionChars float64 `json:"per_million_chars,omitempty"`
	PerPiece        float64 `json:"per_piece,omitempty"`
	ImageInput      float64 `json:"image_input,omitempty"`
	ImageOutput     float64 `json:"image_output,omitempty"`
	Currency        string  `json:"currency,omitempty"`
	Source          string  `json:"source"`
}

// Whose key a provider's calls would use (ModelConfigProvider.Key).
const (
	ModelConfigKeyNone     = "none" // the provider needs none
	ModelConfigKeyTenant   = "tenant"
	ModelConfigKeyOperator = "operator"
	ModelConfigKeyMissing  = "missing"
)

// ModelConfigProvider is a provider a layer may name.
type ModelConfigProvider struct {
	ID     string `json:"id"`
	Driver string `json:"driver"`
	// Key is whose key the tenant's runs would use; KeyName the credential name
	// that would hold the tenant's own.
	Key     string `json:"key"`
	KeyName string `json:"key_name,omitempty"`
	// Reachable is the last check of the provider; absent before the first. A
	// provider the operator has no working key for is reachable to a tenant with
	// its own.
	Reachable *bool `json:"reachable,omitempty"`
	// Own: the tenant added it, and only its own key goes there.
	Own bool `json:"own,omitempty"`
	// Refused is why the policy keeps the tenant from naming it.
	Refused string `json:"refused,omitempty"`
}

// ModelConfigAgent is where one agent runs. Fixed: it names a concrete model or
// carries its own list, so a change of tiers and aliases does not move it.
type ModelConfigAgent struct {
	Name     string `json:"name"`
	Tier     string `json:"tier,omitempty"`
	Alias    string `json:"alias,omitempty"`
	Fixed    bool   `json:"fixed,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Problem  string `json:"problem,omitempty"`
}

// ModelConfigMove is a group of agents a change sends from one first choice to
// another, under one user tier. From or To is empty when there is none; Reason
// then says why the runs are refused after the change.
type ModelConfigMove struct {
	UserTier string   `json:"user_tier,omitempty"`
	From     string   `json:"from,omitempty"` // provider/model
	To       string   `json:"to,omitempty"`
	Reason   string   `json:"reason,omitempty"`
	Agents   []string `json:"agents"`
}

// ModelConfigPolicy is what the operator lets a tenant change.
type ModelConfigPolicy struct {
	SelfService  bool     `json:"self_service"`
	Providers    []string `json:"providers"`
	Models       []string `json:"models"`
	OwnProviders bool     `json:"own_providers"`
	OperatorKey  string   `json:"operator_key"` // allow | deny
}

// ModelConfigRevision is one stored version of a layer. Layer is filled when
// the request named the revision.
type ModelConfigRevision struct {
	Revision  int64           `json:"revision"`
	Action    string          `json:"action"`
	CreatedAt string          `json:"created_at,omitempty"`
	CreatedBy string          `json:"created_by,omitempty"`
	Layer     json.RawMessage `json:"layer,omitempty"`
}

// ModelConfigTest is the answer of one short call to a model.
type ModelConfigTest struct {
	OK       bool   `json:"ok"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Key is whose key paid.
	Key          string  `json:"key,omitempty"`
	Answer       string  `json:"answer,omitempty"`
	Error        string  `json:"error,omitempty"`
	DurationMS   int64   `json:"duration_ms"`
	InputTokens  int     `json:"input_tokens,omitempty"`
	OutputTokens int     `json:"output_tokens,omitempty"`
	Cost         float64 `json:"cost,omitempty"`
	Currency     string  `json:"currency,omitempty"`
}
