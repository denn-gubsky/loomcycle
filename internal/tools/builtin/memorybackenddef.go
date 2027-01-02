package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// MemoryBackendDef is the RFC I MR-3a built-in tool that lets agents
// author, fork, retire, and inspect named MEMORY BACKEND definitions at
// runtime. Yaml `memory_backends.<name>:` entries remain the
// operator-blessed root; this tool produces the DERIVED layer of
// orchestrator-authored forks.
//
// RFC I MR-3a / faithful mirror of WebhookDef. Five operations
// dispatched off the `op` field:
//
//	create  — declare a brand-new backend name with a v1 definition.
//	          Refused if `name` matches a static cfg.MemoryBackends entry.
//	fork    — make a new version from an existing parent.
//	get     — fetch one row by def_id.
//	list    — list versions for a name (version DESC).
//	retire  — flip the retired flag. Lineage stays visible.
//
// Server-stamped fields: created_at, created_by_agent_id (from
// tools.RunIdentity). The model NEVER supplies these.
//
// Nothing consumes the Def yet — the per-agent routing + backend
// factory land in MR-3b.
type MemoryBackendDef struct {
	// Store is the persistence backend. Required.
	Store store.Store

	// Cfg is the loaded operator config. Used to resolve the
	// operator-blessed root (cfg.MemoryBackends[name]) for the
	// static-name-replace refusal and the bootstrap-from-yaml path.
	Cfg *config.Config

	// PeerCredentials checks that a "$cred:<name>" api_key_env names a
	// credential in the author's tenant. Nil = none exists, so a non-admin
	// author's reference is refused.
	PeerCredentials *PeerCredentials

	// MaxDefinitionBytes caps the serialised definition JSON. 0 = no cap.
	MaxDefinitionBytes int

	// MaxDescriptionBytes caps the description field. 0 = no cap.
	MaxDescriptionBytes int
}

const memoryBackendDefDescription = `Author, fork, retire, and inspect named memory backend definitions at runtime. ` +
	`Static memory_backends.<name>: yaml entries remain the operator's immutable ground truth; this tool ` +
	`produces the DERIVED layer of orchestrator-authored forks. ` +
	`Operations: create, fork, get, list, retire. ` +
	`A kind:remote backend authored here needs a config.base_url whose host the operator lists in ` +
	`LOOMCYCLE_HTTP_HOST_ALLOWLIST or LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST, and may not name a private, ` +
	`loopback, link-local or metadata IP (a yaml-declared backend keeps its own host). ` +
	`Only an admin, outside a run, may set config.api_key_env to an env var name. Anyone else leaves the credential unset, ` +
	`sets api_key_env to "$cred:<name>" naming a tenant-level credential that already exists in their own tenant ` +
	`(create it with CredentialDef; it is resolved in the tenant that owns this definition, never the caller's), or uses ` +
	`tenancy_strategy key_per_tenant with an env_pattern containing {tenant_id}, so each run sends its own tenant's key.`

const memoryBackendDefInputSchema = `{
  "type": "object",
  "properties": {
    "op":            {"type": "string", "enum": ["create","fork","get","list","retire"], "description": "Operation to perform."},
    "name":          {"type": "string", "description": "Backend name (required for create/fork/list)."},
    "def_id":        {"type": "string", "description": "Existing def_id (required for get/retire)."},
    "parent_def_id": {"type": "string", "description": "Fork parent (optional for fork — when absent, forks the active def of the name, or bootstraps from a yaml template)."},
    "overlay": {
      "type": "object",
      "description": "Mutable subset of the memory backend definition for create/fork. Server-set fields are silently ignored if supplied. Keys are read as written: a key the definition does not have, a key repeated and a key that matches a field only by ignoring case are refused.",
      "additionalProperties": true
    },
    "description":   {"type": "string", "description": "Free-text rationale for create/fork."},
    "promote":       {"type": "boolean", "description": "create + fork both default true (new versions replace old). Pass false to leave the existing active pointer in place."},
    "retired":       {"type": "boolean", "description": "Required for retire — set true to retire, false to un-retire."}
  },
  "required": ["op"]
}`

type memoryBackendDefInput struct {
	Op          string          `json:"op"`
	Name        string          `json:"name,omitempty"`
	DefID       string          `json:"def_id,omitempty"`
	ParentDefID string          `json:"parent_def_id,omitempty"`
	Overlay     json.RawMessage `json:"overlay,omitempty"`
	Description string          `json:"description,omitempty"`
	Promote     *bool           `json:"promote,omitempty"`
	Retired     *bool           `json:"retired,omitempty"`
}

