package builtin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/webhookout"
)

// OutboundWebhookDef is the op handler for outbound webhook definitions (RFC
// HX §3): the endpoints a run may call through the Webhook tool. A
// definition is owned by the tenant or by one user of it, versioned per
// (tenant, level, name) with an active pointer.
//
// It is NOT an in-run tool (RFC HX D3): a definition says where a stored
// credential is sent, so a model must never write one. It is not in the boot
// catalog, and it refuses any call made with a run on ctx, as EgressRouteDef
// and HookDef do, so a wiring mistake cannot hand it to a run. The operator
// surfaces reach it through the connector, gated at substrate:tenant.
//
// Tenant is tools.RunIdentity(ctx).TenantID, which the operator surfaces set
// from the authoritative principal, never from the wire.
type OutboundWebhookDef struct {
	// Store is the persistence backend. Required.
	Store store.Store
	// Credentials answers metadata lookups for the credentials a definition
	// names. Nil refuses every definition that names one: the check that the
	// credential covers the URL cannot be made.
	Credentials OutboundWebhookCredentials
	// Hosts, when set, are the only hosts a definition may name: a host
	// matches an entry exactly or as a sub-domain of it. Empty, any public
	// host (the network guard refuses a private address at use).
	Hosts []string
	// Sender makes the request of op=test. Nil refuses the op.
	Sender *webhookout.Sender
	// Audit is told every test attempt. Nil records none.
	Audit func(webhookout.Line)
}

// OutboundWebhookCredentials is the one call authoring makes on the
// credential engine: metadata, never the secret. *credential.Engine
// satisfies it.
type OutboundWebhookCredentials interface {
	Get(ctx context.Context, id credential.Identity) (credential.Meta, error)
	// URLAllowed is the engine's one allowed_urls rule (RFC IG).
	URLAllowed(allowed *[]string, target string) bool
}

// OutboundWebhookDefToolName is the handler's name on the operator surfaces.
const OutboundWebhookDefToolName = "OutboundWebhookDef"

// OutboundWebhookDefMaxDescriptionBytes caps a version's description.
const OutboundWebhookDefMaxDescriptionBytes = 2048

const outboundWebhookDefDescription = `Write the outbound webhooks this tenant's agents may call (RFC HX): remote endpoints called through the Webhook tool, ` +
	`with a stored credential the agent never sees. A definition holds the https url (a path segment may be a placeholder "{name}"), ` +
	`the method (POST by default), auth {kind: bearer|basic|header|none, credential: "$cred:<name>", header}, fixed headers, an optional ` +
	`signing_secret ("$cred:<name>"), the params a caller may fill ({in: path|query, type, enum, pattern, max_length, required}), an optional ` +
	`body_schema (a subset of JSON Schema), modes (call, send), timeout_ms, max_request_bytes, max_response_bytes, retries, send ` +
	`{max_attempts, max_age_seconds}, rate_limit and enabled. ` +
	`Where the URL itself is the secret (a Teams workflow, a Slack or Discord incoming webhook), url holds only its public start (the host, or more of the path) ` +
	`and url_credential ("$cred:<name>") names the credential whose value is the whole URL, query included; it takes no params and no placeholders. ` +
	`Operations: create, fork, get, list, promote, retire, delete, test, deliveries. level is tenant (the default: every agent of the tenant granted the name) ` +
	`or user with user_id (only runs for that user); a run resolves a name at its user's level first, then at tenant level. ` +
	`Every credential it names, the signing secret included, must be restricted (allowed_urls) to URLs covering the url up to its first placeholder: a tenant credential ` +
	`for a tenant-level definition, the user's or the tenant's for a user-level one. A literal secret is refused everywhere. ` +
	`fork writes a new version from a whole new definition (or the parent's when none is given); create and fork promote the new version ` +
	`unless promote is false. test sends one real request through a version (def_id, or the active version of name) with the params and body you give, ` +
	`and returns the status and the response with every credential replaced: use it to check a definition before an agent relies on it. ` +
	`deliveries lists the queued sends of one webhook (name, with level and user_id), newest first: each one's state (queued, delivered, failed, dead), ` +
	`attempts, last status and last error, never its body. ` +
	`Definitions are written by people and applications: no agent can call this. ` +
	`Do NOT use it to receive deliveries — that is WebhookDef, the inbound direction.`

