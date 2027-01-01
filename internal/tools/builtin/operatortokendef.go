package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/dynvol"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// OperatorTokenDef is the RFC L built-in that mints, rotates, retires,
// and inspects the bearer tokens that replace the single
// LOOMCYCLE_AUTH_TOKEN shared secret. Each token binds an AUTHORITATIVE
// PRINCIPAL (tenant_id + subject + allowed_scopes) that the auth
// middleware (PR2) stamps into ctx.
//
// This is an OPERATOR-ADMIN capability — it is reached only via the
// admin transports (CLI / POST /v1/_operatortokendef / gRPC / MCP), all
// of which set OperatorTokenDefPolicy{Admin:true} after clearing the
// substrate:admin scope check. Agents do NOT get this tool in their
// tools, and the default policy is deny.
//
// NOT a versioned/forkable substrate Def: a secret has no "content hash
// to fork", so there is no fork op, no version, no active pointer —
// rotation (not promotion) is the lifecycle.
type OperatorTokenDef struct {
	// Store is the persistence backend. Required.
	Store store.Store

	// Hasher turns a minted token into its stored token_hash — the same
	// hasher the auth lookup uses (config.Env.TokenHasher: the explicit
	// LOOMCYCLE_OPERATOR_TOKEN_PEPPER, else one derived from
	// LOOMCYCLE_SECRET_KEY). The zero value hashes with no pepper
	// (single-binary dev).
	Hasher auth.TokenHasher

	// Audit records create/rotate/retire. Never nil at runtime (main.go
	// wires audit.NopSink when no path is configured).
	Audit audit.Sink
	// Unrecorded counts a retirement made although its audit record could
	// not be written ahead (loomcycle_audit_unrecorded_total); nil = not
	// counted.
	Unrecorded func(action string)

	// RotationGraceSeconds is the default window during which a rotated
	// token still authenticates. 0 → 24h.
	RotationGraceSeconds int

	// MaxScopes caps the allowed_scopes list length (defense-in-depth).
	// 0 → 64.
	MaxScopes int

	// LegacyTokenSet reports whether LOOMCYCLE_AUTH_TOKEN is configured.
	// When false, retiring the LAST admin-scoped token would leave no admin
	// credential (and a restart would find no authentication configured), so
	// the last-admin guard in endToken refuses it. When a legacy fallback
	// exists, retiring the last admin merely re-enables it (recoverable), so
	// the guard does not fire. A func read at retire time, like AdminPrincipalDeclared: a config
	// reload can set or clear the secret, and the bearer check reads it live,
	// so the guard must judge the same config. Nil means not set.
	LegacyTokenSet func() bool

	// AdminPrincipalDeclared reports whether a config principal that can log in
	// holds substrate:admin. Then retiring the last admin token leaves an admin
	// credential and, since declared principals keep auth on, no open mode, so
	// endToken allows it. A declared principal WITHOUT admin keeps auth on
	// too, but the retire would leave nobody able to manage tokens, so it stays
	// refused. A func read at retire time, not a boot value: a config reload
	// can drop the admin principal, and a stale "yes" would then let the last
	// admin token go — leaving no admin, or with no principal left, open mode.
	// Nil means no admin principal.
	AdminPrincipalDeclared func() bool

	// ConfigTenants are the tenant ids the config `principals:` block declares
	// (config.PrincipalTenants, captured at boot like the principals themselves).
	// create refuses a tenant that differs from one of these only by case.
	ConfigTenants []string

	// PersonalWorkers reports whether workspace.personal_workers is on, read
	// at each create so a reload that turns it off stops new mints. Nil is
	// off: a worker_personal create is refused.
	PersonalWorkers func() bool

	// MintNeedsAuditStream refuses a create that would make the posture
	// require the store-backed audit stream the server did not open at boot
	// (Server.AuditStreamMintGuard); nil checks nothing. Called before the
	// audit intent, so a refused mint writes nothing. On success it returns
	// release, called once the insert has returned: the check and the
	// insert are one step against other mints.
	MintNeedsAuditStream func(ctx context.Context, tenant, name string) (release func(), err error)

	// rotationCleanup bounds each step that settles a failed rotation;
	// 0 is rotationCleanupTimeout.
	rotationCleanup time.Duration
}

// operatorTokenNameRe constrains name / tenant_id / subject. RFC L:
// the subject becomes the authoritative user_id (it overrides the wire
// user_id at run creation), and user_id must satisfy validIdent
// ([A-Za-z0-9_-]) so it is safe as a URL path segment + fairness key —
// hence no '.' or ':' here. Tenants/names share the charset for symmetry.
var operatorTokenNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

const operatorTokenDefDescription = `Mint, rotate, retire, and inspect operator auth tokens (see Context op=help topic=operator-tokens). ` +
	`Each token binds a principal {tenant_id, subject, allowed_scopes}. ` +
	`OPERATOR-ADMIN, except that a tenant operator may manage its own tenant's metrics scrape tokens ` +
	`(scopes ["metrics:read"], always tenant_metrics). A workspace worker's token holds ["workers:attach"] alone ` +
	`and serves its tenant_id, or every tenant with worker_shared (admin only). Operations: create, rotate, retire, get, list. ` +
	`The token plaintext is shown ONCE on create/rotate and never again.`