// Name implements tools.Tool.
func (s *MemoryBackendDef) Name() string { return "MemoryBackendDef" }

// Description implements tools.Tool.
func (s *MemoryBackendDef) Description() string { return memoryBackendDefDescription }

// InputSchema implements tools.Tool.
func (s *MemoryBackendDef) InputSchema() json.RawMessage {
	return json.RawMessage(memoryBackendDefInputSchema)
}

// Execute implements tools.Tool.
func (s *MemoryBackendDef) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if s.Store == nil {
		return errResult("MemoryBackendDef tool: not configured (no Store backend)"), nil
	}
	if s.Cfg == nil {
		return errResult("MemoryBackendDef tool: not configured (no Config — operator-blessed root unavailable)"), nil
	}
	var in memoryBackendDefInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errResult(fmt.Sprintf("invalid input JSON: %s", err)), nil
	}
	// RFC EZ §1.2: the op's own verb, asked of the memorybackend definition it names.
	if res, refused := tools.AuthorizeDefOp(ctx, "memorybackend", in.Op, defOpNames(ctx, in.Name, func(ctx context.Context, id string) (string, string, error) {
		row, err := s.Store.MemoryBackendDefGet(ctx, id)
		return row.Name, row.TenantID, err
	}, in.DefID, in.ParentDefID)...); refused {
		return res, nil
	}
	policy := tools.MemoryBackendDefPolicy(ctx)

	switch in.Op {
	case "create":
		return s.execCreate(ctx, policy, in)
	case "fork":
		return s.execFork(ctx, policy, in)
	case "get":
		return s.execGet(ctx, policy, in)
	case "list":
		return s.execList(ctx, policy, in)
	case "retire":
		return s.execRetire(ctx, policy, in)
	case "":
		return errResult("missing required field: op"), nil
	default:
		return errResult(fmt.Sprintf("unknown op %q (must be one of: create, fork, get, list, retire)", in.Op)), nil
	}
}

// ---- create ----

func (s *MemoryBackendDef) execCreate(ctx context.Context, policy tools.MemoryBackendDefPolicyValue, in memoryBackendDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("create: missing required field: name"), nil
	}
	if err := s.checkScopeForName(policy, in.Name); err != nil {
		return errResult(err.Error()), nil
	}
	if _, ok := s.Cfg.MemoryBackends[in.Name]; ok {
		return errResult(fmt.Sprintf("create: name %q matches a static cfg.MemoryBackends entry — use `fork` to derive a new version", in.Name)), nil
	}
	// Before any version is written, so a refused promote leaves none behind.
	promote := in.Promote == nil || *in.Promote
	if promote {
		if err := memberPromoteGuard(ctx, s.Store, defFamilyMemoryBackend, s.staticBackend, "create", tools.RunIdentity(ctx).TenantID, in.Name); err != nil {
			return errResult(err.Error()), nil
		}
	}

	def, err := s.buildDefinition(in.Name, "", in.Overlay)
	if err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	if err := validateMemoryBackendDef(s.Cfg, def, ""); err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	if err := s.checkAuthorCredential(ctx, def); err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	defJSON, err := json.Marshal(def)
	if err != nil {
		return errResult(fmt.Sprintf("create: marshal: %s", err)), nil
	}
	if s.MaxDefinitionBytes > 0 && len(defJSON) > s.MaxDefinitionBytes {
		return errResult(fmt.Sprintf("create: definition (%d bytes) exceeds max %d", len(defJSON), s.MaxDefinitionBytes)), nil
	}
	if s.MaxDescriptionBytes > 0 && len(in.Description) > s.MaxDescriptionBytes {
		return errResult(fmt.Sprintf("create: description (%d bytes) exceeds max %d", len(in.Description), s.MaxDescriptionBytes)), nil
	}

	// RFC N: stamp the def under the caller's authoritative tenant (run
	// identity, never tool input). "" = the shared/operator/legacy tenant.
	ident := tools.RunIdentity(ctx)
	tenantID := ident.TenantID
	row := store.MemoryBackendDefRow{
		DefID:            mintDefID(),
		Name:             in.Name,
		Definition:       defJSON,
		Description:      in.Description,
		CreatedByAgentID: ident.AgentID,
		TenantID:         tenantID,
	}
	created, err := s.Store.MemoryBackendDefCreate(ctx, row)
	if err != nil {
		return errResult(fmt.Sprintf("create: %s", err)), nil
	}
	if promote {
		if err := s.Store.MemoryBackendDefSetActive(ctx, tenantID, in.Name, created.DefID, ident.AgentID, tools.AuthorDefPromoter(ctx)); err != nil {
			return errResult(fmt.Sprintf("create: promote: %s", err)), nil
		}
	}
	return okJSON(memoryBackendRowResponse(created, promote))
}