const outboundWebhookDefInputSchema = `{
  "type": "object",
  "properties": {
    "op":            {"type": "string", "enum": ["create","fork","get","list","promote","retire","delete","test","deliveries"]},
    "name":          {"type": "string", "description": "Webhook name (create/fork/list): a lowercase letter, then up to 62 lowercase letters, digits or -. The name an agent's webhooks grant lists."},
    "level":         {"type": "string", "enum": ["tenant","user"], "description": "The level the definition is owned at. Default tenant."},
    "user_id":       {"type": "string", "description": "With level user: the user the definition belongs to."},
    "def_id":        {"type": "string", "description": "A version's id (get/promote/retire/delete; test: the version to try, instead of name)."},
    "parent_def_id": {"type": "string", "description": "fork: the version to fork. Default: the name's active version."},
    "definition":    {"type": "object", "description": "create/fork: the whole definition. A key it does not have is refused.", "additionalProperties": true},
    "description":   {"type": "string", "description": "create/fork: a note on this version."},
    "promote":       {"type": "boolean", "description": "create/fork: make the new version the active one. Default true."},
    "retired":       {"type": "boolean", "description": "retire: true retires the version, false brings it back."},
    "params":        {"type": "object", "description": "test: a value for each parameter the definition declares.", "additionalProperties": true},
    "body":          {"description": "test: the JSON body to send."},
    "state":         {"type": "string", "enum": ["queued","delivered","failed","dead"], "description": "deliveries: only deliveries in this state."},
    "limit":         {"type": "integer", "description": "deliveries: at most this many, newest first. Default 50, at most 200."},
    "before":        {"type": "string", "description": "deliveries: the next_before of the previous page, to continue after it."}
  },
  "required": ["op"]
}`

type outboundWebhookDefInput struct {
	Op   string `json:"op"`
	Name string `json:"name,omitempty"`
	// Level, not "scope": on a tool, a scope argument is a grant an agent
	// holds (tools.ScopedTool). This is who owns the definition, and no
	// agent calls this tool.
	Level       string                     `json:"level,omitempty"`
	UserID      string                     `json:"user_id,omitempty"`
	DefID       string                     `json:"def_id,omitempty"`
	ParentDefID string                     `json:"parent_def_id,omitempty"`
	Definition  json.RawMessage            `json:"definition,omitempty"`
	Description string                     `json:"description,omitempty"`
	Promote     *bool                      `json:"promote,omitempty"`
	Retired     *bool                      `json:"retired,omitempty"`
	Params      map[string]json.RawMessage `json:"params,omitempty"`
	Body        json.RawMessage            `json:"body,omitempty"`
	State       string                     `json:"state,omitempty"`
	Limit       int                        `json:"limit,omitempty"`
	Before      string                     `json:"before,omitempty"`
}

// Name implements tools.Tool.
func (o *OutboundWebhookDef) Name() string { return OutboundWebhookDefToolName }

// Description implements tools.Tool.
func (o *OutboundWebhookDef) Description() string { return outboundWebhookDefDescription }

// InputSchema implements tools.Tool.
func (o *OutboundWebhookDef) InputSchema() json.RawMessage {
	return json.RawMessage(outboundWebhookDefInputSchema)
}

