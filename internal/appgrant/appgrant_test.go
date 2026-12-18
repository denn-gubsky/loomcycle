package appgrant

import (
	"encoding/json"
	"slices"
	"testing"
)

// grantAll names every grant name of the tables for each tool given, with a
// budget and every scope: the widest grant there can be, so a refusal it
// meets is the tables', not the grant's.
func grantAll(tools ...string) Grant {
	g := Grant{Tools: map[string][]string{}, Scopes: append([]string(nil), scopeNames...), ModelBudget: true}
	for _, tool := range tools {
		for n := range opTables[tool].names {
			g.Tools[tool] = append(g.Tools[tool], n)
		}
	}
	return g
}

func wantRefusal(t *testing.T, d Decision, code string) {
	t.Helper()
	if d.Refusal == nil || d.Refusal.Code != code {
		t.Fatalf("decision = %+v (refusal %v), want %s", d, d.Refusal, code)
	}
}

func wantAllowed(t *testing.T, d Decision, name string) {
	t.Helper()
	if d.Refusal != nil {
		t.Fatalf("refused: %v", d.Refusal)
	}
	if d.Name != name {
		t.Fatalf("name = %q, want %q", d.Name, name)
	}
}

// §6 and A1 §5: a forbidden tool, op or argument is refused even by a grant
// that names it (a grant cannot carry one past load, but a check that
// trusted the grant would be one bug away from it).
func TestAppGrant_ForbiddenOpIsRefusedWhateverTheGrant(t *testing.T) {
	for _, tc := range []struct{ tool, input string }{
		{"Agent", `{"op":"spawn"}`},
		{"Webhook", `{"op":"send"}`},
		{"Workspace", `{"op":"exec"}`},
		{"AgentDef", `{"op":"create"}`},
		{"CredentialDef", `{"op":"get"}`},
		{"Crypto", `{"op":"sign"}`},
		{"Context", `{"op":"compact"}`},
		{"Context", `{"op":"wait"}`},
		{"File", `{"op":"download"}`},
		{"File", `{"op":"upload"}`},
		{"Memory", `{"op":"pending_drain","scope":"user"}`},
		{"Memory", `{"op":"cursor_lease","scope":"user"}`},
		{"Document", `{"op":"sync"}`},
		{"Document", `{"op":"diff_remote"}`},
		{"Document", `{"op":"take_release"}`},
		{"Document", `{"op":"accept_statement"}`},
		{"Document", `{"op":"node_stats"}`},
		{"Document", `{"op":"delete_document","id":"d1","purge":true}`},
		{"Document", `{"op":"update_chunk","id":"c1","plan_fingerprint":"fp"}`},
		{"Document", `{"op":"update_chunk","id":"c1","merge_into":"c2"}`},
		{"Document", `{"op":"move_chunk","id":"c1","plan_fingerprint":"fp"}`},
	} {
		g := grantAll("Context", "File", "Memory", "Document")
		// Name the forbidden thing outright too.
		g.Tools[tc.tool] = append(g.Tools[tc.tool], "spawn", "send", "exec", "create", "get", "sign", "compact", "wait",
			"download", "upload", "pending_drain", "cursor_lease", "sync", "diff_remote", "take_release", "accept_statement", "node_stats")
		d := Check(g, tc.tool, []byte(tc.input))
		if d.Refusal == nil || d.Refusal.Code != RefuseOpForbidden {
			t.Errorf("%s %s: decision %+v (refusal %v), want %s", tc.tool, tc.input, d, d.Refusal, RefuseOpForbidden)
		}
	}
}

// A tool outside v1, an op of Context other than self, and any tool the
// tables do not know (MCP, A2A, a client tool, a builtin added later) are
// unsupported.
func TestAppGrant_UnsupportedToolIsRefused(t *testing.T) {
	g := grantAll("Context")
	g.Tools["Write"] = []string{"call"}
	g.Tools["mcp__srv__tool"] = []string{"call"}
	for _, tc := range []struct{ tool, input string }{
		{"Write", `{}`},
		{"Edit", `{}`},
		{"Skill", `{"op":"invoke"}`},
		{"History", `{"op":"recap"}`},
		{"mcp__srv__tool", `{}`},
		{"NewBuiltin", `{}`},
		{"Context", `{"op":"tools"}`},
	} {
		wantRefusal(t, Check(g, tc.tool, []byte(tc.input)), RefuseToolUnsupported)
	}
	wantAllowed(t, Check(g, "Context", []byte(`{"op":"self"}`)), "self")
}

