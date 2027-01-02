package authz

// Baseline ACLs express today's principal classes as rule lists (RFC EY
// §11): what a scope-gated token may do, written in the catalog's
// vocabulary. They are code constants, visible read-only in the console,
// and what compat mode falls back to. A drift test at the HTTP layer (RFC
// EZ §2) holds that, for every principal class and surface, the baseline's
// answer equals the legacy gate's; that test is what lets the legacy tables
// be deleted.
//
// Names carry the `builtin:` prefix so a tenant-authored list can never
// shadow one: ValidName admits `:`, and the store refuses the prefix on a
// write.
const (
	BaselineAdmin          = "builtin:admin"
	BaselineTenantOperator = "builtin:tenant-operator"
	BaselineMember         = "builtin:member"
	BaselineIsolated       = "builtin:isolated"
	BaselineRunPlane       = "builtin:run-plane"
	BaselineAuthManager    = "builtin:auth-manager"
	// BaselineSCIMProvisioner is a scim:provision credential's list: the
	// SCIM service's users and groups, read and managed, which is what
	// /scim/v2 asks. The scope gate keeps it on /scim/v2, and the service
	// confines it to its own token's tenant.
	BaselineSCIMProvisioner = "builtin:scim-provisioner"
	// BaselineMetricsReader is a metrics:read credential's list: the
	// Prometheus scrape's question and nothing else. The scope gate keeps it
	// on GET /metrics; this list is what lets it through under enforce.
	BaselineMetricsReader = "builtin:metrics-reader"
	// BaselineWorkerAttacher is a workers:attach credential's list: a deny
	// of every verb on every type. The token reaches no API surface (the
	// scope gate refuses it everywhere, and the worker endpoint decides its
	// attach by auth.WorkerAttachment, not by this list), and a deny rather
	// than an empty allow means no list an operator binds to the worker's
	// subject can open one either.
	BaselineWorkerAttacher = "builtin:worker-attacher"
)

// BuiltinPrefix marks a baseline name.
const BuiltinPrefix = "builtin:"

func allowAll(types ...string) []Rule {
	var rules []Rule
	for _, t := range types {
		spec := catalogByName[t]
		var verbs []string
		for _, v := range spec.Verbs {
			if !IsRetired(t, v) {
				verbs = append(verbs, v)
			}
		}
		if len(verbs) == 0 {
			continue
		}
		rules = append(rules, Rule{Effect: Allow, Actions: verbs, Resources: []string{t + ":*"}})
	}
	return rules
}

// denyAll is allowAll with every rule a deny.
func denyAll(types ...string) []Rule {
	rules := allowAll(types...)
	for i := range rules {
		rules[i].Effect = Deny
	}
	return rules
}

// everyType is every catalog type; the admin baseline allows every verb of
// each.
func everyType() []string { return Types() }

// mcpTools names the loomcycle-as-MCP-server meta-tools a class may invoke
// as `mcp-tool:<name>` selectors. The baselines name them one by one rather
// than `mcp-tool:*`: the per-tool gate (principalMayCallTool) admits each
// class to a fixed list, so a wildcard reached the operator-plane tools
// (snapshots, pause, token minting) in enforce mode. The equivalence test in
// internal/api/mcp fails when a tool is added to a class's list without its
// grant here.
func mcpTools(names ...string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = "mcp-tool:" + n
	}
	return out
}

// memberMCPTools is what the per-tool gate admits a non-isolated member to:
// the tenant-confinable tools less the fifteen that need substrate:tenant by
// name (retention_override, telemetry, modelconfig, crypto, groupdef, acldef,
// aclbinding, clientdef, ontology, erasure, operatortokendef, egressroutedef,
// outboundwebhookdef, designsystemdef, fontdef).
var memberMCPTools = []string{
	"spawn_run", "spawn_runs", "cancel_run", "get_run", "compact_run", "retune_run", "review_run",
	"configured_run", "list_runs", "list_walks", "list_walk_steps", "stream_walks", "delete_run_tree", "register_agent", "unregister_agent", "list_agents",
	"agentdef", "skilldef", "teamdef", "list_team_channels", "peek_team_channel", "release_team_channel",
	"hookdef", "mcpserverdef", "scheduledef", "a2aservercarddef", "a2aagentdef", "webhookdef",
	"memorybackenddef", "documentsourcedef", "volumedef", "credentialdef", "authz",
	"memory", "channel", "channeldef", "path", "document", "history", "decision",
	"evaluation", "context", "interruption_resolve", "publish_channel", "subscribe_channel",
	"peek_channel", "ack_channel", "stream_user_run_states", "identity", "file", "calc",
	// walk_group: a member lists its tenant's; writing needs substrate:tenant.
	"walk_group",
	// review: reaching the tool is not ruling; each statement asks the
	// member's `review` grant, which no member baseline holds.
	"review",
}