// Execute implements tools.Tool.
func (o *OutboundWebhookDef) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if o.Store == nil {
		return errResult("OutboundWebhookDef: not configured (no Store backend)"), nil
	}
	if tools.RunID(ctx) != "" {
		return errResult("OutboundWebhookDef is not available inside a run; outbound webhooks are written by a tenant operator or an application through the operator surfaces"), nil
	}
	// The surfaces gate at substrate:tenant; checked here too, so a surface
	// that forgot its gate cannot let a member choose where a credential is
	// sent. No principal is the open-mode operator.
	if p, ok := auth.PrincipalFromContext(ctx); ok && !auth.HasScope(p.Scopes, auth.ScopeTenant) {
		return errResult("OutboundWebhookDef needs " + auth.ScopeTenant + ": outbound webhooks are written by the tenant's operators"), nil
	}
	var in outboundWebhookDefInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errResult(fmt.Sprintf("invalid input JSON: %s", err)), nil
	}
	tenant := tools.RunIdentity(ctx).TenantID
	// RFC EZ §1.2: the op's own verb, asked of the definition it names.
	if res, refused := tools.AuthorizeDefOp(ctx, "outboundwebhook", in.Op, defOpNames(ctx, in.Name, func(ctx context.Context, id string) (string, string, error) {
		row, err := o.Store.OutboundWebhookDefGet(ctx, tenant, id)
		return row.Name, row.TenantID, err
	}, in.DefID, in.ParentDefID)...); refused {
		return res, nil
	}
	switch in.Op {
	case "create":
		return o.execCreate(ctx, tenant, in), nil
	case "fork":
		return o.execFork(ctx, tenant, in), nil
	case "get":
		return o.execGet(ctx, tenant, in), nil
	case "list":
		return o.execList(ctx, tenant, in), nil
	case "promote":
		return o.execPromote(ctx, tenant, in), nil
	case "retire":
		return o.execRetire(ctx, tenant, in), nil
	case "delete":
		return o.execDelete(ctx, tenant, in), nil
	case "test":
		return o.execTest(ctx, tenant, in), nil
	case "deliveries":
		return o.execDeliveries(ctx, tenant, in), nil
	case "":
		return errResult("missing required field: op"), nil
	}
	return errResult(fmt.Sprintf("unknown op %q (must be one of: create, fork, get, list, promote, retire, delete, test, deliveries)", in.Op)), nil
}

// key reads the level and name an op addresses.
func (in outboundWebhookDefInput) key(op, tenant string) (store.OutboundWebhookKey, error) {
	k := store.OutboundWebhookKey{TenantID: tenant, Scope: in.Level, ScopeID: in.UserID, Name: in.Name}
	if k.Scope == "" {
		k.Scope = store.OutboundWebhookScopeTenant
	}
	switch {
	case k.Scope == store.OutboundWebhookScopeTenant && in.UserID != "":
		return k, fmt.Errorf("%s: user_id is set only with level user", op)
	case k.Scope == store.OutboundWebhookScopeUser && in.UserID == "":
		return k, fmt.Errorf("%s: level user needs user_id, the user the definition belongs to", op)
	case k.Scope != store.OutboundWebhookScopeTenant && k.Scope != store.OutboundWebhookScopeUser:
		return k, fmt.Errorf("%s: level %q is not one of tenant, user", op, in.Level)
	}
	return k, nil
}

