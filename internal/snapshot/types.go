// Package snapshot implements the v0.8.17 runtime-state capture
// envelope. Capture() reads every section the
// pause-resume-snapshot RFC defines (agent_defs, agent_def_active,
// memory, channels, evaluations, paused_runs, interaction_history)
// into a single JSON envelope; HTTP handlers + the CLI consume the
// resulting *store.SnapshotRow to persist + export.
//
// The Memory section's `embedding` field is locked at v1.0 with the
// optional shape defined in doc-internal/rfcs/semantic-memory.md
// § "Snapshot integration". In Phase 1 (this package) every memory
// entry's embedding is null because the Phase 2 vector ops haven't
// landed yet; the shape ships now so the v1.0 → v1.1 migration
// is avoidable when vector lands. See memory_embedding.go.
package snapshot

import (
	"encoding/json"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// SchemaVersion is the outer envelope version. Bumped only when a
// structurally breaking change lands; per-section schemas evolve
// independently via the additive-fields rule (see
// doc-internal/rfcs/pause-resume-snapshot.md § "Forward-compat
// additive-fields rule").
const SchemaVersion = 1

// SectionVersion is the wire-stable per-section version string.
// Today every section is at "1.0"; PR 3 (export/restore) builds a
// per-section migration registry keyed on these strings.
const SectionVersion = "1.0"

// Envelope is the full snapshot JSON shape. Marshalled by Capture()
// and stored in snapshots.json_content. The outer shape pins:
//
//	{
//	  "schema_version": 1,
//	  "created_at": "...",
//	  "sections": {
//	    "agent_defs":         { "version": "1.0", "entries": [...] },
//	    "agent_def_active":   { "version": "1.0", "entries": [...] },
//	    "memory":             { "version": "1.0", "entries": [...] },
//	    "channels":           { "version": "1.0", "config":  [...], "messages": [...], "cursors": [...] },
//	    "evaluations":        { "version": "1.0", "entries": [...] },
//	    "paused_runs":        { "version": "1.0", "entries": [...] },
//	    "interaction_history":{ "version": "1.0", "since_ts": "...", "events": [...] }  // optional
//	  }
//	}
type Envelope struct {
	SchemaVersion int       `json:"schema_version"`
	CreatedAt     time.Time `json:"created_at"`
	Sections      Sections  `json:"sections"`
	// Checksum is an OPTIONAL "sha256:<hex>" digest over the canonical JSON
	// bytes of the Sections object (exp7 I4). Additive + backward-compatible:
	// Export stamps it, Restore verifies it ONLY when present — snapshots
	// captured before this field (no checksum) still restore unchanged.
	// omitempty keeps pre-checksum readers byte-identical and lets the
	// human-only ExportPretty path omit it.
	Checksum string `json:"checksum,omitempty"`
}

// Sections is the named section map. Each field is the section's
// declared shape; the per-section version field is the migration
// anchor (PR 3 reads it to dispatch into the registry).
type Sections struct {
	// Users and TokenLimits restore first: nothing references them by foreign
	// key, but the users must be in place before a token is re-minted, and the
	// budgets before a resumed run makes its next call.
	Users       UsersSection       `json:"users"`
	TokenLimits TokenLimitsSection `json:"token_limits"`
	// WalkGroups are the shared limits on team walks (RFC JR), restored before
	// the queued walks that wait in them.
	WalkGroups WalkGroupsSection `json:"walk_groups"`
	// ACL is the RFC EY access control: rule lists, groups, memberships and
	// bindings. Restored right after the users and before anything a resumed
	// or re-queued run does, because those runs are re-narrowed by their
	// caller's CURRENT set — a set the restore had not brought back yet would
	// resume them on the target's rows instead of the source's.
	ACL ACLSection `json:"acl"`
	// OAuthCredentials is the config of every OAuth credential (RFC GB), and
	// nothing sealed: restored without a grant, before the definitions that
	// name them. Present only when there is one (omitempty), so a capture
	// without any is byte-identical to one taken before the section existed.
	OAuthCredentials *OAuthCredentialsSection `json:"oauth_credentials,omitempty"`
	// TenantTelemetry is every tenant's own trace export policy, naming its
	// header credential but never carrying it. Present only when there is
	// one (omitempty), like OAuthCredentials.
	TenantTelemetry *TenantTelemetrySection `json:"tenant_telemetry,omitempty"`
	// ModelConfig is the model configuration stored while the service ran
	// (RFC IU). Present only when there is some (omitempty).
	ModelConfig *ModelConfigSection `json:"model_config,omitempty"`
	// Deployment is the stored deployment id (RFC IF Q3b), which a restore
	// adopts, and whether code authoring is closed by default (RFC JF), which
	// it sets. Present only when one is stored (omitempty).
	Deployment     *DeploymentSection    `json:"deployment,omitempty"`
	AgentDefs      AgentDefsSection      `json:"agent_defs"`
	AgentDefActive AgentDefActiveSection `json:"agent_def_active"`
	SkillDefs      SkillDefsSection      `json:"skill_defs"`
	SkillDefActive SkillDefActiveSection `json:"skill_def_active"`
	// DesignSystemDefs are the tenants' stored FluidUI design systems (RFC
	// HM Amendment 4 §A4.9). Present only when a tenant stored one, so a
	// snapshot of a host without them reads as it did before.
	DesignSystemDefs      *DesignSystemDefsSection      `json:"design_system_defs,omitempty"`
	DesignSystemDefActive *DesignSystemDefActiveSection `json:"design_system_def_active,omitempty"`
	TeamDefs              TeamDefsSection               `json:"team_defs"`
	TeamDefActive         TeamDefActiveSection          `json:"team_def_active"`
	// HookDefs travel with the definitions that name them, so a restored
	// agent or team is gated the way it was.
	HookDefs           HookDefsSection           `json:"hook_defs"`
	HookDefActive      HookDefActiveSection      `json:"hook_def_active"`
	MCPServerDefs      MCPServerDefsSection      `json:"mcp_server_defs"`
	MCPServerDefActive MCPServerDefActiveSection `json:"mcp_server_def_active"`
	// VolumeDefs carry each dynamic volume's name and mode, never its host
	// path: lookup trusts a stored path at run time, so restore derives it
	// under the target's own dynamic root and creates the empty directory.
	// Before the defs and runs that bind a volume by name.
	VolumeDefs VolumeDefsSection `json:"volume_defs"`
	// Workspaces carry each workspace's row, never its files (RFC GW P12):
	// restored after the runs that own them, every row lost until its
	// worker lists it.
	Workspaces WorkspacesSection `json:"workspaces"`
	// Memory-backend and document-source defs name an endpoint the target
	// dials and an env var whose value is sent there, so restore re-runs the
	// authoring validators on every body. Both precede memory: a routing def
	// is in place before the data routed through it, and before any resumed
	// run makes its first Memory or Document call.
	MemoryBackendDefs      MemoryBackendDefsSection      `json:"memory_backend_defs"`
	MemoryBackendDefActive MemoryBackendDefActiveSection `json:"memory_backend_def_active"`
	DocSourceDefs          DocSourceDefsSection          `json:"document_source_defs"`
	DocSourceDefActive     DocSourceDefActiveSection     `json:"document_source_def_active"`
	// A2A peer and server-card defs hold no secret: a peer's auth names a
	// per-run credential key, a card's security schemes are public
	// descriptions. Restore re-runs the authoring validators on every body,
	// because a peer endpoint is something the target will dial.
	A2AAgentDefs           A2AAgentDefsSection           `json:"a2a_agent_defs"`
	A2AAgentDefActive      A2AAgentDefActiveSection      `json:"a2a_agent_def_active"`
	A2AServerCardDefs      A2AServerCardDefsSection      `json:"a2a_server_card_defs"`
	A2AServerCardDefActive A2AServerCardDefActiveSection `json:"a2a_server_card_def_active"`
	Memory                 MemorySection                 `json:"memory"`
	// MemoryPending is the consolidation queue's UNDRAINED rows: adds that
	// were accepted but not yet consolidated. It is read BEFORE memory at
	// capture (a row that drains between the two reads is then in both, a
	// duplicate, never in neither) and restored after it, un-drained, so the
	// target's consolidator picks the rows up. The per-target watermark and
	// lease (memory_cursors) do not travel.
	MemoryPending MemoryPendingSection `json:"memory_pending"`
	Channels      ChannelsSection      `json:"channels"`
	ChannelDefs   ChannelDefsSection   `json:"channel_defs"`
	// WebhookDefs lose their literal user_credentials values at capture, as
	// schedules do; a def that lost any travels disabled.
	WebhookDefs      WebhookDefsSection      `json:"webhook_defs"`
	WebhookDefActive WebhookDefActiveSection `json:"webhook_def_active"`
	// OutboundWebhookDefs are the outbound webhooks agents call (RFC HX),
	// tenant- and user-level. Present only when a tenant stored one, so a
	// snapshot of a host without them reads as it did before.
	OutboundWebhookDefs      *OutboundWebhookDefsSection      `json:"outbound_webhook_defs,omitempty"`
	OutboundWebhookDefActive *OutboundWebhookDefActiveSection `json:"outbound_webhook_def_active,omitempty"`
	// ScheduleDefs carry each def's run state inside its entry, so a fire
	// count can never travel without its def or a def without its count.
	// Literal user_credentials values are stripped at capture.
	ScheduleDefs      ScheduleDefsSection      `json:"schedule_defs"`
	ScheduleDefActive ScheduleDefActiveSection `json:"schedule_def_active"`
	Evaluations       EvaluationsSection       `json:"evaluations"`
	PausedRuns        PausedRunsSection        `json:"paused_runs"`
	// QueuedRuns are the runs waiting for a run slot. A paused runtime starts
	// none of them, so the set is stable while it is paused.
	QueuedRuns         QueuedRunsSection          `json:"queued_runs"`
	InteractionHistory *InteractionHistorySection `json:"interaction_history,omitempty"`
	// SqlMem is the optional RFC AA Phase-3e SQL Memory facet — a logical dump
	// of every durable per-scope SQL database. Present only when the runtime has
	// SQL Memory enabled at capture time (the pointer is omitempty); a snapshot
	// taken without it, or restored into a reader that predates it, sees the
	// section absent (back-compat, like interaction_history).
	SqlMem *SqlMemSection `json:"sqlmem,omitempty"`
	// Dirents is the Path tree: the names documents, memory entries and volume
	// mounts are found by. Restored LAST, after everything a name can point at
	// (documents live in memory + sqlmem, mounts in volume_defs), so a name
	// whose target did not arrive is recognised and not restored.
	Dirents DirentsSection `json:"dirents"`
	// CaptureFindings reports what the capture carried that an operator should
	// act on — a literal-looking credential in a definition (headers, URLs,
	// stdio env/command/args), and a paused run found parked on a pending
	// interrupt, which travels without it. Inside
	// Sections so the integrity checksum covers it. Present only when there is
	// at least one finding (omitempty), so a capture with none is byte-identical
	// to one taken before the section existed; an older reader ignores it.
	CaptureFindings *CaptureFindingsSection `json:"capture_findings,omitempty"`
}

// CaptureFindingsSection lists the capture's findings. Restore writes nothing
// from it; it re-emits each entry as a warning, so the operator on the target
// learns which definitions still carry a literal.
type CaptureFindingsSection struct {
	Version string                `json:"version"`
	Entries []CaptureFindingEntry `json:"entries"`
}

// CaptureFindingEntry names WHERE a finding is — never the value, a prefix of
// it, its length or a hash of it.
type CaptureFindingEntry struct {
	// Section is the envelope section holding the row ("mcp_server_defs").
	Section  string `json:"section"`
	TenantID string `json:"tenant_id,omitempty"`
	// Name is the row's name (a def's or channel's name, a paused run's id).
	Name  string `json:"name"`
	DefID string `json:"def_id,omitempty"`
	// Field is the path to the value inside the row, e.g.
	// "body.headers.Authorization".
	Field string `json:"field"`
	// Detector says which rule matched: a credential rule for a literal value
	// ("secret-pattern" for a secret-shaped value, "credential-header-name" /
	// "credential-env-name" for a header or stdio env entry whose name marks
	// it as a credential, and the like), or "pending-interrupt" for a paused
	// run with a pending interrupt (Field "interrupts"). findings.go holds the
	// full list.
	Detector string `json:"detector"`
}

// UsersSection carries every tenant's user identity rows.
type UsersSection struct {
	Version string      `json:"version"`
	Entries []UserEntry `json:"entries"`
	// Bootstraps are the tenant_bootstraps markers: every tenant that ever
	// had a user, including one whose users were all deleted. A marker is
	// what refuses a second owner bootstrap of such a tenant, and the
	// users rows alone cannot re-derive it for a tenant that has none, so
	// without this a snapshot round trip would re-arm that bootstrap.
	// Additive and optional: a snapshot written before it has no field, and
	// its restore re-derives markers only from the users rows it creates
	// (UserCreate writes one), so an emptied tenant in such a snapshot is
	// not marked on the target.
	Bootstraps []TenantBootstrapEntry `json:"bootstraps,omitempty"`
	// UnlinkedAccounts are the provider accounts that were unlinked from a
	// user. No identity travels, so every user's first sign-in on the target
	// links the account its gate names; without this an unlinked one would be
	// linked again there. Additive and optional, as Bootstraps is.
	UnlinkedAccounts []UnlinkedAccountEntry `json:"unlinked_accounts,omitempty"`
}

// UnlinkedAccountEntry mirrors a user_identity_unlinks row. It holds no secret
// and only ever refuses a sign-in.
type UnlinkedAccountEntry struct {
	TenantID        string    `json:"tenant_id,omitempty"`
	Gate            string    `json:"gate"`
	Issuer          string    `json:"issuer,omitempty"`
	ExternalSubject string    `json:"external_subject"`
	Subject         string    `json:"subject"`
	UnlinkedAt      time.Time `json:"unlinked_at"`
	ByOperator      bool      `json:"by_operator,omitempty"`
	LandedBy        string    `json:"landed_by,omitempty"`
}

// TenantBootstrapEntry mirrors a tenant_bootstraps row. It holds no secret.
type TenantBootstrapEntry struct {
	TenantID string `json:"tenant_id,omitempty"`
	// At is when the tenant first had a user; zero when the source did not
	// know (a sqlite backfill), and then the target stamps its restore time.
	At  time.Time `json:"at"`
	Via string    `json:"via,omitempty"`
}

// UserEntry mirrors a users row. It holds no secret. AccessMode and Status
// travel because a re-minted token's grantable scopes are derived from the
// row: a user lost on restore would be re-created with the default
// access_mode, which widens an isolated user.
type UserEntry struct {
	TenantID    string    `json:"tenant_id,omitempty"`
	Subject     string    `json:"subject"`
	DisplayName string    `json:"display_name,omitempty"`
	AccessMode  string    `json:"access_mode"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	CreatedBy   string    `json:"created_by,omitempty"`
	// ErasedAt is set for an erasure's tombstone, which is restored as one:
	// never re-enabled, renamed, or its subject id registered again.
	ErasedAt *time.Time `json:"erased_at,omitempty"`
}

// ACLSection carries every tenant's RFC EY rows. None holds a secret: a rule
// list names resources and verbs, a membership or binding names a subject, a
// group or a token DEFINITION id (never a bearer). The per-tenant acl_version
// counter does not travel; each restored row bumps the target's own.
type ACLSection struct {
	Version  string            `json:"version"`
	Lists    []ACLListEntry    `json:"lists"`
	Groups   []ACLGroupEntry   `json:"groups"`
	Members  []ACLMemberEntry  `json:"members"`
	Bindings []ACLBindingEntry `json:"bindings"`
}

// ACLListEntry mirrors an acl_defs row. The content hash and catalog version
// do not travel: the target re-validates the rules against its own catalog
// and computes both, so a list it cannot enforce is refused, not stored inert.
type ACLListEntry struct {
	TenantID    string          `json:"tenant_id,omitempty"`
	Name        string          `json:"name"`
	Version     int             `json:"version"`
	Rules       json.RawMessage `json:"rules"`
	Description string          `json:"description,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
	CreatedBy   string          `json:"created_by,omitempty"`
	// RetiredAt is set on a retired list; a later write un-retires it, so
	// it travels like a live one.
	RetiredAt *time.Time `json:"retired_at,omitempty"`
}

// ACLGroupEntry mirrors a user_groups row. ExternalID marks a group an
// identity provider manages (RFC FA); it is an id there, not a credential.
type ACLGroupEntry struct {
	TenantID    string    `json:"tenant_id,omitempty"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	ExternalID  string    `json:"external_id,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	CreatedBy   string    `json:"created_by,omitempty"`
}

// ACLMemberEntry mirrors a user_group_members edge: MemberID (a subject, or a
// group name) is a member of Group.
type ACLMemberEntry struct {
	TenantID   string    `json:"tenant_id,omitempty"`
	Group      string    `json:"group"`
	MemberKind string    `json:"member_kind"`
	MemberID   string    `json:"member_id"`
	AddedAt    time.Time `json:"added_at"`
	AddedBy    string    `json:"added_by,omitempty"`
}

// ACLBindingEntry mirrors an acl_bindings row. A token binding names a token
// DEFINITION id; the token itself never travels (operator_token_defs is
// never-snapshot), so on another deployment such a binding matches nothing
// until a token with that def id exists there — which only a restore in place
// gives back.
type ACLBindingEntry struct {
	BindingID   string     `json:"binding_id"`
	TenantID    string     `json:"tenant_id,omitempty"`
	ACL         string     `json:"acl"`
	SubjectKind string     `json:"subject_kind"`
	SubjectID   string     `json:"subject_id,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	CreatedBy   string     `json:"created_by,omitempty"`
	RetiredAt   *time.Time `json:"retired_at,omitempty"`

	// ExceptGroups is the binding's exemptions (RFC HT D1); absent in a
	// snapshot taken before them, which restores as no exemption.
	ExceptGroups []string `json:"except_groups,omitempty"`
}

// WalkGroupsSection carries every walk group.
type WalkGroupsSection struct {
	Version string           `json:"version"`
	Entries []WalkGroupEntry `json:"entries"`
}

// WalkGroupEntry is one walk group.
type WalkGroupEntry struct {
	TenantID   string    `json:"tenant_id,omitempty"`
	Name       string    `json:"name"`
	MaxRunning int       `json:"max_running"`
	UpdatedAt  time.Time `json:"updated_at"`
	UpdatedBy  string    `json:"updated_by,omitempty"`
}

// WalkPlaceEntry is a queued team walk's place in its group.
type WalkPlaceEntry struct {
	Group      string `json:"group"`
	ChunkScope string `json:"chunk_scope,omitempty"`
	ChunkID    string `json:"chunk_id,omitempty"`
}

// TokenLimitsSection carries every per-scope token budget and, optionally, the
// month-to-date usage those budgets are enforced against.
type TokenLimitsSection struct {
	Version string            `json:"version"`
	Entries []TokenLimitEntry `json:"entries"`
	// UsageMTD is present when the source had any usage this month. Without it
	// a tenant at 90% of its budget on the source would start near 0% on the
	// target.
	UsageMTD *UsageMTDBlock `json:"usage_mtd,omitempty"`
}

// TokenLimitEntry mirrors a token_limits row. The tiers stay pointers: an
// unset tier (no ceiling) is not the same as a ceiling of 0, and omitempty on
// a pointer drops only nil.
type TokenLimitEntry struct {
	TenantID  string    `json:"tenant_id,omitempty"`
	Scope     string    `json:"scope"`
	ScopeID   string    `json:"scope_id,omitempty"`
	SoftLimit *int64    `json:"soft_limit,omitempty"`
	HardLimit *int64    `json:"hard_limit,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by,omitempty"`
}

// UsageMTDBlock is the minimum the budget tracker needs from the source: one
// token total per (tenant, user) for one UTC month. There are deliberately no
// costs, providers, models, key sources or timestamps — this is budget state,
// not billing data, and the per-call ledger never travels.
type UsageMTDBlock struct {
	// Month is the UTC month start the totals cover.
	Month   time.Time       `json:"month"`
	Entries []UsageMTDEntry `json:"entries"`
}

// UsageMTDEntry is one (tenant, user) month-to-date total. UserID is "" for
// runs with no user. Only non-zero totals are carried.
type UsageMTDEntry struct {
	TenantID string `json:"tenant_id,omitempty"`
	UserID   string `json:"user_id,omitempty"`
	Tokens   int64  `json:"tokens"`
}

// AgentDefsSection wraps the list of every agent_defs row.
type AgentDefsSection struct {
	Version string          `json:"version"`
	Entries []AgentDefEntry `json:"entries"`
}

// AgentDefEntry mirrors store.AgentDefRow with stable JSON field
// names. Kept distinct from the store type so the snapshot envelope
// can evolve independently — adding a field here doesn't require
// adding it to the store struct, and vice versa.
type AgentDefEntry struct {
	DefID string `json:"def_id"`
	// TenantID is the RFC N tenant-isolation axis. Carried through the snapshot
	// so a multi-tenant capture→restore preserves each def's owning tenant;
	// without it every def collapsed to the shared "" tenant on restore
	// (cross-tenant disclosure + same-name active-pointer collisions). Additive
	// (omitempty) — older snapshots restore with an empty tenant as before.
	TenantID               string          `json:"tenant_id,omitempty"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// ContentSHA256 — v0.9.x deterministic hash of the agent's content-
	// bearing fields. Empty on snapshots captured before v0.9.x; the
	// boot-time backfill in cmd/loomcycle/main.go computes the hash for
	// rows restored without one on the next startup. Additive field
	// (omitempty); restoring older snapshots into newer readers works
	// without a section-version bump.
	ContentSHA256 string `json:"content_sha256,omitempty"`
	// OperatorAuthored records whether an OPERATOR wrote this definition.
	//
	// Carried through the snapshot because losing it is a silent DEMOTION:
	// the flag gates the widened prompt-expansion families, so a restore that
	// dropped it would leave an operator's own definitions unable to resolve
	// bindings that worked before the capture — a working def broken by an
	// operation that is supposed to preserve it.
	//
	// Additive (omitempty): an older snapshot restores as not-operator-authored,
	// which is the same safe direction the column default takes.
	OperatorAuthored bool `json:"operator_authored,omitempty"`
	// CodeAuthorClass is who stored the code the version carries (RFC JF 5.3).
	// Additive: absent restores as not known, never as an operator's.
	CodeAuthorClass string `json:"code_author_class,omitempty"`
}

// AgentDefActiveSection wraps the active-pointer entries.
type AgentDefActiveSection struct {
	Version string                `json:"version"`
	Entries []AgentDefActiveEntry `json:"entries"`
}

type AgentDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"` // RFC N — see AgentDefEntry.TenantID
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2). Additive: nil —
	// an older snapshot, or a pointer promoted before it was recorded —
	// restores a pointer whose holder is unknown, never one held by nobody.
	Promoter *DefPromoterEntry `json:"promoter,omitempty"`
}

