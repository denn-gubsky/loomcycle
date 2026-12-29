package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/cryptoops"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// CredentialDef is the RFC AR secure per-tenant credential store tool. It stores
// named secrets (API tokens, per-user Telegram/Slack bot tokens, …) encrypted
// at rest, scoped tenant | user | agent, that other Defs reference by name as
// $cred:<name> and the runtime binds server-side (the model never sees the
// value).
//
// Security invariants:
//   - scope_id is derived from the caller's authoritative identity, NEVER the
//     wire. user scope stamps the caller's OWN subject, so a user can only
//     author/read their own credentials; agent scope stamps the calling agent.
//   - get/list return METADATA ONLY — never a secret value.
//   - create's plaintext `value` is field-masked out of the persisted transcript
//     (see CredentialValueField + the redaction path in internal/api/http).
//   - the plaintext is sealed via the credential.Engine (AES-256-GCM under a
//     per-tenant HKDF key); nothing plaintext ever hits the store.
type CredentialDef struct {
	// Engine is the credential domain layer (store + crypto). Required.
	Engine *credential.Engine
	// Audit records every credential and key change, before it is made; one
	// it cannot record is refused. Nil: not recorded, and nothing refused.
	Audit audit.Sink
	// KMS reaches external KMSs, for a crypto key held in one (shared with
	// the Crypto tool). Nil: such keys cannot be created.
	KMS *KMSAccess
	// OAuth connects and disconnects OAuth credentials (RFC GB). Nil: they
	// can be created and listed, not connected.
	OAuth *credential.OAuthManager
	// Users looks up the user a credential is placed for (RFC ID part B): it
	// must exist and not be erased. Nil: no credential can be placed for a
	// user.
	Users UserLookup
	// Agents reports whether an agent of that name exists in the tenant,
	// declared or runtime-defined: the agent a credential is placed for (RFC
	// ID amendment 1). Nil: no credential can be placed for an agent.
	Agents func(ctx context.Context, tenantID, name string) bool
	// PostQuantum is crypto.post_quantum; the empty value is warn.
	PostQuantum PostQuantumPolicy
	// AuthConfigured reports whether callers must authenticate. Only when it
	// says no may a run that names no caller change a tenant credential. Nil
	// reads as configured.
	AuthConfigured func(context.Context) bool
	// AgentDefs says who holds an agent: a member's run changes the
	// credentials of an agent that member holds and of no other. Nil: a
	// member's run changes no agent's.
	AgentDefs *AgentDef
}

// UserLookup is what placing a credential needs of the users table.
type UserLookup interface {
	UserGet(ctx context.Context, tenantID, subject string) (store.UserRow, error)
}

// CredentialToolName is the in-band tool name (tools:[CredentialDef]).
const CredentialToolName = "CredentialDef"

// CredentialValueField is the create-op input field carrying the plaintext
// secret. The transcript redactor masks it so a create tool-call never persists
// the value (the tool-call event is stored before the tool runs, so masking —
// not post-hoc registration — is the timing-safe fix).
const CredentialValueField = "value"

func (c *CredentialDef) Name() string { return CredentialToolName }

func (c *CredentialDef) Description() string {
	return "Store and manage encrypted API credentials (see Context op=help topic=credentials). Named secrets scoped tenant | user | agent, " +
		"encrypted at rest, that other config references as $cred:<name> and the runtime binds server-side — the " +
		"model never sees the value. user scope keys on YOUR subject (per-user tokens, e.g. a personal Telegram/Slack " +
		"bot token); tenant scope is shared across the tenant and changed only by an operator; agent scope is used in everyone's runs of the agent, and a run changes it only for the agent's holder or an operator. Ops: create (store/rotate a value), get + list (metadata " +
		"only, never the secret), delete. allowed_urls on create restricts where the value may be sent: a restricted " +
		"credential is given only to a caller that names a matching destination, and an empty list means it is sent nowhere. " +
		"Requires LOOMCYCLE_SECRET_KEY for the inline backend. It also holds crypto keys for the Crypto tool (usage crypto): " +
		"generate makes one nobody ever sees, rotate adds a version, set_min_version retires old ones. A crypto key can also " +
		"reference a key held in Vault, AWS KMS or Google Cloud KMS (create with backend and external). Inside a run, crypto " +
		"keys are made and changed in agent scope only. An OAuth credential (usage oauth, with an oauth object naming the resource) " +
		"connects to an OAuth authorization server: its owner runs oauth_connect_start and approves the code shown, " +
		"oauth_connect_status reports the state, oauth_disconnect revokes it; other config names it as $oauth:<name> and the " +
		"runtime sends a fresh access token. OAuth credentials are managed outside a run. Outside a run, an operator may place " +
		"a secret for a named user or agent of its tenant (create, delete and list with scope_id; allowed_urls required): " +
		"it records placed_by, never overwrites a credential its owner wrote, and is refused inside a run. lend_to (RFC IK) lends an agent-scope secret to the child agents it starts in a run with no person behind it; set_lend_to changes it without the value, with the authority that writes the credential (the agent for its own, the placer for a placed one, outside a run). See Context op=help topic=credentials."
}