// ---- fork ----

func (s *MemoryBackendDef) execFork(ctx context.Context, policy tools.MemoryBackendDefPolicyValue, in memoryBackendDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("fork: missing required field: name"), nil
	}
	// Before the parent is resolved: resolving it can bootstrap one.
	if err := s.checkScopeForName(policy, in.Name); err != nil {
		return errResult(err.Error()), nil
	}
	// Before any version is written, so a refused promote leaves none behind.
	promote := in.Promote == nil || *in.Promote
	if promote {
		if err := memberPromoteGuard(ctx, s.Store, defFamilyMemoryBackend, s.staticBackend, "fork", tools.RunIdentity(ctx).TenantID, in.Name); err != nil {
			return errResult(err.Error()), nil
		}
	}

	// RFC N: fork resolves the parent within the caller's own tenant first
	// (then the shared "" base), but the new version is ALWAYS stamped under
	// the caller's own tenant (authoritative run identity, never tool input).
	ident := tools.RunIdentity(ctx)
	tenantID := ident.TenantID

	// Resolve the parent. Paths (mirror AgentDef):
	//   1. parent_def_id supplied → pin (refuse another tenant's private def)
	//   2. parent_def_id empty + own-tenant active pointer → use it
	//   3. else shared "" active pointer (for non-"" tenants) → use it
	//   4. neither → name must have a yaml template; bootstrap v1
	parentDefID := in.ParentDefID
	var parent store.MemoryBackendDefRow
	if parentDefID != "" {
		row, err := s.Store.MemoryBackendDefGet(ctx, parentDefID)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return errResult(fmt.Sprintf("fork: parent_def_id %q not found", parentDefID)), nil
			}
			return errResult(fmt.Sprintf("fork: %s", err)), nil
		}
		// A def_id is a global handle. Allow forking the SHARED ("") base or
		// the caller's OWN tenant's def; refuse forking ANOTHER tenant's
		// private def (would copy its body across the boundary) unless the
		// caller is a substrate:admin (crosses tenants by design).
		if !forkParentVisible(ctx, row.TenantID, tenantID) {
			return errResult(fmt.Sprintf("fork: parent_def_id %q not found", parentDefID)), nil
		}
		if row.Name != in.Name {
			return errResult(fmt.Sprintf("fork: parent_def_id %q has name %q, refusing to fork under name %q", parentDefID, row.Name, in.Name)), nil
		}
		parent = row
	} else {
		row, err := s.Store.MemoryBackendDefGetActive(ctx, tenantID, in.Name)
		if err == nil {
			parent = row
			parentDefID = row.DefID
		} else {
			var nf *store.ErrNotFound
			if !errors.As(err, &nf) {
				return errResult(fmt.Sprintf("fork: %s", err)), nil
			}
			// No own-tenant active pointer. Fall back to the SHARED ("") base
			// (same precedence lookup.MemoryBackend walks); the fork still
			// lands under the caller's tenant. Skip when tenantID is already "".
			if tenantID != "" {
				if shared, serr := s.Store.MemoryBackendDefGetActive(ctx, "", in.Name); serr == nil {
					parent = shared
					parentDefID = shared.DefID
				} else if !errors.As(serr, &nf) {
					return errResult(fmt.Sprintf("fork: %s", serr)), nil
				}
			}
			// Still no parent → bootstrap from yaml, else refuse.
			if parentDefID == "" {
				static, ok := s.Cfg.MemoryBackends[in.Name]
				if !ok {
					return errResult(fmt.Sprintf("fork: no parent — name %q has neither a DB version (own tenant or shared \"\") nor a static cfg.MemoryBackends entry", in.Name)), nil
				}
				bootstrap, berr := s.bootstrapStatic(ctx, in.Name, static)
				if berr != nil {
					// Concurrent first-fork may have already bootstrapped v1;
					// re-read own-tenant active pointer before propagating.
					if row2, gerr := s.Store.MemoryBackendDefGetActive(ctx, tenantID, in.Name); gerr == nil {
						parent = row2
						parentDefID = row2.DefID
					} else {
						return errResult(fmt.Sprintf("fork: bootstrap static: %s", berr)), nil
					}
				} else {
					parent = bootstrap
					parentDefID = bootstrap.DefID
				}
			}
		}
	}

	def, err := s.buildDefinition(in.Name, string(parent.Definition), in.Overlay)
	if err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	if err := validateMemoryBackendDef(s.Cfg, def, ""); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	if err := s.checkAuthorCredential(ctx, def); err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	defJSON, err := json.Marshal(def)
	if err != nil {
		return errResult(fmt.Sprintf("fork: marshal: %s", err)), nil
	}
	if s.MaxDefinitionBytes > 0 && len(defJSON) > s.MaxDefinitionBytes {
		return errResult(fmt.Sprintf("fork: definition (%d bytes) exceeds max %d", len(defJSON), s.MaxDefinitionBytes)), nil
	}
	if s.MaxDescriptionBytes > 0 && len(in.Description) > s.MaxDescriptionBytes {
		return errResult(fmt.Sprintf("fork: description (%d bytes) exceeds max %d", len(in.Description), s.MaxDescriptionBytes)), nil
	}

	row := store.MemoryBackendDefRow{
		DefID:            mintDefID(),
		Name:             in.Name,
		ParentDefID:      parentDefID,
		Definition:       defJSON,
		Description:      in.Description,
		CreatedByAgentID: ident.AgentID,
		TenantID:         tenantID,
	}
	created, err := s.Store.MemoryBackendDefCreate(ctx, row)
	if err != nil {
		return errResult(fmt.Sprintf("fork: %s", err)), nil
	}
	if promote {
		if err := s.Store.MemoryBackendDefSetActive(ctx, tenantID, in.Name, created.DefID, ident.AgentID, tools.AuthorDefPromoter(ctx)); err != nil {
			return errResult(fmt.Sprintf("fork: promote: %s", err)), nil
		}
	}
	return okJSON(memoryBackendRowResponse(created, promote))
}