// SkillDefsSection mirrors AgentDefsSection. v0.8.22.
type SkillDefsSection struct {
	Version string          `json:"version"`
	Entries []SkillDefEntry `json:"entries"`
}

// SkillDefEntry mirrors AgentDefEntry. Same field set; the
// definition payload's JSON schema (body / description /
// tools) is owned by the SkillDef tool.
type SkillDefEntry struct {
	DefID                  string          `json:"def_id"`
	TenantID               string          `json:"tenant_id,omitempty"` // RFC N — see AgentDefEntry.TenantID
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// ContentSHA256 — see AgentDefEntry.ContentSHA256.
	ContentSHA256 string `json:"content_sha256,omitempty"`
}

// SkillDefActiveSection mirrors AgentDefActiveSection.
type SkillDefActiveSection struct {
	Version string                `json:"version"`
	Entries []SkillDefActiveEntry `json:"entries"`
}

type SkillDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"` // RFC N — see AgentDefEntry.TenantID
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2). Additive: nil —
	// an older snapshot, or a pointer promoted before it was recorded —
	// restores a pointer whose holder is unknown, never one held by nobody.
	Promoter *DefPromoterEntry `json:"promoter,omitempty"`
}

// TeamDefsSection mirrors SkillDefsSection.
type TeamDefsSection struct {
	Version string         `json:"version"`
	Entries []TeamDefEntry `json:"entries"`
}

