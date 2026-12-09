package builtin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// DesignSystemDefMaxDescriptionBytes caps a version's free-text rationale.
const DesignSystemDefMaxDescriptionBytes = 8 << 10

// DesignSystemDef is the tool that authors a tenant's own FluidUI design
// systems (RFC HM Amendment 4 §A4.9): a brand defined once for every agent of
// the tenant. A stored design is a whole design object, the shape of a
// built-in, held to the same checks (types, ranges, colours, contrast). It is
// versioned like a skill definition, with the same six operations:
//
//	create  — a new version of a name, promoted by default.
//	fork    — a new version from a parent (the active one by default), not
//	          promoted by default.
//	get     — one version by def_id, with its design; by name, a built-in
//	          whole or the name's active version.
//	list    — a name's versions, or with no name the tenant's names.
//	retire  — retire or un-retire one version; retiring the active one leaves
//	          the name with no active version.
//	promote — make a version the one surfaces resolve.
//
// and check, which validates a design and returns it resolved without
// storing anything, for an editor's live preview.
//
// Every operation is confined to the run's own tenant, read from the run
// identity, never from the input: no op reads or changes another tenant's
// design, and a def_id of another tenant reads as not found. Using a stored
// design on a surface (Surface design.system) and reading one need no grant;
// writing one needs design_def_scopes naming it (or "any"), unless the call
// is the operator's own off-run call. A built-in system's name cannot be
// taken, so a system name always resolves the same way.
type DesignSystemDef struct {
	Store store.DesignSystemDefStore
}

const designSystemDefDescription = `Store your tenant's own FluidUI design systems: a brand defined once that every agent of the tenant can name as a surface's design.system, as it names a built-in (loom, paper, slate, bloom, mono, clear). ` +
	`A design is a WHOLE design object, the shape Surface op=designs returns for a built-in (type, space, shape, motion, density, components, themes, default_theme), checked as a built-in with overrides is: typed tokens in range, colours parsed, every theme over the readable-contrast floor. ` +
	`Versioned like a skill: create (promoted by default), fork (a new version, not promoted by default), get, list, retire, promote; check validates a design and returns it resolved without storing it. ` +
	`Writing needs design_def_scopes naming the design (or any); reading and using one need none. A built-in's name cannot be taken. ` +
	`A surface stores the design it resolved when it was set, so a new version reaches surfaces opened (or given op=design) after it, not ones already showing. ` +
	`Do NOT use it to change one surface's look: that is Surface op=design with overrides.`

const designSystemDefInputSchema = `{
  "type": "object",
  "properties": {
    "op":            {"type": "string", "enum": ["create","fork","get","list","retire","promote","check"], "description": "Operation to perform."},
    "name":          {"type": "string", "description": "The design's name (create, fork; list for one name's versions; check, optional): a lower-case letter, then letters, digits and -, at most 32, and not a built-in's."},
    "def_id":        {"type": "string", "description": "A version (get, retire, promote). get takes name instead to read a built-in whole, or the name's active version."},
    "parent_def_id": {"type": "string", "description": "fork: the version to fork (default: the name's active version)."},
    "design":        {"type": "object", "description": "create, check (required) and fork (optional; default the parent's): the whole design object — type, space, shape, motion, density, components, themes, default_theme, and optionally label and description. Read a built-in whole with Surface op=designs name=<built-in> as a starting point."},
    "description":   {"type": "string", "description": "create, fork: why this version (distinct from the design's own description)."},
    "promote":       {"type": "boolean", "description": "create defaults true, fork defaults false."},
    "retired":       {"type": "boolean", "description": "retire: true to retire, false to un-retire."}
  },
  "required": ["op"]
}`

type designSystemDefInput struct {
	Op          string          `json:"op"`
	Name        string          `json:"name,omitempty"`
	DefID       string          `json:"def_id,omitempty"`
	ParentDefID string          `json:"parent_def_id,omitempty"`
	Design      json.RawMessage `json:"design,omitempty"`
	Description string          `json:"description,omitempty"`
	Promote     *bool           `json:"promote,omitempty"`
	Retired     *bool           `json:"retired,omitempty"`
}

func (d *DesignSystemDef) Name() string        { return "DesignSystemDef" }
func (d *DesignSystemDef) Description() string { return designSystemDefDescription }
func (d *DesignSystemDef) InputSchema() json.RawMessage {
	return json.RawMessage(designSystemDefInputSchema)
}