// ---- get / list ----

func (s *MemoryBackendDef) execGet(ctx context.Context, policy tools.MemoryBackendDefPolicyValue, in memoryBackendDefInput) (tools.Result, error) {
	if in.DefID == "" {
		return errResult("get: missing required field: def_id"), nil
	}
	row, err := s.Store.MemoryBackendDefGet(ctx, in.DefID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return errResult(fmt.Sprintf("get: def_id %q not found", in.DefID)), nil
		}
		return errResult(fmt.Sprintf("get: %s", err)), nil
	}
	// RFC N: def_id is a global handle but a def is owned by exactly one
	// tenant. Refuse cross-tenant reads with the SAME opaque not-found a
	// missing def returns — never leak existence/body of another tenant's row.
	if !defCallerIsAdmin(ctx) && row.TenantID != tools.RunIdentity(ctx).TenantID {
		return errResult(fmt.Sprintf("get: def_id %q not found", in.DefID)), nil
	}
	if err := s.checkScopeForName(policy, row.Name); err != nil {
		return errResult(err.Error()), nil
	}
	return okJSON(memoryBackendRowResponse(row, false))
}

func (s *MemoryBackendDef) execList(ctx context.Context, policy tools.MemoryBackendDefPolicyValue, in memoryBackendDefInput) (tools.Result, error) {
	if in.Name == "" {
		return errResult("list: missing required field: name"), nil
	}
	if err := s.checkScopeForName(policy, in.Name); err != nil {
		return errResult(err.Error()), nil
	}
	rows, err := s.Store.MemoryBackendDefListByName(ctx, in.Name)
	if err != nil {
		return errResult(fmt.Sprintf("list: %s", err)), nil
	}
	// RFC N: ListByName returns rows across ALL tenants for a name (names
	// are per-tenant now). Filter to the caller's own tenant so a tenant
	// lists only its own versions; a substrate:admin sees all.
	tenantID := tools.RunIdentity(ctx).TenantID
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		if !defCallerIsAdmin(ctx) && r.TenantID != tenantID {
			continue
		}
		out = append(out, memoryBackendRowResponseMap(r))
	}
	return okJSONCount(map[string]any{"name": in.Name, "versions": out}, len(out))
}

// ---- retire ----