// TeamDefEntry mirrors SkillDefEntry. Same field set; the
// definition payload (an opaque workflow graph) is owned by the
// TeamDef tool.
type TeamDefEntry struct {
	DefID                  string          `json:"def_id"`
	TenantID               string          `json:"tenant_id,omitempty"` // RFC N — see AgentDefEntry.TenantID
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// ContentSHA256 — see AgentDefEntry.ContentSHA256.
	ContentSHA256 string `json:"content_sha256,omitempty"`
	// OperatorAuthored — see AgentDefEntry.OperatorAuthored. It matters more
	// here: a team node's prompt is expanded under this flag, so a demoted
	// TeamDef stops resolving the bindings its own nodes were written around.
	OperatorAuthored bool `json:"operator_authored,omitempty"`
	// CodeAuthorClass is who stored the code the version carries (RFC JF 5.3).
	// Additive: absent restores as not known, never as an operator's.
	CodeAuthorClass string `json:"code_author_class,omitempty"`
}

// TeamDefActiveSection mirrors SkillDefActiveSection.
type TeamDefActiveSection struct {
	Version string               `json:"version"`
	Entries []TeamDefActiveEntry `json:"entries"`
}

type TeamDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"` // RFC N — see AgentDefEntry.TenantID
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is the promoting caller's confinement, which an armed
	// subscription's walks run under (see store.TeamDefPromoter). Additive: an
	// older snapshot has none and restores a pointer whose walks run fully
	// confined until the team is promoted again — never unrestricted.
	Promoter *TeamDefPromoterEntry `json:"promoter,omitempty"`
}

