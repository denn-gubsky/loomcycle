package builtin

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC IO A1 §5: a program changes nothing of the tenant ontology, by any
// Document op that can change or remove a chunk or document, on the main
// ontology document or a scheme document. Each call is refused with the
// program's own code; the same call from an ordinary run meets only the
// checks it meets today, and a program still writes an ordinary document.
func TestExecuteApp_NoDocumentOpChangesTheTenantOntology(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	ontConcept := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.section+
		`","title":"spare","body":"A spare entry."}`)["id"].(string)
	note := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.other+`","title":"n","body":"x"}`)["id"].(string)
	md, _ := json.Marshal("## Smuggled\n")
	rev := func(id string) int { return e.revision(t, id) }

	type call struct{ name, req string }
	var calls []call
	for _, target := range []struct{ what, doc, root, chunk string }{
		{"the ontology", e.ontology, e.ontRoot, ontConcept},
		{"a scheme document", e.schemeDoc, e.schemeRoot, e.concept},
	} {
		c, doc := target.chunk, target.doc
		add := func(name, req string) { calls = append(calls, call{name + " (" + target.what + ")", req}) }
		add("update_chunk", fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":"%s","body":"changed","revision":%d}`, c, rev(c)))
		add("delete_chunk", `{"op":"delete_chunk","scope":"tenant","id":"`+c+`"}`)
		add("move_chunk", `{"op":"move_chunk","scope":"tenant","id":"`+c+`","new_parent_id":"`+target.root+`"}`)
		add("move_chunk into", `{"op":"move_chunk","scope":"tenant","id":"`+note+`","new_parent_id":"`+c+`"}`)
		add("reorder_chunk", `{"op":"reorder_chunk","scope":"tenant","id":"`+c+`","after_id":""}`)
		add("create_chunk", `{"op":"create_chunk","scope":"tenant","document_id":"`+doc+`","parent_id":"`+target.root+`","title":"Live","body":""}`)
		add("supersede_chunk", `{"op":"supersede_chunk","scope":"tenant","id":"`+note+`","supersedes_id":"`+c+`"}`)
		add("set_annotation", `{"op":"set_annotation","scope":"tenant","id":"`+doc+`","abstract":"x"}`)
		add("delete_annotation", `{"op":"delete_annotation","scope":"tenant","id":"`+doc+`"}`)
		add("set_annotation by document_id", `{"op":"set_annotation","scope":"tenant","document_id":"`+doc+`","abstract":"x"}`)
		add("delete_annotation by document_id", `{"op":"delete_annotation","scope":"tenant","document_id":"`+doc+`"}`)
		add("import_md under a parent", `{"op":"import_md","scope":"tenant","parent_id":"`+c+`","markdown":`+string(md)+`}`)
		add("upsert_chunk about", `{"op":"upsert_chunk","scope":"tenant","natural_key":"k:about","title":"x","body":"x","about_ids":["`+c+`"]}`)
		add("add_tags", `{"op":"add_tags","scope":"tenant","id":"`+c+`","tags":["x"]}`)
		add("remove_tags", `{"op":"remove_tags","scope":"tenant","id":"`+doc+`","tags":["x"]}`)
		add("define_type", `{"op":"define_type","scope":"tenant","document_id":"`+doc+`","name":"T","fields":[]}`)
		add("set_path", `{"op":"set_path","scope":"tenant","id":"`+doc+`","path":"/kb/elsewhere"}`)
		add("set_asset", `{"op":"set_asset","scope":"tenant","id":"`+c+`"}`)
		add("import_md reimport", `{"op":"import_md","scope":"tenant","document_id":"`+doc+`","markdown":`+string(md)+`}`)
		add("delete_document", `{"op":"delete_document","scope":"tenant","id":"`+doc+`"}`)
		add("move_documents", `{"op":"move_documents","scope":"tenant","document_ids":["`+doc+`"],"to_scope":"user","dry_run":true}`)
		add("copy_documents", `{"op":"copy_documents","scope":"tenant","document_ids":["`+doc+`"],"to_scope":"tenant","path_map":{"/":"/copy/"},"dry_run":true}`)
		add("link_chunks from", `{"op":"link_chunks","scope":"tenant","from_id":"`+c+`","to_id":"`+note+`","kind":"related"}`)
		add("unlink_chunks", `{"op":"unlink_chunks","scope":"tenant","from_id":"`+c+`","to_id":"`+note+`","kind":"related"}`)
	}
	calls = append(calls,
		call{"delete_document by path", `{"op":"delete_document","scope":"tenant","path":"` + memrank.OntologyPath + `"}`},
		call{"upsert_chunk into the ontology", `{"op":"upsert_chunk","scope":"tenant","document_id":"` + e.ontology + `","natural_key":"k:x","title":"x","body":"x"}`},
	)

	names := map[string][]string{"Document": {}}
	for _, op := range []string{"update_chunk", "delete_chunk", "move_chunk", "reorder_chunk", "create_chunk", "supersede_chunk",
		"set_annotation", "delete_annotation", "add_tags", "remove_tags", "define_type", "set_path", "set_asset",
		"import_md", "import_md:reimport", "delete_document", "move_documents", "copy_documents", "link_chunks",
		"unlink_chunks", "upsert_chunk"} {
		names["Document"] = append(names["Document"], op)
	}
	grant := appgrant.Grant{Tools: names, Scopes: []string{"tenant", "user"}}

	for _, c := range calls {
		_, r := e.do(t, appCtx(e.agentCtx, grant, "Document", c.req), c.req)
		if !r.IsError || appCode(t, r) != appgrant.RefuseOpForbidden {
			t.Errorf("a program's %s = %s, want refused %s", c.name, r.Text, appgrant.RefuseOpForbidden)
		}
		if _, r := e.do(t, e.agentCtx, c.req); appCode(t, r) == appgrant.RefuseOpForbidden {
			t.Errorf("an ordinary run's %s met the program's refusal: %s", c.name, r.Text)
		}
	}

	// What the guard is not for: a program writes an ordinary tenant document,
	// and files a placement from it into a concept.
	app := appCtx(e.agentCtx, grant, "Document", `{}`)
	for _, req := range []string{
		`{"op":"create_chunk","scope":"tenant","document_id":"` + e.other + `","title":"note","body":"x"}`,
		fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":"%s","body":"edited","revision":%d}`, note, rev(note)),
		`{"op":"link_chunks","scope":"tenant","from_id":"` + note + `","to_id":"` + e.concept + `","kind":"related"}`,
	} {
		if _, r := e.do(t, app, req); appCode(t, r) == appgrant.RefuseOpForbidden {
			t.Errorf("a program's ordinary write was refused as an ontology change: %s -> %s", req, r.Text)
		}
	}
}

