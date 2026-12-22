// Package appgrant holds what a workspace program may call as its run (RFC
// IO): the tables of allowed, named, model, forbidden and unsupported tools
// and ops, the argument rules that turn one call into the grant name it
// needs, and the SQL statement classifier behind the define name.
//
// It is pure: no store, no config, no ctx. The app call path asks Check
// before a call reaches the run's dispatcher; config asks ValidateName when
// a grant is loaded or authored. Neither the tables nor the rules are read
// from a grant: §6's refusals hold whatever any grant says.
package appgrant

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// The named refusals (RFC IO §5, §6). A refusal's code is part of the
// program-facing contract: a client library maps it to a typed error.
const (
	// RefuseToolNotGranted: the grant names a tool the agent does not hold
	// (at load).
	RefuseToolNotGranted = "app_tool_not_granted"
	// RefuseToolUnsupported: the tool, or this op of it, is not offered to
	// programs in v1.
	RefuseToolUnsupported = "app_tool_unsupported"
	// RefuseOpForbidden: §6, refused whatever a grant says.
	RefuseOpForbidden = "app_op_forbidden"
	// RefuseOpUnknown: the tool has no such op or grant name.
	RefuseOpUnknown = "app_op_unknown"
	// RefuseOpWildcard: a grant name that is a pattern (at load).
	RefuseOpWildcard = "app_op_wildcard"
	// RefuseOpNotGranted: an op the tables allow that the grant does not
	// name.
	RefuseOpNotGranted = "app_op_not_granted"
	// RefuseScopeNotGranted: a scope the grant does not name, or (at load)
	// one outside the agent's memory_scopes and sql_scopes.
	RefuseScopeNotGranted = "app_scope_not_granted"
	// RefuseBudgetRequired: a model call with no model_budget.
	RefuseBudgetRequired = "app_budget_required"
	// RefuseBudgetAboveCeiling: a model_budget over the operator's
	// workspace.app.max_model_tokens_per_binding (at load).
	RefuseBudgetAboveCeiling = "app_budget_above_ceiling"
	// RefuseSQLUnclassifiable: a sql_exec statement the classifier cannot
	// place, more than one statement among them.
	RefuseSQLUnclassifiable = "app_sql_unclassifiable"
	// RefuseWorkspaceNotBound: a workspace: reference to a workspace other
	// than the one the program's binding is of (a sibling, a shared one).
	RefuseWorkspaceNotBound = "app_workspace_not_bound"
	// RefuseInputInvalid: the input is not a JSON object, or lacks its op.
	RefuseInputInvalid = "app_input_invalid"
)

// The scopes a grant may name (RFC IO §5): those Document, Path and Memory
// share. global and run are left out of v1.
var scopeNames = []string{"agent", "user", "tenant"}

// ValidScope reports whether s is a scope a grant may name.
func ValidScope(s string) bool { return slices.Contains(scopeNames, s) }

// Error is a named refusal.
type Error struct {
	Code   string
	Detail string
}

func (e *Error) Error() string { return e.Detail + " (" + e.Code + ")" }

func refuse(code, format string, a ...any) *Error {
	return &Error{Code: code, Detail: fmt.Sprintf(format, a...)}
}

// Name is what a grant name does, for a grant check.
type Name struct {
	// Model: the name calls a model, so a grant naming it needs a budget.
	Model bool
	// Removes: the name removes or overwrites.
	Removes bool
}

// ValidateName says whether a grant may name name for tool, and what it
// does. Exact names only: a pattern is refused, and so is a name the tables
// do not hold, a forbidden one and an unsupported one.
func ValidateName(tool, name string) (Name, *Error) {
	if strings.ContainsAny(name, "*?") || strings.ContainsAny(tool, "*?") {
		return Name{}, refuse(RefuseOpWildcard, "%s: %q is a pattern; name each op exactly", tool, name)
	}
	if toolsForbidden[tool] {
		return Name{}, refuse(RefuseOpForbidden, "%s is refused to a program whatever the grant says", tool)
	}
	t, ok := opTables[tool]
	if !ok {
		return Name{}, refuse(RefuseToolUnsupported, "%s is not offered to programs", tool)
	}
	base, _, _ := strings.Cut(name, ":")
	switch {
	case t.forbidden[name] || t.forbidden[base]:
		return Name{}, refuse(RefuseOpForbidden, "%s %q is refused to a program whatever the grant says", tool, name)
	case t.unsupported[name] || t.unsupported[base]:
		return Name{}, refuse(RefuseToolUnsupported, "%s %q is not offered to programs", tool, name)
	}
	k, ok := t.names[name]
	if !ok {
		return Name{}, refuse(RefuseOpUnknown, "%s has no op or grant name %q", tool, name)
	}
	return Name{Model: k&kindModel != 0, Removes: k&kindRemoves != 0}, nil
}