const operatorTokenDefInputSchema = `{
  "type": "object",
  "properties": {
    "op":         {"type": "string", "enum": ["create","rotate","retire","get","list"], "description": "Operation to perform."},
    "name":       {"type": "string", "description": "Token name (required for create/list; create/rotate/retire accept name or def_id)."},
    "def_id":     {"type": "string", "description": "Existing def_id (for get; alternative target for rotate/retire)."},
    "tenant_id":  {"type": "string", "description": "Authoritative tenant (required for create)."},
    "subject":    {"type": "string", "description": "Authoritative subject (optional for create; defaults to tok-<name>). May not start with \"_\", reserved for the runtime's own names."},
    "scopes":     {"type": "array", "items": {"type": "string"}, "description": "Allowed scopes from the closed catalog. REQUIRED on create (except with import_token) — an omitted list is refused rather than defaulting to [substrate:admin], because that made a mistyped key mint a full-power token. Note the asymmetry: the request field is scopes, the response echoes it as allowed_scopes."},
    "ttl_seconds": {"type": "integer", "description": "Lifetime in seconds (create). The token stops authenticating when it runs out, and a later rotate does not extend it. Omit for a token that never expires. Refused for a token holding substrate:admin."},
    "agents": {"type": "array", "items": {"type": "string"}, "description": "Optional (create). Limits the token to starting these agents as top-level runs, and to the run endpoints: it is refused everywhere else, whatever its scopes. An agent a listed one spawns is not limited. Omit for no limit; an empty list is refused."},
    "surfaces": {"type": "array", "items": {"type": "string", "enum": ["speech", "transcription", "inbox_put", "volume_files"]}, "description": "Optional (create, with agents). Off-run calls the agent-limited token may still make: \"speech\" (POST /v1/audio/speech) and \"transcription\" (POST /v1/audio/transcriptions), either of which also opens GET /v1/_speech; \"inbox_put\" (PUT /v1/runs/{run_id}/inbox/{name}, a file into the inbox of a run the token's subject owns); \"volume_files\" (GET /v1/volumes/{volume}/files/{path}, a file of a named volume the token's subject wrote). Refused without agents. A token can grant only the surfaces it holds itself."},
    "overrides": {"description": "Optional (create). Locks the per-run settings for runs this token starts, and for retunes it makes: the string \"none\" (every such setting is locked — the model, provider, tier, effort, sampling, limits, output format and the rest), or an array of the settings it may still set. A request that sets a locked one is refused, not ignored. Omit for no lock."},
    "rate": {"type": "object", "description": "Optional (create). Bounds how often this token may start runs: {\"per_minute\": N, \"burst\": M}. burst is how many it may start at once from idle (default: per_minute). A start past the rate is refused with a time to wait. Omit to use the server's default, if it has one.", "properties": {"per_minute": {"type": "integer"}, "burst": {"type": "integer"}}, "required": ["per_minute"]},
    "retention": {"type": "string", "enum": ["none", "default"], "description": "Optional (create). \"none\" makes every run this token starts a no-trace run: its content is delivered to the caller and stored nowhere, and neither a request nor an agent can change that. Omit (or \"default\") to leave the mode to the request and the agent."},
    "worker_personal": {"type": "boolean", "description": "Optional (create, scopes exactly [\"workers:attach\"] only; admin only; needs workspace.personal_workers on). true mints a user's PERSONAL workspace-worker token (RFC GW P13): the worker serves only subject's runs, and subject must be an enabled user of tenant_id. Never with worker_shared. A tenant operator mints one on POST /v1/_users/{subject}/tokens with purpose personal_worker instead."},
    "tenant_metrics": {"type": "boolean", "description": "Optional (create, scopes exactly [\"metrics:read\"] only). true limits the scrape token to its own tenant's series on GET /metrics, with none of the whole runtime's. Omit for the full view. Always on for a token a tenant operator mints, which may not set it false."},
    "worker_shared": {"type": "boolean", "description": "Optional (create, scopes exactly [\"workers:attach\"] only; admin only). true mints a SHARED workspace-worker token: the worker serves every tenant. Omit for a worker that serves only the token's tenant_id. A tenant operator cannot set it."},
    "grace_seconds": {"type": "integer", "description": "Rotation grace window override (rotate)."},
    "import_token": {"type": "string", "description": "Migration only (create): bind an existing secret (the legacy LOOMCYCLE_AUTH_TOKEN) instead of minting. Hashed, never echoed."}
  },
  "required": ["op"]
}`

type operatorTokenDefInput struct {
	Op         string   `json:"op"`
	Name       string   `json:"name,omitempty"`
	DefID      string   `json:"def_id,omitempty"`
	TenantID   string   `json:"tenant_id,omitempty"`
	Subject    string   `json:"subject,omitempty"`
	Scopes     []string `json:"scopes,omitempty"`
	TTLSeconds *int64   `json:"ttl_seconds,omitempty"`
	// Agents is a pointer so an absent list (no limit) and an empty one
	// (refused) are told apart.
	Agents    *[]string            `json:"agents,omitempty"`
	Surfaces  []string             `json:"surfaces,omitempty"`
	Overrides *auth.OverridePolicy `json:"overrides,omitempty"`
	Rate      *auth.RateLimit      `json:"rate,omitempty"`
	Retention string               `json:"retention,omitempty"`
	// TenantMetrics is a pointer so a tenant operator's explicit false is
	// refused rather than read as "omitted".
	TenantMetrics *bool `json:"tenant_metrics,omitempty"`
	// WorkerShared mints a workers:attach token that serves every tenant
	// (RFC GW Q2). Only the admin path reads it; the tenant operator's path
	// refuses the field.
	WorkerShared *bool `json:"worker_shared,omitempty"`
	// WorkerPersonal mints a user's personal worker token (RFC GW P13).
	WorkerPersonal *bool `json:"worker_personal,omitempty"`
	GraceSeconds   *int  `json:"grace_seconds,omitempty"`
	// ImportToken (Decision 10 migration) binds an existing secret —
	// the legacy LOOMCYCLE_AUTH_TOKEN via `--copy-from-env` — instead of
	// minting. Admin-only; the plaintext is hashed, never echoed.
	ImportToken string `json:"import_token,omitempty"`
}

// Name implements tools.Tool.
func (s *OperatorTokenDef) Name() string { return "OperatorTokenDef" }

// Description implements tools.Tool.
func (s *OperatorTokenDef) Description() string { return operatorTokenDefDescription }

// InputSchema implements tools.Tool.
func (s *OperatorTokenDef) InputSchema() json.RawMessage {
	return json.RawMessage(operatorTokenDefInputSchema)
}