// Execute implements tools.Tool.
func (d *DesignSystemDef) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	var in designSystemDefInput
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return errResult(fmt.Sprintf("invalid input JSON: %s", err)), nil
	}
	if in.Op == "check" {
		return d.execCheck(in), nil
	}
	if d.Store == nil {
		return errResult("DesignSystemDef tool: not configured (no Store backend)"), nil
	}
	tenant := tools.RunIdentity(ctx).TenantID
	// RFC EZ §1.2: the op's own verb, asked of the design it names.
	if res, refused := tools.AuthorizeDefOp(ctx, "design", in.Op, defOpNames(ctx, in.Name, func(ctx context.Context, id string) (string, string, error) {
		row, err := d.Store.DesignSystemDefGet(ctx, tenant, id)
		return row.Name, row.TenantID, err
	}, in.DefID, in.ParentDefID)...); refused {
		return res, nil
	}
	switch in.Op {
	case "create":
		return d.execCreate(ctx, tenant, in), nil
	case "fork":
		return d.execFork(ctx, tenant, in), nil
	case "get":
		return d.execGet(ctx, tenant, in), nil
	case "list":
		return d.execList(ctx, tenant, in), nil
	case "retire":
		return d.execRetire(ctx, tenant, in), nil
	case "promote":
		return d.execPromote(ctx, tenant, in), nil
	case "":
		return errResult("missing required field: op"), nil
	}
	return errResult(fmt.Sprintf("unknown op %q (must be one of: create, fork, get, list, retire, promote, check)", in.Op)), nil
}

// mayWrite is the write gate: the operator's own off-run call, or a run
// whose design_def_scopes names the design.
func mayWrite(ctx context.Context, op, name string) error {
	if tools.IsOperatorPlane(ctx) || tools.PolicyOf(ctx).DesignDef.Allows(name) {
		return nil
	}
	return fmt.Errorf("%s: design %q is not in this agent's design_def_scopes (%v); an operator grants it with design_def_scopes: [named:%s] or [any]",
		op, name, tools.PolicyOf(ctx).DesignDef.Scopes, name)
}

// checkDesign validates a design body for name and returns it as stored.
func checkDesign(op, name string, body json.RawMessage) (json.RawMessage, error) {
	if len(body) == 0 || string(body) == "null" {
		return nil, fmt.Errorf("%s: design is required: the whole design object (read a built-in with Surface op=designs name=<built-in> to start from)", op)
	}
	canonical, _, err := fluid.CheckStoredDesign(name, body)
	if err != nil {
		return nil, fmt.Errorf("%s: %s: %s", op, designCode(err), strings.TrimPrefix(err.Error(), fluid.ErrInvalid.Error()+": "))
	}
	return canonical, nil
}

func designCode(err error) string {
	if c := fluid.DesignErrorCode(err); c != "" {
		return c
	}
	return fluid.DesignCodeInvalid
}

func (d *DesignSystemDef) execCheck(in designSystemDefInput) tools.Result {
	name := in.Name
	if name != "" {
		if err := fluid.ValidateStoredDesignName(name); err != nil {
			return errResult("check: " + strings.TrimPrefix(err.Error(), fluid.ErrInvalid.Error()+": "))
		}
	} else {
		name = "preview"
	}
	canonical, err := checkDesign("check", name, in.Design)
	if err != nil {
		return errResult(err.Error())
	}
	st, err := fluid.ResolveStoredDesign(fluid.DesignSelection{System: name}, canonical)
	if err != nil {
		return errResult(fmt.Sprintf("check: %s: %s", designCode(err), strings.TrimPrefix(err.Error(), fluid.ErrInvalid.Error()+": ")))
	}
	return okJSONResult(map[string]any{"ok": true, "resolved": st.Resolved, "content_sha256": signDesignSystemDef(name, canonical)})
}

func (d *DesignSystemDef) newRow(ctx context.Context, op, tenant, name, parent string, body json.RawMessage, description string) (store.DesignSystemDefRow, error) {
	if len(description) > DesignSystemDefMaxDescriptionBytes {
		return store.DesignSystemDefRow{}, fmt.Errorf("%s: description (%d bytes) exceeds %d bytes", op, len(description), DesignSystemDefMaxDescriptionBytes)
	}
	canonical, err := checkDesign(op, name, body)
	if err != nil {
		return store.DesignSystemDefRow{}, err
	}
	ident := tools.RunIdentity(ctx)
	return store.DesignSystemDefRow{
		DefID:            mintDesignSystemDefID(),
		TenantID:         tenant,
		Name:             name,
		ParentDefID:      parent,
		Definition:       canonical,
		Description:      description,
		ContentSHA256:    signDesignSystemDef(name, canonical),
		CreatedByAgentID: ident.AgentID,
		CreatedByRunID:   tools.RunID(ctx),
	}, nil
}