const credentialDefInputSchema = `{
  "type": "object",
  "properties": {
    "op":         {"type": "string", "enum": ["create","get","list","delete","set_lend_to","generate","rotate","set_min_version","delete_version","export_key","import_key","oauth_connect_start","oauth_connect_status","oauth_disconnect"], "description": "The operation. generate, rotate, set_min_version, delete_version, export_key and import_key are for crypto keys (usage crypto), used by the Crypto tool. oauth_connect_start, oauth_connect_status and oauth_disconnect are for OAuth credentials (usage oauth), outside a run."},
    "usage":      {"type": "string", "enum": ["secret","crypto","oauth"], "description": "create only: secret (default) stores a value other config sends as $cred:<name>; crypto stores a key for the Crypto tool, never sent anywhere. A crypto key needs key_type. oauth stores the config of a connection to an OAuth authorization server (with oauth), named as $oauth:<name> once connected."},
    "oauth":      {"type": "object", "description": "create with usage oauth: resource is the https URL of the protected resource (an MCP server) the access token is for; issuer the authorization server, needed when the resource lists more than one and always with a static client; client.registration is dynamic (the default; the runtime registers itself) or static (a client the owner registered by hand, e.g. in the Google Cloud console: client.client_id, and client.client_secret unless token_endpoint_auth is none; the secret is sealed and never returned); client.token_endpoint_auth is none (default; client_secret_post for a static client given a secret), client_secret_basic or client_secret_post; client.flow fixes the connect flow, code or device (default: code for a static client, device for a dynamic one; the code flow needs LOOMCYCLE_PUBLIC_URL, and a dynamic client then registers its callback as the redirect URI); scopes are the scopes to ask for; authorize_params adds access_type, prompt, include_granted_scopes, login_hint or hd to the code flow's authorization URL (for Google: {\"access_type\": \"offline\", \"prompt\": \"consent\"}). allowed_urls defaults to [resource]. Create-only: to change it, delete it and create it again.", "properties": {"resource": {"type": "string"}, "issuer": {"type": "string"}, "client": {"type": "object", "properties": {"registration": {"type": "string", "enum": ["dynamic","static"]}, "token_endpoint_auth": {"type": "string", "enum": ["none","client_secret_basic","client_secret_post"]}, "client_id": {"type": "string"}, "client_secret": {"type": "string", "description": "Write-only: sealed at create, masked from the persisted transcript, never returned."}, "flow": {"type": "string", "enum": ["code","device"]}}, "additionalProperties": false}, "scopes": {"type": "array", "items": {"type": "string"}}, "authorize_params": {"type": "object", "properties": {"access_type": {"type": "string"}, "prompt": {"type": "string"}, "include_granted_scopes": {"type": "string"}, "login_hint": {"type": "string"}, "hd": {"type": "string"}}, "additionalProperties": false}}, "additionalProperties": false},
    "flow":       {"type": "string", "enum": ["code","device"], "description": "oauth_connect_start only: the connect flow (default: the credential's client.flow, else code for a static client and device for a dynamic one). code answers an authorization_url to open in a browser; device a user_code and verification_uri."},
    "key_type":   {"type": "string", "enum": ["aes-256-gcm","xchacha20-poly1305","hmac-sha256","hmac-sha512","ed25519","ecdsa-p256","totp","mlkem768-x25519","mlkem1024-p384","ml-dsa-44","ml-dsa-65","ml-dsa-87","x25519","rsa-oaep-2048","rsa-oaep-3072","rsa-oaep-4096","rsa-pss-2048","rsa-pss-3072","rsa-pss-4096","mlkem768","mlkem1024"], "description": "create (usage crypto) and generate: what kind of key. Fixed for the key's life. An rsa-oaep key encrypts and an rsa-pss key signs, never both. mlkem768 and mlkem1024 are only for create with backend aws_kms."},
    "key_encoding": {"type": "string", "enum": ["raw","base64","hex","base32","pem"], "description": "create (usage crypto) and rotate with a value: how value is written (default by key_type: base64 for AEAD, HMAC, mlkem and ml-dsa types, base32 for totp, pem for the other asymmetric types; an ml-dsa PEM is recognised)."},
    "min_version": {"type": "integer", "description": "set_min_version: the lowest version still used. Versions below it are retired: nothing decrypts or verifies with them, and only they can be deleted. It can only go up."},
    "version":    {"type": "integer", "description": "delete_version: the retired version to delete."},
    "passphrase": {"type": "string", "description": "export_key and import_key: at least 16 characters; the exported key is encrypted with it. Operators only, outside a run. Masked from the persisted transcript."},
    "blob":       {"type": "string", "description": "import_key: what export_key returned on the deployment the key comes from."},
    "name":       {"type": "string", "description": "Credential name (charset ^[A-Za-z0-9_-]{1,128}$). Referenced elsewhere as $cred:<name>. Required for create/get/delete."},
    "scope":      {"type": "string", "enum": ["tenant","user","agent"], "description": "Which bucket (default tenant, which only an operator changes). user = the calling principal's own subject (per-user tokens); agent = the calling agent (in a run, changed only when whoever started it holds the agent or is an operator). scope_id is derived from your identity unless an operator names one (below)."},
    "scope_id":   {"type": "string", "description": "An operator's placement, outside a run only: the user (scope user) or agent (scope agent) to create, delete or list a credential for (or set_lend_to on one placed for an agent), in the operator's own tenant. allowed_urls is then required; the row records placed_by, its user or agent resolves it as its own, and a name it wrote itself is never overwritten (conflict). Refused inside a run; a target you may not name reads as not found."},
    "tenant":     {"type": "string", "description": "With scope_id, ADMIN ONLY: the tenant the user or agent is in. Leave it out otherwise."},
    "value":      {"type": "string", "description": "create only: the plaintext secret to encrypt (inline backend). Masked from the persisted transcript; never returned."},
    "backend":    {"type": "string", "enum": ["inline","vault","aws_kms","gcp_kms"], "description": "create only: where it is held. inline (default) stores it here, encrypted. vault, aws_kms and gcp_kms are for a crypto key held in that external KMS (usage crypto, with external): only a reference is stored, every Crypto op is a call to the KMS, and the key is rotated and retired there. Such a key is added outside a run."},
    "external":   {"type": "object", "description": "create with backend vault, aws_kms or gcp_kms: the key in the KMS. vault: address (https URL; its host must be on the operator's host allowlist), mount (default transit), key (the Transit key name), namespace (optional), token. aws_kms: region, key_id (key id, ARN or alias/<name>), access_key_id, secret_access_key, session_token (optional). gcp_kms: key (projects/<p>/locations/<l>/keyRings/<r>/cryptoKeys/<k>, optionally /cryptoKeyVersions/<n>), service_account (a service-account key JSON). Each credential field (token, access_key_id, secret_access_key, session_token, service_account) is $cred:<name>, an ordinary credential in the same scope as the key.", "properties": {"address": {"type": "string"}, "mount": {"type": "string"}, "key": {"type": "string"}, "namespace": {"type": "string"}, "token": {"type": "string"}, "region": {"type": "string"}, "key_id": {"type": "string"}, "access_key_id": {"type": "string"}, "secret_access_key": {"type": "string"}, "session_token": {"type": "string"}, "service_account": {"type": "string"}}, "additionalProperties": false},
    "expires_at": {"type": "string", "description": "create only: optional RFC3339 time, in the future, when the value stops being sent. From then on it is refused wherever it is referenced, and nothing stands in for it (not the operator's provider key, not a host env var); get and list still show it, with expired: true. Rotate by creating it again with the same name (a create without expires_at clears it)."},
    "allowed_urls": {"type": "array", "items": {"type": "string"}, "description": "create only: the https URLs this value may be sent to, e.g. [\"https://github.com/acme/app\"]; an http URL only for a host the operator's LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST names exactly (or an IP in a listed range). An entry covers that URL and everything under it, by whole path segments. Omit for no restriction; pass [] for a value that is never sent anywhere. Omitting it when the credential already exists keeps the list it has, so rotating a value does not lift its restriction; to lift one, delete the credential and create it again. A restricted credential is used only where the destination is known and covered: an MCP server's header, a hook's webhook header, a remote memory or document peer's key, a git source. It is never a provider key or a Bash environment variable, and nothing stands in for it there: the provider call fails, and the variable is left unset."},
    "username":   {"type": "string", "description": "create only: optional user name sent with the value where the destination takes one: HTTP basic auth for a git source (default by host: oauth2 for GitLab, x-access-token otherwise). No ':' and no control characters. Omitting it when the credential already exists keeps the one it has; pass \"\" to remove it."},
    "lend_to":    {"type": "array", "items": {"type": "string"}, "description": "create and set_lend_to, an agent-scope secret only: the child agents (names or /-globs, a leading - denies, matched as a spawn: list) this agent lends it to. In a run with no person behind it (a webhook's or a schedule's), a child this agent starts, that its spawn: list allows and that lend_to names, resolves the credential from this agent's scope after its own; the child records the names at its start, so a lend added later reaches only later children, and a removed one is refused at the child's next use, never taken from the tenant. allowed_urls still applies. Omitted on a rotation keeps the list; [] lends it to no one. A credential an operator placed for the agent takes it only from its placer, outside a run."}
  },
  "required": ["op"]
}`

