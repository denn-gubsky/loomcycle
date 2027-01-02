package snapshot

import (
	"path"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Guards on the envelope's TYPES (RFC DP §3.2 c, d): a field cannot join a
// snapshot entry without someone deciding it is safe in a portable file, and a
// store row type cannot be embedded so that its next column rides along.

var storePkgPath = reflect.TypeOf(store.Run{}).PkgPath()

// allowedStoreTypes are store types an entry may hold, each reviewed. A
// store row type is not here: a column added to it would flow into every
// envelope without anyone deciding it is safe to. store.ParentContext is an
// alias: the type is defined in internal/runident, so it is named
// "runident.ParentContext" below.
var allowedStoreTypes = map[reflect.Type]bool{
	reflect.TypeOf(store.ParentContext{}): true,
	// RFC IK: a sub-run's credential lend, agent and credential names only.
	reflect.TypeOf(runident.CredentialLend{}): true,
}

// envelopeStructs walks every struct type reachable from Sections: the
// snapshot package's own, and the allowlisted store types (whose fields are
// envelope content too). Returns them keyed by a stable name.
func envelopeStructs() map[string]reflect.Type {
	out := map[string]reflect.Type{}
	snapPkg := reflect.TypeOf(Sections{}).PkgPath()
	var walk func(reflect.Type)
	walk = func(rt reflect.Type) {
		for rt.Kind() == reflect.Pointer || rt.Kind() == reflect.Slice || rt.Kind() == reflect.Array || rt.Kind() == reflect.Map {
			if rt.Kind() == reflect.Map {
				walk(rt.Key())
			}
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct {
			return
		}
		if rt.PkgPath() != snapPkg && !allowedStoreTypes[rt] {
			return
		}
		name := typeName(rt)
		if _, seen := out[name]; seen {
			return
		}
		out[name] = rt
		for i := 0; i < rt.NumField(); i++ {
			walk(rt.Field(i).Type)
		}
	}
	walk(reflect.TypeOf(Sections{}))
	return out
}

// typeName qualifies a type from outside this package with its package name,
// so an allowlisted type keeps a distinct, stable pin name wherever it lives.
func typeName(rt reflect.Type) string {
	if pkg := rt.PkgPath(); pkg != reflect.TypeOf(Sections{}).PkgPath() {
		return path.Base(pkg) + "." + rt.Name()
	}
	return rt.Name()
}

// TestSnapshotEntries_NeverEmbedStoreRows: no field of any envelope type is a
// store type (bare, pointer, slice, map or embedded) other than the reviewed
// allowlist.
func TestSnapshotEntries_NeverEmbedStoreRows(t *testing.T) {
	structs := envelopeStructs()
	if len(structs) < 30 {
		t.Fatalf("walked %d envelope types; the walk is not reaching the entries", len(structs))
	}
	var check func(owner, field string, rt reflect.Type, embedded bool)
	check = func(owner, field string, rt reflect.Type, embedded bool) {
		for rt.Kind() == reflect.Pointer || rt.Kind() == reflect.Slice || rt.Kind() == reflect.Array || rt.Kind() == reflect.Map {
			if rt.Kind() == reflect.Map {
				check(owner, field, rt.Key(), false)
			}
			rt = rt.Elem()
		}
		if rt.PkgPath() != storePkgPath {
			return
		}
		if embedded || !allowedStoreTypes[rt] {
			t.Errorf("%s.%s has type %s from package store. Mirror the fields you mean to carry in "+
				"a snapshot type instead, so a new store column cannot reach the envelope unreviewed.",
				owner, field, typeName(rt))
		}
	}
	for name, rt := range structs {
		if rt.PkgPath() == storePkgPath {
			continue // an allowlisted store type's own fields are pinned below
		}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			check(name, f.Name, f.Type, f.Anonymous)
		}
	}
}

// pinnedEntryKeys is the reviewed JSON key set of every envelope type. A new
// field fails the test below until it is added here, which is the point: the
// person adding it must decide it is safe in a PORTABLE file that leaves this
// deployment. Do not add a key without that decision.
var pinnedEntryKeys = map[string][]string{
	"Sections": {"users", "token_limits", "walk_groups", "acl", "oauth_credentials", "tenant_telemetry", "model_config", "deployment", "agent_defs", "agent_def_active", "skill_defs", "skill_def_active", "design_system_defs", "design_system_def_active", "team_defs",
		"team_def_active", "hook_defs", "hook_def_active", "mcp_server_defs", "mcp_server_def_active", "volume_defs", "workspaces",
		"memory_backend_defs", "memory_backend_def_active", "document_source_defs", "document_source_def_active",
		"a2a_agent_defs", "a2a_agent_def_active", "a2a_server_card_defs", "a2a_server_card_def_active",
		"memory", "memory_pending", "channels", "channel_defs", "webhook_defs", "webhook_def_active", "outbound_webhook_defs", "outbound_webhook_def_active", "schedule_defs",
		"schedule_def_active", "evaluations", "paused_runs", "queued_runs", "interaction_history", "sqlmem", "dirents", "capture_findings"},

	"UsersSection": {"version", "entries", "bootstraps", "unlinked_accounts"},
	// RFC IF Q3b: the deployment id is not secret; its hash is in every
	// shared-tenant commit address.
	// RFC JF: code_authoring_closed says the source had several principals once,
	// not who they were.
	"DeploymentSection":     {"version", "id", "code_authoring_closed"},
	"TokenLimitsSection":    {"version", "entries", "usage_mtd"},
	"AgentDefsSection":      {"version", "entries"},
	"AgentDefActiveSection": {"version", "entries"},
	"SkillDefsSection":      {"version", "entries"},
	// RFC HM A4 §A4.9: a design is typed tokens; it names no host and holds no secret.
	"DesignSystemDefsSection":      {"version", "entries"},
	"DesignSystemDefActiveSection": {"version", "entries"},
	"DesignSystemDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"content_sha256", "created_at", "created_by_agent_id", "created_by_run_id", "retired"},
	"DesignSystemDefActiveEntry": {"tenant_id", "name", "def_id", "promoted_at", "promoted_by_agent_id"},
	"SkillDefActiveSection":      {"version", "entries"},
	"TeamDefsSection":            {"version", "entries"},
	"TeamDefActiveSection":       {"version", "entries"},
	"HookDefsSection":            {"version", "entries"},
	"HookDefActiveSection":       {"version", "entries"},
	"MCPServerDefsSection":       {"version", "entries"},
	"MCPServerDefActiveSection":  {"version", "entries"},
	"MemorySection":              {"version", "entries", "previous"},
	"ChannelsSection":            {"version", "config", "messages", "cursors"},
	"ChannelDefsSection":         {"version", "entries"},
	"EvaluationsSection":         {"version", "entries"},
	"PausedRunsSection":          {"version", "entries"},
	"QueuedRunsSection":          {"version", "entries"},
	"InteractionHistorySection":  {"version", "since_ts", "events"},
	"SqlMemSection":              {"version", "tier", "scopes", "skipped_scopes"},
	"CaptureFindingsSection":     {"version", "entries"},

	// RFC HX: an outbound webhook names its URL and its credentials by $cred:
	// reference only (D6); no value travels, and created_by is a subject.
	"OutboundWebhookDefsSection":      {"version", "entries"},
	"OutboundWebhookDefActiveSection": {"version", "entries"},
	"OutboundWebhookDefEntry": {"def_id", "tenant_id", "scope", "scope_id", "name", "version", "parent_def_id", "definition",
		"description", "content_sha256", "created_at", "created_by", "retired"},
	"OutboundWebhookDefActiveEntry": {"tenant_id", "scope", "scope_id", "name", "def_id", "promoted_at", "promoted_by"},

	// erased_at marks an erasure's tombstone (a time, no personal data).
	"UserEntry": {"tenant_id", "subject", "display_name", "access_mode", "status", "created_at", "created_by", "erased_at"},
	// A bootstrap marker names a tenant, a time and the route that wrote it
	// ("users", "invite:<gate name>", "backfill"): no login, no credential.
	"TenantBootstrapEntry": {"tenant_id", "at", "via"},
	// An unlinked account names a gate, the account's id there and the user it
	// was unlinked from: it refuses a sign-in and opens none.
	"UnlinkedAccountEntry": {"tenant_id", "gate", "issuer", "external_subject", "subject", "unlinked_at", "by_operator", "landed_by"},
	"WalkGroupsSection":    {"version", "entries"},
	// updated_by is a user id, as token_limits carries it.
	"WalkGroupEntry": {"tenant_id", "name", "max_running", "updated_at", "updated_by"},
	"WalkPlaceEntry": {"group", "chunk_scope", "chunk_id"},
	"TokenLimitEntry": {"tenant_id", "scope", "scope_id", "soft_limit", "hard_limit", "updated_at",
		"updated_by"},
	// Budget state only: one total per (tenant, user). It must never gain a
	// cost, provider, model, key source or per-call time — that is billing data.
	"UsageMTDBlock": {"month", "entries"},
	"UsageMTDEntry": {"tenant_id", "user_id", "tokens"},

	// RFC EY authority rows. No content hash or catalog version: the target
	// re-validates the rules and computes both. A binding names a token
	// DEFINITION id, never a bearer, and nothing here may ever carry one.
	"ACLSection": {"version", "lists", "groups", "members", "bindings"},
	// RFC GB: an OAuth credential's config, URL restriction and key. Never
	// a token, a device code, a client registration or a status time —
	// those are sealed or imply a grant, and the target connects again.
	// A tenant's trace export: the endpoint and the NAME of its header
	// credential. Never a header value.
	"TenantTelemetrySection": {"version", "entries"},
	// content_capture / content_max_chars: settings, not content; the target's
	// operator gate still decides whether a restored "on" captures anything.
	"TenantTelemetryEntry": {"tenant_id", "endpoint", "protocol", "headers_credential", "signals", "sampler_ratio",
		"updated_at", "updated_by", "content_capture", "content_max_chars"},
	// RFC IU: models, providers and prices by name. A provider's key is a
	// credential, which is never carried.
	"ModelConfigSection":      {"version", "layers", "policies"},
	"ModelConfigLayerEntry":   {"scope", "tenant_id", "body", "created_at", "created_by"},
	"ModelConfigPolicyEntry":  {"tenant_id", "policy", "updated_at", "updated_by"},
	"OAuthCredentialsSection": {"version", "entries"},
	"OAuthCredentialEntry":    {"tenant_id", "scope", "scope_id", "name", "config", "allowed_urls", "had_grant"},
	"OAuthConfigEntry":        {"resource", "issuer", "client", "scopes", "authorize_params"},
	"OAuthClientConfigEntry":  {"registration", "token_endpoint_auth", "client_id", "flow"},
	"ACLListEntry": {"tenant_id", "name", "version", "rules", "description", "created_at", "updated_at",
		"created_by", "retired_at"},
	"ACLGroupEntry":  {"tenant_id", "name", "description", "external_id", "created_at", "updated_at", "created_by"},
	"ACLMemberEntry": {"tenant_id", "group", "member_kind", "member_id", "added_at", "added_by"},
	"ACLBindingEntry": {"binding_id", "tenant_id", "acl", "subject_kind", "subject_id", "expires_at", "created_at",
		"created_by", "retired_at", "except_groups"},

	// code_author_class (RFC JF 5.3) is a kind of author (admin, member, run),
	// never a subject; a restore must not make a member's code read as unknown.
	"AgentDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "bootstrapped_from_static",
		"content_sha256", "operator_authored", "code_author_class"},
	"SkillDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "bootstrapped_from_static",
		"content_sha256"},
	"TeamDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "bootstrapped_from_static",
		"content_sha256", "operator_authored", "code_author_class"},
	"HookDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "content_sha256", "code_author_class"},
	"MCPServerDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "bootstrapped_from_static",
		"content_sha256"},
	"AgentDefActiveEntry":  {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},
	"SkillDefActiveEntry":  {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},
	"TeamDefActiveEntry":   {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},
	"TeamDefPromoterEntry": {"operator_key_restricted", "isolated", "acl_owner", "acl_owner_recorded", "class"},
	// RFC HP: who promoted an active pointer, ids and a class only (authz.SubjectRef carries no bearer and no rules).
	"DefPromoterEntry":        {"subject", "class"},
	"HookDefActiveEntry":      {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},
	"MCPServerDefActiveEntry": {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},

	"WebhookDefsSection":      {"version", "entries"},
	"WebhookDefActiveSection": {"version", "entries"},
	// definition has its literal user_credentials values stripped at capture;
	// stripped_credentials lists KEYS only. It must never gain a field for a
	// credential value, nor one that re-projects the body through a struct.
	"WebhookDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "bootstrapped_from_static",
		"stripped_credentials"},
	"WebhookDefActiveEntry": {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},

	// A dynamic volume travels as name and mode. NO path and no definition:
	// lookup trusts a stored path, so the target derives it. Never add one.
	"VolumeDefsSection": {"version", "entries"},
	// creator is the promoter entry the definition pointers carry: ids and
	// a class, never a bearer, and the envelope is an admin's to read and restore.
	"VolumeDefEntry": {"tenant_id", "name", "mode", "created_at", "updated_at", "creator"},
	// RFC GW P12: a workspace's row, never its files; the git credential is
	// a reference ($cred:/$ghapp: name), and the restore refuses any other.
	"WorkspacesSection": {"version", "entries"},
	"WorkspaceEntry": {"id", "tenant_id", "user_id", "name", "worker_id", "kind", "lifetime", "engine", "owner_kind",
		"owner_run_id", "owner_agent_id", "root_run_id", "state", "root", "egress", "shares", "git", "toolchains", "channels", "created_at", "surface"},
	// RFC IH D31: a parked surface, as last drawn. No credential: a feed
	// names its source (a channel, a route, an MCP tool), never a secret, and
	// an adoption checks it again; members are ids; the copies are the
	// pictures and scripts the tree named, which every member was shown;
	// presence_events is the owning agent's boolean opt-in (RFC IH §6.8),
	// naming no one. media are the pinned pictures its tree shows (RFC IR
	// §4.11): the tenant's own content, stripped of Exif and XMP when it was
	// pinned, as assets are; media_omitted are hashes only.
	"WorkspaceSurfaceEntry": {"exposure_id", "title", "kind", "port", "idle_timeout_s", "tree", "data", "design", "feeds",
		"persist", "parked_at", "created_at", "shared", "shared_with_feeds", "presence_events", "members", "assets",
		"media", "media_omitted"},
	"WorkspaceSurfaceMemberEntry": {"kind", "member_id", "role", "granted_by_kind", "granted_by", "created_at", "expires_at"},
	"WorkspaceSurfaceAssetEntry":  {"path", "sha256", "media_type", "bytes"},
	"WorkspaceSurfaceMediaEntry":  {"sha256", "media_type", "bytes"},
	"WorkspaceShareEntry":         {"run_id", "agent_id", "access", "connect", "created_at"},
	"WorkspaceGitEntry":           {"url", "branch", "base_ref", "base", "default_branch", "credential", "mirror"},
	// RFC HL P2: a declared channel's names and bounds, never its messages.
	"WorkspaceChannelEntry": {"from", "wake", "listen", "max_messages", "ttl_s", "max_per_minute", "max_bytes", "schema"},

	// Memory-backend and document-source defs carry env var NAMES only. The
	// definition is the stored body; it must never gain a resolved value.
	"MemoryBackendDefsSection":      {"version", "entries"},
	"MemoryBackendDefActiveSection": {"version", "entries"},
	"MemoryBackendDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "bootstrapped_from_static"},
	"MemoryBackendDefActiveEntry": {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},
	"DocSourceDefsSection":        {"version", "entries"},
	"DocSourceDefActiveSection":   {"version", "entries"},
	"DocSourceDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "bootstrapped_from_static"},
	"DocSourceDefActiveEntry": {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},

	// A2A defs carry references only (a per-run credential key, an env name).
	"A2AAgentDefsSection":      {"version", "entries"},
	"A2AAgentDefActiveSection": {"version", "entries"},
	"A2AAgentDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "bootstrapped_from_static"},
	"A2AAgentDefActiveEntry":        {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},
	"A2AServerCardDefsSection":      {"version", "entries"},
	"A2AServerCardDefActiveSection": {"version", "entries"},
	"A2AServerCardDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "bootstrapped_from_static"},
	"A2AServerCardDefActiveEntry": {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},

	"ScheduleDefsSection":      {"version", "entries"},
	"ScheduleDefActiveSection": {"version", "entries"},
	// definition has its literal user_credentials values stripped at capture;
	// stripped_credentials lists KEYS only. It must never gain a field for a
	// credential value, nor one that re-projects the body through a struct.
	"ScheduleDefEntry": {"def_id", "tenant_id", "name", "version", "parent_def_id", "definition", "description",
		"created_at", "created_by_agent_id", "created_by_run_id", "retired", "bootstrapped_from_static",
		"stripped_credentials", "run_state", "active_runs"},
	"ScheduleRunStateEntry": {"next_run_at", "last_run_at", "last_run_id", "last_status", "last_error", "paused_until", "fire_count", "catch_up_until"},
	// A run id, its slot and start instants, and a replica name — no secret.
	"ScheduleActiveRunEntry": {"run_id", "slot_at", "catch_up", "started_at", "claimed_by"},
	"ScheduleDefActiveEntry": {"name", "tenant_id", "def_id", "promoted_at", "promoted_by_agent_id", "promoter"},

	"MemoryEntry": {"tenant_id", "scope", "scope_id", "key", "value", "expires_at", "created_at", "updated_at",
		"observed_at", "valid_at", "invalid_at", "embedding"},
	"MemoryEmbeddingSnapshot": {"provider", "model", "dimension", "vector", "embed_text", "created_at"},
	// A key's one previous value (RFC HW §3.7): the same user data as a
	// memory row, with when it was set aside and whether a delete did it.
	"MemoryPreviousEntry": {"tenant_id", "scope", "scope_id", "key", "value", "expires_at", "created_at", "set_at",
		"replaced_at", "deleted", "origin", "class", "source_session_id", "source_run_id", "observed_at", "valid_at", "invalid_at"},

	// An undrained consolidation-queue row. The payload is the queued
	// conversation — user data, not an operator secret. NO drained_at (only
	// undrained rows travel) and NO lease or claim holder: a source replica's
	// claim must never come back on the target. Never add one.
	"MemoryPendingSection": {"version", "entries"},
	"MemoryPendingEntry": {"id", "tenant_id", "scope", "scope_id", "payload", "origin", "source_session_id",
		"source_run_id", "created_at"},

	// A Path-tree name, keyed by its full coordinate. resource_ref is a
	// pointer (document id, memory key, volume name), never content.
	"DirentsSection": {"version", "entries"},
	"DirentEntry": {"tenant_id", "scope", "scope_id", "parent_path", "name", "kind", "resource_ref",
		"created_at", "updated_at"},

	"ChannelConfigEntry": {"name", "description", "scope", "ttl_seconds", "max_messages", "allowed_publishers"},
	"ChannelMessageEntry": {"id", "channel", "scope", "scope_id", "payload", "published_at", "expires_at",
		"visible_at", "published_by_user_id", "tenant_id", "origin", "hook_tenant", "requested_visible_at"},
	// subscriber is '' (the shared cursor) or run:<run_id> (RFC HL): a run
	// id, no secret, and a restored run reads on from its own cursor.
	"ChannelCursorEntry": {"channel", "tenant_id", "scope", "scope_id", "cursor", "updated_at", "subscriber"},
	"ChannelDefEntry": {"name", "tenant_id", "description", "scope", "semantic", "default_ttl", "max_messages",
		"publisher", "period", "hold", "hooks", "webhooks", "created_at"},

	"EvaluationEntry": {"eval_id", "run_id", "def_id", "score", "dimensions", "judgement", "rationale",
		"emitter_role", "emitter_agent_id", "emitter_run_id", "created_at"},

	"PausedRunEntry": {"run_id", "agent_id", "parent_agent_id", "user_id", "user_tier", "agent", "agent_def_id",
		"session_id", "started_at", "model", "pause_state", "tenant_id", "parent_run_id", "interactive",
		"operator_key_restricted", "isolated", "credentials_no_user_scope", "credential_lend", "lend_eligible", "parent_context", "run_config", "idempotency_key",
		"delivery_alt_key", "transcript_events", "transcript_error"},
	// A sub-run's credential lend (RFC IK): agent names and credential
	// names, never a value.
	"runident.CredentialLend": {"parent", "child", "names"},
	// queued_input is the run's own request, as run_config is a paused run's
	// own settings: the caller's per-run hooks travel in both. Its secrets do
	// not: user_bearer / user_credentials are blanked when it is stored, and
	// the sealed copy is removed at capture (StripQueuedSecrets).
	"QueuedRunEntry": {"walk_place", "run_id", "agent_id", "user_id", "user_tier", "agent", "session_id", "started_at",
		"tenant_id", "interactive", "operator_key_restricted", "isolated", "credentials_no_user_scope", "lend_eligible", "retention", "parent_context",
		"idempotency_key", "delivery_alt_key", "queued_input", "secrets_dropped", "transcript_events"},
	"TranscriptEvent": {"seq", "ts_ns", "type", "payload"},
	"runident.ParentContext": {"root_agent_run_id", "function_key", "tier_at_run", "board_scope", "board_chunk_id",
		"board_document_id", "walk_id", "wave_id", "wave_index", "state", "state_visit",
		// A walk's labels: refused at start when a value holds a known secret.
		"labels"},

	// left_out is counts of object kinds, and names of tables whose DDL the scope
	// carries anyway: no definition and no row value.
	"SqlMemScope":   {"tenant", "scope", "scope_id", "ddl", "post_ddl", "tables", "doc_tail", "left_out"},
	"SqlMemDocTail": {"ddl", "post_ddl", "tables"},
	// reason is one of the runtime's own words, never an error's text.
	"SqlMemSkippedScope": {"tenant", "scope", "scope_id", "bytes", "reason"},
	"SqlMemTable":        {"name", "columns", "column_types", "rows"},

	// A finding names a location. It must never gain a key for the value, a
	// prefix, a length or a hash of it.
	"CaptureFindingEntry": {"section", "tenant_id", "name", "def_id", "field", "detector"},
}