// checkDefinition decodes, validates and canonicalises a definition body.
func (o *OutboundWebhookDef) checkDefinition(ctx context.Context, op string, key store.OutboundWebhookKey, body json.RawMessage) (json.RawMessage, error) {
	if len(body) == 0 || string(body) == "null" {
		return nil, fmt.Errorf("%s: definition is required: the whole definition object", op)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	// A key the definition does not have is refused, not dropped: a
	// misspelt "credential" or "body_schema" must not silently become a
	// webhook with no auth or no check.
	dec.DisallowUnknownFields()
	var def config.OutboundWebhook
	if err := dec.Decode(&def); err != nil {
		// The decoder's message names the key and never a value.
		return nil, fmt.Errorf("%s: definition: %s", op, strings.TrimPrefix(err.Error(), "json: "))
	}
	// A copied URL often carries ":443". Dropped before it is stored, as a
	// credential's allowed_urls do, so one endpoint is written one way.
	def.URL = config.DropDefaultPort(def.URL)
	if err := config.ValidateOutboundWebhook(def); err != nil {
		return nil, fmt.Errorf("%s: %s", op, err)
	}
	if msg := outboundHostRefusal(o.Hosts, def.Host()); msg != "" {
		return nil, fmt.Errorf("%s: %s", op, msg)
	}
	if msg := o.credentialRefusal(ctx, key, def); msg != "" {
		return nil, fmt.Errorf("%s: %s", op, msg)
	}
	// Stored as written, not with defaults filled in: a default that
	// changes later then applies to every definition that did not choose.
	canonical, err := json.Marshal(def)
	if err != nil {
		return nil, fmt.Errorf("%s: encode definition: %s", op, err)
	}
	return canonical, nil
}

// OutboundWebhookDefBodyValidator returns the authoring validation of a
// stored OutboundWebhookDef body, for a snapshot restore to run before
// writing one: it decodes strictly, passes config.ValidateOutboundWebhook,
// and names a host THIS host's operator allows (hosts is its
// outbound_webhooks.hosts; a snapshot taken elsewhere does not bring its own
// list). The credentials are not checked here: a restore may land before
// they exist, and the sender refuses, at every attempt, a credential that is
// missing, unrestricted or does not cover the URL.
func OutboundWebhookDefBodyValidator(hosts []string) func(json.RawMessage) error {
	return func(body json.RawMessage) error {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		var def config.OutboundWebhook
		if err := dec.Decode(&def); err != nil {
			return fmt.Errorf("definition does not decode as an outbound webhook: %s", strings.TrimPrefix(err.Error(), "json: "))
		}
		if err := config.ValidateOutboundWebhook(def); err != nil {
			return err
		}
		if msg := outboundHostRefusal(hosts, def.Host()); msg != "" {
			return errors.New(msg)
		}
		return nil
	}
}

// outboundHostRefusal applies the operator's host list: a host matches an
// entry exactly or as a sub-domain of it.
func outboundHostRefusal(hosts []string, host string) string {
	if len(hosts) == 0 {
		return ""
	}
	for _, h := range hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return ""
		}
	}
	return fmt.Sprintf("url: host %q is not on the operator's outbound_webhooks.hosts", host)
}

// credentialRefusal checks, from metadata only, every credential the
// definition names: the ones it sends and its signing secret alike
// (config.OutboundWebhook.CredentialRefs says why the secret is included).
// Each must be restricted to URLs and cover the definition's CoverURL, so
// every URL the webhook can produce is one the credential was stored for;
// the sender checks the exact URL again at every attempt.
//
// Where a name is looked for follows the definition's level: a tenant-level
// definition is used by every user's runs, so it takes a tenant credential
// only; a user-level one takes that user's credential, else the tenant's.
func (o *OutboundWebhookDef) credentialRefusal(ctx context.Context, key store.OutboundWebhookKey, def config.OutboundWebhook) string {
	refs := def.CredentialRefs()
	if len(refs) == 0 {
		return ""
	}
	if o.Credentials == nil {
		return "credential: no credential store is configured, so a definition that names a credential cannot be checked"
	}
	cover := def.CoverURL()
	for _, name := range refs {
		meta, msg := o.credentialMeta(ctx, key, name)
		switch {
		case msg != "":
			return msg
		case meta.AllowedURLs == nil:
			return fmt.Sprintf("credential: %q is not restricted to URLs; an outbound webhook uses only a credential whose allowed_urls cover its url", name)
		case !o.Credentials.URLAllowed(meta.AllowedURLs, cover):
			return fmt.Sprintf("credential: the allowed_urls of %q do not cover %s", name, cover)
		}
	}
	return ""
}

func (o *OutboundWebhookDef) credentialMeta(ctx context.Context, key store.OutboundWebhookKey, name string) (credential.Meta, string) {
	ids := []credential.Identity{{TenantID: key.TenantID, Scope: "tenant", Name: name}}
	where := "tenant credential"
	if key.Scope == store.OutboundWebhookScopeUser {
		ids = append([]credential.Identity{{TenantID: key.TenantID, Scope: "user", ScopeID: key.ScopeID, Name: name}}, ids...)
		where = "credential of that user or of the tenant"
	}
	for _, id := range ids {
		meta, err := o.Credentials.Get(ctx, id)
		var nf *store.ErrNotFound
		switch {
		case errors.As(err, &nf):
			continue
		case err != nil:
			return credential.Meta{}, fmt.Sprintf("credential: %q could not be read", name)
		case meta.Expired:
			// The most specific row is the one a run would get; an expired
			// one does not fall through to a wider level there either.
			return credential.Meta{}, fmt.Sprintf("credential: %q has expired", name)
		}
		return meta, ""
	}
	return credential.Meta{}, fmt.Sprintf("credential: no %s %q; create it first, restricted to URLs covering the webhook's url", where, name)
}