func (c *CredentialDef) InputSchema() json.RawMessage {
	return json.RawMessage(credentialDefInputSchema)
}

type credentialDefInput struct {
	Op    string `json:"op"`
	Name  string `json:"name"`
	Scope string `json:"scope"`
	// ScopeID and Tenant name the user or agent an operator places a
	// credential for (RFC ID part B), outside a run only; see
	// credentialdef_placed.go. Never read for the caller's own scope.
	ScopeID   string `json:"scope_id"`
	Tenant    string `json:"tenant"`
	Value     string `json:"value"`
	Backend   string `json:"backend"`
	ExpiresAt string `json:"expires_at"`
	// A pointer, so an absent list (no restriction) and an empty one (sent
	// nowhere) stay different.
	AllowedURLs *[]string `json:"allowed_urls"`
	// A pointer, so an absent user name (keep the stored one) and an empty
	// one (remove it) stay different.
	Username *string `json:"username"`
	// LendTo is the child agents an agent-scope credential is lent to (RFC
	// IK). A pointer: absent keeps the stored list on a rotation, [] clears it.
	LendTo *[]string `json:"lend_to"`

	// Crypto keys (RFC EP).
	Usage       string `json:"usage"`
	KeyType     string `json:"key_type"`
	KeyEncoding string `json:"key_encoding"`
	MinVersion  int    `json:"min_version"`
	Version     int    `json:"version"`
	Passphrase  string `json:"passphrase"`
	Blob        string `json:"blob"`
	// External names a key held in an external KMS (backend vault, aws_kms
	// or gcp_kms); its fields depend on the backend.
	External json.RawMessage `json:"external"`

	// OAuth is the config of an OAuth credential (usage oauth, RFC GB).
	OAuth json.RawMessage `json:"oauth"`
	// Flow is oauth_connect_start's flow (RFC IM): code or device; "" for
	// the credential's default.
	Flow string `json:"flow"`
}

var credNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func (c *CredentialDef) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if c.Engine == nil {
		return errResult("CredentialDef tool: not configured (no credential engine)"), nil
	}
	var in credentialDefInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errResult("invalid input JSON: " + err.Error()), nil
	}
	if in.isPlacement() {
		return c.execPlacement(ctx, in)
	}
	tenantID, scope, scopeID, serr := c.resolveScope(ctx, in.Scope)
	if serr != nil {
		return errResult(serr.Error()), nil
	}
	// RFC EZ §1.5 seam 5: the caller's access-control set is asked about the
	// credential this call names; list is filtered instead.
	acl := tools.CallerACL(ctx)
	if acl != nil && in.Op != "list" {
		verb := credentialACLVerb(in.Op)
		res := credentialACLResource(scope, scopeID, in.Name)
		if !tools.ACLAllowsInstance(ctx, acl, verb, res) {
			return errPermission(fmt.Sprintf("%s: the caller's access-control rules do not allow %s on %s:%s", in.Op, verb, res.Type, res.Name),
				"This credential is outside what the caller may "+verb+"; do not retry it."), nil
		}
	}
	if res, refused := c.refuseTenantWrite(ctx, in, scope); refused {
		return res, nil
	}
	if res, refused := c.refuseAgentWrite(ctx, in, tenantID, scope, scopeID); refused {
		return res, nil
	}
	switch in.Op {
	case "create":
		if in.LendTo != nil && in.Usage != "" && in.Usage != "secret" {
			return errValidation("create: lend_to applies only to a secret, not a crypto key or an OAuth credential", "Drop lend_to."), nil
		}
		if in.Usage == credential.UsageCrypto {
			return c.execCreateKey(ctx, tenantID, scope, scopeID, in)
		}
		if in.Usage == credential.UsageOAuth {
			return c.execCreateOAuth(ctx, tenantID, scope, scopeID, in)
		}
		if in.Usage != "" && in.Usage != "secret" {
			return errResult(fmt.Sprintf("create: unknown usage %q (secret | crypto | oauth)", in.Usage)), nil
		}
		if len(in.OAuth) > 0 {
			return errValidation("create: oauth applies only to usage oauth", "Pass usage: \"oauth\"."), nil
		}
		return c.execCreate(ctx, tenantID, scope, scopeID, in)
	case "get":
		return c.execGet(ctx, tenantID, scope, scopeID, in)
	case "list":
		return c.execList(ctx, tenantID, scope, scopeID, acl)
	case "delete":
		return c.execDelete(ctx, tenantID, scope, scopeID, in)
	case "set_lend_to":
		return c.execSetLendTo(ctx, credential.Identity{TenantID: tenantID, Scope: scope, ScopeID: scopeID, Name: in.Name}, in, "")
	case "generate", "rotate", "set_min_version", "delete_version", "export_key", "import_key":
		return c.execKeyOp(ctx, tenantID, scope, scopeID, in)
	case "oauth_connect_start", "oauth_connect_status", "oauth_disconnect":
		return c.execOAuthOp(ctx, tenantID, scope, scopeID, in)
	case "":
		return errResult("missing required field: op"), nil
	default:
		return errResult(fmt.Sprintf("unknown op %q (must be one of: create, get, list, delete, set_lend_to, generate, rotate, set_min_version, delete_version, export_key, import_key, oauth_connect_start, oauth_connect_status, oauth_disconnect)", in.Op)), nil
	}
}