// A move into the tenant scope keeps each document's id, and a document under
// an id a scheme entry references becomes a scheme document: a program may not
// move one in.
func TestExecuteApp_MoveIntoTheTenantScopeCannotFillAReferencedSchemeID(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	user := e.mustDo(t, e.agentCtx, `{"op":"create_document","scope":"user","title":"Mine","path":"/mine"}`)["document_id"].(string)
	plain := e.mustDo(t, e.agentCtx, `{"op":"create_document","scope":"user","title":"Plain","path":"/plain"}`)["document_id"].(string)
	body, _ := json.Marshal("Waits for its document.\n@origin adopted\n@document " + user + "\n")
	e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.section+
		`","title":"waiting","body":`+string(body)+`}`)
	grant := appgrant.Grant{Tools: map[string][]string{"Document": {"move_documents"}}, Scopes: []string{"tenant", "user"}}
	move := func(id string) string {
		return `{"op":"move_documents","scope":"user","document_ids":["` + id + `"],"to_scope":"tenant","dry_run":true}`
	}
	if _, r := e.do(t, appCtx(e.agentCtx, grant, "Document", move(user)), move(user)); !r.IsError || appCode(t, r) != appgrant.RefuseOpForbidden {
		t.Errorf("a program's move of a referenced id into the tenant = %s", r.Text)
	}
	if _, r := e.do(t, appCtx(e.agentCtx, grant, "Document", move(plain)), move(plain)); appCode(t, r) == appgrant.RefuseOpForbidden {
		t.Errorf("a program's move of an unreferenced document was refused as an ontology change: %s", r.Text)
	}
}