// A1 Q-C: an op that removes or overwrites is allowed only by its exact
// name, and an argument that makes a call overwrite turns it into a
// qualified name of its own. Names are exact both ways: the qualified name
// does not stand in for the plain one.
func TestAppGrant_DestructiveOpNeedsItsExactName(t *testing.T) {
	scopes := []string{"user"}
	for _, tc := range []struct {
		tool, input, plain, needs string
	}{
		{"File", `{"op":"keep","from":"a","to":"b","overwrite":true}`, "keep", "keep:overwrite"},
		{"File", `{"op":"copy","from":"a","to":"b","overwrite":true}`, "copy", "copy:overwrite"},
		{"File", `{"op":"render","document":"d","overwrite":true}`, "render", "render:overwrite"},
		{"File", `{"op":"unpack","path":"a","overwrite":true}`, "unpack", "unpack:overwrite"},
		{"File", `{"op":"transcribe","path":"a","overwrite":true}`, "transcribe", "transcribe:overwrite"},
		{"File", `{"op":"import","path":"a","reimport":true,"work_key":"k"}`, "import", "import:reimport"},
		{"Document", `{"op":"import_md","markdown":"# x","reimport":true}`, "import_md", "import_md:reimport"},
		{"Document", `{"op":"move_documents","to_scope":"user","dangling":"drop"}`, "move_documents", "move_documents:dangling"},
		{"Document", `{"op":"classify","id":"c"}`, "classify", "classify:propose"},
		{"Document", `{"op":"find_duplicates","propose":true}`, "find_duplicates", "find_duplicates:propose"},
		{"Calc", `{"expr":"1+1","to":"memory:user/k"}`, "call", "call:to"},
	} {
		// Memory set: Calc's to reference writes a key.
		g := Grant{Tools: map[string][]string{tc.tool: {tc.plain}, "Memory": {"set"}}, Scopes: scopes, ModelBudget: true}
		d := Check(g, tc.tool, []byte(tc.input))
		wantRefusal(t, d, RefuseOpNotGranted)
		if d.Name != tc.needs {
			t.Errorf("%s: needs %q, want %q", tc.input, d.Name, tc.needs)
		}
		g.Tools[tc.tool] = []string{tc.needs}
		wantAllowed(t, Check(g, tc.tool, []byte(tc.input)), tc.needs)
	}

	// Each remover is refused until named, and is marked as one.
	for _, tc := range []struct{ tool, op, input string }{
		{"Document", "delete_document", `{"op":"delete_document","id":"d"}`},
		{"Document", "update_chunk", `{"op":"update_chunk","id":"c","revision":1}`},
		{"Document", "set_path", `{"op":"set_path","id":"d","path":"/x"}`},
		{"Memory", "set", `{"op":"set","scope":"user","key":"k","value":1}`},
		{"Memory", "incr", `{"op":"incr","scope":"user","key":"k"}`},
		{"File", "rm", `{"op":"rm","path":"a"}`},
		{"File", "clear", `{"op":"clear"}`},
		{"Path", "mv", `{"op":"mv","path":"/a","to":"/b"}`},
	} {
		g := Grant{Tools: map[string][]string{tc.tool: {"get", "ls", "stat", "get_document"}}, Scopes: []string{"user", "agent"}}
		wantRefusal(t, Check(g, tc.tool, []byte(tc.input)), RefuseOpNotGranted)
		g.Tools[tc.tool] = []string{tc.op}
		d := Check(g, tc.tool, []byte(tc.input))
		wantAllowed(t, d, tc.op)
		if !d.Removes {
			t.Errorf("%s %s is not marked as removing", tc.tool, tc.op)
		}
	}
}

