package snapshot

// Snapshot coverage (RFC DP §3.2 a).
//
// Every table in the store schema is classified here: carried by a named
// envelope section, never allowed in an envelope, or deliberately left out for
// a stated reason. TestSnapshotCoverage_EveryTableIsClassified reads the table
// set from a freshly migrated store on each backend and fails in both
// directions — on a table with no entry here, and on an entry naming a table
// the schema no longer has. So adding a table forces the question "does a
// restore need this, and is it safe in a portable file?" on whoever adds it,
// instead of waiting for the next census to find the gap.
//
// The map is data for that guard (and for the restore-side cache refresh the
// later phases add); nothing at run time reads it.

// coverageKind is how a table relates to the snapshot envelope.
type coverageKind string

const (
	// coverSection: the table's rows travel in the named envelope section.
	coverSection coverageKind = "section"
	// coverNever: the table's rows must never reach an envelope — secret
	// material, or billing data (§3.1). The planted-value test enforces it.
	coverNever coverageKind = "never"
	// coverOmitted: not carried, for a stated non-secret reason (derived,
	// instance-local, TTL-bound, operational).
	coverOmitted coverageKind = "omitted"
)

// backendSet says which store backends have a table. Most tables exist on
// both; a few are postgres-only because only a postgres deployment can run
// multi-replica or use pgvector.
type backendSet uint8

const (
	onSQLite backendSet = 1 << iota
	onPostgres
	onBoth = onSQLite | onPostgres
)

// tableCoverage classifies one table.
type tableCoverage struct {
	Kind coverageKind
	// Section is the envelope section key that carries the rows (coverSection
	// only). It must be a key of the Sections struct.
	Section string
	// Secrets says what secret material the carried rows can hold
	// (coverSection only), leading with one of: "none", "by-reference",
	// "stripped:", "reported:".
	Secrets string
	// Reason explains a never / omitted classification, or a partial capture
	// of a section table.
	Reason string
	// Backends is where the table exists.
	Backends backendSet
	// Conditional, when set, says why the table may legitimately be absent
	// from a migrated schema; the guard then does not require it to exist.
	Conditional string
	// Cache names an in-process cache over this table that is filled at boot
	// and that a restore must refresh, or the restored rows are not live until
	// a restart (§4.11).
	Cache string
}