func (o *OutboundWebhookDef) newRow(ctx context.Context, op string, key store.OutboundWebhookKey, parent string, body json.RawMessage, description string) (store.OutboundWebhookDefRow, error) {
	if len(description) > OutboundWebhookDefMaxDescriptionBytes {
		return store.OutboundWebhookDefRow{}, fmt.Errorf("%s: description (%d bytes) exceeds %d bytes", op, len(description), OutboundWebhookDefMaxDescriptionBytes)
	}
	// Here and not in checkDefinition, which a promote also asks about a stored
	// body. Its decoder lets a repeated key and a key in another case through.
	if issues := teamgraph.KeyIssuesOf(body, reflect.TypeOf(config.OutboundWebhook{})); len(issues) > 0 {
		return store.OutboundWebhookDefRow{}, fmt.Errorf("%s: %s", op, issues[0].Msg)
	}
	canonical, err := o.checkDefinition(ctx, op, key, body)
	if err != nil {
		return store.OutboundWebhookDefRow{}, err
	}
	return store.OutboundWebhookDefRow{
		DefID:         mintOutboundWebhookDefID(),
		TenantID:      key.TenantID,
		Scope:         key.Scope,
		ScopeID:       key.ScopeID,
		Name:          key.Name,
		ParentDefID:   parent,
		Definition:    canonical,
		Description:   description,
		ContentSHA256: signOutboundWebhookDef(key.Name, canonical),
		CreatedBy:     outboundWebhookAuthor(ctx),
	}, nil
}

// save writes row and, when promote, makes it active.
func (o *OutboundWebhookDef) save(ctx context.Context, op string, row store.OutboundWebhookDefRow, promote bool) tools.Result {
	created, err := o.Store.OutboundWebhookDefCreate(ctx, row)
	if err != nil {
		return errResult(fmt.Sprintf("%s: %s", op, err))
	}
	if promote {
		if err := o.Store.OutboundWebhookDefSetActive(ctx, created.Key(), created.DefID, outboundWebhookAuthor(ctx)); err != nil {
			return errResult(fmt.Sprintf("%s: promote: %s", op, err))
		}
	}
	out := outboundWebhookDefRowMap(created)
	out["promoted"] = promote
	return outboundWebhookResult(out)
}

func (o *OutboundWebhookDef) execCreate(ctx context.Context, tenant string, in outboundWebhookDefInput) tools.Result {
	key, err := in.key("create", tenant)
	if err != nil {
		return errResult(err.Error())
	}
	if !config.ValidOutboundWebhookName(in.Name) {
		return errResult(fmt.Sprintf("create: %q is not a webhook name (a lowercase letter, then up to 62 lowercase letters, digits or -)", in.Name))
	}
	// create starts a name; a name that has versions takes fork, so two
	// authors cannot each believe they wrote version 1.
	existing, err := o.Store.OutboundWebhookDefListByName(ctx, key)
	if err != nil {
		return errResult(fmt.Sprintf("create: %s", err))
	}
	if len(existing) > 0 {
		return errResult(fmt.Sprintf("create: outbound webhook %q already exists at this level; use fork to write a new version", in.Name))
	}
	row, err := o.newRow(ctx, "create", key, "", in.Definition, in.Description)
	if err != nil {
		return errResult(err.Error())
	}
	return o.save(ctx, "create", row, in.Promote == nil || *in.Promote)
}