// The case of a key and a repeated key read as the tool reads them
// (encoding/json): a check that missed "Overwrite" would let the tool
// overwrite on a grant that named only keep.
func TestAppGrant_InputReadAsTheToolReadsIt(t *testing.T) {
	g := Grant{Tools: map[string][]string{"File": {"keep"}}}
	for _, input := range []string{
		`{"op":"keep","Overwrite":true}`,
		`{"op":"keep","overwrite":false,"OVERWRITE":true}`,
	} {
		d := Check(g, "File", []byte(input))
		if d.Name != "keep:overwrite" || d.Refusal == nil {
			t.Errorf("%s: decision %+v, want keep:overwrite refused", input, d)
		}
	}
	for _, input := range []string{`[]`, `"x"`, `{"op":5}`, `{"op":`} {
		wantRefusal(t, Check(g, "File", []byte(input)), RefuseInputInvalid)
	}
	wantRefusal(t, Check(g, "File", []byte(`{}`)), RefuseInputInvalid)
	wantRefusal(t, Check(g, "File", []byte(`{"op":"frobnicate"}`)), RefuseOpUnknown)
}

// A1 §2: a plain extract runs with ocr never whatever the agent's own
// setting; an extract asking for OCR is extract:ocr, a model call.
func TestAppGrant_PlainExtractNeverOCRs(t *testing.T) {
	g := Grant{Tools: map[string][]string{"File": {"extract"}}}
	for _, input := range []string{`{"op":"extract","path":"a"}`, `{"op":"extract","path":"a","ocr":"never"}`} {
		d := Check(g, "File", []byte(input))
		wantAllowed(t, d, "extract")
		if !d.ForceOCRNever || d.Model {
			t.Errorf("%s: decision %+v, want ocr forced never and no model", input, d)
		}
	}
	for _, ocr := range []string{"auto", "always"} {
		d := Check(g, "File", []byte(`{"op":"extract","path":"a","ocr":"`+ocr+`"}`))
		wantRefusal(t, d, RefuseOpNotGranted)
		if d.Name != "extract:ocr" || d.ForceOCRNever {
			t.Errorf("ocr %s: decision %+v", ocr, d)
		}
	}
}

// §5.1: a model call needs a budget even when its name is granted.
func TestAppGrant_ModelCallWithoutBudgetIsRefused(t *testing.T) {
	for _, tc := range []struct{ tool, name, input string }{
		{"Decision", "call", `{"question":"q"}`},
		{LlmToolName, "chat", `{"messages":[]}`},
		{"File", "transcribe", `{"op":"transcribe","path":"a"}`},
		{"File", "extract:ocr", `{"op":"extract","path":"a","ocr":"always"}`},
		{"Memory", "add:infer", `{"op":"add","scope":"user","messages":[]}`},
		{"Document", "classify", `{"op":"classify","id":"c","write":"report"}`},
	} {
		g := Grant{Tools: map[string][]string{tc.tool: {tc.name}}, Scopes: []string{"user"}}
		d := Check(g, tc.tool, []byte(tc.input))
		wantRefusal(t, d, RefuseBudgetRequired)
		if !d.Model {
			t.Errorf("%s %s is not marked as a model call", tc.tool, tc.name)
		}
		g.ModelBudget = true
		wantAllowed(t, Check(g, tc.tool, []byte(tc.input)), tc.name)
	}
	// Memory add with infer false stores verbatim: no model.
	g := Grant{Tools: map[string][]string{"Memory": {"add"}}, Scopes: []string{"user"}}
	wantAllowed(t, Check(g, "Memory", []byte(`{"op":"add","scope":"user","infer":false}`)), "add")
}