// Execute implements tools.Tool.
func (s *OperatorTokenDef) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if s.Store == nil {
		return errResult("OperatorTokenDef tool: not configured (no Store backend)"), nil
	}
	pol := tools.OperatorTokenDefPolicy(ctx)
	if !pol.Admin && !pol.TenantScrape {
		// Default-deny: only the transports grant this, from the principal.
		return errResult("OperatorTokenDef tool: requires operator-admin (substrate:admin)"), nil
	}
	// ⚠️ UNKNOWN KEYS ARE REFUSED ON THIS TOOL, which is not how the rest of
	// the substrate reads its input — and the asymmetry is the point.
	//
	// Everywhere else a stray field is harmless: the value is dropped and the
	// caller gets a def that differs from what they typed. Here the dropped
	// field decided PRIVILEGE, and the surrounding defaults turned "I did not
	// understand your key" into "you now hold admin". `allowed_scopes` is the
	// key that did it, and it is not an unreasonable guess: the response echoes
	// the list under that name and so does the stored column.
	//
	// So this input is parsed strictly. An operator who mistypes a field on a
	// token mint gets a 400 naming the field, not a token with more power than
	// they asked for.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var in operatorTokenDefInput
	if err := dec.Decode(&in); err != nil {
		return errResult(fmt.Sprintf("invalid input JSON: %s%s", err, mintKeyHint(err))), nil
	}
	if !pol.Admin {
		return s.execTenantScrape(ctx, pol.Tenant, in)
	}
	if r, refused := tools.AuthorizeTokenOp(ctx, in.Op, "*"); refused {
		return r, nil
	}
	switch in.Op {
	case "create":
		return s.execCreate(ctx, in)
	case "rotate":
		return s.execRotate(ctx, in)
	case "retire":
		return s.execRetire(ctx, in)
	case "get":
		return s.execGet(ctx, in)
	case "list":
		return s.execList(ctx, in)
	case "":
		return errResult("missing required field: op"), nil
	default:
		return errResult(fmt.Sprintf("unknown op %q (must be one of: create, rotate, retire, get, list)", in.Op)), nil
	}
}

func (s *OperatorTokenDef) grace() time.Duration {
	if s.RotationGraceSeconds > 0 {
		return time.Duration(s.RotationGraceSeconds) * time.Second
	}
	return 24 * time.Hour
}

func (s *OperatorTokenDef) maxScopes() int {
	if s.MaxScopes > 0 {
		return s.MaxScopes
	}
	return 64
}

// ---- create ----

func (s *OperatorTokenDef) execCreate(ctx context.Context, in operatorTokenDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("create: missing required field: name"), nil
	}
	if !operatorTokenNameRe.MatchString(in.Name) {
		return errResult(fmt.Sprintf("create: name %q invalid (must match [a-zA-Z0-9_-]{1,64})", in.Name)), nil
	}
	if auth.IsUserTokenName(in.Name) {
		return errResult(fmt.Sprintf("create: name %q is in the per-user token namespace (%q…) — choose another name",
			in.Name, auth.UserTokenNamePrefix)), nil
	}
	if in.TenantID == "" {
		return errResult("create: missing required field: tenant_id"), nil
	}
	if !operatorTokenNameRe.MatchString(in.TenantID) {
		return errResult(fmt.Sprintf("create: tenant_id %q invalid (must match [a-zA-Z0-9_-]{1,64})", in.TenantID)), nil
	}
	if err := s.checkTenantCaseFold(ctx, in.TenantID); err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	// Hoisted above the scope check: the migration path is the one place an
	// omitted scope list still means admin.
	imported := in.ImportToken != ""
	subject := in.Subject
	if subject == "" {
		// Decision 4: default to a stable per-token id so attribution /
		// fairness / audit are still distinct even without an explicit
		// subject. Hyphen (not colon) so the derived user_id stays
		// validIdent-safe — it overrides the wire user_id (RFC L).
		subject = "tok-" + in.Name
	} else if !operatorTokenNameRe.MatchString(subject) {
		return errResult(fmt.Sprintf("create: subject %q invalid (must match [a-zA-Z0-9_-]{1,64})", subject)), nil
	} else if auth.IsReservedSubject(subject) {
		return errResult(fmt.Sprintf("create: subject %q is reserved: a subject starting with %q names the runtime itself (_system, _admin, _operator, a workspace's application)", subject, auth.ReservedSubjectPrefix)), nil
	}
	scopes := in.Scopes
	if len(scopes) == 0 {
		// ⚠️ AN OMITTED SCOPE LIST USED TO MEAN [substrate:admin], which made
		// the failure mode of every mistake MAXIMUM PRIVILEGE — and that
		// mistake is self-locking: one admin-scoped def turns off the legacy
		// LOOMCYCLE_AUTH_TOKEN fallback (legacyFallbackDisabled →
		// OperatorTokenDefCountActiveAdminMatching), so an accidental admin token
		// revokes the very bearer that minted it. Hit live on 2026-09-21: a
		// caller sent `allowed_scopes` — the name the RESPONSE and the stored
		// column both use — json.Unmarshal dropped the unknown key, and three
		// tenant tokens came back as admin, two of them locking their
		// deployment out of the API entirely.
		//
		// The legitimate admin mint is not a mistake: it is an operator typing
		// a command. So admin is now stated rather than inherited, and the
		// failure mode of a typo is an inert 400.
		//
		// import_token is the one exception, below: binding the legacy
		// LOOMCYCLE_AUTH_TOKEN means "this IS the admin token", and the
		// migration cannot ask the operator to say so twice.
		if !imported {
			return errResult("create: missing required field: scopes — name them explicitly " +
				"(e.g. [\"substrate:tenant\"], or [\"" + auth.ScopeAdmin + "\"] for a full-power token). " +
				"An omitted list no longer defaults to " + auth.ScopeAdmin + ": that made every " +
				"mis-spelled key mint an admin token, which also disables the legacy " +
				"LOOMCYCLE_AUTH_TOKEN login and locks the deployment out"), nil
		}
		scopes = []string{auth.ScopeAdmin}
	}
	if len(scopes) > s.maxScopes() {
		return errResult(fmt.Sprintf("create: too many scopes (%d > %d)", len(scopes), s.maxScopes())), nil
	}
	if bad := auth.UnknownScopes(scopes); bad != nil {
		return errResult(fmt.Sprintf("create: unknown scope(s) %v — not in the closed catalog", bad)), nil
	}
	if err := auth.ValidateScopeSet(scopes); err != nil {
		return errResult("create: " + err.Error()), nil
	}

	var restrictions auth.Restrictions
	if in.Agents != nil {
		restrictions.Agents = *in.Agents
	}
	restrictions.Surfaces = in.Surfaces
	restrictions.Overrides, restrictions.Rate = in.Overrides, in.Rate
	retention, rerr := auth.ParseRetention(in.Retention)
	if rerr != nil {
		return errResult(fmt.Sprintf("create: %s", rerr)), nil
	}
	restrictions.Retention = retention
	if in.TenantMetrics != nil {
		restrictions.TenantMetrics = *in.TenantMetrics
	}
	if in.WorkerShared != nil {
		restrictions.WorkerShared = *in.WorkerShared
	}
	if in.WorkerPersonal != nil && *in.WorkerPersonal {
		if err := s.checkPersonalWorker(ctx, in); err != nil {
			return errResult("create: " + err.Error()), nil
		}
		restrictions.WorkerPersonal = true
	}
	if err := restrictions.Validate(in.Agents != nil); err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	restrictions, rerr = heldToMinter(ctx, restrictions)
	if rerr != nil {
		return errResult(fmt.Sprintf("create: %s", rerr)), nil
	}
	// After the minter's: a marker the minter passed on must fit too.
	if err := restrictions.CheckScopes(scopes); err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	// A token confined to the run plane cannot mint, rotate or retire, so an
	// admin token carrying an allowlist would be an admin token that cannot
	// administer — and one that still switches the legacy login off.
	if restrictions.RunPlaneOnly() && auth.HasScope(scopes, auth.ScopeAdmin) {
		return errResult("create: agents is not allowed on a token holding " + auth.ScopeAdmin), nil
	}
	restrictionsJSON, err := auth.MarshalRestrictions(restrictions)
	if err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	var expiresAt time.Time
	if in.TTLSeconds != nil {
		if imported {
			return errResult("create: ttl_seconds cannot be combined with import_token"), nil
		}
		// An admin token that expires is a lockout waiting for a date: once
		// one exists the legacy LOOMCYCLE_AUTH_TOKEN login is off, and when
		// the last one runs out nothing can mint its replacement.
		if auth.HasScope(scopes, auth.ScopeAdmin) {
			return errResult("create: ttl_seconds is not allowed on a token holding " + auth.ScopeAdmin +
				" — an expiring admin token can lock the deployment out"), nil
		}
		const maxTTLSeconds = int64(100 * 365 * 24 * 3600)
		if *in.TTLSeconds <= 0 || *in.TTLSeconds > maxTTLSeconds {
			return errResult(fmt.Sprintf("create: ttl_seconds must be between 1 and %d", maxTTLSeconds)), nil
		}
		expiresAt = time.Now().Add(time.Duration(*in.TTLSeconds) * time.Second).UTC()
	}

	// A name has at most one current (non-retired) token; force `rotate`
	// for an existing live name so a create can't silently shadow it.
	if _, err := s.Store.OperatorTokenDefGetCurrentByName(ctx, in.Name); err == nil {
		return errResult(fmt.Sprintf("create: name %q already has a live token — use `rotate` to replace it", in.Name)), nil
	} else {
		var nf *store.ErrNotFound
		if !errors.As(err, &nf) {
			return errResult(fmt.Sprintf("create: %s", err)), nil
		}
	}

	// Token source. Default: mint a fresh CSPRNG token. Migration
	// exception (Decision 10): `import_token` binds an EXISTING secret —
	// the legacy LOOMCYCLE_AUTH_TOKEN, via `--copy-from-env` — to a real
	// principal so the env token keeps working as an admin token after
	// the legacy fallback disables (zero-disruption upgrade). This is the
	// only sanctioned operator-supplied-token path; it imports a hash,
	// never echoes the plaintext back.
	var plaintext, suffix string
	if imported {
		if len(in.ImportToken) < 8 {
			return errResult("create: import_token too short (min 8 chars)"), nil
		}
	} else {
		var err error
		if plaintext, suffix, err = auth.MintToken(); err != nil {
			return errResult(fmt.Sprintf("create: %s", err)), nil
		}
	}
	hashInput := plaintext
	if imported {
		hashInput = in.ImportToken
	}
	created, failed := s.insertCreated(ctx, store.OperatorTokenDefRow{
		DefID:            mintDefID(),
		Name:             in.Name,
		TenantID:         in.TenantID,
		Subject:          subject,
		TokenHash:        s.Hasher.Hash(hashInput),
		AllowedScopes:    scopes,
		CreatedByAgentID: creatorAgentID(ctx),
		ExpiresAt:        expiresAt,
		RestrictionsJSON: restrictionsJSON,
	})
	if failed != nil {
		return *failed, nil
	}
	if imported {
		// No plaintext to show — the operator already holds the env token.
		m := operatorTokenRowResponse(created)
		m["imported"] = true
		return okJSON(m)
	}
	return okJSON(operatorTokenCreateResponse(created, plaintext, suffix))
}