// DefPromoterEntry mirrors a recorded store.DefPromoter: who made a
// definition's version active and the plane they made it on (RFC HP §2).
// Only a recorded promoter has an entry, so its absence is "unknown".
type DefPromoterEntry struct {
	// Subject is the promoter (ids only); nil is a promote nobody made.
	Subject *authz.SubjectRef `json:"subject,omitempty"`
	Class   string            `json:"class"`
}

// TeamDefPromoterEntry mirrors store.TeamDefPromoter.
type TeamDefPromoterEntry struct {
	OperatorKeyRestricted bool `json:"operator_key_restricted"`
	Isolated              bool `json:"isolated"`
	// ACLOwner is whose access-control set binds the subscription's walks
	// (store.TeamDefPromoter.ACLOwner); ids only.
	ACLOwner *authz.SubjectRef `json:"acl_owner,omitempty"`
	// ACLOwnerRecorded says ACLOwner was recorded — so a nil one means
	// "nobody's set", not "unknown". Positive on purpose: a snapshot from
	// before the owner was recorded has neither field and restores a pointer
	// whose owner is unknown, as the store reads one promoted before 0121.
	ACLOwnerRecorded bool `json:"acl_owner_recorded,omitempty"`
	// Class is the promoter's class (store.TeamDefPromoter.Class, RFC HP).
	// "" — an older snapshot — restores a pointer whose holder is unknown.
	Class string `json:"class,omitempty"`
}

// HookDefsSection mirrors TeamDefsSection. Additive: an older snapshot has no
// such section and restores with no HookDefs.
type HookDefsSection struct {
	Version string         `json:"version"`
	Entries []HookDefEntry `json:"entries"`
}

// HookDefEntry mirrors store.HookDefRow; the definition payload (a hooks.Def)
// is owned by the HookDef tool.
type HookDefEntry struct {
	DefID            string          `json:"def_id"`
	TenantID         string          `json:"tenant_id,omitempty"`
	Name             string          `json:"name"`
	Version          int             `json:"version"`
	ParentDefID      string          `json:"parent_def_id,omitempty"`
	Definition       json.RawMessage `json:"definition"`
	Description      string          `json:"description,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	CreatedByAgentID string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID   string          `json:"created_by_run_id,omitempty"`
	Retired          bool            `json:"retired"`
	ContentSHA256    string          `json:"content_sha256,omitempty"`
	// CodeAuthorClass — see AgentDefEntry.CodeAuthorClass.
	CodeAuthorClass string `json:"code_author_class,omitempty"`
}

// HookDefActiveSection mirrors TeamDefActiveSection.
type HookDefActiveSection struct {
	Version string               `json:"version"`
	Entries []HookDefActiveEntry `json:"entries"`
}

type HookDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2). Additive: nil —
	// an older snapshot, or a pointer promoted before it was recorded —
	// restores a pointer whose holder is unknown, never one held by nobody.
	Promoter *DefPromoterEntry `json:"promoter,omitempty"`
}

// MCPServerDefsSection mirrors SkillDefsSection. v0.9.x dynamic MCP
// server registration substrate. Additive snapshot section — pre-
// v0.9.x readers don't know about it; pre-v0.9.x snapshots restored
// to v0.9.x readers find this section empty.
type MCPServerDefsSection struct {
	Version string              `json:"version"`
	Entries []MCPServerDefEntry `json:"entries"`
}

// MCPServerDefEntry mirrors AgentDefEntry / SkillDefEntry. The
// definition payload schema (transport / url / headers / description
// / discovered_tools) is owned by the MCPServerDef tool.
type MCPServerDefEntry struct {
	DefID                  string          `json:"def_id"`
	TenantID               string          `json:"tenant_id,omitempty"` // RFC N — see AgentDefEntry.TenantID
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// ContentSHA256 — see AgentDefEntry.ContentSHA256.
	ContentSHA256 string `json:"content_sha256,omitempty"`
}

// MCPServerDefActiveSection mirrors SkillDefActiveSection.
type MCPServerDefActiveSection struct {
	Version string                    `json:"version"`
	Entries []MCPServerDefActiveEntry `json:"entries"`
}

type MCPServerDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"` // RFC N — see AgentDefEntry.TenantID
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2). Additive: nil —
	// an older snapshot, or a pointer promoted before it was recorded —
	// restores a pointer whose holder is unknown, never one held by nobody.
	Promoter *DefPromoterEntry `json:"promoter,omitempty"`
}

// ScheduleDefsSection carries every tenant's schedule defs, each with its run
// state.
type ScheduleDefsSection struct {
	Version string             `json:"version"`
	Entries []ScheduleDefEntry `json:"entries"`
}