// §5: a call names only the scopes its grant names, including a scope it
// leaves to the tool's default, a copy's target and another scope's
// evidence.
func TestAppGrant_ScopeOutsideTheGrantIsRefused(t *testing.T) {
	g := Grant{Tools: map[string][]string{
		"Document": {"get_document", "copy_documents", "link_chunks"},
		"Path":     {"ls"},
		"Memory":   {"search"},
		"File":     {"import"},
	}, Scopes: []string{"tenant"}}
	for _, tc := range []struct{ tool, input string }{
		{"Document", `{"op":"get_document","id":"d"}`},                 // default user
		{"Document", `{"op":"get_document","id":"d","scope":"agent"}`}, // named
		{"Document", `{"op":"copy_documents","scope":"tenant","to_scope":"user"}`},
		{"Document", `{"op":"link_chunks","scope":"tenant","evidence":[{"scope":"user","natural_key":"k","quote":"q"}]}`},
		{"Path", `{"op":"ls","path":"/"}`}, // default agent
		{"Memory", `{"op":"search","scope":"tenant","documents_scope":"user"}`},
		{"Memory", `{"op":"search","scope":"run"}`},
		{"File", `{"op":"import","path":"a"}`}, // default user
	} {
		wantRefusal(t, Check(g, tc.tool, []byte(tc.input)), RefuseScopeNotGranted)
	}
	wantAllowed(t, Check(g, "Document", []byte(`{"op":"get_document","id":"d","scope":"tenant"}`)), "get_document")
	wantAllowed(t, Check(g, "Path", []byte(`{"op":"ls","path":"/","scope":"tenant"}`)), "ls")
	wantRefusal(t, Check(g, "Memory", []byte(`{"op":"search"}`)), RefuseInputInvalid)
}

// A1 §1: sql_exec carrying DDL needs define, which sql_exec does not imply,
// and define does not imply sql_exec either.
func TestAppGrant_SQLExecNeedsDefineForDDL(t *testing.T) {
	exec := func(stmt string) []byte {
		return []byte(`{"op":"sql_exec","scope":"user","statement":` + jsonString(stmt) + `}`)
	}
	g := Grant{Tools: map[string][]string{"Memory": {"sql_exec"}}, Scopes: []string{"user"}}
	wantAllowed(t, Check(g, "Memory", exec("INSERT INTO t VALUES (1)")), "sql_exec")
	d := Check(g, "Memory", exec("create table t (a int)"))
	wantRefusal(t, d, RefuseOpNotGranted)
	if d.Name != "define" {
		t.Errorf("DDL needs %q, want define", d.Name)
	}
	g.Tools["Memory"] = []string{"define"}
	wantAllowed(t, Check(g, "Memory", exec("create table t (a int)")), "define")
	wantRefusal(t, Check(g, "Memory", exec("DELETE FROM t")), RefuseOpNotGranted)
	wantRefusal(t, Check(g, "Memory", exec("DELETE FROM t; DROP TABLE t")), RefuseSQLUnclassifiable)
}

// A1 §5: a Document op that can change or remove a chunk or document is
// refused on the tenant ontology's documents, which needs the store, so Check
// asks its caller to look: for every such op, not only update_chunk. A read
// or a proposal changes nothing and asks nothing.
func TestAppGrant_EveryContentChangingDocumentOpAsksForTheOntologyCheck(t *testing.T) {
	for _, op := range []string{"update_chunk", "move_chunk", "delete_chunk", "delete_document", "upsert_chunk",
		"set_annotation", "delete_annotation", "add_tags", "remove_tags", "define_type", "create_chunk",
		"reorder_chunk", "supersede_chunk", "set_path", "set_asset", "move_documents", "copy_documents",
		"import_md", "import_canvas", "link_chunks", "unlink_chunks", "lease", "release", "remember"} {
		if !DocumentOpChangesContent(op) {
			t.Errorf("%s does not count as changing content", op)
		}
		g := Grant{Tools: map[string][]string{"Document": {op}}, Scopes: []string{"user"}}
		if d := Check(g, "Document", []byte(`{"op":"`+op+`","id":"c"}`)); d.Refusal == nil && !d.CheckOntologyEntry {
			t.Errorf("%s: decision %+v, want the ontology check asked for", op, d)
		}
	}
	for _, op := range []string{"get_chunk", "export_md", "search", "propose_entity", "propose_statement"} {
		g := Grant{Tools: map[string][]string{"Document": {op}}, Scopes: []string{"user"}}
		if d := Check(g, "Document", []byte(`{"op":"`+op+`","id":"c"}`)); d.Refusal != nil || d.CheckOntologyEntry {
			t.Errorf("%s: decision %+v, want allowed with no ontology check", op, d)
		}
	}
}