// Every Document op a grant may name that can change content is listed in
// appWriteOps: the guard refuses one that is not.
func TestAppWriteOps_CoverEveryGrantableWriteOp(t *testing.T) {
	ops := appgrant.GrantableOps("Document")
	if len(ops) == 0 {
		t.Fatal("no Document ops in the grant tables")
	}
	for _, op := range ops {
		_, listed := appWriteOps[op]
		if appgrant.DocumentOpChangesContent(op) && !listed {
			t.Errorf("Document %s can change content but is not in appWriteOps", op)
		}
		if listed && !appgrant.DocumentOpChangesContent(op) {
			t.Errorf("appWriteOps lists %s, which changes no content", op)
		}
	}
	for op := range appWriteOps {
		if !slices.Contains(ops, op) {
			t.Errorf("appWriteOps lists %s, which no grant may name", op)
		}
	}
}

// A content-changing op not in appWriteOps is refused to a program, in any
// scope, and left alone for an ordinary run.
func TestExecuteApp_AWriteOpNotListedIsRefused(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	const in = `{"op":"judge_statements","scope":"user","judgements":[{"id":"s1","verdict":"accept"}]}`
	grant := appgrant.Grant{Tools: map[string][]string{"Document": {"get_chunk"}}, Scopes: []string{"user"}}
	if _, r := docExec(t, d, appCtx(ctx, grant, "Document", in), in); !r.IsError || appCode(t, r) != appgrant.RefuseOpForbidden {
		t.Errorf("a program's judge_statements = %s, want refused", r.Text)
	}
	if _, r := docExec(t, d, ctx, in); appCode(t, r) == appgrant.RefuseOpForbidden {
		t.Errorf("an ordinary run's judge_statements met the program's refusal: %s", r.Text)
	}
}

// Every field of docInput named like a reference is judged by the guard, nested
// ones included; the only reference-named fields it leaves are listed here with
// why. A field added later is judged by default (appRefKindOf goes by name), so
// this fails only on a reference-named field the walk cannot read (a map, say).
func TestAppInputRefs_ReadEveryReferenceField(t *testing.T) {
	notRead := map[string]string{
		"path_map": "renames only the documents the call names (judged by id and path); see the file comment of document_app_ontology.go",
	}
	looksLikeRef := func(name string) bool {
		return name == "id" || name == "about" || strings.Contains(name, "_id") || strings.Contains(name, "path") ||
			strings.Contains(name, "natural_key") || strings.Contains(name, "work_key")
	}
	var walk func(rt reflect.Type, prefix string, seen map[reflect.Type]bool)
	walk = func(rt reflect.Type, prefix string, seen map[reflect.Type]bool) {
		for rt.Kind() == reflect.Pointer || rt.Kind() == reflect.Slice || rt.Kind() == reflect.Array {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct || seen[rt] {
			return
		}
		seen[rt] = true
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				continue
			}
			ft := f.Type
			for ft.Kind() == reflect.Pointer || ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				walk(f.Type, prefix+name+".", seen)
				continue
			}
			if !looksLikeRef(name) {
				continue
			}
			full := prefix + name
			readable := ft.Kind() == reflect.String && appRefKindOf(name) != appRefNone
			if _, ok := notRead[full]; ok == readable {
				t.Errorf("docInput field %s (%s): read by the guard %v, listed as not read %v", full, f.Type, readable, ok)
			}
		}
	}
	walk(reflect.TypeOf(docInput{}), "", map[reflect.Type]bool{})
}

// The guard reads every field the other target extractions read: the cut-id
// check (document_cutid.go) and the access-control target resolution
// (guardDocumentACL, document_acl.go). Read from their source, so a field
// added to either is checked here.
func TestAppInputRefs_CoverTheCutIDAndACLTargetFields(t *testing.T) {
	jsonOf := map[string]string{}
	rt := reflect.TypeOf(docInput{})
	for i := 0; i < rt.NumField(); i++ {
		name, _, _ := strings.Cut(rt.Field(i).Tag.Get("json"), ",")
		jsonOf[rt.Field(i).Name] = name
	}
	body := func(file, fn string) string {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		i := strings.Index(s, fn)
		if i < 0 {
			t.Fatalf("%s not found in %s", fn, file)
		}
		return s[i : i+strings.Index(s[i:], "\n}\n")]
	}
	field := regexp.MustCompile(`\bin\.([A-Z]\w*)`)
	for _, src := range []struct{ file, fn string }{
		{"document_cutid.go", "func refuseCutIDs("},
		{"document_acl.go", "func (d *Document) guardDocumentACL("},
	} {
		for _, m := range field.FindAllStringSubmatch(body(src.file, src.fn), -1) {
			name := jsonOf[m[1]]
			if name == "" {
				continue // not a docInput field (Op, Across)
			}
			if appRefKindOf(name) == appRefNone && name != "op" && name != "across_scopes" && name != "release" && name != "sql" {
				t.Errorf("%s reads in.%s (%q), which the guard does not judge", src.fn, m[1], name)
			}
		}
	}
}