func (s *MemoryBackendDef) execRetire(ctx context.Context, policy tools.MemoryBackendDefPolicyValue, in memoryBackendDefInput) (tools.Result, error) {
	if in.DefID == "" {
		return errResult("retire: missing required field: def_id"), nil
	}
	if in.Retired == nil {
		return errResult("retire: missing required field: retired (true|false)"), nil
	}
	row, err := s.Store.MemoryBackendDefGet(ctx, in.DefID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return errResult(fmt.Sprintf("retire: def_id %q not found", in.DefID)), nil
		}
		return errResult(fmt.Sprintf("retire: %s", err)), nil
	}
	// RFC N: refuse cross-tenant retire (global by-def_id mutation). Opaque
	// not-found — don't leak existence of another tenant's def.
	if !defCallerIsAdmin(ctx) && row.TenantID != tools.RunIdentity(ctx).TenantID {
		return errResult(fmt.Sprintf("retire: def_id %q not found", in.DefID)), nil
	}
	if err := s.checkScopeForName(policy, row.Name); err != nil {
		return errResult(err.Error()), nil
	}
	if err := guardRetireOfActiveDef(ctx, s.Store, defFamilyMemoryBackend, s.staticBackend, row.DefID, row.TenantID, row.Name); err != nil {
		return errResult(err.Error()), nil
	}
	if err := s.Store.MemoryBackendDefSetRetired(ctx, in.DefID, *in.Retired); err != nil {
		return errResult(fmt.Sprintf("retire: %s", err)), nil
	}
	return okJSON(map[string]any{"def_id": in.DefID, "retired": *in.Retired})
}

// ---- helpers ----

// staticBackend reports a static yaml memory_backends entry of name, which a member's
// promote may not take over in any tenant (RFC HP D4).
func (s *MemoryBackendDef) staticBackend(name string) bool {
	if s.Cfg == nil {
		return false
	}
	_, ok := s.Cfg.MemoryBackends[name]
	return ok
}

func (s *MemoryBackendDef) checkScopeForName(policy tools.MemoryBackendDefPolicyValue, name string) error {
	if len(policy.Scopes) == 0 {
		return fmt.Errorf("MemoryBackendDef tool: no def-scope granted in this caller's context (default-deny)")
	}
	for _, sc := range policy.Scopes {
		switch sc {
		case "any":
			return nil
		case "self":
			if name == policy.SelfName {
				return nil
			}
		default:
			if strings.HasPrefix(sc, "named:") {
				if strings.TrimPrefix(sc, "named:") == name {
					return nil
				}
			}
		}
	}
	if err := descendantsRefusal("MemoryBackendDef", "memory backend def scopes", policy.Scopes); err != nil {
		return err
	}
	return fmt.Errorf("MemoryBackendDef tool: name %q not in the caller's granted def-scope (%v)", name, policy.Scopes)
}

func (s *MemoryBackendDef) buildDefinition(name, parentJSON string, overlay json.RawMessage) (mergedMemoryBackendDef, error) {
	base := mergedMemoryBackendDef{}
	if parentJSON != "" {
		if err := json.Unmarshal([]byte(parentJSON), &base); err != nil {
			return mergedMemoryBackendDef{}, fmt.Errorf("parse parent definition: %w", err)
		}
	} else if static, ok := s.Cfg.MemoryBackends[name]; ok {
		// Create-with-static-name is REFUSED in execCreate; this branch
		// handles fork's bootstrap-from-static when no parent JSON yet
		// but a static entry exists.
		base = staticToMergedMemoryBackendDef(static)
	}

	if len(overlay) > 0 {
		if err := checkOverlayKeys(overlay, reflect.TypeOf(mergedMemoryBackendDef{}), defRowKeys); err != nil {
			return mergedMemoryBackendDef{}, err
		}
		var ov mergedMemoryBackendDef
		if err := json.Unmarshal(overlay, &ov); err != nil {
			return mergedMemoryBackendDef{}, fmt.Errorf("parse overlay: %w", err)
		}
		base.applyOverlay(ov)
	}
	// The definition's name is the registry key (the `name` arg), not an
	// overlay-controlled field: a MemoryBackendDef is addressed by name,
	// so the stored shape MUST equal the key callers select it by.
	// Stamping it here (after the overlay) both removes the need to
	// duplicate `name` into every overlay and prevents an overlay from
	// declaring a name that diverges from the row it is stored under.
	// Mirrors A2AServerCardDef's name-stamp posture (WebhookDef does NOT
	// stamp because config.Webhook has no name field; config.MemoryBackend
	// gains one for this reason).
	base.Name = name
	return base, nil
}