// documentReads is the table's reads, each a name the table knows as one.
func TestDocumentReads_AreReadsOfTheDocumentTable(t *testing.T) {
	names := opTables["Document"].names
	for op := range documentReads {
		if k, ok := names[op]; !ok || k != kindRead {
			t.Errorf("%s is in documentReads but the Document table has it as %v (known %v)", op, k, ok)
		}
	}
}

// Every name WritesNothing treats as a read is one its tool's table knows,
// and none of them removes or overwrites.
func TestReadNames_AreNamesTheTablesKnowThatRemoveNothing(t *testing.T) {
	for tool, reads := range readNames {
		table, ok := opTables[tool]
		if !ok {
			t.Errorf("readNames lists %s, which no table has", tool)
			continue
		}
		for n := range reads {
			if k, ok := table.names[n]; !ok || k&kindRemoves != 0 {
				t.Errorf("%s %s is a read but the table has it as %v (known %v)", tool, n, k, ok)
			}
		}
	}
}

func TestWritesNothing_OnlyWhenEveryNameIsARead(t *testing.T) {
	for _, tc := range []struct {
		tool  string
		names []string
		want  bool
	}{
		{"Path", []string{"ls"}, true},
		{"Path", []string{"rm"}, false},
		{"Memory", []string{"sql_query"}, true},
		{"Memory", []string{"sql_exec"}, false},
		{"Memory", []string{"add"}, false}, // adds a row
		{"Document", []string{"get_chunk"}, true},
		{"Document", []string{"create_chunk"}, false},
		{"File", []string{"extract", "extract:overwrite"}, false},
		{"Calc", []string{"call:to"}, false},
		{"Path", nil, false},
		{"Unknown", []string{"ls"}, false},
	} {
		if got := WritesNothing(tc.tool, tc.names); got != tc.want {
			t.Errorf("WritesNothing(%s, %v) = %v, want %v", tc.tool, tc.names, got, tc.want)
		}
	}
}