// tenantMCPTools is what it admits a tenant operator to besides those: every
// other tenant-confinable tool, the token tool among them (its own tenant's scrape
// tokens only). The runtime-global ones (snapshots, pause and resume, the
// resolver probe, the all-channel list) stay the admin's.
//
// workspace is here and not on the member list: it runs commands on a
// workspace worker, so a member reaches it only when an operator grants it
// `invoke mcp-tool:workspace` through an access-control list (RFC GW P9,
// D-P9-13 as ruled by the owner on 2026-11-23).
var tenantMCPTools = []string{"retention_override", "telemetry", "modelconfig", "crypto", "groupdef", "acldef", "aclbinding", "clientdef", "ontology", "erasure", "operatortokendef", "egressroutedef", "outboundwebhookdef", "designsystemdef", "fontdef", "workspace"}

// selfTokenRule is every user's say over its own credentials (RFC FA P5):
// approving a device login, which mints a token for the approver themselves
// (`mint principal:token:self`), and a bearer retiring itself (`manage
// principal:token:self`). Never another principal's: the handlers act only
// on the caller's own session and the presented bearer.
var selfTokenRule = Rule{Effect: Allow, Actions: []string{"mint", "manage"}, Resources: []string{"principal:token:self"}}

// Baselines returns the built-in lists by name. Each validates against the
// catalog (TestBaselines_Validate), so a catalog change that drops a verb a
// baseline names fails the build.
func Baselines() map[string]ACL {
	self := true
	return map[string]ACL{
		BaselineAdmin: {Name: BaselineAdmin, Description: "substrate:admin — every verb on every type",
			Rules: allowAll(everyType()...)},
		BaselineTenantOperator: {Name: BaselineTenantOperator, Description: "substrate:tenant — every verb in its own tenant except the operator plane",
			Rules: append(allowAll("agent", "volume", "tool", "skill", "mcp", "a2a", "client", "localapi",
				"memory", "sqlmem", "document", "history", "channel", "team", "credential", "crypto", "model", "tier",
				"gateway", "evaluation", "run", "transport", "git", "surface", "walk"),
				// Two rules, because one holds at most MaxResourcesPerRule tools.
				Rule{Effect: Allow, Actions: []string{"invoke"}, Resources: mcpTools(memberMCPTools...)},
				Rule{Effect: Allow, Actions: []string{"invoke"}, Resources: mcpTools(tenantMCPTools...)},
				// Every definition family; `manage` (the firing controls)
				// on schedules only — the webhook test and delivery views
				// are operator-admin.
				Rule{Effect: Allow, Actions: []string{"author", "retire", "read"}, Resources: []string{"def:*"}},
				Rule{Effect: Allow, Actions: []string{"manage"}, Resources: []string{"def:schedule/*"}},
				Rule{Effect: Allow, Actions: []string{"read", "manage", "mint"}, Resources: []string{"principal:user:*", "principal:group:*"}},
				Rule{Effect: Allow, Actions: []string{"read"}, Resources: []string{"principal:token:*"}},
				// Its own tenant's metrics scrape tokens, which the token tool
				// asks as principal:token:metrics; every other token is the
				// admin's to mint.
				Rule{Effect: Allow, Actions: []string{"mint", "manage"}, Resources: []string{"principal:token:metrics"}},
				selfTokenRule,
				Rule{Effect: Allow, Actions: []string{"read", "manage"}, Resources: []string{"runtime:limits", "runtime:retention", "runtime:erasure", "runtime:usage", "runtime:routing", "runtime:events", "runtime:telemetry"}},
				// The audit chain export: the operator's record, read-only,
				// and not on the member baseline (the member path refuses it).
				Rule{Effect: Allow, Actions: []string{"read"}, Resources: []string{"runtime:audit"}},
			)},
		BaselineMember: {Name: BaselineMember, Description: "a non-isolated member — the collaboration plane, not the operator controls",
			Rules: []Rule{
				{Effect: Allow, Actions: []string{"run", "read", "spawn", "steer", "cancel", "review"}, Resources: []string{"agent:*"}},
				{Effect: Allow, Actions: []string{"read", "write", "mount"}, Resources: []string{"volume:*"}},
				{Effect: Allow, Actions: []string{"invoke"}, Resources: []string{"tool:*", "mcp:*", "a2a:*", "client:*", "localapi:*"}},
				{Effect: Allow, Actions: []string{"invoke"}, Resources: mcpTools(memberMCPTools...)},
				{Effect: Allow, Actions: []string{"invoke", "read", "author"}, Resources: []string{"skill:*"}},
				{Effect: Allow, Actions: []string{"use"}, Resources: []string{"model:*", "tier:*", "gateway:*", "transport:*"}},
				{Effect: Allow, Actions: []string{"read", "write", "recall"}, Resources: []string{"memory:user", "memory:agent", "memory:tenant"}},
				{Effect: Allow, Actions: []string{"browse"}, Resources: []string{"memory:user", "memory:agent"}, When: &Condition{OwnerIsSelf: &self}},
				{Effect: Allow, Actions: []string{"read", "write"}, Resources: []string{"sqlmem:user", "sqlmem:agent", "sqlmem:tenant"}},
				// define (CREATE/ALTER/DROP) on its own scopes only: a tenant's
				// tables are the operator's to shape (RFC HN §3.3).
				{Effect: Allow, Actions: []string{"define"}, Resources: []string{"sqlmem:user", "sqlmem:agent"}},
				{Effect: Allow, Actions: []string{"read", "write", "delete", "link", "propose", "sync"}, Resources: []string{"document:user", "document:agent", "document:tenant"}},
				{Effect: Allow, Actions: []string{"browse"}, Resources: []string{"document:user", "document:agent"}, When: &Condition{OwnerIsSelf: &self}},
				{Effect: Allow, Actions: []string{"read"}, Resources: []string{"history:self", "history:user"}},
				// manage: the member path admits the /v1/_channels writes
				// (create, patch, delete, purge, release).
				{Effect: Allow, Actions: []string{"publish", "subscribe", "ack", "await", "broadcast", "manage"}, Resources: []string{"channel:*"}},
				{Effect: Allow, Actions: []string{"author", "retire", "read"}, Resources: []string{"def:agent/*", "def:skill/*", "def:team/*", "def:mcpserver/*", "def:schedule/*", "def:webhook/*", "def:volume/*", "def:a2a/*", "def:a2aserver/*", "def:hook/*", "def:memorybackend/*", "def:documentsource/*"}},
				// The /v1/_schedules run-now / pause / resume controls are on
				// the member path.
				{Effect: Allow, Actions: []string{"manage"}, Resources: []string{"def:schedule/*"}},
				{Effect: Allow, Actions: []string{"run", "read", "cancel", "author"}, Resources: []string{"team:*"}},
				{Effect: Allow, Actions: []string{"use", "manage"}, Resources: []string{"credential:user:*", "credential:agent:*"}},
				{Effect: Allow, Actions: []string{"use"}, Resources: []string{"credential:tenant:*"}},
				{Effect: Allow, Actions: []string{"read"}, Resources: []string{"evaluation:*"}},
				// delete: a member token granted runs:delete deletes run trees;
				// the scope stays the ceiling for one that was not. run:* because
				// the run verbs are asked only at the type level: a member
				// reaches only the runs it started (auth.OwnedRowVisible), which
				// no selector could narrow or widen.
				{Effect: Allow, Actions: []string{"read", "steer", "cancel", "compact", "retune", "review", "delete"}, Resources: []string{"run:*"}},
				{Effect: Allow, Actions: []string{"read"}, Resources: []string{"principal:user:*"}},
				selfTokenRule,
				{Effect: Allow, Actions: []string{"read"}, Resources: []string{"runtime:limits", "runtime:retention", "runtime:usage", "runtime:routing", "runtime:events"}},
				{Effect: Allow, Actions: []string{"fetch", "push"}, Resources: []string{"git:*"}},
				// A surface another user shares with this one (RFC IH D5); an
				// isolated user is let in only by a rule of the operator's.
				{Effect: Allow, Actions: []string{"view", "act"}, Resources: []string{"surface:*"}},
			}},
		BaselineIsolated: {Name: BaselineIsolated, Description: "substrate:user — own scope only, plus the shared catalog floor",
			Rules: []Rule{
				{Effect: Allow, Actions: []string{"run", "read", "spawn", "steer", "cancel", "review"}, Resources: []string{"agent:*"}},
				{Effect: Allow, Actions: []string{"read", "write", "mount"}, Resources: []string{"volume:*"}},
				// A walk an isolated user starts runs isolated, and its own runs
				// may run, poll and cancel it (TeamDef run/poll/cancel); the
				// definitions stay out of reach (no def: rule).
				{Effect: Allow, Actions: []string{"run", "read", "cancel"}, Resources: []string{"team:*"}},
				{Effect: Allow, Actions: []string{"invoke"}, Resources: []string{"tool:*", "mcp:*", "a2a:*", "client:*", "localapi:*"}},
				{Effect: Allow, Actions: []string{"invoke", "read"}, Resources: []string{"skill:*"}},
				// gateway: the decision call (runs:create) is an isolated
				// user's; the raw model endpoints need llm:gateway granted by
				// name, which the scope gate holds as the ceiling.
				{Effect: Allow, Actions: []string{"use"}, Resources: []string{"model:*", "tier:*", "gateway:*"}},
				// The loomcycle-as-MCP-server session an isolated user is let in
				// for (RFC CN credential self-service), and the self-service
				// tools its scope gate admits there (userSelfServiceTools in
				// internal/api/mcp), by name — not mcp-tool:*, which would let
				// enforce mode reach tools the scope gate refuses. Without these
				// enforce refused the session and every tool on it.
				{Effect: Allow, Actions: []string{"use"}, Resources: []string{"transport:mcp"}},
				{Effect: Allow, Actions: []string{"invoke"}, Resources: []string{"mcp-tool:credentialdef", "mcp-tool:evaluation", "mcp-tool:authz", "mcp-tool:calc"}},
				{Effect: Allow, Actions: []string{"read", "write", "recall"}, Resources: []string{"memory:user", "memory:agent"}},
				{Effect: Allow, Actions: []string{"read", "write", "define"}, Resources: []string{"sqlmem:user", "sqlmem:agent"}},
				{Effect: Allow, Actions: []string{"read", "write", "delete", "link", "propose", "sync"}, Resources: []string{"document:user", "document:agent"}},
				{Effect: Allow, Actions: []string{"read"}, Resources: []string{"history:self", "history:user"}},
				// The per-user channel surface (its own subject only) and the
				// channel RPCs, which the channel scopes admit an isolated
				// user to.
				{Effect: Allow, Actions: []string{"publish", "subscribe", "ack"}, Resources: []string{"channel:*"}},
				// use, unconditionally: the credential route asks it at the
				// type level, where an owner_is_self condition cannot hold,
				// and an isolated user's run resolves only its own user
				// keyspace. Writing one stays limited to its own.
				{Effect: Allow, Actions: []string{"use"}, Resources: []string{"credential:user:*"}},
				{Effect: Allow, Actions: []string{"manage"}, Resources: []string{"credential:user:*"}, When: &Condition{OwnerIsSelf: &self}},
				{Effect: Allow, Actions: []string{"read"}, Resources: []string{"evaluation:*"}}, // whose: the token's evaluation scopes
				// The Git tool's network reach, which it asks per remote now
				// (RFC FY Part E): an isolated user's run reached it before any
				// surface asked, and the operator's host lists and the agent's
				// git_remote grant still bound it.
				{Effect: Allow, Actions: []string{"fetch", "push"}, Resources: []string{"git:*"}},
				{Effect: Allow, Actions: []string{"read", "steer", "cancel", "compact", "retune", "review", "delete"}, Resources: []string{"run:*"}},
				selfTokenRule,
				{Effect: Deny, Actions: []string{"read", "write", "recall", "browse"}, Resources: []string{"memory:tenant", "memory:global"}},
				{Effect: Deny, Actions: []string{"read", "write", "define"}, Resources: []string{"sqlmem:tenant"}},
				{Effect: Deny, Actions: []string{"read", "write", "delete", "link", "browse", "propose", "review", "sync"}, Resources: []string{"document:tenant"}},
				{Effect: Deny, Actions: []string{"read"}, Resources: []string{"history:tenant", "history:global"}},
			}},
		// RFC FA D16: a website's user-management credential. The roster and
		// the password gate's management questions, across tenants; nothing
		// else.
		BaselineAuthManager: {Name: BaselineAuthManager, Description: "auth:manage — the user roster and the password gate's invites, resets and logins, nothing else",
			Rules: []Rule{
				{Effect: Allow, Actions: []string{"read", "manage"}, Resources: []string{"principal:user:*"}},
			}},
		BaselineSCIMProvisioner: {Name: BaselineSCIMProvisioner,
			Description: "scim:provision — the SCIM 2.0 service of its own tenant: its users and groups, never a token",
			Rules: []Rule{
				{Effect: Allow, Actions: []string{"read", "manage"}, Resources: []string{"principal:scim:*"}},
				{Effect: Deny, Actions: []string{"mint"}, Resources: []string{"principal:*"}},
			}},
		BaselineMetricsReader: {Name: BaselineMetricsReader,
			Description: "metrics:read — the Prometheus scrape, nothing else",
			Rules: []Rule{
				{Effect: Allow, Actions: []string{"read"}, Resources: []string{"runtime:metrics"}},
			}},
		BaselineWorkerAttacher: {Name: BaselineWorkerAttacher,
			Description: "workers:attach — a workspace worker's credential: nothing on any API surface",
			Rules:       denyAll(everyType()...)},
		BaselineRunPlane: {Name: BaselineRunPlane, Description: "a token limited to certain agents (RFC EF): the run plane only",
			Rules: []Rule{
				{Effect: Deny, Actions: []string{"author", "retire"}, Resources: []string{"def:*"}},
				{Effect: Deny, Actions: []string{"run", "author"}, Resources: []string{"team:*"}},
				{Effect: Deny, Actions: []string{"use"}, Resources: []string{"gateway:*"}},
				{Effect: Deny, Actions: []string{"manage"}, Resources: []string{"def:schedule/*", "def:webhook/*"}},
				{Effect: Deny, Actions: []string{"delete"}, Resources: []string{"run:*"}},
			}},
	}
}