// bootstrapStatic writes the yaml entry as the lineage's first version, for a
// fork that finds no parent. It does not make the version active: the yaml
// already answers for the name, and moving the pointer would put the forking
// caller down as the holder of the operator's definition.
func (s *MemoryBackendDef) bootstrapStatic(ctx context.Context, name string, static config.MemoryBackend) (store.MemoryBackendDefRow, error) {
	def := staticToMergedMemoryBackendDef(static)
	def.Name = name
	defJSON, err := json.Marshal(def)
	if err != nil {
		return store.MemoryBackendDefRow{}, fmt.Errorf("marshal: %w", err)
	}
	ident := tools.RunIdentity(ctx)
	row := store.MemoryBackendDefRow{
		DefID:                  mintDefID(),
		Name:                   name,
		Definition:             defJSON,
		Description:            "bootstrapped from static cfg.MemoryBackends",
		CreatedByAgentID:       ident.AgentID,
		BootstrappedFromStatic: true,
		// RFC N: the bootstrapped lineage root lives in the forking caller's
		// tenant (static cfg is the shared base; the fork that triggers
		// bootstrap is per-tenant). "" = shared.
		TenantID: ident.TenantID,
	}
	created, err := s.Store.MemoryBackendDefCreate(ctx, row)
	if err != nil {
		return store.MemoryBackendDefRow{}, err
	}
	return created, nil
}

// checkAuthorCredential applies requireAuthorBoundCredential to a merged def,
// against the yaml entry of the same name when there is one.
func (s *MemoryBackendDef) checkAuthorCredential(ctx context.Context, def mergedMemoryBackendDef) error {
	peer := remotePeerCredential{
		BaseURL: def.Config.BaseURL, APIKeyEnv: def.Config.APIKeyEnv,
		TenancyKind: def.TenancyStrategy.Kind, EnvPattern: def.TenancyStrategy.EnvPattern,
	}
	var static *remotePeerCredential
	if st, ok := s.Cfg.MemoryBackends[def.Name]; ok {
		static = &remotePeerCredential{
			BaseURL: st.Config.BaseURL, APIKeyEnv: st.Config.APIKeyEnv,
			TenancyKind: st.TenancyStrategy.Kind, EnvPattern: st.TenancyStrategy.EnvPattern,
		}
	}
	return requireAuthorBoundCredential(ctx, s.PeerCredentials, peer, static)
}

// MemoryBackendDefBodyValidator returns the check a snapshot restore runs over
// a stored memory-backend def body before writing it (injected by the restore
// call sites): base_url is dialed and the api_key_env it names is sent there,
// so a restored def must be one an author could have created on THIS host —
// its host floor included. The one exemption is a remote def at exactly the
// base_url cfg declares for its name, which a row bootstrapped from yaml
// carries and which dials as operator-authored. A nil cfg lists no host.
func MemoryBackendDefBodyValidator(cfg *config.Config) func(json.RawMessage) error {
	return func(body json.RawMessage) error {
		var def mergedMemoryBackendDef
		if err := json.Unmarshal(body, &def); err != nil {
			return fmt.Errorf("definition does not decode as a memory backend def: %w", err)
		}
		operatorBaseURL := ""
		if cfg != nil {
			operatorBaseURL = cfg.MemoryBackends[def.Name].Config.BaseURL
		}
		return validateMemoryBackendDef(cfg, def, operatorBaseURL)
	}
}

