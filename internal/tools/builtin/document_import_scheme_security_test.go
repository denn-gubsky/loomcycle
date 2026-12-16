package builtin

// document_import_scheme_security_test.go — the import proposal is trusted only when
// import_scheme made it: an agent cannot write its mark, a marked chunk import_scheme did
// not record is not accepted as one, and accepting a real one moves and puts in force
// only the concepts it checked.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// TestOntologyGuard_AgentCannotWriteSchemeImportMark: the import proposal's mark is
// import_scheme's to write; an agent filing a proposed chunk carrying it is refused.
func TestOntologyGuard_AgentCannotWriteSchemeImportMark(t *testing.T) {
	e := newImportEnv(t)
	fields, _ := json.Marshal(map[string]any{schemeImportField: schemeImportMark{Scheme: e.subjectsEntry}})
	_, r := e.do(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.subjectsDoc+`","parent_id":"`+e.subjectsRoot+
		`","title":"Import into subjects","status":"proposed","fields":`+string(fields)+`}`)
	if !r.IsError || !strings.Contains(r.Text, schemeImportField) {
		t.Fatalf("an agent wrote the %s mark: %s", schemeImportField, r.Text)
	}
}

// TestAcceptSchemeImport_RefusesAMarkImportSchemeDidNotRecord: a chunk carrying the
// import mark that import_scheme did not file (written straight into the document, as
// an agent could before the document became a scheme document) is not an import: the
// accept refuses it and nothing is in force, and import_scheme does not file into it.
func TestAcceptSchemeImport_RefusesAMarkImportSchemeDidNotRecord(t *testing.T) {
	e := newImportEnv(t)
	fields, _ := json.Marshal(map[string]any{schemeImportField: schemeImportMark{Scheme: e.subjectsEntry}})
	forged := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.subjectsDoc+`","parent_id":"`+e.subjectsRoot+
		`","title":"Import into subjects","status":"proposed","fields":`+string(fields)+`}`)["id"].(string)
	member, _ := json.Marshal(map[string]any{conceptProposalField: conceptProposalMark{Notation: "X", Import: forged}})
	e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.subjectsDoc+`","parent_id":"`+forged+
		`","title":"Smuggled","status":"proposed","fields":`+string(member)+`}`)
	handled, _, err := e.d.AcceptSchemeProposal(e.opCtx, "tenant", forged, nil)
	if !handled || !errors.Is(err, ErrSchemeProposalInvalid) || !strings.Contains(err.Error(), "import_scheme") {
		t.Fatalf("accepting a forged import = handled %v, %v; want refused as not made by import_scheme", handled, err)
	}
	if s := schemeOf(e.tenantRead(t), "subjects"); s == nil || len(s.Concepts) != 0 {
		t.Fatalf("a forged import put concepts in force: %+v", s)
	}
	out := e.mustImport(t, "subjects", importOutline, true)
	if id, _ := out["import_chunk_id"].(string); id == forged || id == "" {
		t.Errorf("import_scheme filed into the forged import proposal (%v)", out["import_chunk_id"])
	}
}

// TestAcceptSchemeImport_LeavesAChunkSmuggledUnderTheImport: a proposed chunk an agent
// files under a real import proposal is no concept of the import: the accept neither
// puts it in force nor moves it.
func TestAcceptSchemeImport_LeavesAChunkSmuggledUnderTheImport(t *testing.T) {
	e := newImportEnv(t)
	container := e.mustImport(t, "subjects", importOutline, true)["import_chunk_id"].(string)
	smuggled := e.mustDo(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.subjectsDoc+`","parent_id":"`+container+
		`","title":"Smuggled","status":"proposed"}`)["id"].(string)
	if err := e.acceptAsRoute(t, container, true); err != nil {
		t.Fatalf("accept: %v", err)
	}
	row := e.row(t, smuggled)
	if row.Status != memrank.OntologyStatusProposed || row.ParentID != container {
		t.Errorf("the smuggled chunk is %q under %s after the accept; want it a proposal left under the import proposal %s",
			row.Status, row.ParentID, container)
	}
	if s := schemeOf(e.tenantRead(t), "subjects"); s == nil || len(s.Concepts) != 4 || conceptNamed(s, "Smuggled") != nil {
		t.Errorf("the scheme reads as %+v; want the 4 imported concepts only", s)
	}
}