// Grant is the part of an app grant a call is checked against.
type Grant struct {
	// Tools maps each tool to the grant names it holds.
	Tools map[string][]string
	// Scopes are the scopes a call may name.
	Scopes []string
	// ModelBudget says the grant has a model budget left to spend. The
	// budget itself is counted by the binding (PR8); without one no model
	// call passes.
	ModelBudget bool
	// Workspace and WorkspaceID are the workspace the binding is of: its name
	// as the run names it, and its id. A workspace: reference may name only
	// it; empty refuses every workspace: reference.
	Workspace, WorkspaceID string
}

// Decision is Check's answer for one call.
type Decision struct {
	// Names are the grant names the call needs, every one of them: the
	// plain op (or call), or else each qualified name an argument implies
	// (extract:ocr and extract:overwrite together, say). Each argument is
	// judged on its own, so no name can carry another argument past the
	// grant. Set when the call reached the grant check.
	Names []string
	// Name is Names joined with ",", for messages and logs.
	Name string
	// Model and Removes are what any of Names does.
	Model, Removes bool
	// ForceOCRNever: the call is a plain File extract, which must run with
	// ocr never whatever the agent's own setting is (A1 §2). The caller
	// rewrites the input.
	ForceOCRNever bool
	// CheckOntologyEntry: a Document op that can change or remove a chunk
	// or document (DocumentOpChangesContent), which is refused when what it
	// touches is in the tenant ontology's documents (A1 §5). That needs the
	// store, so the caller checks it.
	CheckOntologyEntry bool
	// ForceNoSTT: a File extract by a grant without File transcribe and a
	// model budget. Extract transcribes a recording whatever ocr says, and
	// Check cannot see the file's type, so the caller must refuse the
	// extract when the file is audio or video (A1 §2).
	ForceNoSTT bool
	// CheckRecordedScope: a File commit, which writes to the scope its
	// checkout recorded, not to any scope in its input. The caller must
	// check that recorded scope against the grant, and run the nested
	// Document checks, before it lets the commit through.
	CheckRecordedScope bool
	// ClaimDocumentPath: a call that makes a document without naming its
	// path (Document create_document, import_md, import_canvas; File import
	// without doc_path), which files it under /documents/<title>. That name
	// may be held by another document; the caller must create it in claim
	// mode (the tool's claimPath), so a taken name is reported, never
	// re-pointed. An explicit path needs op:path instead.
	ClaimDocumentPath bool
	// Refusal is nil when the call may go on.
	Refusal *Error
}