func (o *OutboundWebhookDef) execFork(ctx context.Context, tenant string, in outboundWebhookDefInput) tools.Result {
	key, err := in.key("fork", tenant)
	if err != nil {
		return errResult(err.Error())
	}
	if in.Name == "" {
		return errResult("fork: missing required field: name")
	}
	var parent store.OutboundWebhookDefRow
	if in.ParentDefID != "" {
		parent, err = o.Store.OutboundWebhookDefGet(ctx, tenant, in.ParentDefID)
		if err != nil {
			return outboundWebhookNotFound("fork", "parent_def_id", in.ParentDefID, err)
		}
		if parent.Key() != key {
			return errResult(fmt.Sprintf("fork: parent_def_id %q is not a version of %q at this level", in.ParentDefID, in.Name))
		}
	} else {
		parent, err = o.Store.OutboundWebhookDefGetActive(ctx, key)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return errResult(fmt.Sprintf("fork: outbound webhook %q has no active version to fork: pass parent_def_id, or create it", in.Name))
			}
			return errResult(fmt.Sprintf("fork: %s", err))
		}
	}
	body := in.Definition
	if len(body) == 0 {
		body = parent.Definition
	}
	row, err := o.newRow(ctx, "fork", key, parent.DefID, body, in.Description)
	if err != nil {
		return errResult(err.Error())
	}
	return o.save(ctx, "fork", row, in.Promote == nil || *in.Promote)
}

func (o *OutboundWebhookDef) execGet(ctx context.Context, tenant string, in outboundWebhookDefInput) tools.Result {
	if in.DefID == "" {
		return errResult("get: missing required field: def_id")
	}
	row, err := o.Store.OutboundWebhookDefGet(ctx, tenant, in.DefID)
	if err != nil {
		return outboundWebhookNotFound("get", "def_id", in.DefID, err)
	}
	return outboundWebhookResult(outboundWebhookDefRowMap(row))
}

func (o *OutboundWebhookDef) execList(ctx context.Context, tenant string, in outboundWebhookDefInput) tools.Result {
	key, err := in.key("list", tenant)
	if err != nil {
		return errResult(err.Error())
	}
	if in.Name == "" {
		names, err := o.Store.OutboundWebhookDefListNames(ctx, tenant, key.Scope, key.ScopeID)
		if err != nil {
			return errResult(fmt.Sprintf("list: %s", err))
		}
		if names == nil {
			names = []store.OutboundWebhookDefNameSummary{}
		}
		res, _ := okJSONCount(map[string]any{"level": key.Scope, "user_id": key.ScopeID, "names": names}, len(names))
		return res
	}
	rows, err := o.Store.OutboundWebhookDefListByName(ctx, key)
	if err != nil {
		return errResult(fmt.Sprintf("list: %s", err))
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		m := outboundWebhookDefRowMap(r)
		delete(m, "definition") // get reads one whole; a listing stays small
		out = append(out, m)
	}
	res, _ := okJSONCount(map[string]any{"name": in.Name, "level": key.Scope, "user_id": key.ScopeID, "versions": out}, len(out))
	return res
}

func (o *OutboundWebhookDef) execPromote(ctx context.Context, tenant string, in outboundWebhookDefInput) tools.Result {
	if in.DefID == "" {
		return errResult("promote: missing required field: def_id")
	}
	row, err := o.Store.OutboundWebhookDefGet(ctx, tenant, in.DefID)
	if err != nil {
		return outboundWebhookNotFound("promote", "def_id", in.DefID, err)
	}
	// A version is promoted under today's rules, not the ones it was
	// written under: the operator's host list may have been narrowed since,
	// a ceiling lowered, or its credential restricted away. The whole
	// authoring check runs again, so the active version is never one a
	// create here would refuse. (Bringing a version back with retire
	// retired=false needs no such check: retiring cleared its pointer, and
	// only a promote makes it usable again.) A version already active when
	// a rule changed stays active; the sender applies the host list and the
	// credential check at every attempt.
	if _, err := o.checkDefinition(ctx, "promote", row.Key(), row.Definition); err != nil {
		return errResult(err.Error())
	}
	if err := o.Store.OutboundWebhookDefSetActive(ctx, row.Key(), row.DefID, outboundWebhookAuthor(ctx)); err != nil {
		return errResult(fmt.Sprintf("promote: %s", err))
	}
	return outboundWebhookResult(map[string]any{"def_id": row.DefID, "name": row.Name, "promoted": true})
}