// resolveScope derives the authoritative (tenant, scope, scope_id) from the run
// identity — NEVER the wire. Default scope is tenant. user stamps the caller's
// own subject; agent stamps the calling agent. This is the user/agent-scope
// isolation crux: a user can't address another user's credentials.
func (c *CredentialDef) resolveScope(ctx context.Context, requested string) (tenantID, scope, scopeID string, err error) {
	tenantID = tools.RunIdentity(ctx).TenantID
	if requested == "" {
		requested = "tenant"
	}
	switch requested {
	case "tenant":
		return tenantID, "tenant", "", nil
	case "user":
		uid := tools.RunIdentity(ctx).UserID
		if uid == "" {
			return "", "", "", errors.New("CredentialDef: scope=user requires a user_id on the run")
		}
		return tenantID, "user", uid, nil
	case "agent":
		name := tools.AgentName(ctx)
		if name == "" {
			return "", "", "", errors.New("CredentialDef: scope=agent requires a yaml-declared agent (no agent name on the run)")
		}
		return tenantID, "agent", name, nil
	default:
		return "", "", "", fmt.Errorf("CredentialDef: unknown scope %q (tenant | user | agent)", requested)
	}
}

func (c *CredentialDef) execCreate(ctx context.Context, tenantID, scope, scopeID string, in credentialDefInput) (tools.Result, error) {
	if !credNameRe.MatchString(in.Name) {
		return errResult("create: name must match ^[A-Za-z0-9_-]{1,128}$"), nil
	}
	backend := in.Backend
	if backend == "" {
		backend = credential.BackendInline
	}
	if backend != credential.BackendInline {
		return errResult(fmt.Sprintf("create: backend %q is not supported yet (use inline)", backend)), nil
	}
	if in.Value == "" {
		return errResult("create: value is required (the plaintext secret to encrypt)"), nil
	}
	if !c.Engine.InlineEnabled() {
		return errResult("create: inline credential storage is disabled — the operator must set LOOMCYCLE_SECRET_KEY"), nil
	}
	var expires *time.Time
	if in.ExpiresAt != "" {
		t, perr := time.Parse(time.RFC3339, in.ExpiresAt)
		if perr != nil {
			return errResult("create: expires_at must be RFC3339 (e.g. 2026-12-31T00:00:00Z)"), nil
		}
		expires = &t
	}
	allowed, uerr := c.Engine.NormalizeAllowedURLs(in.AllowedURLs)
	if uerr != nil {
		return errResult("create: " + uerr.Error()), nil
	}
	lendTo, lerr := credential.NormalizeLendTo(scope, in.LendTo)
	if lerr != nil {
		return errResult("create: " + lerr.Error()), nil
	}
	if in.Username != nil {
		if err := credential.ValidUsername(*in.Username); err != nil {
			return errResult("create: " + err.Error()), nil
		}
	}
	id := credential.Identity{TenantID: tenantID, Scope: scope, ScopeID: scopeID, Name: in.Name}
	row, err := c.recorded(ctx, func(m credential.Meta) audit.Event { return setEvent(ctx, id, m) }, nil,
		func(ctx context.Context) (credential.Meta, error) {
			if c.heldToAgent(ctx, scope) {
				return c.Engine.PutInlineUnplaced(ctx, id, in.Value, expires, allowed, in.Username, lendTo, agentWriter(ctx, id))
			}
			return c.Engine.PutInlineLendTo(ctx, id, in.Value, expires, allowed, in.Username, lendTo)
		})
	if errors.Is(err, credential.ErrPlacementConflict) {
		return placedForAgent("create", in.Name), nil
	}
	if err != nil {
		return credentialWriteFailure("create", err), nil
	}
	return jsonResult(credentialMeta(row, "stored"))
}