func TestValidateName_RefusesWhatNoGrantMayName(t *testing.T) {
	for _, tc := range []struct{ tool, name, code string }{
		{"Document", "*", RefuseOpWildcard},
		{"Document", "get_*", RefuseOpWildcard},
		{"Document", "sync", RefuseOpForbidden},
		{"Document", "delete_document:purge", RefuseOpUnknown},
		{"File", "download", RefuseOpForbidden},
		{"Agent", "spawn", RefuseOpForbidden},
		{"Write", "call", RefuseToolUnsupported},
		{"mcp__a__b", "call", RefuseToolUnsupported},
		{"Context", "tools", RefuseToolUnsupported},
		{"Context", "compact", RefuseOpForbidden},
		{"Path", "frobnicate", RefuseOpUnknown},
		{"Read", "read", RefuseOpUnknown},
		{"Memory", "sql_exec:ddl", RefuseOpUnknown},
	} {
		if _, err := ValidateName(tc.tool, tc.name); err == nil || err.Code != tc.code {
			t.Errorf("%s %q: err = %v, want %s", tc.tool, tc.name, err, tc.code)
		}
	}
	for _, tc := range []struct {
		tool, name     string
		model, removes bool
	}{
		{"Read", "call", false, false},
		{"Decision", "call", true, false},
		{LlmToolName, "chat", true, false},
		{"Memory", "define", false, true},
		{"File", "transcribe:overwrite", true, true},
		{"Document", "get_document", false, false},
	} {
		n, err := ValidateName(tc.tool, tc.name)
		if err != nil || n.Model != tc.model || n.Removes != tc.removes {
			t.Errorf("%s %q: %+v, %v", tc.tool, tc.name, n, err)
		}
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// Calc's from and to reach Memory and Document by reference: each reference
// needs the grant's read or write name on that tool and a scope the grant
// names, and a volume or workspace reference, or one that does not parse,
// is refused.
func TestAppGrant_CalcReferencesAreHeldToTheGrant(t *testing.T) {
	base := func() Grant {
		return Grant{Tools: map[string][]string{"Calc": {"call", "call:to"}, "Memory": {"get"}, "Document": {"get_chunk"}}, Scopes: []string{"user"}}
	}
	for _, tc := range []struct{ input, code string }{
		{`{"expr":"x","from":{"x":"memory:tenant/k"}}`, RefuseScopeNotGranted},
		{`{"expr":"x","from":{"x":"document:agent/c1"}}`, RefuseScopeNotGranted},
		{`{"expr":"1","to":"memory:user/k"}`, RefuseOpNotGranted},    // needs Memory set
		{`{"expr":"1","to":"document:user/c1"}`, RefuseOpNotGranted}, // needs Document update_chunk
		{`{"expr":"1","to":"memory:tenant/k"}`, RefuseScopeNotGranted},
		{`{"expr":"x","from":{"x":"volume:data.csv"}}`, RefuseToolUnsupported},
		{`{"expr":"x","from":{"x":"workspace:w:a.csv"}}`, RefuseToolUnsupported},
		{`{"expr":"1","to":"volume:out.csv"}`, RefuseToolUnsupported},
		{`{"expr":"x","from":{"x":"memory:user"}}`, RefuseInputInvalid},
		{`{"expr":"x","from":{"x":"memory:global/k"}}`, RefuseInputInvalid},
		{`{"expr":"x","from":{"x":"http://x"}}`, RefuseInputInvalid},
	} {
		wantRefusal(t, Check(base(), "Calc", []byte(tc.input)), tc.code)
	}
	g := base()
	g.Tools["Memory"] = []string{"get", "set"}
	g.Tools["Document"] = []string{"get_chunk", "update_chunk"}
	wantAllowed(t, Check(g, "Calc", []byte(`{"expr":"x","from":{"x":"memory:user/k","y":"document:user/c1"}}`)), "call")
	wantAllowed(t, Check(g, "Calc", []byte(`{"expr":"1","to":"memory:user/k"}`)), "call:to")
	d := Check(g, "Calc", []byte(`{"expr":"1","to":"document:user/c1"}`))
	wantAllowed(t, d, "call:to")
	if !d.CheckOntologyEntry {
		t.Error("a Calc write to a chunk did not ask for the ontology check")
	}
	// A grant without the Memory read name cannot read a key through Calc.
	g.Tools["Memory"] = []string{"set"}
	wantRefusal(t, Check(g, "Calc", []byte(`{"expr":"x","from":{"x":"memory:user/k"}}`)), RefuseOpNotGranted)
}

// across_scopes reaches the other scopes a subject lives in, which the grant
// does not name: refused to programs.
func TestAppGrant_AcrossScopesIsRefused(t *testing.T) {
	g := grantAll("Document")
	wantRefusal(t, Check(g, "Document", []byte(`{"op":"get_document","id":"d","across_scopes":true}`)), RefuseScopeNotGranted)
	wantRefusal(t, Check(g, "Document", []byte(`{"op":"list_facts","about":"c","across_scopes":true}`)), RefuseScopeNotGranted)
	wantAllowed(t, Check(g, "Document", []byte(`{"op":"get_document","id":"d","across_scopes":false}`)), "get_document")
}

// A plain extract of a recording would transcribe it: without File
// transcribe and a model budget the caller must refuse a recording.
func TestAppGrant_ExtractWithoutTranscribeMustNotTranscribe(t *testing.T) {
	d := Check(Grant{Tools: map[string][]string{"File": {"extract"}}}, "File", []byte(`{"op":"extract","path":"a"}`))
	wantAllowed(t, d, "extract")
	if !d.ForceNoSTT {
		t.Error("extract without transcribe in the grant: ForceNoSTT unset")
	}
	d = Check(Grant{Tools: map[string][]string{"File": {"extract", "transcribe"}}, ModelBudget: true}, "File", []byte(`{"op":"extract","path":"a"}`))
	if d.Refusal != nil || d.ForceNoSTT {
		t.Errorf("extract with transcribe and a budget: %+v", d)
	}
}

// Recall reads the agent's, user's and tenant's memory together, so the
// grant must name all three scopes.
func TestAppGrant_RecallNeedsEveryScopeItReads(t *testing.T) {
	g := Grant{Tools: map[string][]string{"Recall": {"call"}}, Scopes: []string{"user"}}
	wantRefusal(t, Check(g, "Recall", []byte(`{"query":"x"}`)), RefuseScopeNotGranted)
	g.Scopes = []string{"agent", "user", "tenant"}
	wantAllowed(t, Check(g, "Recall", []byte(`{"query":"x"}`)), "call")
}

// A SQL transaction is keyed by run and scope, so a program's would be the
// agent's, and a query inside one is not read-only: not offered in v1.
func TestAppGrant_SQLTransactionsAreUnsupported(t *testing.T) {
	for _, op := range []string{"sql_begin", "sql_commit", "sql_rollback"} {
		wantRefusal(t, Check(grantAll("Memory"), "Memory", []byte(`{"op":"`+op+`","scope":"user"}`)), RefuseToolUnsupported)
		if _, err := ValidateName("Memory", op); err == nil || err.Code != RefuseToolUnsupported {
			t.Errorf("%s as a grant name: %v, want %s", op, err, RefuseToolUnsupported)
		}
	}
}

// commit writes back to the scope its checkout recorded, not one in its
// input: no input scope is judged, and the caller must check the record.
func TestAppGrant_CommitScopeIsTheCheckoutsRecord(t *testing.T) {
	g := Grant{Tools: map[string][]string{"File": {"commit"}}, Scopes: []string{"user"}, Workspace: "w"}
	d := Check(g, "File", []byte(`{"op":"commit","path":"workspace:w:docs/","scope":"tenant"}`))
	wantAllowed(t, d, "commit")
	if !d.CheckRecordedScope {
		t.Error("commit: CheckRecordedScope unset")
	}
}

// extract with to and overwrite replaces what is there.
func TestAppGrant_ExtractOverwriteNeedsItsName(t *testing.T) {
	g := Grant{Tools: map[string][]string{"File": {"extract"}}, Workspace: "w"}
	d := Check(g, "File", []byte(`{"op":"extract","path":"a","to":"workspace:w:out/","overwrite":true}`))
	wantRefusal(t, d, RefuseOpNotGranted)
	if d.Name != "extract:overwrite" || !d.Removes {
		t.Errorf("decision = %+v, want extract:overwrite, removes", d)
	}
	g.Tools["File"] = []string{"extract", "extract:overwrite"}
	wantAllowed(t, Check(g, "File", []byte(`{"op":"extract","path":"a","to":"workspace:w:out/","overwrite":true}`)), "extract:overwrite")
}

// Ops that replace what a name or key holds are named like any removal.
func TestAppGrant_UpsertingDocumentOpsRemove(t *testing.T) {
	for _, op := range []string{"define_type", "upsert_chunk", "set_annotation"} {
		n, err := ValidateName("Document", op)
		if err != nil || !n.Removes {
			t.Errorf("%s: %+v, %v; want removes", op, n, err)
		}
	}
	g := Grant{Tools: map[string][]string{"Document": {"create_document"}}, Scopes: []string{"user"}}
	d0 := Check(g, "Document", []byte(`{"op":"create_document","title":"t","scope":"user"}`))
	wantAllowed(t, d0, "create_document")
	// Its default /documents/<title> name may be taken: the caller claims
	// it, never re-points it.
	if !d0.ClaimDocumentPath {
		t.Error("create_document without a path: ClaimDocumentPath unset")
	}
	d := Check(g, "Document", []byte(`{"op":"create_document","title":"t","path":"/a/b","scope":"user"}`))
	wantRefusal(t, d, RefuseOpNotGranted)
	if d.Name != "create_document:path" || !d.Removes {
		t.Errorf("create_document with a path: %+v", d)
	}
}

// Each argument is judged on its own: a call needs every qualified name its
// arguments imply, so one name cannot carry another argument past the grant.
func TestAppGrant_EveryQualifierIsNeeded(t *testing.T) {
	both := `{"op":"extract","path":"a","ocr":"auto","to":"workspace:w:out/","overwrite":true}`
	for _, names := range [][]string{{"extract:ocr"}, {"extract:overwrite"}, {"extract", "extract:ocr"}} {
		g := Grant{Tools: map[string][]string{"File": names}, ModelBudget: true, Workspace: "w"}
		wantRefusal(t, Check(g, "File", []byte(both)), RefuseOpNotGranted)
	}
	g := Grant{Tools: map[string][]string{"File": {"extract:ocr", "extract:overwrite"}}, ModelBudget: true, Workspace: "w"}
	d := Check(g, "File", []byte(both))
	if d.Refusal != nil || !slices.Equal(d.Names, []string{"extract:ocr", "extract:overwrite"}) || !d.Model || !d.Removes || d.ForceOCRNever {
		t.Errorf("both named: %+v", d)
	}
}

// import_md, import_canvas and File import make a document as
// create_document does: an explicit path re-points a name another document
// may hold, so it is named (:path, a removal); with none the default name
// is claimed, never re-pointed.
func TestAppGrant_ImportsNameTheirPathLikeCreateDocument(t *testing.T) {
	for _, tc := range []struct{ tool, op, pathKey string }{
		{"Document", "import_md", "path"},
		{"Document", "import_canvas", "path"},
		{"File", "import", "doc_path"},
	} {
		g := Grant{Tools: map[string][]string{tc.tool: {tc.op}}, Scopes: []string{"user"}}
		d := Check(g, tc.tool, []byte(`{"op":"`+tc.op+`","scope":"user","path":"a"}`))
		if tc.tool == "Document" {
			d = Check(g, tc.tool, []byte(`{"op":"`+tc.op+`","scope":"user","markdown":"# Budget"}`))
		}
		wantAllowed(t, d, tc.op)
		if !d.ClaimDocumentPath {
			t.Errorf("%s without a path: ClaimDocumentPath unset", tc.op)
		}
		in := `{"op":"` + tc.op + `","scope":"user","` + tc.pathKey + `":"/reports/q3"`
		if tc.tool == "File" {
			in += `,"path":"volume:inbox:a.md"`
		}
		d = Check(g, tc.tool, []byte(in+`}`))
		wantRefusal(t, d, RefuseOpNotGranted)
		if d.Name != tc.op+":path" || !d.Removes {
			t.Errorf("%s with a path: %+v, want %s:path, removes", tc.op, d, tc.op)
		}
		// With reimport too, both names.
		if tc.op != "import_canvas" {
			g.Tools[tc.tool] = []string{tc.op + ":path", tc.op + ":reimport"}
			d = Check(g, tc.tool, []byte(in+`,"reimport":true}`))
			if d.Refusal != nil || !slices.Equal(d.Names, []string{tc.op + ":reimport", tc.op + ":path"}) {
				t.Errorf("%s with a path and reimport: %+v", tc.op, d)
			}
		}
	}
}

// A program reaches its own workspace only: a workspace: reference anywhere in
// a File input that names a sibling, or one another run shared, is refused.
func TestAppGrant_FileReachesOnlyTheBoundWorkspace(t *testing.T) {
	g := Grant{Tools: map[string][]string{"File": {"copy", "extract", "checkout"}}, Scopes: []string{"user"}, Workspace: "ws_a"}
	for _, in := range []string{
		`{"op":"copy","from":"workspace:ws_b:secrets/key.txt","to":"workspace:ws_a:loot/"}`,
		`{"op":"copy","from":"workspace:ws_a:a.txt","to":"workspace:ws_b:a.txt"}`,
		`{"op":"copy","from":"workspace:ws_a@agent1:a.txt","to":"workspace:ws_a:a.txt"}`,
		`{"op":"extract","path":"workspace:ws_b:a.pdf"}`,
		`{"op":"checkout","under_path":"/kb","to":"workspace:ws_b:docs/"}`,
	} {
		wantRefusal(t, Check(g, "File", []byte(in)), RefuseWorkspaceNotBound)
	}
	wantAllowed(t, Check(g, "File", []byte(`{"op":"copy","from":"workspace:ws_a:a.txt","to":"workspace:ws_a:b.txt"}`)), "copy")
	unbound := Grant{Tools: g.Tools, Scopes: g.Scopes}
	wantRefusal(t, Check(unbound, "File", []byte(`{"op":"extract","path":"workspace:ws_a:a.pdf"}`)), RefuseWorkspaceNotBound)
}