// ScheduleDefEntry mirrors a schedule_defs row. Definition is the stored body
// with its literal user_credentials values removed (a value that is a
// reference, like $cred:<name> or ${...}, stays); StrippedCredentials names
// the keys that were removed, and a def that lost any is carried with
// enabled:false. The owning tenant and the body's execution tenant_id and
// confinement bits (operator_key_restricted, isolated) travel verbatim.
type ScheduleDefEntry struct {
	DefID                  string          `json:"def_id"`
	TenantID               string          `json:"tenant_id,omitempty"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// StrippedCredentials is a list of KEYS, never values.
	StrippedCredentials []string `json:"stripped_credentials,omitempty"`
	// RunState is absent for a def that never had one (never promoted).
	RunState *ScheduleRunStateEntry `json:"run_state,omitempty"`
	// ActiveRuns are the def's started, unfinished runs (RFC DZ). A run that
	// was running when the snapshot was taken travels as a paused run; its
	// row here lets the target's reconciler finish it — record its outcome,
	// dispatch its hooks — when the relaunched run ends.
	ActiveRuns []ScheduleActiveRunEntry `json:"active_runs,omitempty"`
}

// ScheduleActiveRunEntry mirrors a schedule_active_runs row.
type ScheduleActiveRunEntry struct {
	RunID     string    `json:"run_id"`
	SlotAt    time.Time `json:"slot_at"`
	CatchUp   bool      `json:"catch_up,omitempty"`
	StartedAt time.Time `json:"started_at"`
	ClaimedBy string    `json:"claimed_by,omitempty"`
}

// ScheduleRunStateEntry mirrors a schedule_run_state row. FireCount is always
// written: it is what keeps a max_fires budget spent across the move.
type ScheduleRunStateEntry struct {
	NextRunAt   time.Time  `json:"next_run_at"`
	LastRunAt   *time.Time `json:"last_run_at,omitempty"`
	LastRunID   string     `json:"last_run_id,omitempty"`
	LastStatus  string     `json:"last_status,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	PausedUntil *time.Time `json:"paused_until,omitempty"`
	FireCount   int        `json:"fire_count"`
	// CatchUpUntil marks a catch-up backlog being drained (RFC DZ), so its
	// last slot is still a catch-up slot on the target.
	CatchUpUntil *time.Time `json:"catch_up_until,omitempty"`
}

// ScheduleDefActiveSection mirrors the other active-pointer sections.
type ScheduleDefActiveSection struct {
	Version string                   `json:"version"`
	Entries []ScheduleDefActiveEntry `json:"entries"`
}

type ScheduleDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2). Additive: nil —
	// an older snapshot, or a pointer promoted before it was recorded —
	// restores a pointer whose holder is unknown, never one held by nobody.
	Promoter *DefPromoterEntry `json:"promoter,omitempty"`
}

// WebhookDefsSection carries every tenant's webhook defs.
type WebhookDefsSection struct {
	Version string            `json:"version"`
	Entries []WebhookDefEntry `json:"entries"`
}

// WebhookDefEntry mirrors a webhook_defs row. Definition is the stored body
// with its literal user_credentials values removed (a reference, like
// $cred:<name> or ${...}, stays); StrippedCredentials names the keys that
// were removed, and a def that lost any is carried with enabled:false. The
// signing-secret and bearer env NAMES, the owning tenant, the body's
// execution tenant_id and its confinement bits travel verbatim.
type WebhookDefEntry struct {
	DefID                  string          `json:"def_id"`
	TenantID               string          `json:"tenant_id,omitempty"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
	// StrippedCredentials is a list of KEYS, never values.
	StrippedCredentials []string `json:"stripped_credentials,omitempty"`
}

// WebhookDefActiveSection mirrors the other active-pointer sections.
type WebhookDefActiveSection struct {
	Version string                  `json:"version"`
	Entries []WebhookDefActiveEntry `json:"entries"`
}

type WebhookDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2). Additive: nil —
	// an older snapshot, or a pointer promoted before it was recorded —
	// restores a pointer whose holder is unknown, never one held by nobody.
	Promoter *DefPromoterEntry `json:"promoter,omitempty"`
}

// A2AAgentDefsSection carries every tenant's A2A peer defs.
type A2AAgentDefsSection struct {
	Version string             `json:"version"`
	Entries []A2AAgentDefEntry `json:"entries"`
}

// A2AAgentDefEntry mirrors an a2a_agent_defs row. The body's
// auth.bearer_credential_ref is a per-run credential KEY, not a value.
type A2AAgentDefEntry struct {
	DefID                  string          `json:"def_id"`
	TenantID               string          `json:"tenant_id,omitempty"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
}

type A2AAgentDefActiveSection struct {
	Version string                   `json:"version"`
	Entries []A2AAgentDefActiveEntry `json:"entries"`
}

type A2AAgentDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2). Additive: nil —
	// an older snapshot, or a pointer promoted before it was recorded —
	// restores a pointer whose holder is unknown, never one held by nobody.
	Promoter *DefPromoterEntry `json:"promoter,omitempty"`
}

// A2AServerCardDefsSection carries every tenant's A2A server-card defs.
type A2AServerCardDefsSection struct {
	Version string                  `json:"version"`
	Entries []A2AServerCardDefEntry `json:"entries"`
}

// A2AServerCardDefEntry mirrors an a2a_server_card_defs row. The body's
// security_schemes are public descriptions; sign_with_key_env is an env NAME.
type A2AServerCardDefEntry struct {
	DefID                  string          `json:"def_id"`
	TenantID               string          `json:"tenant_id,omitempty"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
}

type A2AServerCardDefActiveSection struct {
	Version string                        `json:"version"`
	Entries []A2AServerCardDefActiveEntry `json:"entries"`
}

type A2AServerCardDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2). Additive: nil —
	// an older snapshot, or a pointer promoted before it was recorded —
	// restores a pointer whose holder is unknown, never one held by nobody.
	Promoter *DefPromoterEntry `json:"promoter,omitempty"`
}

// VolumeDefsSection carries every tenant's persistent dynamic volumes.
type VolumeDefsSection struct {
	Version string           `json:"version"`
	Entries []VolumeDefEntry `json:"entries"`
}

// VolumeDefEntry is a volume_defs row minus its definition's path. There is
// deliberately no path field, and none may be added: the stored path is a
// filesystem grant lookup hands to agents verbatim, so restore derives it on
// the target from (tenant, name) alone. A hand-edited envelope that adds one
// is decoded into this struct, which drops it.
type VolumeDefEntry struct {
	TenantID  string    `json:"tenant_id,omitempty"`
	Name      string    `json:"name"`
	Mode      string    `json:"mode"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Creator is who created the volume (store.VolumeDefRow.Creator).
	// Additive: absent from an older snapshot, and for a volume whose creator
	// was not recorded, which restores as unknown.
	Creator *DefPromoterEntry `json:"creator,omitempty"`
}

// MemoryBackendDefsSection carries every tenant's memory-backend defs.
type MemoryBackendDefsSection struct {
	Version string                  `json:"version"`
	Entries []MemoryBackendDefEntry `json:"entries"`
}