func (c *CredentialDef) execGet(ctx context.Context, tenantID, scope, scopeID string, in credentialDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("get: name is required"), nil
	}
	row, err := c.Engine.Get(ctx, credential.Identity{TenantID: tenantID, Scope: scope, ScopeID: scopeID, Name: in.Name})
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return errResult(fmt.Sprintf("get: no credential %q in %s scope", in.Name, scope)), nil
		}
		return errResult("get: " + err.Error()), nil
	}
	out := credentialMeta(row, "")
	c.addRedirectURI(out, row)
	return jsonResult(out)
}

func (c *CredentialDef) execList(ctx context.Context, tenantID, scope, scopeID string, acl *authz.Effective) (tools.Result, error) {
	rows, err := c.Engine.List(ctx, tenantID, scope, scopeID)
	if err != nil {
		return errResult("list: " + err.Error()), nil
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		// A listing is a search (RFC EZ §1.6): a credential the caller may not
		// use is absent, not refused.
		if !tools.ACLFilterAllows(ctx, acl, "use", credentialACLResource(scope, scopeID, r.Name)) {
			continue
		}
		m := credentialMeta(r, "")
		c.addRedirectURI(m, r)
		out = append(out, m)
	}
	return jsonResult(map[string]any{"scope": scope, "credentials": out})
}

func (c *CredentialDef) execDelete(ctx context.Context, tenantID, scope, scopeID string, in credentialDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("delete: name is required"), nil
	}
	id := credential.Identity{TenantID: tenantID, Scope: scope, ScopeID: scopeID, Name: in.Name}
	// Which kind it is decides who may delete it, so a row that cannot be read
	// is not deleted.
	prev, err := c.Engine.Get(ctx, id)
	if err != nil && !isNotFound(err) {
		return errResult("delete: " + err.Error()), nil
	}
	if prev.Usage == credential.UsageOAuth {
		// Managed outside a run, by whoever may connect it.
		if res, ok := oauthScopeAllowed(ctx, "delete", scope); !ok {
			return res, nil
		}
	}
	del := c.Engine.Delete
	if c.heldToAgent(ctx, scope) {
		del = c.Engine.DeleteUnplaced
	}
	var found bool
	_, err = c.recorded(ctx, func(m credential.Meta) audit.Event { return deleteEvent(ctx, id, m) }, deleteRefused(ctx, id),
		func(ctx context.Context) (m credential.Meta, err error) {
			// An OAuth grant is revoked first, best effort: deleting the row
			// alone would leave a live refresh token at the server.
			revoked := false
			if prev.Usage == credential.UsageOAuth && c.OAuth != nil {
				if revoked, err = c.OAuth.RevokeBeforeDelete(ctx, id); err != nil {
					return prev, err
				}
			}
			if revoked {
				// A caller that leaves now does not stop it half-way.
				ctx = context.WithoutCancel(ctx)
			}
			if m, found, err = del(ctx, id); err == nil && !found {
				err = errNothingDeleted
			}
			if err != nil && revoked {
				err = fmt.Errorf("%w: %w", credential.ErrGrantRevoked, err)
			}
			return m, err
		})
	if errors.Is(err, errNothingDeleted) {
		err = nil
	}
	if errors.Is(err, credential.ErrPlacementConflict) {
		return placedForAgent("delete", in.Name), nil
	}
	if err != nil {
		return credentialWriteFailure("delete", err), nil
	}
	return jsonResult(map[string]any{"name": in.Name, "scope": scope, "deleted": found})
}