// Check decides whether a program may make one call: the fixed refusals
// first, then the argument rules that pick the grant name the call needs,
// then the grant's names, budget and scopes. It does not consult the run's
// own policy, which the dispatcher still applies after it.
//
// The input is read with encoding/json into structs tagged as the tools'
// own inputs are, so a key's case, a repeated key and an absent key read the
// same here as in the tool: a check that read keys differently from the
// tool could be talked past.
func Check(g Grant, tool string, input []byte) Decision {
	if toolsForbidden[tool] {
		return Decision{Refusal: refuse(RefuseOpForbidden, "%s is refused to a program whatever the grant says", tool)}
	}
	t, ok := opTables[tool]
	if !ok {
		return Decision{Refusal: refuse(RefuseToolUnsupported, "%s is not offered to programs", tool)}
	}
	trimmed := bytes.TrimSpace(input)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	if trimmed[0] != '{' {
		return Decision{Refusal: refuse(RefuseInputInvalid, "%s: the input must be a JSON object", tool)}
	}
	var head struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(trimmed, &head); err != nil {
		return Decision{Refusal: refuse(RefuseInputInvalid, "%s: %v", tool, err)}
	}
	var d Decision
	plain := head.Op
	if t.opless {
		plain = "call"
		if tool == LlmToolName {
			plain = "chat"
		}
	} else {
		switch {
		case head.Op == "":
			return Decision{Refusal: refuse(RefuseInputInvalid, "%s: op is required", tool)}
		case t.forbidden[head.Op]:
			return Decision{Refusal: refuse(RefuseOpForbidden, "%s op %q is refused to a program whatever the grant says", tool, head.Op)}
		case t.unsupported[head.Op]:
			return Decision{Refusal: refuse(RefuseToolUnsupported, "%s op %q is not offered to programs", tool, head.Op)}
		}
		if _, known := t.names[head.Op]; !known {
			return Decision{Refusal: refuse(RefuseOpUnknown, "%s has no op %q", tool, head.Op)}
		}
	}
	scopes, refusal := argumentRules(g, tool, head.Op, trimmed, &d)
	if len(d.Names) == 0 {
		d.Names = []string{plain}
	}
	d.Name = strings.Join(d.Names, ",")
	if refusal != nil {
		d.Refusal = refusal
		return d
	}
	for _, n := range d.Names {
		k := t.names[n]
		d.Model, d.Removes = d.Model || k&kindModel != 0, d.Removes || k&kindRemoves != 0
	}
	for _, n := range d.Names {
		if !slices.Contains(g.Tools[tool], n) {
			d.Refusal = refuse(RefuseOpNotGranted, "%s %q is not in the program's grant", tool, n)
			return d
		}
	}
	if d.Model && !g.ModelBudget {
		d.Refusal = refuse(RefuseBudgetRequired, "%s %q calls a model, and the grant has no model budget", tool, d.Name)
		return d
	}
	for _, s := range scopes {
		if !slices.Contains(g.Scopes, s) {
			d.Refusal = refuse(RefuseScopeNotGranted, "%s %q names scope %q, which the program's grant does not", tool, d.Name, s)
			return d
		}
	}
	return d
}

// The tools' scope defaults, where a call may leave scope out.
const (
	documentDefaultScope = "user" // Document and File's document store
	pathDefaultScope     = "agent"
)

// namePath is the rule for an op that makes a document under a Path name
// (create_document, import_md, import_canvas, File import): an explicit path
// may re-point a name another document holds, so it needs op:path, a
// removal; with none the tool files it under /documents/<title>, which the
// caller must claim, never re-point (ClaimDocumentPath).
func namePath(d *Decision, op, path string) {
	if path != "" {
		d.need(op + ":path")
	} else {
		d.ClaimDocumentPath = true
	}
}

// need adds a qualified grant name the call needs.
func (d *Decision) need(name string) {
	if !slices.Contains(d.Names, name) {
		d.Names = append(d.Names, name)
	}
}