// save writes row and, when promote, makes it active.
func (d *DesignSystemDef) save(ctx context.Context, op, tenant string, row store.DesignSystemDefRow, promote bool) tools.Result {
	created, err := d.Store.DesignSystemDefCreate(ctx, row)
	if err != nil {
		return errResult(fmt.Sprintf("%s: %s", op, err))
	}
	if promote {
		if err := d.Store.DesignSystemDefSetActive(ctx, tenant, created.Name, created.DefID, tools.RunIdentity(ctx).AgentID); err != nil {
			return errResult(fmt.Sprintf("%s: promote: %s", op, err))
		}
	}
	out := designSystemDefRowMap(created)
	out["promoted"] = promote
	return okJSONResult(out)
}

func (d *DesignSystemDef) execCreate(ctx context.Context, tenant string, in designSystemDefInput) tools.Result {
	if in.Name == "" {
		return errResult("create: missing required field: name")
	}
	if err := fluid.ValidateStoredDesignName(in.Name); err != nil {
		return errResult("create: " + strings.TrimPrefix(err.Error(), fluid.ErrInvalid.Error()+": "))
	}
	if err := mayWrite(ctx, "create", in.Name); err != nil {
		return errResult(err.Error())
	}
	row, err := d.newRow(ctx, "create", tenant, in.Name, "", in.Design, in.Description)
	if err != nil {
		return errResult(err.Error())
	}
	return d.save(ctx, "create", tenant, row, in.Promote == nil || *in.Promote)
}

func (d *DesignSystemDef) execFork(ctx context.Context, tenant string, in designSystemDefInput) tools.Result {
	if in.Name == "" {
		return errResult("fork: missing required field: name")
	}
	if err := fluid.ValidateStoredDesignName(in.Name); err != nil {
		return errResult("fork: " + strings.TrimPrefix(err.Error(), fluid.ErrInvalid.Error()+": "))
	}
	if err := mayWrite(ctx, "fork", in.Name); err != nil {
		return errResult(err.Error())
	}
	var parent store.DesignSystemDefRow
	var err error
	if in.ParentDefID != "" {
		parent, err = d.Store.DesignSystemDefGet(ctx, tenant, in.ParentDefID)
		if err != nil {
			return notFoundOr("fork", "parent_def_id", in.ParentDefID, err)
		}
		if parent.Name != in.Name {
			return errResult(fmt.Sprintf("fork: parent_def_id %q is design %q, not %q", in.ParentDefID, parent.Name, in.Name))
		}
	} else {
		parent, err = d.Store.DesignSystemDefGetActive(ctx, tenant, in.Name)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return errResult(fmt.Sprintf("fork: design %q has no active version to fork: pass parent_def_id, or create it", in.Name))
			}
			return errResult(fmt.Sprintf("fork: %s", err))
		}
	}
	body := in.Design
	if len(body) == 0 {
		body = parent.Definition
	}
	row, err := d.newRow(ctx, "fork", tenant, in.Name, parent.DefID, body, in.Description)
	if err != nil {
		return errResult(err.Error())
	}
	return d.save(ctx, "fork", tenant, row, in.Promote != nil && *in.Promote)
}

func (d *DesignSystemDef) execGet(ctx context.Context, tenant string, in designSystemDefInput) tools.Result {
	if in.DefID == "" && in.Name != "" {
		// By name: a built-in whole (an editor's starting point), else the
		// tenant's active version.
		if raw, ok := fluid.BuiltinDesign(in.Name); ok {
			return okJSONResult(map[string]any{"name": in.Name, "builtin": true, "definition": json.RawMessage(raw)})
		}
		row, err := d.Store.DesignSystemDefGetActive(ctx, tenant, in.Name)
		if err != nil {
			return notFoundOr("get", "design", in.Name, err)
		}
		out := designSystemDefRowMap(row)
		out["active"] = true
		return okJSONResult(out)
	}
	if in.DefID == "" {
		return errResult("get: missing required field: def_id (or name)")
	}
	row, err := d.Store.DesignSystemDefGet(ctx, tenant, in.DefID)
	if err != nil {
		return notFoundOr("get", "def_id", in.DefID, err)
	}
	return okJSONResult(designSystemDefRowMap(row))
}