// TestSnapshotEntries_KeySetsArePinned: every envelope type's JSON key set is
// exactly its reviewed pin, and every pin is for a type the envelope still
// reaches.
func TestSnapshotEntries_KeySetsArePinned(t *testing.T) {
	structs := envelopeStructs()
	for name, rt := range structs {
		pin, ok := pinnedEntryKeys[name]
		if !ok {
			t.Errorf("envelope type %s has no key-set pin. Review each of its fields for a portable, "+
				"secret-free envelope, then pin them.", name)
			continue
		}
		want := map[string]bool{}
		for _, k := range pin {
			want[k] = true
		}
		have := map[string]bool{}
		for i := 0; i < rt.NumField(); i++ {
			if k := jsonKey(rt.Field(i)); k != "" {
				have[k] = true
			}
		}
		for k := range have {
			if !want[k] {
				t.Errorf("%s carries an unreviewed key %q. Pin it only after deciding it is safe to put "+
					"in a portable envelope — the question this test exists to force.", name, k)
			}
		}
		for k := range want {
			if !have[k] {
				t.Errorf("%s no longer has pinned key %q; update the pin", name, k)
			}
		}
	}
	for name := range pinnedEntryKeys {
		if _, ok := structs[name]; !ok {
			t.Errorf("pin for %s names a type the envelope no longer reaches; remove it", name)
		}
	}
}