// MemoryBackendDefEntry mirrors a memory_backend_defs row. The body's
// config.api_key_env and tenancy_strategy.env_pattern are env-var NAMES,
// carried as written and never resolved; config.base_url is an endpoint.
type MemoryBackendDefEntry struct {
	DefID                  string          `json:"def_id"`
	TenantID               string          `json:"tenant_id,omitempty"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
}

type MemoryBackendDefActiveSection struct {
	Version string                        `json:"version"`
	Entries []MemoryBackendDefActiveEntry `json:"entries"`
}

type MemoryBackendDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2). Additive: nil —
	// an older snapshot, or a pointer promoted before it was recorded —
	// restores a pointer whose holder is unknown, never one held by nobody.
	Promoter *DefPromoterEntry `json:"promoter,omitempty"`
}

// DocSourceDefsSection carries every tenant's document-source defs.
type DocSourceDefsSection struct {
	Version string              `json:"version"`
	Entries []DocSourceDefEntry `json:"entries"`
}

// DocSourceDefEntry mirrors a document_source_defs row, with the same
// env-NAME and endpoint fields as a memory-backend def.
type DocSourceDefEntry struct {
	DefID                  string          `json:"def_id"`
	TenantID               string          `json:"tenant_id,omitempty"`
	Name                   string          `json:"name"`
	Version                int             `json:"version"`
	ParentDefID            string          `json:"parent_def_id,omitempty"`
	Definition             json.RawMessage `json:"definition"`
	Description            string          `json:"description,omitempty"`
	CreatedAt              time.Time       `json:"created_at"`
	CreatedByAgentID       string          `json:"created_by_agent_id,omitempty"`
	CreatedByRunID         string          `json:"created_by_run_id,omitempty"`
	Retired                bool            `json:"retired"`
	BootstrappedFromStatic bool            `json:"bootstrapped_from_static"`
}

type DocSourceDefActiveSection struct {
	Version string                    `json:"version"`
	Entries []DocSourceDefActiveEntry `json:"entries"`
}

type DocSourceDefActiveEntry struct {
	Name              string    `json:"name"`
	TenantID          string    `json:"tenant_id,omitempty"`
	DefID             string    `json:"def_id"`
	PromotedAt        time.Time `json:"promoted_at"`
	PromotedByAgentID string    `json:"promoted_by_agent_id,omitempty"`
	// Promoter is who made the version active (RFC HP §2). Additive: nil —
	// an older snapshot, or a pointer promoted before it was recorded —
	// restores a pointer whose holder is unknown, never one held by nobody.
	Promoter *DefPromoterEntry `json:"promoter,omitempty"`
}

// MemorySection wraps memory rows. Each entry carries an optional
// `embedding` field — null in Phase 1 (vector ops not yet shipped),
// populated in Phase 2. The field's presence-and-nil shape is the
// load-bearing forward-compat contract: snapshots written by Phase 1
// readers carry the field as null; Phase 2 readers populate it; old
// readers that don't know about embedding ignore the field
// gracefully (Go's encoding/json drops unknown fields).
type MemorySection struct {
	Version string        `json:"version"`
	Entries []MemoryEntry `json:"entries"`
	// Previous carries each key's one previous value (RFC HW §3.7), so a
	// restore can still undo an overwrite or a delete. omitempty and no
	// version bump, as for the temporal fields below: an older reader drops
	// it, and an older snapshot restores with no previous values.
	Previous []MemoryPreviousEntry `json:"previous,omitempty"`
}

// MemoryPreviousEntry is one memory_prev row: the value a key held before its
// last overwrite or delete, with the times a restore keeps.
type MemoryPreviousEntry struct {
	TenantID        string          `json:"tenant_id,omitempty"`
	Scope           string          `json:"scope"`
	ScopeID         string          `json:"scope_id"`
	Key             string          `json:"key"`
	Value           json.RawMessage `json:"value"`
	ExpiresAt       *time.Time      `json:"expires_at,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
	SetAt           time.Time       `json:"set_at"`
	ReplacedAt      time.Time       `json:"replaced_at"`
	Deleted         bool            `json:"deleted,omitempty"`
	Origin          string          `json:"origin,omitempty"`
	Class           string          `json:"class,omitempty"`
	SourceSessionID string          `json:"source_session_id,omitempty"`
	SourceRunID     string          `json:"source_run_id,omitempty"`
	ObservedAt      *time.Time      `json:"observed_at,omitempty"`
	ValidAt         *time.Time      `json:"valid_at,omitempty"`
	InvalidAt       *time.Time      `json:"invalid_at,omitempty"`
}

// MemoryEntry mirrors store.MemorySnapshotEntry with the additional
// `embedding` field. CreatedAt / UpdatedAt come from MemorySnapshotEntry's
// embedded MemoryEntry. ExpiresAt is omitted when zero (no TTL).
type MemoryEntry struct {
	// TenantID is the row's isolation axis (RFC BL). omitempty so a
	// single-tenant snapshot stays byte-identical to a pre-RFC-BL one, and a
	// snapshot written before the column existed decodes to "" (the legacy
	// tenant) on restore — the graceful cross-version path.
	TenantID  string          `json:"tenant_id,omitempty"`
	Scope     string          `json:"scope"`
	ScopeID   string          `json:"scope_id"`
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	ExpiresAt *time.Time      `json:"expires_at,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
	// The bi-temporal columns: when the remembered thing was SAID
	// (ObservedAt) and when it became / stopped being true in the world
	// (ValidAt / InvalidAt). Carried so a snapshot round trip does not
	// silently undate every fact — before these existed here, capture read
	// them from nothing and restore inserted nothing, so a restored corpus
	// answered "undated" for rows that were correctly dated at the source.
	//
	// Pointers with omitempty, matching ExpiresAt and following the
	// tenant_id/embedding precedent: an undated row adds no bytes (a
	// single-tenant undated snapshot stays byte-identical to a pre-change
	// one), and a snapshot written before the fields existed decodes them as
	// nil → the zero instant → undated, which is the honest answer. Deliberately
	// NOT a section-version bump: bumping would make an older reader reject
	// the whole memory section with ErrSnapshotVersionTooNew, trading a
	// graceful degrade (older reader drops the unknown fields, exactly as it
	// does today) for a hard restore failure.
	ObservedAt *time.Time               `json:"observed_at,omitempty"`
	ValidAt    *time.Time               `json:"valid_at,omitempty"`
	InvalidAt  *time.Time               `json:"invalid_at,omitempty"`
	Embedding  *MemoryEmbeddingSnapshot `json:"embedding"` // explicit null when nil; see memory_embedding.go
}

// MemoryPendingSection carries every tenant's undrained consolidation-queue
// rows.
type MemoryPendingSection struct {
	Version string               `json:"version"`
	Entries []MemoryPendingEntry `json:"entries"`
}

// MemoryPendingEntry is one undrained memory_pending row. There is no
// drained_at: only undrained rows are captured, and a restored row is always
// work still to do. There is no lease or claim either — a row carries none;
// the per-target lease lives in memory_cursors, which never travels. Payload
// is the queued conversation the consolidator will read: user data, carried
// as written.
type MemoryPendingEntry struct {
	ID              string          `json:"id"`
	TenantID        string          `json:"tenant_id,omitempty"`
	Scope           string          `json:"scope"`
	ScopeID         string          `json:"scope_id"`
	Payload         json.RawMessage `json:"payload"`
	Origin          string          `json:"origin,omitempty"`
	SourceSessionID string          `json:"source_session_id,omitempty"`
	SourceRunID     string          `json:"source_run_id,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
}

// DirentsSection carries every Path-tree entry: every tenant's, every scope's
// tree.
type DirentsSection struct {
	Version string        `json:"version"`
	Entries []DirentEntry `json:"entries"`
}

// DirentEntry mirrors one dirents row, keyed by its full coordinate (tenant,
// scope, scope_id, parent_path, name). A name holds no secret: resource_ref is
// a pointer — a document id, a memory key in the entry's own tree, a volume
// name — never content. ScopeID is empty for tenant scope, where the tenant
// carries the identity; the three keying planes differ here (SQL Memory repeats
// the tenant as the scope id, and stores tenant "" as "default"), and the entry
// carries the dirent plane's coordinates verbatim.
type DirentEntry struct {
	TenantID    string          `json:"tenant_id,omitempty"`
	Scope       string          `json:"scope"`
	ScopeID     string          `json:"scope_id,omitempty"`
	ParentPath  string          `json:"parent_path"`
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	ResourceRef json.RawMessage `json:"resource_ref"`
	CreatedAt   time.Time       `json:"created_at"`
	UpdatedAt   time.Time       `json:"updated_at"`
}

// ChannelsSection wraps channels config + messages + cursors. Channel
// config (declared channels list from operator yaml) lives in the
// snapshot so a restore on a different machine knows what channels
// existed; the operator on the new machine reconciles against their
// own yaml.
type ChannelsSection struct {
	Version  string                `json:"version"`
	Config   []ChannelConfigEntry  `json:"config"`
	Messages []ChannelMessageEntry `json:"messages"`
	Cursors  []ChannelCursorEntry  `json:"cursors"`
}

// ChannelConfigEntry mirrors the operator-yaml shape that loomcycle
// validates per-channel. Captured at snapshot time so restore on a
// different host has the operator-declared shape to reconcile
// against.
type ChannelConfigEntry struct {
	Name              string   `json:"name"`
	Description       string   `json:"description,omitempty"`
	Scope             string   `json:"scope"`
	TTLSeconds        int      `json:"ttl_seconds,omitempty"`
	MaxMessages       int      `json:"max_messages,omitempty"`
	AllowedPublishers []string `json:"allowed_publishers,omitempty"`
}