func (o *OutboundWebhookDef) execRetire(ctx context.Context, tenant string, in outboundWebhookDefInput) tools.Result {
	if in.DefID == "" {
		return errResult("retire: missing required field: def_id")
	}
	if in.Retired == nil {
		return errResult("retire: missing required field: retired (true|false)")
	}
	row, err := o.Store.OutboundWebhookDefGet(ctx, tenant, in.DefID)
	if err != nil {
		return outboundWebhookNotFound("retire", "def_id", in.DefID, err)
	}
	if err := o.Store.OutboundWebhookDefSetRetired(ctx, tenant, in.DefID, *in.Retired); err != nil {
		return outboundWebhookNotFound("retire", "def_id", in.DefID, err)
	}
	return outboundWebhookResult(map[string]any{"def_id": in.DefID, "name": row.Name, "retired": *in.Retired})
}

func (o *OutboundWebhookDef) execDelete(ctx context.Context, tenant string, in outboundWebhookDefInput) tools.Result {
	if in.DefID == "" {
		return errResult("delete: missing required field: def_id")
	}
	deleted, err := o.Store.OutboundWebhookDefDelete(ctx, tenant, in.DefID)
	if err != nil {
		return errResult(fmt.Sprintf("delete: %s", err))
	}
	if !deleted {
		return errResult(fmt.Sprintf("delete: def_id %q not found", in.DefID))
	}
	return outboundWebhookResult(map[string]any{"def_id": in.DefID, "deleted": true})
}

// execTest sends one real request through a version, for an operator to
// check a definition before an agent relies on it. It is the request a call
// would make: the same sender, the same checks at the attempt, the same
// masking. The definition's rate limit is not applied (an operator's test
// does not spend an agent's allowance), and a version need not be active.
func (o *OutboundWebhookDef) execTest(ctx context.Context, tenant string, in outboundWebhookDefInput) tools.Result {
	if o.Sender == nil {
		return errResult("test: not configured (no sender)")
	}
	var row store.OutboundWebhookDefRow
	var err error
	switch {
	case in.DefID != "":
		row, err = o.Store.OutboundWebhookDefGet(ctx, tenant, in.DefID)
		if err != nil {
			return outboundWebhookNotFound("test", "def_id", in.DefID, err)
		}
	case in.Name != "":
		key, kerr := in.key("test", tenant)
		if kerr != nil {
			return errResult(kerr.Error())
		}
		row, err = o.Store.OutboundWebhookDefGetActive(ctx, key)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return errResult(fmt.Sprintf("test: outbound webhook %q has no active version at this level; pass def_id to try another", in.Name))
			}
			return errResult(fmt.Sprintf("test: %s", err))
		}
	default:
		return errResult("test: name or def_id is required")
	}
	line := webhookout.Line{
		TenantID: tenant, UserID: outboundWebhookAuthor(ctx),
		Webhook: row.Name, Level: row.Scope, DefID: row.DefID,
		Mode: "test", DeliveryID: mintWebhookDeliveryID(), Attempt: 1,
	}
	resp, err := o.Sender.Attempt(ctx, webhookout.Request{Row: row, Params: in.Params, Body: in.Body, DeliveryID: line.DeliveryID})
	if err != nil {
		line.Refused = err.Error()
		o.audit(line)
		return errResult("test: " + err.Error())
	}
	line.Host, line.Status, line.DurationMS, line.Bytes = resp.Host, resp.Status, resp.DurationMS, int64(len(in.Body)+len(resp.Body))
	o.audit(line)
	out := map[string]any{
		"def_id": row.DefID, "name": row.Name, "version": row.Version, "delivery_id": line.DeliveryID,
		"status": resp.Status, "ok": resp.Status >= 200 && resp.Status <= 299,
		"body": resp.Body, "duration_ms": resp.DurationMS,
	}
	if len(resp.Headers) > 0 {
		out["headers"] = resp.Headers
	}
	if resp.Truncated {
		out["truncated"] = true
	}
	return outboundWebhookResult(out)
}