// credentialACLVerb is the catalog verb an op asks of `credential:`: reading
// metadata is use (the weaker verb, which every class that may reference a
// credential holds); everything that writes, rotates, retires or exports is
// manage, and so is an op this table does not know (the stronger verb).
func credentialACLVerb(op string) string {
	if op == "get" || op == "oauth_connect_status" {
		return "use"
	}
	return "manage"
}

// credentialACLResource names a credential for the engine:
// `credential:<scope>:<name>`, owned by the subject for user scope.
func credentialACLResource(scope, scopeID, name string) authz.Resource {
	r := authz.Resource{Type: "credential", Name: scope + ":" + name}
	if scope == "user" {
		r.Owner = scopeID
	}
	return r
}

// credentialMeta renders a row as METADATA ONLY — never the sealed definition or
// the secret value. `note` is an optional status word (e.g. "stored").
func credentialMeta(row credential.Meta, note string) map[string]any {
	m := map[string]any{
		"name":       row.Name,
		"scope":      row.Scope,
		"backend":    row.Backend,
		"created_at": row.CreatedAt,
		"updated_at": row.UpdatedAt,
	}
	if row.ExpiresAt != nil {
		m["expires_at"] = *row.ExpiresAt
		// An expired credential is kept so it can be seen and rotated, but
		// it no longer resolves anywhere; say so rather than make a reader
		// compare the time.
		m["expired"] = row.Expired
	}
	// Present only for a restricted credential; [] means "sent nowhere".
	if row.AllowedURLs != nil {
		m["allowed_urls"] = *row.AllowedURLs
	}
	// A member wrote it as the agent's holder and no longer is: it does not
	// resolve until the holder or an operator stores it again.
	if row.FormerHolder {
		m["former_holder"] = true
	}
	// The same of who set lend_to: no child may use it through the lend until
	// the holder or an operator sets it again.
	if row.LendFormerHolder {
		m["lend_former_holder"] = true
	}
	if row.Username != "" {
		m["username"] = row.Username
	}
	// Who placed it for its user or agent (RFC ID part B); absent for one its
	// owner wrote.
	if row.PlacedBy != "" {
		m["placed_by"] = row.PlacedBy
	}
	// The child agents it is lent to (RFC IK); absent when it is lent to no
	// one. Names and patterns only, never a value.
	if len(row.LendTo) > 0 {
		m["lend_to"] = row.LendTo
	}
	// A crypto key (RFC EP): its type and versions, never its material.
	if row.Usage == credential.UsageCrypto {
		m["usage"] = row.Usage
		m["key_type"] = row.KeyType
		// A key type a quantum computer would break (RFC JD); absent for the
		// others.
		if cryptoops.KeyType(row.KeyType).QuantumVulnerable() {
			m["quantum_vulnerable"] = true
		}
		if row.KeyBackend != "" {
			// Held in an external KMS: its versions are the KMS's, not listed here.
			m["key_backend"] = row.KeyBackend
		}
		m["current_version"] = row.CurrentVersion
		m["min_version"] = row.MinVersion
		versions := make([]map[string]any, 0, len(row.Versions))
		for _, v := range row.Versions {
			versions = append(versions, map[string]any{"version": v.Version, "created_at": v.CreatedAt, "retired": v.Retired})
		}
		m["versions"] = versions
	}
	// An OAuth credential (RFC GB): its config and status, never a token.
	if row.Usage == credential.UsageOAuth && row.OAuth != nil {
		m["usage"] = row.Usage
		oauthMetaFields(m, row.OAuth)
	}
	if note != "" {
		m["status"] = note
	}
	return m
}