func (d *DesignSystemDef) execList(ctx context.Context, tenant string, in designSystemDefInput) tools.Result {
	if in.Name == "" {
		names, err := d.Store.DesignSystemDefListNames(ctx, tenant)
		if err != nil {
			return errResult(fmt.Sprintf("list: %s", err))
		}
		if names == nil {
			names = []store.DesignSystemDefNameSummary{}
		}
		res, _ := okJSONCount(map[string]any{"names": names}, len(names))
		return res
	}
	rows, err := d.Store.DesignSystemDefListByName(ctx, tenant, in.Name)
	if err != nil {
		return errResult(fmt.Sprintf("list: %s", err))
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		m := designSystemDefRowMap(r)
		delete(m, "definition") // get reads one whole; a listing stays small
		out = append(out, m)
	}
	res, _ := okJSONCount(map[string]any{"name": in.Name, "versions": out}, len(out))
	return res
}

func (d *DesignSystemDef) execRetire(ctx context.Context, tenant string, in designSystemDefInput) tools.Result {
	if in.DefID == "" {
		return errResult("retire: missing required field: def_id")
	}
	if in.Retired == nil {
		return errResult("retire: missing required field: retired (true|false)")
	}
	row, err := d.Store.DesignSystemDefGet(ctx, tenant, in.DefID)
	if err != nil {
		return notFoundOr("retire", "def_id", in.DefID, err)
	}
	if err := mayWrite(ctx, "retire", row.Name); err != nil {
		return errResult(err.Error())
	}
	if err := d.Store.DesignSystemDefSetRetired(ctx, tenant, in.DefID, *in.Retired); err != nil {
		return notFoundOr("retire", "def_id", in.DefID, err)
	}
	return okJSONResult(map[string]any{"def_id": in.DefID, "name": row.Name, "retired": *in.Retired})
}

func (d *DesignSystemDef) execPromote(ctx context.Context, tenant string, in designSystemDefInput) tools.Result {
	if in.DefID == "" {
		return errResult("promote: missing required field: def_id")
	}
	row, err := d.Store.DesignSystemDefGet(ctx, tenant, in.DefID)
	if err != nil {
		return notFoundOr("promote", "def_id", in.DefID, err)
	}
	if err := mayWrite(ctx, "promote", row.Name); err != nil {
		return errResult(err.Error())
	}
	if err := d.Store.DesignSystemDefSetActive(ctx, tenant, row.Name, row.DefID, tools.RunIdentity(ctx).AgentID); err != nil {
		return errResult(fmt.Sprintf("promote: %s", err))
	}
	return okJSONResult(map[string]any{"def_id": row.DefID, "name": row.Name, "promoted": true})
}

// notFoundOr answers a store miss as the same opaque not-found whether the
// version is missing or another tenant's.
func notFoundOr(op, field, id string, err error) tools.Result {
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return errResult(fmt.Sprintf("%s: %s %q not found", op, field, id))
	}
	return errResult(fmt.Sprintf("%s: %s", op, err))
}

func designSystemDefRowMap(row store.DesignSystemDefRow) map[string]any {
	return map[string]any{
		"def_id":              row.DefID,
		"name":                row.Name,
		"version":             row.Version,
		"parent_def_id":       row.ParentDefID,
		"description":         row.Description,
		"content_sha256":      row.ContentSHA256,
		"created_at":          row.CreatedAt.UTC().Format("2006-01-02T15:04:05.000000000Z"),
		"created_by_agent_id": row.CreatedByAgentID,
		"retired":             row.Retired,
		"definition":          json.RawMessage(row.Definition),
	}
}

func okJSONResult(v any) tools.Result {
	res, _ := okJSON(v)
	return res
}

// signDesignSystemDef is a version's content_sha256: over the name and the
// compacted body, so the same design under the same name hashes the same in
// every tenant and on every host.
func signDesignSystemDef(name string, canonical json.RawMessage) string {
	h := sha256.New()
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write(canonical)
	return hex.EncodeToString(h.Sum(nil))
}

func mintDesignSystemDefID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "dsd_" + hex.EncodeToString(b[:])
}