// argumentRules turns one call into the grant names it needs (d.need),
// refuses an argument §6 forbids, and returns the scopes the call names.
func argumentRules(g Grant, tool, op string, input []byte, d *Decision) ([]string, *Error) {
	switch tool {
	case "Calc":
		return calcRules(g, input, d)
	case "Path":
		var in struct {
			Scope string `json:"scope"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, refuse(RefuseInputInvalid, "Path: %v", err)
		}
		return []string{orDefault(in.Scope, pathDefaultScope)}, nil
	case "File":
		return fileRules(g, op, input, d)
	case "Recall":
		// Recall reads the agent's, the user's and the tenant's memory
		// together (Memory.RecallFallback), so the grant names all three.
		// Each must also be in the agent's memory_scopes and sql_scopes
		// (config.CheckAgentWorkspaceApp), so under the default sql_scopes
		// [user] Recall cannot be granted: it fails closed.
		return []string{"agent", "user", "tenant"}, nil
	case "Memory":
		return memoryRules(op, input, d)
	case "Document":
		return documentRules(op, input, d)
	case "Media":
		return nil, mediaRules(g, input)
	}
	return nil, nil
}

// fileContentOps are the File ops that read what a volume's file holds, rather
// than list, describe or remove it. keep reads the run's inbox alone.
var fileContentOps = set("copy", "extract", "import", "unpack", "transcribe")

// ReadsFiles reports whether the grant reads the contents of a volume's files:
// the run's inbox, or a volume it is bound to.
func (g Grant) ReadsFiles(inbox bool) bool {
	return slices.Contains(g.Tools["Read"], "call") || slices.ContainsFunc(g.Tools["File"], func(name string) bool {
		op, _, _ := strings.Cut(name, ":")
		return fileContentOps[op] || (inbox && op == "keep")
	})
}

// mediaRules holds a generated file's copy into a volume (to) to the File
// name for the same write: Media keeps it there as File op=keep does. The
// references it reads are held to the grant by the tool, which parses them.
func mediaRules(g Grant, input []byte) *Error {
	var in struct {
		To *struct {
			Document *json.RawMessage `json:"document"`
		} `json:"to"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return refuse(RefuseInputInvalid, "Media: %v", err)
	}
	// The tool asks this grant again for the chunk's scope.
	if in.To != nil && in.To.Document != nil {
		if !slices.Contains(g.Tools["Document"], "set_asset") {
			return refuse(RefuseOpNotGranted, "Media to writes a document's picture, which needs Document \"set_asset\" in the program's grant")
		}
		return nil
	}
	if in.To != nil && !slices.Contains(g.Tools["File"], "keep") {
		return refuse(RefuseOpNotGranted, "Media to writes into a volume, which needs File \"keep\" in the program's grant")
	}
	return nil
}

// calcRules holds Calc's from and to references to the grant (RFC IO
// Amendment 1 §4): each names a Memory key or a Document chunk, needs the
// read or write name on that tool, and its scope is one the call names. A
// volume or workspace reference is refused: the run's volume grant is not
// the program's, and v1 offers programs no Calc reach into either.
func calcRules(g Grant, input []byte, d *Decision) ([]string, *Error) {
	var in struct {
		From map[string]string `json:"from"`
		To   *string           `json:"to"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, refuse(RefuseInputInvalid, "Calc: %v", err)
	}
	type ref struct {
		raw   string
		write bool
	}
	var refs []ref // no capacity from the input's size (CodeQL go/allocation-size-overflow)
	if in.To != nil {
		d.need("call:to")
		refs = append(refs, ref{*in.To, true})
	}
	names := make([]string, 0, len(in.From))
	for name := range in.From {
		names = append(names, name)
	}
	slices.Sort(names) // a stable first refusal
	for _, name := range names {
		refs = append(refs, ref{in.From[name], false})
	}
	for _, r := range refs {
		kind, rest, _ := strings.Cut(r.raw, ":")
		var tool, need string
		switch kind {
		case "memory":
			tool, need = "Memory", "get"
			if r.write {
				need = "set"
			}
		case "document":
			tool, need = "Document", "get_chunk"
			if r.write {
				need = "update_chunk"
				d.CheckOntologyEntry = true
			}
		case "volume", "workspace":
			return nil, refuse(RefuseToolUnsupported, "Calc: a %s reference (%q) is not offered to programs; pass the data in vars", kind, r.raw)
		default:
			return nil, refuse(RefuseInputInvalid, "Calc: %q is not a memory:<scope>/<key> or document:<scope>/<chunk_id> reference", r.raw)
		}
		scope, id, ok := strings.Cut(rest, "/")
		if !ok || id == "" || !ValidScope(scope) {
			return nil, refuse(RefuseInputInvalid, "Calc: %q is not a %s:<scope>/<id> reference with scope agent, user or tenant", r.raw, kind)
		}
		if !slices.Contains(g.Scopes, scope) {
			return nil, refuse(RefuseScopeNotGranted, "Calc: %q names scope %q, which the program's grant does not", r.raw, scope)
		}
		if !slices.Contains(g.Tools[tool], need) {
			return nil, refuse(RefuseOpNotGranted, "Calc: %q needs %s %q in the program's grant", r.raw, tool, need)
		}
	}
	return nil, nil
}

func fileRules(g Grant, op string, input []byte, d *Decision) ([]string, *Error) {
	var in struct {
		Overwrite bool   `json:"overwrite"`
		To        string `json:"to"`
		OCR       string `json:"ocr"`
		Reimport  bool   `json:"reimport"`
		Scope     string `json:"scope"`
		DocPath   string `json:"doc_path"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, refuse(RefuseInputInvalid, "File: %v", err)
	}
	if e := workspaceRefRule(g, input); e != nil {
		return nil, e
	}
	switch op {
	case "extract":
		// Unset ocr means the agent's own setting, which may be auto: a
		// plain extract would OCR on the agent's word, not the grant's.
		// Each argument on its own: ocr and overwrite may both be asked.
		if in.OCR != "" && in.OCR != "never" {
			d.need("extract:ocr")
		} else {
			d.ForceOCRNever = true
		}
		if in.To != "" && in.Overwrite {
			// Writing <name>.md and images/ over what is at to.
			d.need("extract:overwrite")
		}
		// Extract transcribes a recording whatever ocr says.
		d.ForceNoSTT = !g.ModelBudget || !slices.Contains(g.Tools["File"], "transcribe")
	case "import":
		if in.Reimport {
			d.need("import:reimport")
		}
		// The document import makes is named as create_document's is.
		namePath(d, "import", in.DocPath)
	case "copy", "keep", "render", "unpack", "transcribe":
		if in.Overwrite {
			d.need(op + ":overwrite")
		}
	}
	switch op {
	case "import", "render", "checkout":
		// These ops reach the document store in the scope their input
		// names. (checkout refuses an existing folder, so it overwrites
		// nothing.)
		return []string{orDefault(in.Scope, documentDefaultScope)}, nil
	case "commit":
		// commit writes to the scope its checkout recorded, whatever its
		// input says: the caller checks that one.
		d.CheckRecordedScope = true
	}
	return nil, nil
}

func memoryRules(op string, input []byte, d *Decision) ([]string, *Error) {
	var in struct {
		Scope          string `json:"scope"`
		DocumentsScope string `json:"documents_scope"`
		Infer          *bool  `json:"infer"`
		Statement      string `json:"statement"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, refuse(RefuseInputInvalid, "Memory: %v", err)
	}
	switch op {
	case "add":
		// infer defaults to true.
		if in.Infer == nil || *in.Infer {
			d.need("add:infer")
		}
	case "sql_exec":
		kind, err := ClassifySQL(in.Statement)
		if err != nil {
			return nil, err
		}
		if kind == SQLDefine {
			d.need("define")
		}
	}
	if in.Scope == "" {
		return nil, refuse(RefuseInputInvalid, "Memory: scope is required")
	}
	scopes := []string{in.Scope}
	if in.DocumentsScope != "" {
		scopes = append(scopes, in.DocumentsScope)
	}
	return scopes, nil
}

func documentRules(op string, input []byte, d *Decision) ([]string, *Error) {
	var in struct {
		Scope             string `json:"scope"`
		ToScope           string `json:"to_scope"`
		Path              string `json:"path"`
		Purge             bool   `json:"purge"`
		Reimport          bool   `json:"reimport"`
		Propose           bool   `json:"propose"`
		CreatePlaceholder bool   `json:"create_placeholder"`
		Dangling          string `json:"dangling"`
		Write             string `json:"write"`
		PlanFingerprint   string `json:"plan_fingerprint"`
		MergeInto         string `json:"merge_into"`
		AcrossScopes      bool   `json:"across_scopes"`
		Evidence          []struct {
			Scope string `json:"scope"`
		} `json:"evidence"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, refuse(RefuseInputInvalid, "Document: %v", err)
	}
	// across_scopes reads the subject in every scope the run may read, not
	// only those the grant names.
	if in.AcrossScopes {
		return nil, refuse(RefuseScopeNotGranted, "Document across_scopes reaches scopes the program's grant does not name; ask each scope with its own call")
	}
	switch op {
	case "create_document", "import_canvas":
		namePath(d, op, in.Path)
	case "delete_document":
		if in.Purge {
			return nil, refuse(RefuseOpForbidden, "Document delete_document with purge is refused to a program whatever the grant says")
		}
	case "import_md":
		if in.Reimport {
			d.need("import_md:reimport")
		}
		namePath(d, op, in.Path)
	case "find_duplicates":
		if in.Propose {
			d.need("find_duplicates:propose")
		}
	case "resolve_anchor":
		if in.CreatePlaceholder {
			d.need("resolve_anchor:create_placeholder")
		}
	case "classify":
		if in.Write != "report" {
			d.need("classify:propose")
		}
	case "move_documents":
		if in.Dangling == "drop" {
			d.need("move_documents:dangling")
		}
	case "update_chunk", "move_chunk":
		// A plan fingerprint or a merge is an operator's change to the
		// tenant ontology, which starts rename and merge jobs (A1 §5).
		if in.PlanFingerprint != "" || in.MergeInto != "" {
			return nil, refuse(RefuseOpForbidden, "Document %s of an ontology entry is refused to a program whatever the grant says", op)
		}
	}
	d.CheckOntologyEntry = DocumentOpChangesContent(op)
	scopes := []string{orDefault(in.Scope, documentDefaultScope)}
	if in.ToScope != "" {
		scopes = append(scopes, in.ToScope)
	}
	for _, e := range in.Evidence {
		if e.Scope != "" {
			scopes = append(scopes, e.Scope)
		}
	}
	return scopes, nil
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// Class is where the tables put a tool or one of its ops.
type Class uint8

const (
	// ClassUnclassified: in none of the tables. A program's call to it is
	// refused as unsupported; the registry test fails on a builtin here.
	ClassUnclassified Class = iota
	// ClassOffered: a grant may name it.
	ClassOffered
	// ClassForbidden: refused whatever a grant says (§6).
	ClassForbidden
	// ClassUnsupported: not offered to programs in v1.
	ClassUnsupported
)

// Classify places a tool's op ("" for a tool that takes none) in the
// tables, by its plain op name.
func Classify(tool, op string) Class {
	switch {
	case toolsForbidden[tool]:
		return ClassForbidden
	case toolsUnsupported[tool]:
		return ClassUnsupported
	}
	t, ok := opTables[tool]
	switch {
	case !ok:
		return ClassUnclassified
	case t.opless:
		return ClassOffered
	case t.forbidden[op]:
		return ClassForbidden
	case t.unsupported[op]:
		return ClassUnsupported
	}
	if _, ok := t.names[op]; ok {
		return ClassOffered
	}
	return ClassUnclassified
}

// TableOps lists the plain ops the tables name for an op-bearing tool, in
// any class, so a test can find an entry naming an op the tool lost.
func TableOps(tool string) []string {
	t, ok := opTables[tool]
	if !ok || t.opless {
		return nil
	}
	var out []string
	add := func(op string) {
		if !slices.Contains(out, op) {
			out = append(out, op)
		}
	}
	for n := range t.names {
		base, _, _ := strings.Cut(n, ":")
		if base != "define" { // define is a grant name, not an op (A1 §1)
			add(base)
		}
	}
	for n := range t.forbidden {
		add(n)
	}
	for n := range t.unsupported {
		add(n)
	}
	slices.Sort(out)
	return out
}

// workspaceRefRule refuses a File input that names a workspace other than the
// binding's in any workspace:<name>:<path> reference, anywhere in it: a
// program reaches its own workspace only, never a sibling the run also opened
// nor one another run shared with it (<name>@<agent>). The tool checks the
// workspace's id again where it resolves the reference.
func workspaceRefRule(g Grant, input []byte) *Error {
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return refuse(RefuseInputInvalid, "File: %v", err)
	}
	var bad string
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			rest, ok := strings.CutPrefix(strings.TrimSpace(x), "workspace:")
			if !ok || bad != "" {
				return
			}
			name, _, _ := strings.Cut(rest, ":")
			if g.Workspace == "" || name != g.Workspace {
				bad = x
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(v)
	if bad != "" {
		return refuse(RefuseWorkspaceNotBound, "File: %q names a workspace other than the program's own", bad)
	}
	return nil
}