// creatorAgentID is the agent to record as a row's creator: the run's agent
// when an agent's run made it, else none. The off-run planes stamp a
// synthetic agent identity on every call, which names no agent.
func creatorAgentID(ctx context.Context) string {
	if tools.RunID(ctx) == "" {
		return ""
	}
	return tools.RunIdentity(ctx).AgentID
}

// insertCreated stores a newly minted row with its audit record written
// ahead, or returns the result that refuses the create.
func (s *OperatorTokenDef) insertCreated(ctx context.Context, row store.OperatorTokenDefRow) (store.OperatorTokenDefRow, *tools.Result) {
	if s.MintNeedsAuditStream != nil {
		release, err := s.MintNeedsAuditStream(ctx, row.TenantID, row.Name)
		if err != nil {
			r := errResult(fmt.Sprintf("create: %s", err))
			return store.OperatorTokenDefRow{}, &r
		}
		defer release()
	}
	ev, aErr := s.auditIntent(ctx, audit.Event{
		Action: "create", TargetDefID: row.DefID, TargetName: row.Name,
		TargetTenant: row.TenantID, TargetSubject: row.Subject, ScopesAfter: row.AllowedScopes,
	})
	if aErr != nil {
		r := tools.AuditUnavailable("create")
		return store.OperatorTokenDefRow{}, &r
	}
	created, err := s.Store.OperatorTokenDefCreate(ctx, row)
	if err != nil {
		s.auditFailed(ev)
		r := errResult(fmt.Sprintf("create: %s", err))
		return store.OperatorTokenDefRow{}, &r
	}
	return created, nil
}

// checkTenantCaseFold refuses a tenant id that would share an on-disk volume
// tree with another tenant on a case-insensitive filesystem (the macOS
// default, a ZFS dataset with casesensitivity=insensitive): a reserved
// segment in any case ("_Shared"), or an id that differs only by case from a
// tenant that already exists ("Acme" beside "acme").
//
// "Already exists" means: named by any token row, retired ones included (a
// retired tenant's volumes stay on disk), or declared by a config principal.
// Those are the two registries of tenants; there is no tenants table, and a
// principal-bearing run / user / def carries a tenant one of them issued. (A
// legacy-token or open-mode caller may name any wire tenant; that is the
// operator's own choice, not a registry, so it is not consulted — and the
// volume tool still refuses a reserved or non-charset one at use.)
// A tenant spelled exactly as an existing one is that tenant and passes.
// A store fault refuses the mint rather than skipping the check.
func (s *OperatorTokenDef) checkTenantCaseFold(ctx context.Context, tenantID string) error {
	if dynvol.ReservedTenant(tenantID) {
		return fmt.Errorf("tenant_id %q is reserved", tenantID)
	}
	known, err := tokenTenants(ctx, s.Store)
	if err != nil {
		return fmt.Errorf("listing existing tenants: %w", err)
	}
	known = append(known, s.ConfigTenants...)
	for _, k := range known {
		if k == tenantID {
			return nil
		}
	}
	if other, clash := dynvol.CaseFoldCollision(tenantID, known); clash {
		return fmt.Errorf("tenant_id %q differs only by case from existing tenant %q — they would share one volume directory on a case-insensitive filesystem; use %q or a distinct name", tenantID, other, other)
	}
	return nil
}