type ChannelMessageEntry struct {
	ID                string          `json:"id"`
	Channel           string          `json:"channel"`
	Scope             string          `json:"scope"`
	ScopeID           string          `json:"scope_id"`
	Payload           json.RawMessage `json:"payload"`
	PublishedAt       time.Time       `json:"published_at"`
	ExpiresAt         *time.Time      `json:"expires_at,omitempty"`
	VisibleAt         *time.Time      `json:"visible_at,omitempty"`
	PublishedByUserID string          `json:"published_by_user_id,omitempty"`
	// TenantID is the tenant the row is stored under; "" (omitted) is the
	// shared tenant, so a tenant-less entry from an older snapshot restores
	// there as it always did.
	TenantID string `json:"tenant_id,omitempty"`
	// Origin, HookTenant and RequestedVisibleAt carry a message awaiting its
	// channel's hooks across a restore: without them the restored message
	// would lose the definition that governs it and the delivery time its
	// publisher asked for.
	Origin             string     `json:"origin,omitempty"`
	HookTenant         string     `json:"hook_tenant,omitempty"`
	RequestedVisibleAt *time.Time `json:"requested_visible_at,omitempty"`
}

type ChannelCursorEntry struct {
	Channel string `json:"channel"`
	// TenantID is the keyspace the subscriber's cursor lives in, and part of
	// the cursor's key. Without it every restored cursor landed in the shared
	// "" tenant: two tenants' cursors on one (channel, scope, scope_id)
	// collapsed into one, the other silently dropped, and each tenant's
	// subscriber resumed from a position that was not its own. "" (omitted)
	// is the operator layer, where a cursor from an older snapshot still
	// restores.
	TenantID string `json:"tenant_id,omitempty"`
	Scope    string `json:"scope"`
	ScopeID  string `json:"scope_id"`
	// Subscriber is the cursor's reader (RFC HL §1.1): "" (omitted) is the
	// shared cursor, where a cursor from an older snapshot restores; a
	// listening run's own cursor travels with it, so a run restored on
	// another instance listens on from where it was.
	Subscriber string    `json:"subscriber,omitempty"`
	Cursor     string    `json:"cursor"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// ChannelDefsSection carries the runtime-created channel definitions (the
// `channels` table; yaml-declared channels travel in ChannelsSection.Config
// and are never written back). Without it a restore brought back a runtime
// channel's messages and cursors but not the channel: a held channel stopped
// holding, a hooked channel's messages awaiting its hooks were dropped at
// their deadline as undeclared, and its limits reverted to defaults.
// Additive: an older snapshot has no such section and restores no
// definitions, as before.
type ChannelDefsSection struct {
	Version string            `json:"version"`
	Entries []ChannelDefEntry `json:"entries"`
}

// ChannelDefEntry mirrors store.ChannelRow. A channel definition is mutable
// and unversioned, so (tenant_id, name) is its whole identity.
type ChannelDefEntry struct {
	Name string `json:"name"`
	// TenantID is the owning tenant; "" (omitted) is the operator layer, the
	// owner of a global channel every tenant reads.
	TenantID    string `json:"tenant_id,omitempty"`
	Description string `json:"description,omitempty"`
	Scope       string `json:"scope"`
	Semantic    string `json:"semantic"`
	DefaultTTL  int    `json:"default_ttl,omitempty"`
	MaxMessages int    `json:"max_messages,omitempty"`
	Publisher   string `json:"publisher,omitempty"`
	Period      string `json:"period,omitempty"`
	Hold        bool   `json:"hold,omitempty"`
	// Hooks is the channel's hooks as stored ({"channel_publish": [...]});
	// omitted for none. The HookDefs they name travel in hook_defs.
	Hooks json.RawMessage `json:"hooks,omitempty"`
	// Webhooks are the outbound webhooks the channel delivers to (RFC HX
	// §5A), as stored ([{"name", "params"}]); omitted for none. The
	// definitions they name travel in outbound_webhook_defs, restored first.
	Webhooks  json.RawMessage `json:"webhooks,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
}

// EvaluationsSection wraps evaluation rows.
type EvaluationsSection struct {
	Version string            `json:"version"`
	Entries []EvaluationEntry `json:"entries"`
}

type EvaluationEntry struct {
	EvalID         string             `json:"eval_id"`
	RunID          string             `json:"run_id"`
	DefID          string             `json:"def_id,omitempty"`
	Score          float64            `json:"score"`
	Dimensions     map[string]float64 `json:"dimensions,omitempty"`
	Judgement      json.RawMessage    `json:"judgement,omitempty"`
	Rationale      string             `json:"rationale,omitempty"`
	EmitterRole    string             `json:"emitter_role"`
	EmitterAgentID string             `json:"emitter_agent_id,omitempty"`
	EmitterRunID   string             `json:"emitter_run_id,omitempty"`
	CreatedAt      time.Time          `json:"created_at"`
}

// PausedRunsSection wraps paused runs + their transcript events. The
// transcript events are required for resume — the model picks up
// from the last completed iteration boundary, and needs the prior
// turns in its context.
type PausedRunsSection struct {
	Version string           `json:"version"`
	Entries []PausedRunEntry `json:"entries"`
}

type PausedRunEntry struct {
	RunID         string    `json:"run_id"`
	AgentID       string    `json:"agent_id,omitempty"`
	ParentAgentID string    `json:"parent_agent_id,omitempty"`
	UserID        string    `json:"user_id,omitempty"`
	UserTier      string    `json:"user_tier,omitempty"`
	Agent         string    `json:"agent"`
	AgentDefID    string    `json:"agent_def_id,omitempty"`
	SessionID     string    `json:"session_id"`
	StartedAt     time.Time `json:"started_at"`
	Model         string    `json:"model,omitempty"`
	PauseState    string    `json:"pause_state"`
	// TenantID is the run's owning tenant. Without it a restored run landed in
	// the shared "" tenant: every tenant-filtered read hid it from its own
	// tenant, and the resumed run resolved its agent, credentials and budget
	// under the wrong one. Omitted for single-tenant runs and absent from older
	// snapshots, which restore under the restored session's tenant.
	TenantID string `json:"tenant_id,omitempty"`
	// ParentRunID is the run that spawned this one, when the row names it.
	// Carried as a bare id: the parent need not be in the snapshot (it may
	// not have been paused) nor on the target, and the column has no foreign
	// key. Omitted for top-level runs and absent from older snapshots, which
	// restore with no parent run.
	ParentRunID string `json:"parent_run_id,omitempty"`
	// Interactive marks a persistent interactive run (F42 / RFC X Phase 2),
	// captured so a restored paused run re-dispatches with the correct
	// park-at-end_turn (vs run-to-completion) semantics. Omitted for batch
	// runs + snapshots taken before this field existed (decode to false).
	Interactive bool `json:"interactive,omitempty"`
	// OperatorKeyRestricted and Isolated are the run's confinement bits. A
	// resumed run has no principal on its context, so resume reads both from
	// the restored row; left out of the entry, a restored run resumed free to
	// spend the operator's provider key and outside its data-scope
	// confinement. Omitted when false, and false for older snapshots.
	OperatorKeyRestricted bool `json:"operator_key_restricted,omitempty"`
	Isolated              bool `json:"isolated,omitempty"`
	// CredentialsNoUserScope: the run resolves $cred: for its agent and
	// tenant only (a trigger's run). Read by resume from the row like the two
	// bits above. Omitted when false, and false for older snapshots.
	CredentialsNoUserScope bool `json:"credentials_no_user_scope,omitempty"`
	// CredentialLend is what a sub-run's parent lent it at its start (RFC IK):
	// the parent and child agent names and the credential names, never a
	// value. Read by resume from the row. Omitted when none, and none for
	// older snapshots.
	CredentialLend *runident.CredentialLend `json:"credential_lend,omitempty"`
	// LendEligible: the run tree was started by a trigger with no person
	// behind it (RFC IK). Omitted when false.
	LendEligible bool `json:"lend_eligible,omitempty"`
	// ParentContext is the run's opaque caller-tracking lineage (v0.12.x),
	// carried through the snapshot so a paused run's parent_context
	// survives pause→snapshot→restore. Omitted when the run had none.
	ParentContext *store.ParentContext `json:"parent_context,omitempty"`
	// RunConfig is the run's own resolved configuration — the sampling,
	// compaction, context and timeout values it STARTED with, plus the
	// caller's host narrowing. Carried so a restored run resumes on its
	// own settings rather than silently reverting to whatever the agent
	// definition resolves to now. Opaque here: the snapshot package does
	// not decode it, exactly as it does not decode a transcript payload.
	// Omitted for runs started before this field existed.
	RunConfig json.RawMessage `json:"run_config,omitempty"`
	// IdempotencyKey and DeliveryAltKey are the run's durable dedup keys: what
	// stops a retried request, a redelivered webhook or a re-fired schedule
	// slot from starting the same work twice. Left out, a run restored on
	// another instance held no key, so the retry that followed started a
	// second run beside it. Omitted for runs with no key and absent from
	// older snapshots.
	IdempotencyKey   string            `json:"idempotency_key,omitempty"`
	DeliveryAltKey   string            `json:"delivery_alt_key,omitempty"`
	TranscriptEvents []TranscriptEvent `json:"transcript_events"`
	// TranscriptError records a per-run transcript-read failure. Set
	// when reading the run's events failed during capture; the entry
	// is otherwise included in the snapshot (RunID, AgentID etc.
	// survive). Operators inspect this field to know which runs lost
	// their replay context and may need manual recovery.
	TranscriptError string `json:"transcript_error,omitempty"`
}