// tableCoverageMap is the classification of every store table, grouped by
// kind and alphabetical within a group.
var tableCoverageMap = map[string]tableCoverage{
	// ---- carried by an existing section ------------------------------------
	// A2A defs hold no secret material: a peer's auth names a per-run
	// credential key, a card's security schemes are public descriptions and
	// sign_with_key_env is an env NAME. Every body is re-validated on restore.
	// The peer tools are enumerated per run from the store, and the card is
	// read per request, so no cache needs a refresh.
	"a2a_agent_def_active":       {Kind: coverSection, Section: "a2a_agent_def_active", Secrets: "none", Backends: onBoth},
	"a2a_agent_defs":             {Kind: coverSection, Section: "a2a_agent_defs", Secrets: "by-reference: auth.bearer_credential_ref (a per-run credential key)", Backends: onBoth},
	"a2a_server_card_def_active": {Kind: coverSection, Section: "a2a_server_card_def_active", Secrets: "none", Backends: onBoth},
	"a2a_server_card_defs":       {Kind: coverSection, Section: "a2a_server_card_defs", Secrets: "by-reference: sign_with_key_env (an env var name)", Backends: onBoth},
	"agent_def_active":           {Kind: coverSection, Section: "agent_def_active", Secrets: "none", Backends: onBoth},
	"agent_defs": {Kind: coverSection, Section: "agent_defs", Backends: onBoth,
		Secrets: "reported: a literal header value in an inline hook block (capture_findings)"},
	"channel_cursors":  {Kind: coverSection, Section: "channels", Secrets: "none", Backends: onBoth},
	"channel_messages": {Kind: coverSection, Section: "channels", Secrets: "none", Backends: onBoth},
	// The `channels` table holds the runtime channel DEFINITIONS; the
	// `channels` envelope section is messages + cursors + the yaml config.
	"channels": {Kind: coverSection, Section: "channel_defs", Backends: onBoth,
		Secrets: "reported: a literal header value in the channel's hooks (capture_findings)"},
	// RFC IF Q3b: the deployment id, adopted by a restore so a moved
	// deployment keeps its commit addresses. The id is not secret: its hash
	// is in every shared-tenant commit address.
	"deployment_identity": {Kind: coverSection, Section: "deployment", Secrets: "none", Backends: onBoth,
		Cache: "useraddr.DeploymentLabel (relabelled from RestoreRefresh.DeploymentID)"},
	// RFC JF: once closed, the default of who may author code stays closed. A
	// restore sets the mark when the source has it and never takes it away.
	"code_authoring_closed": {Kind: coverSection, Section: "deployment", Secrets: "none", Backends: onBoth,
		Cache: "codeauthor.Policy (flushed on RestoreRefresh.CodeAuthoringClosed)"},
	// A Path name is a pointer (a document id, a memory key, a volume name),
	// never content. Restored last, and only when what it names is here; the
	// Path tool reads the store per call, so nothing is cached.
	"dirents": {Kind: coverSection, Section: "dirents", Secrets: "none", Backends: onBoth,
		Reason: "restored last, and a name is skipped when what it names is not on the target"},
	// Memory-backend and document-source defs name env vars, never values:
	// config.api_key_env and tenancy_strategy.env_pattern. Every body is
	// re-validated on restore, since base_url + api_key_env is an
	// exfiltration pair. Both lookups read the active def from the store per
	// call, so no cache needs a refresh.
	"document_source_def_active": {Kind: coverSection, Section: "document_source_def_active", Secrets: "none", Backends: onBoth},
	"document_source_defs": {Kind: coverSection, Section: "document_source_defs", Backends: onBoth,
		Secrets: "by-reference: config.api_key_env, tenancy_strategy.env_pattern (env var names)"},
	"evaluations": {Kind: coverSection, Section: "evaluations", Secrets: "none", Backends: onBoth},
	"events": {Kind: coverSection, Section: "paused_runs", Secrets: "none", Backends: onBoth,
		Reason: "only the transcript events of paused runs travel, inside their run's entry"},
	"hook_def_active": {Kind: coverSection, Section: "hook_def_active", Secrets: "none", Backends: onBoth},
	"hook_defs": {Kind: coverSection, Section: "hook_defs", Backends: onBoth,
		Secrets: "reported: a literal header value in an http hook body (capture_findings)"},
	"mcp_server_def_active": {Kind: coverSection, Section: "mcp_server_def_active", Secrets: "none", Backends: onBoth,
		Cache: "mcp.DynamicRegistry (filled from the active defs at boot)"},
	"mcp_server_defs": {Kind: coverSection, Section: "mcp_server_defs", Backends: onBoth,
		Secrets: "reported: a literal header or stdio env value (capture_findings)",
		Cache:   "mcp.DynamicRegistry (filled from the active defs at boot)"},
	"memory":                    {Kind: coverSection, Section: "memory", Secrets: "none", Backends: onBoth},
	"memory_backend_def_active": {Kind: coverSection, Section: "memory_backend_def_active", Secrets: "none", Backends: onBoth},
	"memory_backend_defs": {Kind: coverSection, Section: "memory_backend_defs", Backends: onBoth,
		Secrets: "by-reference: config.api_key_env, tenancy_strategy.env_pattern (env var names)"},
	"memory_embeddings": {Kind: coverSection, Section: "memory", Secrets: "none", Backends: onPostgres,
		Reason:      "travels as each memory entry's embedding",
		Conditional: "created only when the pgvector extension is available"},
	// The queue's payload is the conversation to consolidate: user data, not
	// an operator secret. Only undrained rows travel, and never a lease (that
	// is memory_cursors). The consolidator reads the queue from the store per
	// pass; nothing is cached.
	// RFC HW §3.7: each key's one previous value travels with the section, so
	// a restore can still undo an overwrite or a delete.
	"memory_prev": {Kind: coverSection, Section: "memory", Secrets: "none", Backends: onBoth,
		Reason: "carried as the memory section's previous values, times kept"},
	"memory_pending": {Kind: coverSection, Section: "memory_pending", Secrets: "none", Backends: onBoth,
		Reason: "undrained rows only, captured before memory (at-least-once) and restored un-drained"},
	"runs": {Kind: coverSection, Section: "paused_runs", Backends: onBoth,
		Secrets: "reported: a literal header value in the run_config's recorded hooks (capture_findings)",
		// user_slot is deliberately not carried: it names a slot in the source
		// cluster's user_quotas, which does not travel, so a restored row reads
		// NULL and its resume gives nothing back (no replica id either).
		Reason: "only runs with pause_state='paused' travel; per-run secrets are not columns; user_slot is omitted (a source-cluster slot)"},
	// A restored schedule's run state rides inside its def's entry, so a fire
	// count never travels without its def. The scheduler re-queries the store
	// every tick; it caches nothing a restore must refresh.
	"schedule_active_runs": {Kind: coverSection, Section: "schedule_defs", Secrets: "none", Backends: onBoth,
		Reason: "travels as the active_runs of its def's entry; the reconciler reads it from the store each tick"},
	"schedule_def_active": {Kind: coverSection, Section: "schedule_def_active", Secrets: "none", Backends: onBoth},
	"schedule_defs": {Kind: coverSection, Section: "schedule_defs", Backends: onBoth,
		Secrets: "stripped: literal user_credentials values (keys kept as stripped_credentials; the def travels with enabled:false)"},
	"schedule_run_state": {Kind: coverSection, Section: "schedule_defs", Secrets: "none", Backends: onBoth,
		Reason: "travels as the run_state of its def's entry"},
	"skill_def_active": {Kind: coverSection, Section: "skill_def_active", Secrets: "none", Backends: onBoth},
	// RFC HM Amendment 4 §A4.9: a tenant's stored design systems.
	"design_system_defs":       {Kind: coverSection, Section: "design_system_defs", Secrets: "none", Backends: onBoth},
	"design_system_def_active": {Kind: coverSection, Section: "design_system_def_active", Secrets: "none", Backends: onBoth},
	"skill_defs":               {Kind: coverSection, Section: "skill_defs", Secrets: "none", Backends: onBoth},
	"teamdef_active":           {Kind: coverSection, Section: "team_def_active", Secrets: "none", Backends: onBoth},
	"teamdefs": {Kind: coverSection, Section: "team_defs", Backends: onBoth,
		Secrets: "reported: a literal header value in an inline hook block (capture_findings)"},
	// A marker is the only record that an emptied tenant once had an owner,
	// and it is what refuses a second owner bootstrap there. The users rows
	// cannot re-derive it for a tenant that has none left, so a restore that
	// dropped it would hand such a tenant to whoever bootstraps it next.
	"tenant_bootstraps": {Kind: coverSection, Section: "users", Secrets: "none", Backends: onBoth,
		Reason: "carried as users.bootstraps (insert-or-ignore on restore); a snapshot written before that field restores markers only for the tenants whose users it creates"},
	"token_limits": {Kind: coverSection, Section: "token_limits", Secrets: "none", Backends: onBoth,
		Cache: "limits.Tracker (ceilings seeded at boot)"},
	"run_verdicts": {Kind: coverOmitted, Backends: onBoth,
		Reason: "a paused run's verdicts are restored from its transcript; who gave them is a person's record and is not carried"},
	"walk_groups": {Kind: coverSection, Section: "walk_groups", Secrets: "none", Backends: onBoth},
	"walk_places": {Kind: coverSection, Section: "queued_runs", Secrets: "none", Backends: onBoth,
		Reason: "the place of a stored waiting walk travels with its queued run; a running walk, or one a process waits for, is not carried"},
	// usage_carry is written FROM the token_limits section's usage_mtd block,
	// and read back into it by the next capture (limits.MonthToDate), so a
	// second hop keeps the first source's usage. Its estimated column (usage
	// counted without a provider's report) is part of that same total.
	"usage_carry": {Kind: coverSection, Section: "token_limits", Secrets: "none", Backends: onBoth,
		Reason: "travels as the aggregate month-to-date total, not as rows",
		Cache:  "limits.Tracker (month-to-date counters seeded at boot)"},
	"users": {Kind: coverSection, Section: "users", Secrets: "none", Backends: onBoth},
	// RFC EY access control. Authority rows with no secret material: a list
	// names resources and verbs, a membership or binding a subject, group or
	// token DEFINITION id (never a bearer). Every row is re-validated by the
	// store on restore. The resolver re-reads the store whenever a tenant's
	// acl_version moves, so the cache it keeps needs no boot-time refill; the
	// restore bumps that version per row and the caller publishes on the
	// invalidation topic for the tenants it touched.
	"acl_bindings":       {Kind: coverSection, Section: "acl", Secrets: "none", Backends: onBoth},
	"acl_defs":           {Kind: coverSection, Section: "acl", Secrets: "none", Backends: onBoth},
	"user_group_members": {Kind: coverSection, Section: "acl", Secrets: "none", Backends: onBoth},
	"user_groups":        {Kind: coverSection, Section: "acl", Secrets: "none", Backends: onBoth},
	// The counter is never copied: a cache compares it for equality, so
	// setting the target's to the source's value could make a stale cached
	// set read as current. Each restored row bumps the target's own instead.
	"acl_version": {Kind: coverSection, Section: "acl", Secrets: "none", Backends: onBoth,
		Reason: "not carried as rows: each restored acl row bumps the target's own per-tenant counter"},
	// RFC FA P5 per-tenant gate policy: names gates of THIS deployment's
	// config, which a target may not have; it is authority without a section
	// yet. auth.tenant_policies in config is the durable floor that survives
	// any restore.
	// A tenant's own trace export. It names its header credential, which is
	// never carried; the target re-applies its own operator rules before it
	// exports.
	"tenant_telemetry_policies": {Kind: coverSection, Section: "tenant_telemetry", Secrets: "none", Backends: onBoth,
		Cache: "tenanttelemetry.Manager (reloaded after a restore and every minute)"},
	// When a tenant's captured content was exported to its own collector.
	// The record is this deployment's account of what IT sent; a target
	// deployment sent nothing, so its erasure report must not claim it did.
	"tenant_telemetry_content_exports": {Kind: coverOmitted, Backends: onBoth,
		Reason: "RFC GG P3: when this deployment exported a tenant's captured content, for its own erasure report; a target exported nothing"},
	// RFC IU: the layers in force. The history is the source's own.
	"model_config_revisions": {Kind: coverSection, Section: "model_config", Secrets: "none", Backends: onBoth,
		Cache:  "modelconfig.Manager (re-read after a restore and every minute)",
		Reason: "each layer's current revision only; the target starts its own history"},
	"model_config_policies": {Kind: coverSection, Section: "model_config", Secrets: "none", Backends: onBoth,
		Cache: "modelconfig.Manager (re-read after a restore and every minute)"},
	"tenant_auth_policies": {Kind: coverOmitted, Backends: onBoth,
		Reason: "RFC FA P5: per-tenant gate policies name the source config's gates; not yet carried, re-declare in auth.tenant_policies or re-apply after a restore"},
	// A volume's stored path is a filesystem grant lookup trusts, so it never
	// travels: the target derives it under its own dynamic root. lookup reads
	// the row per resolution, so nothing is cached.
	"volume_defs": {Kind: coverSection, Section: "volume_defs", Secrets: "none", Backends: onBoth,
		Reason: "name and mode only; the host path is re-derived on the target and the empty directory created there"},
	// RFC HX: outbound webhooks name their credentials as $cred: references only (D6).
	"outbound_webhook_defs": {Kind: coverSection, Section: "outbound_webhook_defs", Backends: onBoth,
		Secrets: "by-reference: credentials and the signing secret are $cred: names, never values (RFC HX D6)"},
	"outbound_webhook_def_active": {Kind: coverSection, Section: "outbound_webhook_def_active", Secrets: "none", Backends: onBoth},
	// The receiver re-reads the active def per delivery; nothing is cached.
	"webhook_def_active": {Kind: coverSection, Section: "webhook_def_active", Secrets: "none", Backends: onBoth},
	"webhook_defs": {Kind: coverSection, Section: "webhook_defs", Backends: onBoth,
		Secrets: "stripped: literal user_credentials values (keys kept as stripped_credentials; the def travels with enabled:false)"},

	// credential_defs is carried only in part (RFC GB, owner decision): an
	// OAuth credential's config, URL restriction and key, restored without a
	// grant so its owner only connects it again. Every sealed value — every
	// ordinary credential and crypto key whole, and an OAuth credential's
	// tokens, device code and registration — stays behind, as do the names of
	// every other credential. Was coverNever before RFC GB.
	"credential_defs": {Kind: coverSection, Section: "oauth_credentials", Backends: onBoth,
		Secrets: "stripped: every sealed value, and every credential but an OAuth one (whose config, allowed_urls and key travel; restored with no grant)"},

	// ---- never in an envelope (§3.1) ----------------------------------------
	"operator_token_defs": {Kind: coverNever, Backends: onBoth,
		Reason: "bearer-authentication material; restoring one would make a source bearer valid on the target"},
	"ui_sessions": {Kind: coverNever, Backends: onBoth,
		Reason: "browser login sessions bound to one browser on THIS deployment; restoring one would let a source cookie authenticate on the target"},
	// RFC FL app sign-ins: hashes of authorization codes and refresh
	// tokens, and the families that bind them. Authentication material like
	// ui_sessions: a restored family would let a source app's refresh token
	// mint access tokens on the target.
	"oauth_codes": {Kind: coverNever, Backends: onBoth,
		Reason: "60-second single-use authorization codes issued on THIS deployment"},
	"oauth_refresh_families": {Kind: coverNever, Backends: onBoth,
		Reason: "app sign-ins on THIS deployment; restoring one would let a source refresh token mint access tokens on the target"},
	// RFC FL P0b: a runtime app client names where people's sign-in codes
	// go. Its redirect URIs and origins are THIS deployment's apps, and its
	// sign-ins (above) never travel; a target registers its own clients.
	// RFC HM Amendment 5 §A5.1 (P4): a tenant's uploaded fonts. Not carried,
	// as ruled with P4: the face files are binary, up to 32 MiB a tenant,
	// and the JSON envelope is the wrong vehicle for them. A restored host
	// has the tenant upload them again; until then a restored surface whose
	// design pins a face (P5) draws that text in its fallback.
	"font_defs": {Kind: coverOmitted, Backends: onBoth,
		Reason: "tenant font families name binary face files (font_files) that are not carried yet; re-uploaded on the target"},
	"font_def_active": {Kind: coverOmitted, Backends: onBoth,
		Reason: "active pointers of font_defs, which are not carried"},
	"font_files": {Kind: coverOmitted, Backends: onBoth,
		Reason: "binary WOFF2 face files, up to 32 MiB a tenant, outside the JSON envelope's size; re-uploaded on the target"},
	"font_file_usage": {Kind: coverOmitted, Backends: onBoth,
		Reason: "derived: the sum of font_files' sizes per tenant, and the row a font create locks"},
	// RFC IR P1: pictures, video and audio surfaces pinned from a tenant's
	// documents, volumes or inbox. Binary, up to the tenant bound (2 GiB by
	// default), so not carried in the JSON envelope, as font files. The
	// surfaces themselves are not restored live either; a surface shown
	// again on the target re-pins from its sources.
	"surface_media": {Kind: coverOmitted, Backends: onBoth,
		Reason: "not carried as a table: the pictures a parked surface shows travel in its workspace entry (RFC IR §4.11) within max_snapshot_mb, and the rest are re-pinned from their sources on the target"},
	"surface_media_refs": {Kind: coverOmitted, Backends: onBoth,
		Reason: "which exposure refers to which surface_media row; derived from the surfaces' trees, and the media are not carried"},
	"surface_media_parts": {Kind: coverOmitted, Backends: onBoth,
		Reason: "the bytes of the video and audio in surface_media, which a snapshot leaves out (RFC IR ruling R5); re-pinned from their sources on the target"},
	"surface_media_stages": {Kind: coverOmitted, Backends: onBoth,
		Reason: "files being written to surface_media right now; a stage ends with the call writing it"},
	"surface_media_usage": {Kind: coverOmitted, Backends: onBoth,
		Reason: "derived: the sum of surface_media sizes per tenant, and the row its writers lock"},
	"client_defs": {Kind: coverOmitted, Backends: onBoth,
		Reason: "runtime app clients registered on THIS deployment; a restored one would send this deployment's sign-in codes to the source's apps"},
	// RFC ID part C: hashes of confidential clients' secrets. Like a
	// bearer, a carried one would let the source's app authenticate here.
	"client_secrets": {Kind: coverNever, Backends: onBoth,
		Reason: "hashes of confidential app-client secrets; carried, one would authenticate a source app on the target"},
	// RFC ID part C: the id_token signing keys. A carried key would let the
	// target sign id_tokens relying parties trust as the source's (and its
	// private half is sealed under the source's LOOMCYCLE_SECRET_KEY anyway);
	// a target makes its own on first use.
	"oidc_signing_keys": {Kind: coverNever, Backends: onBoth,
		Reason: "id_token signing keys of THIS deployment; carried, the target could sign tokens relying parties trust as the source's"},
	"oidc_alg_signing_keys": {Kind: coverNever, Backends: onBoth,
		Reason: "id_token signing keys of THIS deployment, as oidc_signing_keys"},
	"oauth_refresh_tokens": {Kind: coverNever, Backends: onBoth,
		Reason: "hashes of app refresh tokens; carried, one would authenticate a source app on the target"},
	"token_usage": {Kind: coverNever, Backends: onBoth,
		Reason: "the per-call billing ledger; only a month-to-date aggregate may travel, with token_limits"},
	"usage_counters": {Kind: coverNever, Backends: onPostgres,
		Reason: "sums of this deployment's ledger; the month-to-date aggregate travels with token_limits"},
	"usage_archive": {Kind: coverNever, Backends: onBoth,
		Reason: "rolled-up billing ledger"},
	// RFC FA P2 auth-gate state, treated like operator_token_defs and
	// credential_defs: authentication material never travels, and the
	// target re-issues logins. The credentials, second factors and codes are
	// peppered, sealed or hashed with keys the target does not hold (so they
	// would not even work there), and each is still offline-attackable or
	// replayable material. An identity holds no secret, but it is an
	// authentication binding: for an OIDC gate the (issuer, sub) row alone
	// lets that external account log in as the user. The users section
	// carries the users (and the tenant_bootstraps markers); a restored user
	// has no login until one is issued on the target.
	"user_identities": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: login-to-user bindings with no secret, but restoring one would let a source login (an OIDC subject, a password login) sign in on the target"},
	// The one gate table that travels: a denial, not a way in. See
	// UsersSection.UnlinkedAccounts.
	"user_identity_unlinks": {Kind: coverSection, Section: "users", Secrets: "none", Backends: onBoth,
		Reason: "carried as users.unlinked_accounts: identities do not travel, so on the target the gate would link an unlinked account again at its first sign-in"},
	"user_credentials": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: password hashes peppered with a key outside the database; secret material like an operator token hash, and useless on a target without that pepper"},
	"user_totp": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: TOTP secrets sealed under the source's deployment key, like credential_defs ciphertext"},
	"user_recovery_codes": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: hashes of single-use second-factor recovery codes; a carried code would bypass the second factor on the target"},
	"auth_invites": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: hashes of single-use sign-up codes; a restored live invite would admit a sign-up (or attach a password to a user) on the target"},
	"gate_invitations": {Kind: coverNever, Backends: onBoth,
		Reason: "RFC IV: not carried: a restored live invitation would let whoever holds the address sign in as the user on the target; an operator there invites the person again"},
	"auth_resets": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: hashes of single-use password-reset codes; a restored live reset would set a user's password on the target"},
	// RFC FA P4: the replay cache holds only labels of assertions already
	// used here, and a removal is a schedule (unbind, erase) for THIS
	// deployment's lifecycle policy. The users section carries the disabled
	// status, so a restored removed user stays disabled; the target's
	// operator re-starts the removal if its later stages are wanted there.
	"auth_assertion_jtis": {Kind: coverOmitted, Backends: onBoth,
		Reason: "minutes-long replay cache of external-gate assertions used on THIS deployment"},
	"auth_removals": {Kind: coverOmitted, Backends: onBoth,
		Reason: "the source's removal schedule (unbind/erase due times); the carried users keep their disabled status"},
	// The mark goes with the tokens, which never travel: a restore onto a new
	// instance brings no admin token, so it must not say there was one, and a
	// target's own mark is left alone.
	"admin_token_used": {Kind: coverOmitted, Backends: onBoth,
		Reason: "says THIS deployment has had an admin operator token; the tokens never travel (operator_token_defs)"},
	// RFC FA P5: a device authorization is a ten-minute login in progress; an
	// approved row redeems into a bearer for whoever holds the device code.
	"device_authorizations": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: in-flight device logins (hashed codes, at most ten minutes old); a restored approved row would mint a token on the target for a device code issued by the source"},
	// RFC FA P6, on the same footing: a passkey is a login credential (its
	// public key lets the authenticator sign in), and a SCIM resource is a
	// provider-to-user binding like an identity. The users section carries
	// the users; the target's provider re-provisions the bindings.
	"user_passkeys": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: WebAuthn credentials (public keys and counters); restoring one would let the source's authenticator sign in on the target"},
	"webauthn_ceremonies": {Kind: coverOmitted, Backends: onBoth,
		Reason: "not carried: begun WebAuthn challenges of the source, minutes long, consumed once"},
	"scim_users": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: provider-to-user bindings, like user_identities; the target's provider re-provisions them"},
	"scim_groups": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: provider-to-group bindings; the target's provider re-provisions them"},
	"scim_group_members": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: the provider's group memberships; the target's provider re-provisions them"},
	// RFC FZ Part E: the store-backed audit stream. Exported on its own route
	// (GET /v1/_audit), never carried: its rows are signed under the source's
	// key, and splicing them into a target's chains would fork them.
	"audit_events": {Kind: coverNever, Backends: onBoth,
		Reason: "the source's signed audit chain; exported with GET /v1/_audit, never restored into another deployment's chains"},
	"audit_heads": {Kind: coverNever, Backends: onBoth,
		Reason: "the heads and retention anchors of the source's audit chains"},
	"retention_overrides": {Kind: coverNever, Backends: onBoth,
		Reason: "a timed decision (24 hours at most) to store one agent's runs on THIS deployment; carrying it would switch storage on somewhere nobody asked for it"},

	// ---- deliberately not carried -------------------------------------------
	"change_subscription_cursors": {Kind: coverOmitted, Backends: onBoth,
		Reason: "positions of external change subscribers; meaningless on another instance"},
	"channel_hook_state": {Kind: coverOmitted, Backends: onBoth,
		Reason: "advisory hook progress owned by the source; the target re-decides held messages"},
	"team_walk_limit_hits": {Kind: coverOmitted, Backends: onBoth,
		Reason: "how often the source's walks over a queued message ran out of time; the target counts its own walks"},
	"dynamic_agents": {Kind: coverOmitted, Backends: onBoth,
		Reason: "TTL-bound, run-scoped registrations"},
	// RFC GW P4: a tenant's egress routes. Carrying them needs a section and
	// a restore that re-applies the target's operator ceiling (tenant_routes,
	// tenant_hosts, operator route names); until that follow-up a restored
	// tenant re-creates its routes.
	"egress_route_defs": {Kind: coverOmitted, Backends: onBoth,
		Reason: "tenant egress routes must pass the target's operator ceiling again; snapshot section is a follow-up"},
	"volume_def_leftovers": {Kind: coverOmitted, Backends: onBoth,
		Reason: "whose files a deleted volume left on the source's disk, which never travel"},
	"ephemeral_volume_defs": {Kind: coverOmitted, Backends: onBoth,
		Reason: "run-bound scratch volumes"},
	// RFC HE F4 / RFC HS S1: a row is bound to the sha256 of a file on this
	// deployment's disk, which a snapshot does not carry; on a target whose
	// files differ it would be stale, and stale reads as no row anyway.
	"file_provenance": {Kind: coverOmitted, Backends: onBoth,
		Reason: "bound to file bytes on the source's disk, which never travel"},
	// A workspace's files live on a worker and never travel (RFC GW P12).
	// A template's archive is a file under the data directory that never
	// travels; its row joins snapshots, if ever, with durable state (P12).
	"workspace_templates": {Kind: coverOmitted, Backends: onBoth,
		Reason: "RFC GW P6 D-P6-36: template rows stay with their archives under the data directory; durable workspace state is P12"},
	// RFC GW P12: a workspace's row (its pin) travels; its files never do.
	// A git record's credential is a reference ($cred:/$ghapp: name).
	"workspaces": {Kind: coverSection, Section: "workspaces", Backends: onBoth,
		Secrets: "by-reference: git.credential (a $cred:/$ghapp: name)"},
	// A workspace's exposed ports (RFC GW P9): each names a port a server
	// on a worker serves now, and goes with its workspace's row, which is
	// not carried either. A restore must not bring back a page that points
	// at nothing. No secret is in them (the id opens nothing without the
	// user's own bearer), so omitted, not never; idle ones expire.
	"workspace_exposures": {Kind: coverOmitted, Backends: onBoth,
		Reason: "RFC GW P9: an exposure is a live page of a server on a worker; it goes with its workspace row (not carried before P12) and expires when idle; a parked persistent surface travels inside its durable workspace's entry (RFC IH D31)"},
	// A surface's members go with its exposure, which is not carried. RFC IH
	// D31 carries a persistent (parked) surface's with its durable
	// workspace row, in P4.
	"workspace_exposure_members": {Kind: coverOmitted, Backends: onBoth,
		Reason: "RFC IH P1: a live surface's members go with its exposure, which is not carried; a parked persistent surface's travel inside its durable workspace's entry (RFC IH D31)"},
	// RFC IH P4a: each deletion of a user row, so a deleted owner's
	// persistent surfaces close. A snapshot carries the users it was taken
	// with; a deletion after it is the target's own, made there.
	"user_deletions": {Kind: coverOmitted, Backends: onBoth,
		Reason: "RFC IH §6.13.5: a deletion mark is the deployment's own record of a delete made on it; a snapshot carries the users as they were when it was taken"},
	// RFC IP: who is admitted from which tenant. A restored guest's user is a
	// plain row with no token or sign-in (neither travels), so nobody can use
	// it until an operator of the target acts.
	"guest_memberships": {Kind: coverOmitted, Backends: onBoth,
		Reason: "RFC IP: a membership stands on a home user of the deployment it was made on; the restored user row has no token and no sign-in, and the tenant admits the person again"},
	// RFC IH P4a: the pictures and scripts a parked surface's park copied.
	"workspace_exposure_assets": {Kind: coverOmitted, Backends: onBoth,
		Reason: "RFC IH D31: a parked persistent surface's copies travel inside its durable workspace's entry; a live surface keeps none"},
	// RFC IH P3: who has a shared surface's page open.
	"workspace_exposure_presence": {Kind: coverOmitted, Backends: onBoth,
		Reason: "RFC IH §6.8: presence is who has a page open on this deployment now, and last_seen a day's hint; a restored deployment has no page open"},
	// interrupts: a pending ask blocks inside tool dispatch, and a pause parks a
	// run only at an iteration boundary, so a paused run cannot be waiting on
	// one; everything else in the table is audit. Capture checks the
	// assumption for every paused run it carries and reports a violation as a
	// capture finding (see pausedRunInterruptFindings), so a future interrupt
	// kind that parks at a boundary is loud rather than silently dropped.
	"interrupts": {Kind: coverOmitted, Backends: onBoth,
		Reason: "a pending ask cannot belong to a paused run (capture checks it); the rest is audit"},
	"memory_changes": {Kind: coverOmitted, Backends: onBoth,
		Reason: "derived change log"},
	"memory_cursors": {Kind: coverOmitted, Backends: onBoth,
		Reason: "consolidation watermarks and a lease owned by a source replica"},
	// RFC HX §6: deliveries waiting in the outbox are not captured. Their
	// bodies are agent data in flight, and a restore on another deployment
	// would send them a second time from there.
	"outbound_webhook_deliveries": {Kind: coverOmitted, Backends: onBoth,
		Reason: "RFC HX §6: queued sends are agent data in flight; a restore elsewhere would re-send them"},
	"auth_login_states": {Kind: coverNever, Backends: onBoth,
		Reason: "not carried: ten-minute half-finished redirect logins bound to one browser on THIS deployment"},
	"auth_throttle": {Kind: coverOmitted, Backends: onBoth,
		Reason: "not carried: short-lived login-failure counters of the source (no secret); they mean nothing on an instance that did not see the failures"},
	"auth_guard_guesses": {Kind: coverOmitted, Backends: onBoth,
		Reason: "not carried: what the source's auth guard saw, as keyed hashes; it means nothing on an instance that did not see it"},
	"auth_guard_sources": {Kind: coverOmitted, Backends: onBoth,
		Reason: "not carried: what the source's auth guard saw, as keyed hashes; it means nothing on an instance that did not see it"},
	"auth_guard_attacks": {Kind: coverOmitted, Backends: onBoth,
		Reason: "not carried: what the source's auth guard saw, as keyed hashes; it means nothing on an instance that did not see it"},
	"auth_guard_alarms": {Kind: coverOmitted, Backends: onBoth,
		Reason: "not carried: what the source's auth guard saw, as keyed hashes; it means nothing on an instance that did not see it"},
	"process_samples": {Kind: coverOmitted, Backends: onBoth,
		Reason: "operational metrics of the source process"},
	"cluster_leases": {Kind: coverOmitted, Backends: onPostgres,
		Reason: "locks held by the source cluster's live replicas"},
	"online_jobs": {Kind: coverOmitted, Backends: onPostgres,
		Reason: "which index builds this database has had; the target runs its own"},
	"replicas": {Kind: coverOmitted, Backends: onPostgres,
		Reason: "the source cluster's replica membership"},
	"runtime_state": {Kind: coverOmitted, Backends: onPostgres,
		Reason: "the source cluster's pause/resume state"},
	"schema_migrations": {Kind: coverOmitted, Backends: onPostgres,
		Reason: "the target's own migrator stamps its schema version"},
	"session_embeddings": {Kind: coverOmitted, Backends: onBoth,
		Reason: "derived from transcripts and rebuildable"},
	"sessions": {Kind: coverOmitted, Backends: onBoth,
		Reason: "restore synthesizes a session per paused run from the run entry"},
	"snapshots": {Kind: coverOmitted, Backends: onBoth,
		Reason: "the snapshot store itself"},
	"team_webhook_arms": {Kind: coverOmitted, Backends: onBoth,
		Reason: "leases of walks running on the source; a restored instance runs none, and a walk re-arms its own"},
	"tenant_run_counts": {Kind: coverOmitted, Backends: onPostgres,
		Reason: "live run counts of the source cluster's replicas"},
	"user_quotas": {Kind: coverOmitted, Backends: onPostgres,
		Reason: "live concurrency slots of the source cluster"},
	"webhook_deliveries": {Kind: coverOmitted, Backends: onBoth,
		Reason: "TTL-bound replay guard of the deliveries the source accepted, like the receiver's in-process one"},
	"webhook_delivery_counts": {Kind: coverOmitted, Backends: onBoth,
		Reason: "operational counts of the source's deliveries; a restored instance counts its own from zero"},
}