// tokenTenants returns the tenant id of every token name, retired history
// included.
func tokenTenants(ctx context.Context, st store.Store) ([]string, error) {
	names, err := st.OperatorTokenDefListNames(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, n.TenantID)
	}
	return out, nil
}

// CheckPrincipalTenantsAgainstTokens is the boot-time half of the case-fold
// rule for config principals. Config load compares principals only with each
// other (it has no store); a principal added to the config AFTER a token was
// minted for a tenant differing only by case is caught here instead. A
// principal tenant spelled exactly as a token's tenant is the same tenant.
func CheckPrincipalTenantsAgainstTokens(ctx context.Context, st store.Store, principalTenants []string) error {
	if len(principalTenants) == 0 {
		return nil
	}
	known, err := tokenTenants(ctx, st)
	if err != nil {
		return fmt.Errorf("listing token tenants: %w", err)
	}
	for _, pt := range principalTenants {
		if other, clash := dynvol.CaseFoldCollision(pt, known); clash {
			return fmt.Errorf("config principal tenant %q differs only by case from minted token tenant %q — they would share one volume directory on a case-insensitive filesystem; spell the principal's tenant %q", pt, other, other)
		}
	}
	return nil
}

// ---- rotate ----

func (s *OperatorTokenDef) execRotate(ctx context.Context, in operatorTokenDefInput) (tools.Result, error) {
	prior, err := s.resolveTarget(ctx, "rotate", in)
	if err != nil {
		return errResult(err.Error()), nil
	}
	return s.rotateRow(ctx, prior, in.GraceSeconds)
}

// rotateRow replaces prior with a new token carrying everything prior
// carried; prior stops after the grace window (graceSeconds overrides it).
func (s *OperatorTokenDef) rotateRow(ctx context.Context, prior store.OperatorTokenDefRow, graceSeconds *int) (tools.Result, error) {
	// A token an auth gate issued (RFC FA §7) is a short-lived login, not a
	// standing credential: the person signs in through the gate again. A
	// rotation would mint a token the gate never vouched for.
	if prior.IssuedByGate != "" {
		return errResult(fmt.Sprintf("rotate: token %q was issued by auth gate %q for one login; sign in through the gate again instead of rotating it",
			prior.DefID, prior.IssuedByGate)), nil
	}
	// A retired token stays retired. Its row would otherwise be given a new,
	// later retired_at below, so a revoked (say, leaked) secret would work
	// again for the grace window, beside a live successor.
	if !prior.RetiredAt.IsZero() && !time.Now().Before(prior.RetiredAt) {
		return errResult(fmt.Sprintf("rotate: token %q is retired — create a new one", prior.DefID)), nil
	}
	// The replacement inherits the lifetime, so rotating a token that has run
	// out would mint one that is dead on arrival.
	if !prior.ExpiresAt.IsZero() && !time.Now().Before(prior.ExpiresAt) {
		return errResult(fmt.Sprintf("rotate: token %q has expired — create a new one", prior.DefID)), nil
	}
	// The caller gets the new secret, so a token less restricted than the
	// caller would be a way out of the caller's restrictions. Refused, not
	// narrowed: narrowing would quietly take reach from the token's owner,
	// and let a restricted admin downgrade other principals' tokens.
	prev, pErr := auth.ParseRestrictions(prior.RestrictionsJSON)
	if pErr != nil {
		return errResult(fmt.Sprintf("rotate: token %q: %s", prior.DefID, pErr)), nil
	}
	if held, hErr := heldToMinter(ctx, prev); hErr != nil || !sameRestrictions(held, prev) {
		return errResult("rotate: this token is less restricted than your own; only a caller at least as permissive may rotate it"), nil
	}
	plaintext, suffix, mErr := auth.MintToken()
	if mErr != nil {
		return errResult(fmt.Sprintf("rotate: %s", mErr)), nil
	}
	// The new row is the old one with only what a rotation changes: a new
	// id and secret, who rotated it, the link back, a live state. Copying
	// rather than listing fields means everything else — the expiry and the
	// restrictions (a rotation never grants more time or reach), and any
	// field the row gains later — is carried, not silently dropped.
	row := prior
	row.DefID = mintDefID()
	row.TokenHash = s.Hasher.Hash(plaintext)
	row.CreatedAt = time.Time{}
	row.CreatedByAgentID = creatorAgentID(ctx)
	row.CreatedByRunID = ""
	row.RotatedFrom = prior.DefID
	row.RetiredAt = time.Time{}
	ev, aErr := s.auditIntent(ctx, audit.Event{
		Action: "rotate", TargetDefID: row.DefID, TargetName: row.Name,
		TargetTenant: row.TenantID, TargetSubject: row.Subject,
		ScopesBefore: prior.AllowedScopes, ScopesAfter: row.AllowedScopes,
	})
	if aErr != nil {
		return tools.AuditUnavailable("rotate"), nil
	}
	done := false
	defer func() {
		if !done {
			s.auditFailed(ev)
		}
	}()
	created, err := s.Store.OperatorTokenDefCreate(ctx, row)
	if err != nil {
		// An insert can commit and still report an error, a cancelled call
		// or a lost connection.
		if dErr := s.dropUnconfirmedReplacement(ctx, row); dErr != nil {
			return errResult(fmt.Sprintf("rotate: %s; the replacement %q may have been stored and could not be withdrawn: %s. Nobody has its secret: if it exists, retire it by def_id", err, row.DefID, dErr)), nil
		}
		return errResult(fmt.Sprintf("rotate: %s", err)), nil
	}
	grace := s.grace()
	if graceSeconds != nil && *graceSeconds >= 0 {
		grace = time.Duration(*graceSeconds) * time.Second
	}
	retireOldAt := time.Now().Add(grace).UTC()
	// A token already in a grace window keeps the earlier end: a second
	// rotation shortens the window at most, never stretches it.
	if !prior.RetiredAt.IsZero() && prior.RetiredAt.Before(retireOldAt) {
		retireOldAt = prior.RetiredAt.UTC()
	}
	// The replacement stands in for prior, unless another caller retired it
	// since: then prior is the admin token left, and keeps its life.
	kept, err := s.endRotated(ctx, prior, retireOldAt)
	if err != nil {
		ended, rErr := s.priorEnded(ctx, prior, retireOldAt)
		if rErr != nil {
			slog.ErrorContext(ctx, "a failed token rotation left a live replacement whose secret nobody has, and the prior token may have ended; check both",
				"def_id", created.DefID, "prior_def_id", prior.DefID, "tenant", created.TenantID, "err", rErr)
			return errResult(fmt.Sprintf("rotate: retire prior: %s; whether token %q has its end could not be read: it may stop working after its grace window, or at once without one. The replacement %q was kept and is live, but nobody has its secret: get %q by def_id, rotate the replacement if the prior token ends, retire the replacement if it does not", err, prior.DefID, created.DefID, prior.DefID)), nil
		}
		stands, wErr := ended, error(nil)
		if !ended {
			stands, wErr = s.withdrawReplacement(ctx, created)
		}
		if wErr != nil {
			return errResult(fmt.Sprintf("rotate: retire prior: %s; the replacement %q could not be withdrawn and nobody has its secret: retire it by def_id", err, created.DefID)), nil
		}
		if !stands {
			return errResult(fmt.Sprintf("rotate: retire prior: %s", err)), nil
		}
		kept = true
	}
	if !kept {
		return errResult(fmt.Sprintf("rotate: the replacement %q was retired before the rotation finished, and token %q is the last admin-scoped token, so it stays live; rotate it again", created.DefID, prior.DefID)), nil
	}
	done = true
	// Someone may have revoked prior meanwhile, and the store keeps the
	// earlier end: report the one it has. A failed read must not cost the
	// caller the secret, which is shown only here.
	if row, gErr := s.Store.OperatorTokenDefGet(ctx, prior.DefID); gErr == nil && !row.RetiredAt.IsZero() {
		retireOldAt = row.RetiredAt.UTC()
	}
	resp := operatorTokenCreateResponse(created, plaintext, suffix)
	resp["rotated_from"] = prior.DefID
	resp["prior_retires_at"] = retireOldAt.Format(time.RFC3339Nano)
	return okJSON(resp)
}