// RunPlaneGranting is the run-plane list for a token that was granted
// off-run surfaces beside its agents (auth.Restrictions.Surfaces, RFC GA):
// the same denies, except that `use` is denied on every gateway kind but the
// granted ones, rather than on gateway:*. A surface is named as its gateway
// kind (speech, transcription). With none granted it is the list as built,
// so a confined token without a grant compiles exactly as before; a gateway
// kind added later is denied to a granted token too, because the kinds are
// read from the catalog here.
func RunPlaneGranting(surfaces []string) ACL {
	acl := Baselines()[BaselineRunPlane]
	if len(surfaces) == 0 {
		return acl
	}
	granted := make(map[string]bool, len(surfaces))
	for _, s := range surfaces {
		granted[s] = true
	}
	var denied []string
	for _, k := range gatewayKinds {
		if !granted[k] {
			denied = append(denied, "gateway:"+k)
		}
	}
	rules := make([]Rule, 0, len(acl.Rules))
	for _, r := range acl.Rules {
		if len(r.Resources) == 1 && r.Resources[0] == "gateway:*" {
			if len(denied) == 0 {
				continue
			}
			r.Resources = denied
		}
		rules = append(rules, r)
	}
	acl.Rules = rules
	return acl
}

// IsGatewayKind reports whether kind is one the catalog's gateway type names.
func IsGatewayKind(kind string) bool {
	for _, k := range gatewayKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// IsBuiltin reports whether name is a baseline list's.
func IsBuiltin(name string) bool {
	return len(name) > len(BuiltinPrefix) && name[:len(BuiltinPrefix)] == BuiltinPrefix
}