// execDeliveries lists the queued sends of one webhook, for its operator:
// how each is doing, and never a body or a parameter (they are the agent's
// data, and may be a person's).
func (o *OutboundWebhookDef) execDeliveries(ctx context.Context, tenant string, in outboundWebhookDefInput) tools.Result {
	key, err := in.key("deliveries", tenant)
	if err != nil {
		return errResult(err.Error())
	}
	if in.Name == "" {
		return errResult("deliveries: missing required field: name")
	}
	limit := in.Limit
	switch {
	case limit <= 0:
		limit = 50
	case limit > 200:
		limit = 200
	}
	f := store.OutboundDeliveryFilter{Scope: key.Scope, ScopeID: key.ScopeID, Name: key.Name, State: in.State}
	if in.Before != "" {
		// "<unix nanos>.<delivery id>", as next_before is written below.
		ns, id, ok := strings.Cut(in.Before, ".")
		n, perr := strconv.ParseInt(ns, 10, 64)
		if !ok || perr != nil || id == "" {
			return errResult("deliveries: before is not a next_before this op returned")
		}
		f.BeforeCreatedAt, f.BeforeID = time.Unix(0, n), id
	}
	rows, err := o.Store.OutboundDeliveryList(ctx, tenant, f, limit)
	if err != nil {
		return errResult(fmt.Sprintf("deliveries: %s", err))
	}
	out := make([]map[string]any, 0, len(rows))
	for _, d := range rows {
		v := webhookDeliveryView(d)
		v["mode"], v["def_id"], v["run_id"] = d.Mode, d.DefID, d.RunID
		out = append(out, v)
	}
	res := map[string]any{"name": key.Name, "level": key.Scope, "user_id": key.ScopeID, "deliveries": out}
	if len(rows) == limit {
		last := rows[len(rows)-1]
		res["next_before"] = fmt.Sprintf("%d.%s", last.CreatedAt.UnixNano(), last.DeliveryID)
	}
	r, _ := okJSONCount(res, len(out))
	return r
}

func (o *OutboundWebhookDef) audit(l webhookout.Line) {
	if o.Audit != nil {
		o.Audit(l)
	}
}

// outboundWebhookNotFound answers a store miss as the same opaque not-found
// whether the version is missing or another tenant's.
func outboundWebhookNotFound(op, field, id string, err error) tools.Result {
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return errResult(fmt.Sprintf("%s: %s %q not found", op, field, id))
	}
	return errResult(fmt.Sprintf("%s: %s", op, err))
}

func outboundWebhookDefRowMap(row store.OutboundWebhookDefRow) map[string]any {
	return map[string]any{
		"def_id":         row.DefID,
		"name":           row.Name,
		"level":          row.Scope,
		"user_id":        row.ScopeID,
		"version":        row.Version,
		"parent_def_id":  row.ParentDefID,
		"description":    row.Description,
		"content_sha256": row.ContentSHA256,
		"created_at":     row.CreatedAt.UTC().Format("2006-01-02T15:04:05.000000000Z"),
		"created_by":     row.CreatedBy,
		"retired":        row.Retired,
		"definition":     json.RawMessage(row.Definition),
	}
}

func outboundWebhookResult(v any) tools.Result {
	res, _ := okJSON(v)
	return res
}

// outboundWebhookAuthor names who wrote a version: the principal's subject,
// or the identity's user on a surface without one.
func outboundWebhookAuthor(ctx context.Context) string {
	if p, ok := auth.PrincipalFromContext(ctx); ok && p.Subject != "" {
		return p.Subject
	}
	return tools.RunIdentity(ctx).UserID
}

// signOutboundWebhookDef is a version's content_sha256: over the name and
// the canonical body. The tenant and the level are identity, not content, so
// the same definition under the same name hashes the same everywhere.
func signOutboundWebhookDef(name string, canonical json.RawMessage) string {
	h := sha256.New()
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write(canonical)
	return hex.EncodeToString(h.Sum(nil))
}

func mintOutboundWebhookDefID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "owd_" + hex.EncodeToString(b[:])
}