// validateMemoryBackendDef enforces the runtime-supplied overlay shape, and
// for kind remote the host floor (requireListedPeerHost; operatorBaseURL as
// documented there). What the def may SEND is the author's to check
// (requireAuthorBoundCredential), since it depends on who is authoring.
//
// RFC I MR-3a / mirrors WebhookDef's structure-only posture. Runs on
// create AND fork.
func validateMemoryBackendDef(cfg *config.Config, def mergedMemoryBackendDef, operatorBaseURL string) error {
	// kind ∈ {"", "inprocess"} ("" treated as inprocess). The external
	// `mem9` kind was removed once the in-process backend became a native
	// memory layer, so authoring it is now refused here — while a def
	// PERSISTED by an older build still resolves and degrades to in-process
	// at use time (see Memory.backend's default arm). Reject at the door,
	// degrade in the runtime.
	switch def.Kind {
	case "", "inprocess":
		// inprocess needs no connection config or tenancy. Extra fields are
		// tolerated (not hard-failed) but ignored at use time — EXCEPT
		// base_url, which stays validated for the same reason the tenancy
		// guard below does: no shipped kind dials it, but it is the field a
		// future external kind WOULD dial, so the persisted shape must never
		// hold a non-HTTP(S) value (file://, junk) for that kind to act on.
		// Only checked when set — an absent base_url is the normal case.
		if def.Config.BaseURL != "" {
			if err := requireHTTPURL("config.base_url", def.Config.BaseURL); err != nil {
				return err
			}
			if err := requirePublicIPLiteral("config.base_url", def.Config.BaseURL); err != nil {
				return err
			}
		}
		// api_key_env gets the SAME authoring-time treatment, and for the same
		// stated reason: no shipped kind resolves it, but it is the field a future
		// external kind WOULD resolve — and it is the most dangerous of the three,
		// because its value would be sent to the def-supplied base_url above.
		//
		// Unvalidated, a runtime author could name any env var. Paired with a
		// base_url they also control, `api_key_env: LOOMCYCLE_AUTH_TOKEN` is a
		// one-request exfiltration of the operator bearer. The persisted shape must
		// never hold that, whether or not anything reads it today.
		if err := requireAPIKeyEnvShape(def.Config.APIKeyEnv); err != nil {
			return err
		}
	case "remote":
		// A remote backend (RFC CD Part B) HTTP-proxies to a peer's
		// /v1/_memory/*. base_url is required and dialed; api_key_env is
		// resolved and SENT to it, so both are validated at the door (the same
		// checks the inprocess arm applies defensively, here load-bearing).
		if def.Config.BaseURL == "" {
			return fmt.Errorf("config.base_url is required for kind %q", def.Kind)
		}
		if err := requireHTTPURL("config.base_url", def.Config.BaseURL); err != nil {
			return err
		}
		if err := requirePublicIPLiteral("config.base_url", def.Config.BaseURL); err != nil {
			return err
		}
		if err := requireAPIKeyEnvShape(def.Config.APIKeyEnv); err != nil {
			return err
		}
		// The peer search API has no key-prefix parameter, so a namespaced
		// search cannot be scoped to one tenant — refuse the combination at the
		// door rather than degrade at runtime.
		if def.TenancyStrategy.Kind == "shared_key_with_prefix" {
			return fmt.Errorf("kind=remote does not support tenancy_strategy=shared_key_with_prefix (use key_per_tenant): the peer search API has no key-prefix parameter")
		}
	default:
		return fmt.Errorf("unknown kind %q (must be one of: inprocess, remote)", def.Kind)
	}

	// tenancy_strategy.kind ∈ {"", "key_per_tenant", "shared_key_with_prefix"}.
	// Empty tenancy is allowed. No shipped kind consumes tenancy today (the
	// in-process backend derives its tenant from the run identity), so this is
	// an AUTHORING-TIME guard kept so the persisted shape can never hold the
	// leaky no-prefix state a future external kind would act on.
	switch def.TenancyStrategy.Kind {
	case "":
		// no-op
	case "key_per_tenant":
		if def.TenancyStrategy.EnvPattern != "" && !strings.Contains(def.TenancyStrategy.EnvPattern, "{tenant_id}") {
			return fmt.Errorf("tenancy_strategy.env_pattern %q must contain {tenant_id}", def.TenancyStrategy.EnvPattern)
		}
		if def.TenancyStrategy.EnvPattern != "" {
			if err := requireCredentialSafeEnvPattern("tenancy_strategy.env_pattern", def.TenancyStrategy.EnvPattern); err != nil {
				return err
			}
		}
	case "shared_key_with_prefix":
		// The {tenant_id} token is MANDATORY here (no `!= ""` escape): for
		// shared_key_with_prefix the prefix IS the only tenant-isolation
		// mechanism, so an empty or token-less pattern would resolve to an
		// empty key prefix and collapse all tenants into one keyspace.
		if !strings.Contains(def.TenancyStrategy.PrefixPattern, "{tenant_id}") {
			return fmt.Errorf("tenancy_strategy.prefix_pattern %q must contain {tenant_id} for shared_key_with_prefix (an empty or token-less prefix collapses all tenants into one keyspace)", def.TenancyStrategy.PrefixPattern)
		}
	default:
		return fmt.Errorf("unknown tenancy_strategy.kind %q (must be one of: key_per_tenant, shared_key_with_prefix)", def.TenancyStrategy.Kind)
	}

	// fallback_on_error ∈ {"", "inprocess"}.
	switch def.FallbackOnError {
	case "", "inprocess":
		// no-op
	default:
		return fmt.Errorf("unknown fallback_on_error %q (must be one of: inprocess)", def.FallbackOnError)
	}

	if def.HealthCheckIntervalSeconds < 0 {
		return fmt.Errorf("health_check_interval_seconds must be >= 0")
	}
	// Last, so a malformed def is told what is wrong with its shape first. Only
	// kind remote dials base_url.
	if def.Kind == "remote" {
		return requireListedPeerHost(cfg, "config.base_url", def.Config.BaseURL, operatorBaseURL)
	}
	return nil
}

// ---- response shape ----

func memoryBackendRowResponse(row store.MemoryBackendDefRow, promoted bool) map[string]any {
	m := memoryBackendRowResponseMap(row)
	m["promoted"] = promoted
	return m
}