// endRotated is endToken for the two rows of a rotation. A token with an expiry
// was never a standing one, nor is its replacement, so the last-admin guard has
// nothing to keep.
func (s *OperatorTokenDef) endRotated(ctx context.Context, row store.OperatorTokenDefRow, t time.Time) (bool, error) {
	if row.ExpiresAt.IsZero() {
		return s.endToken(ctx, row, t)
	}
	return true, s.Store.OperatorTokenDefSetRetiredAt(ctx, row.DefID, t)
}

// rotationCleanupTimeout bounds each step that settles a failed rotation.
const rotationCleanupTimeout = 10 * time.Second

// rotationCleanupCtx outlives the caller's cancel, which may be what made the
// rotation fail.
func (s *OperatorTokenDef) rotationCleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	d := s.rotationCleanup
	if d <= 0 {
		d = rotationCleanupTimeout
	}
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

// priorEnded reports whether prior got its end although the write that gave it
// one reported an error: that write can commit and the answer be lost.
//
// A read that fails is tried again until the time is up, and is then an error,
// never "not ended": the fault that lost the answer may still be there, and
// withdrawing the replacement of a prior that did end would leave the token's
// owner with neither.
func (s *OperatorTokenDef) priorEnded(ctx context.Context, prior store.OperatorTokenDefRow, retireOldAt time.Time) (bool, error) {
	ctx, cancel := s.rotationCleanupCtx(ctx)
	defer cancel()
	// A store may keep the time less precisely than it was given.
	latest := retireOldAt.Add(time.Millisecond)
	for wait := 50 * time.Millisecond; ; wait *= 2 {
		row, err := s.Store.OperatorTokenDefGet(ctx, prior.DefID)
		var nf *store.ErrNotFound
		switch {
		case err == nil:
			return !row.RetiredAt.IsZero() && !row.RetiredAt.After(latest), nil
		case errors.As(err, &nf): // swept after its expiry
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, err
		case <-time.After(wait):
		}
	}
}

// withdrawReplacement retires created, the replacement of a rotation whose
// prior token did not get its end: nobody was shown its secret, so left alone
// it would stay valid, and count as an admin token, for ever.
//
// It reports true, having changed nothing, when the last-admin guard says that
// created is the admin token left, prior having been revoked meanwhile: the
// rotation then stands, and the caller must get the secret.
func (s *OperatorTokenDef) withdrawReplacement(ctx context.Context, created store.OperatorTokenDefRow) (bool, error) {
	ctx, cancel := s.rotationCleanupCtx(ctx)
	defer cancel()
	retired, err := s.endRotated(ctx, created, time.Now().UTC())
	if err != nil {
		slog.ErrorContext(ctx, "a failed token rotation left a live replacement whose secret nobody has; retire it",
			"def_id", created.DefID, "tenant", created.TenantID, "err", err)
		return false, err
	}
	return !retired, nil
}

// dropUnconfirmedReplacement retires row, a replacement whose insert reported
// an error, in case it was stored. prior is untouched at this point, so no
// guard is needed. An error means that row may be stored and live; a row that
// was not found is none.
func (s *OperatorTokenDef) dropUnconfirmedReplacement(ctx context.Context, row store.OperatorTokenDefRow) error {
	ctx, cancel := s.rotationCleanupCtx(ctx)
	defer cancel()
	err := s.Store.OperatorTokenDefSetRetiredAt(ctx, row.DefID, time.Now().UTC())
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		// Not stored, as a rule. But a database can still be committing an
		// insert whose caller was cancelled, and the row then lands after this.
		slog.WarnContext(ctx, "a token rotation's insert failed and its replacement was not found; if it appears later, retire it",
			"def_id", row.DefID, "tenant", row.TenantID)
		return nil
	case err != nil:
		slog.ErrorContext(ctx, "a failed token rotation may have left a live replacement whose secret nobody has; retire it if it exists",
			"def_id", row.DefID, "tenant", row.TenantID, "err", err)
	}
	return err
}