// import_md with reimport names the document it replaces by work_key alone:
// a work key held by a scheme document reaches it, and the program's guard
// judges it as the document. (The ontology guard refuses a reimport onto the
// ontology too, with its own answer; the program's is asked first, and of
// every op that carries a work key.)
func TestAppOntologyWriteRefusal_JudgesAWorkKey(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	key, _, err := e.d.resolveScope(e.opCtx, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.d.exec(e.opCtx, key, `UPDATE chunks SET work_key = ? WHERE id = ?`, "plan:file", e.schemeRoot); err != nil {
		t.Fatal(err)
	}
	in := docInput{Op: "import_md", Scope: "tenant", Reimport: true, WorkKey: "plan:file", Markdown: "# Smuggled\n"}
	app := appCtx(e.agentCtx, appgrant.Grant{Tools: map[string][]string{"Document": {"import_md:reimport"}}, Scopes: []string{"tenant"}}, "Document", `{}`)
	if r := e.d.appOntologyWriteRefusal(app, key, in); r == nil || appCode(t, *r) != appgrant.RefuseOpForbidden {
		t.Errorf("a program's reimport by a scheme document's work key = %+v, want refused %s", r, appgrant.RefuseOpForbidden)
	}
	in.WorkKey = "plan:other"
	if r := e.d.appOntologyWriteRefusal(app, key, in); r != nil {
		t.Errorf("a work key no ontology document holds was refused: %s", r.Text)
	}
}

// upsert_chunk with no natural_key derives one from its class's identity, and
// reaches the chunk holding it wherever it is: a derived key held in the
// ontology is judged as one passed.
func TestAppOntologyWriteRefusal_JudgesAnUpsertsDerivedKey(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	opCtx := installTenantOntology(t, d, ctx, typedOntologyMD, memrank.OntologyConfirmedStatus)
	read, err := d.OntologyTermsFromTree(opCtx, "tenant", memrank.OntologyPath)
	if err != nil || read.DocumentID == "" {
		t.Fatalf("ontology: %v %+v", err, read)
	}
	held := `{"op":"upsert_chunk","scope":"tenant","document_id":"` + read.DocumentID + `","title":"Art. 9","type":"Provision","body":"x","fields":{"anchor":"art-9"}}`
	if out, r := docExec(t, d, opCtx, held); r.IsError || out["natural_key"] != "provision:art-9" {
		t.Fatalf("the operator's upsert into the ontology: %v %s", out, r.Text)
	}
	other, r := docExec(t, d, opCtx, `{"op":"create_document","scope":"tenant","title":"Notes","path":"/kb/notes"}`)
	if r.IsError {
		t.Fatal(r.Text)
	}
	key, _, err := d.resolveScope(opCtx, "tenant")
	if err != nil {
		t.Fatal(err)
	}
	in := docInput{Op: "upsert_chunk", Scope: "tenant", DocumentID: asStr(other["document_id"]), Title: "Art. 9", Type: "Provision",
		Body: "changed", Fields: json.RawMessage(`{"anchor":"art-9"}`)}
	app := appCtx(opCtx, appgrant.Grant{Tools: map[string][]string{"Document": {"upsert_chunk"}}, Scopes: []string{"tenant"}}, "Document", `{}`)
	if r := d.appOntologyWriteRefusal(app, key, in); r == nil || appCode(t, *r) != appgrant.RefuseOpForbidden {
		t.Errorf("a program's upsert whose derived key the ontology holds = %+v, want refused %s", r, appgrant.RefuseOpForbidden)
	}
	in.Fields = json.RawMessage(`{"anchor":"art-10"}`)
	if r := d.appOntologyWriteRefusal(app, key, in); r != nil {
		t.Errorf("an upsert whose derived key nobody holds was refused: %s", r.Text)
	}
}