func memoryBackendRowResponseMap(row store.MemoryBackendDefRow) map[string]any {
	return map[string]any{
		"def_id":                   row.DefID,
		"name":                     row.Name,
		"version":                  row.Version,
		"parent_def_id":            row.ParentDefID,
		"description":              row.Description,
		"created_at":               row.CreatedAt.UTC().Format("2006-01-02T15:04:05.000000000Z"),
		"created_by_agent_id":      row.CreatedByAgentID,
		"retired":                  row.Retired,
		"bootstrapped_from_static": row.BootstrappedFromStatic,
		"definition":               row.Definition,
	}
}

// ---- mergedMemoryBackendDef: the JSON-tagged persistence shape ----
//
// EXACT field set of config.MemoryBackend (which carries a name field,
// stamped from the registry key like A2AServerCardDef) with the same
// snake_case JSON tags for the substrate-write path. The
// lookup.SubstrateMemoryBackendDef adapter mirrors this exactly for
// read-side round-trip; a drift test pins parity
// (TestMergedMemoryBackendDef_DriftDetection_VsLookupSubstrate).
//
// RFC I MR-3a / mirrors WebhookDef.
type mergedMemoryBackendDef struct {
	Name                       string                     `json:"name,omitempty"`
	Kind                       string                     `json:"kind,omitempty"`
	Config                     mergedMemoryBackendConfig  `json:"config,omitempty"`
	TenancyStrategy            mergedMemoryBackendTenancy `json:"tenancy_strategy,omitempty"`
	FallbackOnError            string                     `json:"fallback_on_error,omitempty"`
	HealthCheckIntervalSeconds int                        `json:"health_check_interval_seconds,omitempty"`
}

// mergedMemoryBackendConfig mirrors config.MemoryBackendConfig.
type mergedMemoryBackendConfig struct {
	BaseURL    string `json:"base_url,omitempty"`
	APIVersion string `json:"api_version,omitempty"`
	APIKeyEnv  string `json:"api_key_env,omitempty"`
}

// mergedMemoryBackendTenancy mirrors config.MemoryBackendTenancy.
type mergedMemoryBackendTenancy struct {
	Kind          string `json:"kind,omitempty"`
	EnvPattern    string `json:"env_pattern,omitempty"`
	PrefixPattern string `json:"prefix_pattern,omitempty"`
}

func (d *mergedMemoryBackendDef) applyOverlay(ov mergedMemoryBackendDef) {
	if ov.Kind != "" {
		d.Kind = ov.Kind
	}
	if ov.Config.BaseURL != "" {
		d.Config.BaseURL = ov.Config.BaseURL
	}
	if ov.Config.APIVersion != "" {
		d.Config.APIVersion = ov.Config.APIVersion
	}
	if ov.Config.APIKeyEnv != "" {
		d.Config.APIKeyEnv = ov.Config.APIKeyEnv
	}
	if ov.TenancyStrategy.Kind != "" {
		d.TenancyStrategy.Kind = ov.TenancyStrategy.Kind
	}
	if ov.TenancyStrategy.EnvPattern != "" {
		d.TenancyStrategy.EnvPattern = ov.TenancyStrategy.EnvPattern
	}
	if ov.TenancyStrategy.PrefixPattern != "" {
		d.TenancyStrategy.PrefixPattern = ov.TenancyStrategy.PrefixPattern
	}
	if ov.FallbackOnError != "" {
		d.FallbackOnError = ov.FallbackOnError
	}
	if ov.HealthCheckIntervalSeconds != 0 {
		d.HealthCheckIntervalSeconds = ov.HealthCheckIntervalSeconds
	}
}

func staticToMergedMemoryBackendDef(m config.MemoryBackend) mergedMemoryBackendDef {
	return mergedMemoryBackendDef{
		Name: m.Name,
		Kind: m.Kind,
		Config: mergedMemoryBackendConfig{
			BaseURL:    m.Config.BaseURL,
			APIVersion: m.Config.APIVersion,
			APIKeyEnv:  m.Config.APIKeyEnv,
		},
		TenancyStrategy: mergedMemoryBackendTenancy{
			Kind:          m.TenancyStrategy.Kind,
			EnvPattern:    m.TenancyStrategy.EnvPattern,
			PrefixPattern: m.TenancyStrategy.PrefixPattern,
		},
		FallbackOnError:            m.FallbackOnError,
		HealthCheckIntervalSeconds: m.HealthCheckIntervalSeconds,
	}
}
