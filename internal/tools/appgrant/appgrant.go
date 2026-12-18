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
}

// Decision is Check's answer for one call.
type Decision struct {
	// Name is the grant name the call needs (e.g. extract, keep:overwrite,
	// define). Set when the call reached the grant check.
	Name string
	// Model and Removes are what Name does.
	Model, Removes bool
	// ForceOCRNever: the call is a plain File extract, which must run with
	// ocr never whatever the agent's own setting is (A1 §2). The caller
	// rewrites the input.
	ForceOCRNever bool
	// CheckOntologyEntry: a Document update_chunk, which is refused when
	// its chunk is an entry of the tenant ontology (A1 §5). That needs the
	// store, so the caller checks it.
	CheckOntologyEntry bool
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
	if t.opless {
		d.Name = "call"
		if tool == LlmToolName {
			d.Name = "chat"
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
		d.Name = head.Op
	}
	scopes, refusal := argumentRules(tool, head.Op, trimmed, &d)
	if refusal != nil {
		d.Refusal = refusal
		return d
	}
	k := t.names[d.Name]
	d.Model, d.Removes = k&kindModel != 0, k&kindRemoves != 0
	if !slices.Contains(g.Tools[tool], d.Name) {
		d.Refusal = refuse(RefuseOpNotGranted, "%s %q is not in the program's grant", tool, d.Name)
		return d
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

// argumentRules turns one call into the grant name it needs (on d.Name),
// refuses an argument §6 forbids, and returns the scopes the call names.
func argumentRules(tool, op string, input []byte, d *Decision) ([]string, *Error) {
	switch tool {
	case "Calc":
		var in struct {
			To *string `json:"to"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, refuse(RefuseInputInvalid, "Calc: %v", err)
		}
		if in.To != nil {
			d.Name = "call:to"
		}
	case "Path":
		var in struct {
			Scope string `json:"scope"`
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, refuse(RefuseInputInvalid, "Path: %v", err)
		}
		return []string{orDefault(in.Scope, pathDefaultScope)}, nil
	case "File":
		return fileRules(op, input, d)
	case "Memory":
		return memoryRules(op, input, d)
	case "Document":
		return documentRules(op, input, d)
	}
	return nil, nil
}

func fileRules(op string, input []byte, d *Decision) ([]string, *Error) {
	var in struct {
		Overwrite bool   `json:"overwrite"`
		OCR       string `json:"ocr"`
		Reimport  bool   `json:"reimport"`
		Scope     string `json:"scope"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, refuse(RefuseInputInvalid, "File: %v", err)
	}
	switch op {
	case "extract":
		// Unset ocr means the agent's own setting, which may be auto: a
		// plain extract would OCR on the agent's word, not the grant's.
		if in.OCR == "" || in.OCR == "never" {
			d.ForceOCRNever = true
		} else {
			d.Name = "extract:ocr"
		}
	case "import":
		if in.Reimport {
			d.Name = "import:reimport"
		}
	case "copy", "keep", "render", "unpack", "transcribe":
		if in.Overwrite {
			d.Name = op + ":overwrite"
		}
	}
	switch op {
	case "import", "render", "checkout", "commit":
		// The ops that reach the document store name its scope.
		return []string{orDefault(in.Scope, documentDefaultScope)}, nil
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
			d.Name = "add:infer"
		}
	case "sql_exec":
		kind, err := ClassifySQL(in.Statement)
		if err != nil {
			return nil, err
		}
		if kind == SQLDefine {
			d.Name = "define"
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
		Purge             bool   `json:"purge"`
		Reimport          bool   `json:"reimport"`
		Propose           bool   `json:"propose"`
		CreatePlaceholder bool   `json:"create_placeholder"`
		Dangling          string `json:"dangling"`
		Write             string `json:"write"`
		PlanFingerprint   string `json:"plan_fingerprint"`
		MergeInto         string `json:"merge_into"`
		Evidence          []struct {
			Scope string `json:"scope"`
		} `json:"evidence"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, refuse(RefuseInputInvalid, "Document: %v", err)
	}
	switch op {
	case "delete_document":
		if in.Purge {
			return nil, refuse(RefuseOpForbidden, "Document delete_document with purge is refused to a program whatever the grant says")
		}
	case "import_md":
		if in.Reimport {
			d.Name = "import_md:reimport"
		}
	case "find_duplicates":
		if in.Propose {
			d.Name = "find_duplicates:propose"
		}
	case "resolve_anchor":
		if in.CreatePlaceholder {
			d.Name = "resolve_anchor:create_placeholder"
		}
	case "classify":
		if in.Write != "report" {
			d.Name = "classify:propose"
		}
	case "move_documents":
		if in.Dangling == "drop" {
			d.Name = "move_documents:dangling"
		}
	case "update_chunk", "move_chunk":
		// A plan fingerprint or a merge is an operator's change to the
		// tenant ontology, which starts rename and merge jobs (A1 §5).
		if in.PlanFingerprint != "" || in.MergeInto != "" {
			return nil, refuse(RefuseOpForbidden, "Document %s of an ontology entry is refused to a program whatever the grant says", op)
		}
		d.CheckOntologyEntry = op == "update_chunk"
	}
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