// heldToMinter is r held to the restrictions of the credential minting it,
// the stricter of each (auth.Restrictions.Within): an admin token restricted
// to no-trace runs, a rate or locked overrides must not be able to mint
// itself a token without them. A caller with no principal — the stdio MCP,
// an open-mode deployment — is the unrestricted operator.
func heldToMinter(ctx context.Context, r auth.Restrictions) (auth.Restrictions, error) {
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok {
		return r, nil
	}
	return r.Within(p.Restrictions)
}

// checkPersonalWorker refuses a worker_personal create (RFC GW P13) the
// deployment or the user does not allow: workspace.personal_workers must be
// on, and the subject named explicitly and an enabled user of tenant_id. A
// derived "tok-<name>" subject would bind the worker to nobody.
func (s *OperatorTokenDef) checkPersonalWorker(ctx context.Context, in operatorTokenDefInput) error {
	if s.PersonalWorkers == nil || !s.PersonalWorkers() {
		return errors.New("personal workers are off on this server (workspace.personal_workers)")
	}
	if in.Subject == "" {
		return errors.New("worker_personal needs subject: the user whose worker it is")
	}
	user, err := s.Store.UserGet(ctx, in.TenantID, in.Subject)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return fmt.Errorf("subject %q is not a user of tenant %q", in.Subject, in.TenantID)
		}
		return err
	}
	if user.Status != "active" {
		return fmt.Errorf("user %q is disabled", in.Subject)
	}
	return nil
}

// sameRestrictions reports whether a and b restrict the same things: the
// same mode, the same rate (an unset burst reads as the per-minute rate), the
// same overrides allowed, the same agents and the same surfaces, in any order,
// the same tenant confinement of a scrape and the same reach of a worker.
func sameRestrictions(a, b auth.Restrictions) bool {
	sameSet := func(x, y []string) bool {
		if len(x) != len(y) {
			return false
		}
		in := make(map[string]bool, len(x))
		for _, v := range x {
			in[v] = true
		}
		for _, v := range y {
			if !in[v] {
				return false
			}
		}
		return true
	}
	if a.Retention != b.Retention || a.TenantMetrics != b.TenantMetrics || a.WorkerShared != b.WorkerShared || a.WorkerPersonal != b.WorkerPersonal || !sameSet(a.Agents, b.Agents) || !sameSet(a.Surfaces, b.Surfaces) {
		return false
	}
	if (a.Rate == nil) != (b.Rate == nil) || (a.Rate != nil &&
		(a.Rate.PerMinute != b.Rate.PerMinute || a.Rate.EffectiveBurst() != b.Rate.EffectiveBurst())) {
		return false
	}
	if (a.Overrides == nil) != (b.Overrides == nil) {
		return false
	}
	return a.Overrides == nil || sameSet(a.Overrides.Allow, b.Overrides.Allow)
}

// ---- retire ----

func (s *OperatorTokenDef) execRetire(ctx context.Context, in operatorTokenDefInput) (tools.Result, error) {
	target, err := s.resolveTarget(ctx, "retire", in)
	if err != nil {
		return errResult(err.Error()), nil
	}
	return s.retireRow(ctx, target)
}

// endToken gives row its end at t. For an admin token of a server whose
// config holds no admin credential it does so only while another admin token
// stands, and reports false, having changed nothing, when none does (the
// last-admin guard, RFC L Decision 12): losing the last one leaves nobody
// able to administer the server. Standing means usable under the configured
// pepper (RFC ES F3) with no scheduled end: a token in its rotation grace is
// gone within a day. A legacy LOOMCYCLE_AUTH_TOKEN or an admin config
// principal is a standing admin credential, so either lifts the guard.
func (s *OperatorTokenDef) endToken(ctx context.Context, row store.OperatorTokenDefRow, t time.Time) (bool, error) {
	adminPrincipal := s.AdminPrincipalDeclared != nil && s.AdminPrincipalDeclared()
	legacy := s.LegacyTokenSet != nil && s.LegacyTokenSet()
	if legacy || adminPrincipal || !auth.HasScope(row.AllowedScopes, auth.ScopeAdmin) {
		return true, s.Store.OperatorTokenDefSetRetiredAt(ctx, row.DefID, t)
	}
	include, exclude := s.Hasher.UsablePrefixes()
	return s.Store.OperatorTokenDefRetireKeepingAdmin(ctx, row.DefID, t, store.TokenHashMatch{Prefixes: include, ExcludePrefixes: exclude})
}

// retireRow retires target now.
func (s *OperatorTokenDef) retireRow(ctx context.Context, target store.OperatorTokenDefRow) (tools.Result, error) {
	// A retirement only takes access away: it goes ahead when its record
	// cannot be written ahead (a compromised token must stay revocable in an
	// audit outage), and the record is retried after it.
	ev, aErr := s.auditIntent(ctx, audit.Event{
		Action: "retire", TargetDefID: target.DefID, TargetName: target.Name,
		TargetTenant: target.TenantID, TargetSubject: target.Subject, ScopesBefore: target.AllowedScopes,
	})
	if aErr != nil && s.Unrecorded != nil {
		s.Unrecorded("retire")
	}
	// An earlier end stands: retiring a retired token again does not move it.
	now := time.Now().UTC()
	if !target.RetiredAt.IsZero() && target.RetiredAt.Before(now) {
		now = target.RetiredAt.UTC()
	}
	kept, err := s.endToken(ctx, target, now)
	if err != nil {
		s.auditFailed(ev)
		return errResult(fmt.Sprintf("retire: %s", err)), nil
	}
	if !kept {
		s.auditFailed(ev)
		return errResult("retire: refusing to retire the last admin-scoped token — with no LOOMCYCLE_AUTH_TOKEN fallback and no admin config principal this would leave no admin credential; create another substrate:admin token first (one in its rotation grace window, or with an expiry, does not count: it ends by itself)"), nil
	}
	if aErr != nil {
		ev.ChangeStatus, ev.TS = "", time.Time{}
		if err := s.Audit.Record(ev); err != nil {
			slog.ErrorContext(ctx, "audit: a token was retired and its audit record is missing", "def_id", target.DefID, "err", err)
		}
	}
	return okJSON(map[string]any{"def_id": target.DefID, "name": target.Name, "retired_at": now.Format(time.RFC3339Nano)})
}

// ---- get / list ----