// TranscriptEvent is one event from the run's transcript — replayed
// to the model on resume to reconstruct context. Payload is the raw
// providers.Event JSON; the snapshot package doesn't decode it.
type TranscriptEvent struct {
	Seq     int64           `json:"seq"`
	TsNs    int64           `json:"ts_ns"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// QueuedRunsSection carries the runs accepted but still waiting for a run
// slot (status queued, RFC EI P3). A queued run has not started: what it will
// start from is the request stored on its row (QueuedInput), not a
// transcript. Restore inserts each as queued and the caller queues it again.
type QueuedRunsSection struct {
	Version string           `json:"version"`
	Entries []QueuedRunEntry `json:"entries"`
}

// QueuedRunEntry is one queued run: its row's identity, confinement bits and
// keys — the fields PausedRunEntry carries for the same reasons — and the
// request it was queued with.
type QueuedRunEntry struct {
	RunID                  string               `json:"run_id"`
	AgentID                string               `json:"agent_id,omitempty"`
	UserID                 string               `json:"user_id,omitempty"`
	UserTier               string               `json:"user_tier,omitempty"`
	Agent                  string               `json:"agent"`
	SessionID              string               `json:"session_id"`
	StartedAt              time.Time            `json:"started_at"`
	TenantID               string               `json:"tenant_id,omitempty"`
	Interactive            bool                 `json:"interactive,omitempty"`
	OperatorKeyRestricted  bool                 `json:"operator_key_restricted,omitempty"`
	Isolated               bool                 `json:"isolated,omitempty"`
	CredentialsNoUserScope bool                 `json:"credentials_no_user_scope,omitempty"`
	LendEligible           bool                 `json:"lend_eligible,omitempty"`
	Retention              string               `json:"retention,omitempty"`
	ParentContext          *store.ParentContext `json:"parent_context,omitempty"`
	IdempotencyKey         string               `json:"idempotency_key,omitempty"`
	DeliveryAltKey         string               `json:"delivery_alt_key,omitempty"`
	// QueuedInput is the request the run was queued with, opaque here as
	// RunConfig is. Its sealed per-run secrets are removed at capture
	// (StripQueuedSecrets): a snapshot carries no secret, sealed or not, and
	// the run restored from it runs without them, as a resumed paused run
	// does. Empty when the row recorded none; the restart then fails it.
	QueuedInput json.RawMessage `json:"queued_input,omitempty"`
	// SecretsDropped says the capture removed per-run secrets from it.
	SecretsDropped bool `json:"secrets_dropped,omitempty"`
	// WalkPlace is set for a team walk waiting in a walk group.
	WalkPlace *WalkPlaceEntry `json:"walk_place,omitempty"`
	// TranscriptEvents are the events the run has so far (its `queued`).
	TranscriptEvents []TranscriptEvent `json:"transcript_events"`
}

// InteractionHistorySection is optional — captured only when
// CaptureOptions.IncludeHistory is true. Carries every event whose
// ts >= since_ts across the captured run set (or all runs if no
// scope restriction was applied at snapshot time).
type InteractionHistorySection struct {
	Version string            `json:"version"`
	SinceTs time.Time         `json:"since_ts"`
	Events  []TranscriptEvent `json:"events"`
}

// SqlMemSection is the RFC AA Phase-3e SQL Memory facet: a tier-tagged logical
// dump of every durable per-scope SQL database. Tier ("sqlite" | "postgres") is
// the load-bearing field — Restore SKIPS a cross-tier archive (a postgres dump
// carries per-column cast types a sqlite scope can't replay, and vice versa),
// mirroring how the embedding snapshot skips on a vector-support mismatch.
type SqlMemSection struct {
	Version string        `json:"version"`
	Tier    string        `json:"tier"`
	Scopes  []SqlMemScope `json:"scopes"`
	// SkippedScopes records durable scopes EXCLUDED from this snapshot, most often
	// because their logical dump exceeded the per-scope cap (CaptureOptions
	// SqlMemMaxScopeBytes, Phase 3f.2). Recording them here — rather than failing
	// the whole snapshot or silently dropping — keeps one runaway scope from
	// sinking an otherwise-good capture, stays visible on inspection, and lets
	// Restore warn. Omitted (nil) when no scope was skipped.
	SkippedScopes []SqlMemSkippedScope `json:"skipped_scopes,omitempty"`
}

// SqlMemSkippedScope identifies a scope left out of the snapshot: for exceeding
// the per-scope size cap, with the dump size that tripped it, or for Reason.
type SqlMemSkippedScope struct {
	Tenant  string `json:"tenant"`
	Scope   string `json:"scope"`
	ScopeID string `json:"scope_id"`
	Bytes   int64  `json:"bytes"`
	// Reason is "" for the size cap, "timed_out" when reading the scope took too
	// long, "unencodable" when it holds a value JSON cannot.
	Reason string `json:"reason,omitempty"`
}

// SqlMemScope is one durable scope's identity + logical dump. DDL is the
// pre-data schema (sequences/tables/non-FK constraints/indexes); PostDDL holds
// FK constraints applied after data load; Tables is the per-table data.
type SqlMemScope struct {
	Tenant  string        `json:"tenant"`
	Scope   string        `json:"scope"`
	ScopeID string        `json:"scope_id"`
	DDL     []string      `json:"ddl"`
	PostDDL []string      `json:"post_ddl,omitempty"`
	Tables  []SqlMemTable `json:"tables"`
	// DocTail marks how much of the end of DDL, PostDDL and Tables is the
	// scope's document plane (see SqlMemDocTail): restored there, not into the
	// agent's reach. Absent in an archive from before it was carried, which
	// restores everything into the agent plane for the Document tool to move.
	DocTail *SqlMemDocTail `json:"doc_tail,omitempty"`
	// LeftOut says what the scope held that a dump does not carry (postgres views,
	// triggers, functions, ...), in words. The capture and every restore warn of it.
	LeftOut []string `json:"left_out,omitempty"`
}

// SqlMemDocTail counts the trailing DDL, PostDDL and Tables entries of a scope
// that belong to its document plane (mirrors sqlmem.DocTail).
type SqlMemDocTail struct {
	DDL     int `json:"ddl"`
	PostDDL int `json:"post_ddl"`
	Tables  int `json:"tables"`
}

// SqlMemTable is one table's data. ColumnTypes is populated for the postgres
// tier (used to cast text values back to their column type on restore) and
// empty for sqlite. Rows hold JSON-safe values (strings/numbers/null, or a
// {"$b64": "..."} object for a sqlite binary cell).
type SqlMemTable struct {
	Name        string   `json:"name"`
	Columns     []string `json:"columns"`
	ColumnTypes []string `json:"column_types,omitempty"`
	Rows        [][]any  `json:"rows"`
}