func (s *OperatorTokenDef) execGet(ctx context.Context, in operatorTokenDefInput) (tools.Result, error) {
	if in.DefID == "" {
		return errResult("get: missing required field: def_id"), nil
	}
	row, err := s.Store.OperatorTokenDefGet(ctx, in.DefID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return errResult(fmt.Sprintf("get: def_id %q not found", in.DefID)), nil
		}
		return errResult(fmt.Sprintf("get: %s", err)), nil
	}
	return okJSON(operatorTokenRowResponse(row))
}

func (s *OperatorTokenDef) execList(ctx context.Context, in operatorTokenDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("list: missing required field: name"), nil
	}
	rows, err := s.Store.OperatorTokenDefListByName(ctx, in.Name)
	if err != nil {
		return errResult(fmt.Sprintf("list: %s", err)), nil
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, operatorTokenRowResponse(r))
	}
	return okJSONCount(map[string]any{"name": in.Name, "tokens": out}, len(out))
}

// ---- helpers ----

// resolveTarget finds the row a rotate/retire targets, by def_id or by
// name (the name's current non-retired token).
func (s *OperatorTokenDef) resolveTarget(ctx context.Context, op string, in operatorTokenDefInput) (store.OperatorTokenDefRow, error) {
	if in.DefID != "" {
		row, err := s.Store.OperatorTokenDefGet(ctx, in.DefID)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return store.OperatorTokenDefRow{}, fmt.Errorf("%s: def_id %q not found", op, in.DefID)
			}
			return store.OperatorTokenDefRow{}, fmt.Errorf("%s: %s", op, err)
		}
		return row, nil
	}
	if in.Name != "" {
		// Names in the per-user namespace are chosen by tenant operators and
		// repeat across tenants, so "the current token named X" there is
		// whichever tenant minted last. Acting on it by name could rotate or
		// retire another tenant's token than the one meant.
		if auth.IsUserTokenName(in.Name) {
			return store.OperatorTokenDefRow{}, fmt.Errorf("%s: name %q is a per-user token name, which is not unique across tenants — target it by def_id", op, in.Name)
		}
		row, err := s.Store.OperatorTokenDefGetCurrentByName(ctx, in.Name)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return store.OperatorTokenDefRow{}, fmt.Errorf("%s: no live token for name %q", op, in.Name)
			}
			return store.OperatorTokenDefRow{}, fmt.Errorf("%s: %s", op, err)
		}
		return row, nil
	}
	return store.OperatorTokenDefRow{}, fmt.Errorf("%s: need name or def_id", op)
}

// auditIntent records a token change before it is made. A change whose
// record cannot be written is refused (RFC GD D3); with no audit sink
// (NopSink) nothing is written and nothing refused.
func (s *OperatorTokenDef) auditIntent(ctx context.Context, ev audit.Event) (audit.Event, error) {
	ev.ActorSubject = tools.RunIdentity(ctx).UserID
	// The authenticated caller, where there is one: the HTTP plane stamps a
	// synthetic run identity, and a tenant operator's change must be told
	// from an admin's by who made it.
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		ev.ActorTenant, ev.ActorTokenSuffix = p.TenantID, p.TokenSuffix
		if p.Subject != "" {
			ev.ActorSubject = p.Subject
		}
	}
	ev.ChangeStatus = audit.ChangeIntent
	if s.Audit == nil {
		return ev, nil
	}
	if err := s.Audit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "audit: a token change was refused because its audit record could not be written",
			"action", ev.Action, "tenant", ev.TargetTenant, "err", err)
		return ev, err
	}
	return ev, nil
}

// auditFailed records, best-effort, that a change whose intent was
// recorded did not happen.
func (s *OperatorTokenDef) auditFailed(ev audit.Event) {
	if s.Audit == nil {
		return
	}
	ev.ChangeStatus, ev.TS = audit.ChangeFailed, time.Time{}
	_ = s.Audit.Record(ev)
}

// operatorTokenRowResponse renders a row WITHOUT any secret material
// (token plaintext is never stored; token_hash is json:"-").
func operatorTokenRowResponse(row store.OperatorTokenDefRow) map[string]any {
	m := map[string]any{
		"def_id":              row.DefID,
		"name":                row.Name,
		"tenant_id":           row.TenantID,
		"subject":             row.Subject,
		"allowed_scopes":      row.AllowedScopes,
		"created_at":          row.CreatedAt.UTC().Format(time.RFC3339Nano),
		"created_by_agent_id": row.CreatedByAgentID,
		"retired":             !row.RetiredAt.IsZero(),
	}
	if row.RotatedFrom != "" {
		m["rotated_from"] = row.RotatedFrom
	}
	if !row.RetiredAt.IsZero() {
		m["retired_at"] = row.RetiredAt.UTC().Format(time.RFC3339Nano)
	}
	if !row.ExpiresAt.IsZero() {
		m["expires_at"] = row.ExpiresAt.UTC().Format(time.RFC3339Nano)
		m["expired"] = !time.Now().Before(row.ExpiresAt)
	}
	if row.RestrictionsJSON != "" {
		// Shown as stored. A record this build cannot read still shows, so an
		// operator can see why the token is refused at login.
		m["restrictions"] = json.RawMessage(row.RestrictionsJSON)
	}
	if row.Authority != "" {
		// RFC EY §8: allowed_scopes is then what the user held at mint, not
		// the token's ceiling.
		m["authority"] = row.Authority
	}
	return m
}

// operatorTokenCreateResponse adds the show-once plaintext + suffix to
// the row response. The ONLY place the plaintext ever crosses the wire.
func operatorTokenCreateResponse(row store.OperatorTokenDefRow, plaintext, suffix string) map[string]any {
	m := operatorTokenRowResponse(row)
	m["token"] = plaintext
	m["token_suffix"] = suffix
	m["warning"] = "store this token now — it is shown once and cannot be retrieved later"
	return m
}

// mintKeyHint names the one wrong key that has actually cost a deployment, so
// the error says what to type instead of only what was wrong.
//
// `allowed_scopes` is what the response and the stored column call this list —
// a caller reading either one back and sending it forward lands exactly here.
func mintKeyHint(err error) string {
	if err == nil || !strings.Contains(err.Error(), "allowed_scopes") {
		return ""
	}
	return " — the request field is \"scopes\"; \"allowed_scopes\" is what the RESPONSE " +
		"calls it. They were silently different until this check existed, and the " +
		"difference minted admin tokens"
}
