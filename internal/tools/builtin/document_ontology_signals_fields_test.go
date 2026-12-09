package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// fieldsOntologyMD has a class with a subclass (Invoice, CreditNote) for the field
// scan, and for near_duplicates: two classes of one word sharing an identity field
// and little else (Contract, Contracts), two of one word with nothing in common (Memo,
// Memos), two of one word overlapping by half (Note, Notes), a class and one whose @alt
// is its plural (Ticket, Issue), two relation kinds and two instances of one word.
const fieldsOntologyMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n" +
	"### Invoice\nA bill sent.\n- `total` number\n\n#### CreditNote\nA bill reversed.\n- `reason` text\n\n" +
	"### Contract\nAn agreement.\n- `number` text @identity\n- `party` text\n- `value` number\n\n" +
	"### Contracts\nAn agreement, again.\n- `number` text @identity\n- `signed` date\n- `region` text\n\n" +
	"### Memo\nA note sent.\n- `to` text\n- `from` text\n\n" +
	"### Memos\nA stock line.\n- `sku` text\n- `price` number\n\n" +
	"### Note\nA note.\n- `topic` text\n\n" +
	"### Notes\nNotes.\n- `topic` text\n- `author` text\n\n" +
	"### Ticket\nA support ticket.\n- `status` text\n\n" +
	"### Issue\n@alt tickets\nA reported issue.\n- `status` text\n\n" +
	"### organization\nAn organisation.\n\n" +
	"## Relations\n@section relations\n\n" +
	"### oversees\nOne body oversees another.\n\n### over_sees\nThe same, spelt apart.\n\n" +
	"## Instances\n@section instances\n\n" +
	"### Main Office\n@a organization\n\n### MainOffice\n@a organization\n"

// fieldValueMark is in every field value the tests write; no answer may carry it.
const fieldValueMark = "FIELD-VALUE-MARK"

func newFieldsFixture(t *testing.T, d *Document, base context.Context) *signalsFixture {
	t.Helper()
	grant := func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"tenant", "user", "agent"}}
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant", "user", "agent"}}
		rp.Tools = []string{"*"}
	}
	base = tools.UpdateRunPolicy(base, grant)
	op := tools.UpdateRunPolicy(installTenantOntology(t, d, base, fieldsOntologyMD, memrank.OntologyConfirmedStatus), grant)
	return &signalsFixture{t: t, d: d, op: op, user: base, tenantID: sqlScopeTenant(op),
		tenantDocs: map[string]bool{}, tenantChunks: map[string]bool{}, tenantEdges: map[string]bool{}, otherIDs: map[string]bool{}}
}

func fieldsOnBothTiers(t *testing.T, check func(t *testing.T, f *signalsFixture)) {
	t.Run("sqlite", func(t *testing.T) {
		d, ctx, _ := documentFixture(t)
		check(t, newFieldsFixture(t, d, ctx))
	})
	t.Run("postgres", func(t *testing.T) {
		d, ctx := pgDocumentOrSkip(t)
		check(t, newFieldsFixture(t, d, tools.WithAgentName(tools.WithRunIdentity(ctx,
			tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt"}), "doc-agent")))
	})
}

// plainDoc creates an untyped tenant document to hold typed chunks.
func (f *signalsFixture) plainDoc() string {
	f.t.Helper()
	out := f.exec(f.op, map[string]any{"op": "create_document", "scope": "tenant", "title": signalsTitleMark + " holder"})
	return out["document_id"].(string)
}

// typed adds n tenant chunks of class to a document, each with these fields.
func (f *signalsFixture) typed(docID, class string, n int, fields map[string]any) []string {
	f.t.Helper()
	var ids []string
	for i := 0; i < n; i++ {
		v := map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": docID,
			"title": signalsTitleMark + " part", "type": class, "body": signalsBodyMark}
		if fields != nil {
			v["fields"] = fields
		}
		ids = append(ids, f.exec(f.op, v)["id"].(string))
	}
	return ids
}

func (f *signalsFixture) fieldClass(s OntologySignals, class string) *UndeclaredFieldsClass {
	f.t.Helper()
	if s.UndeclaredFields == nil {
		f.t.Fatalf("undeclared_fields is missing")
	}
	for i := range s.UndeclaredFields.Classes {
		if s.UndeclaredFields.Classes[i].Class == class {
			return &s.UndeclaredFields.Classes[i]
		}
	}
	return nil
}

func undeclaredField(c *UndeclaredFieldsClass, name string) *UndeclaredField {
	if c == nil {
		return nil
	}
	for i := range c.Fields {
		if c.Fields[i].Name == name {
			return &c.Fields[i]
		}
	}
	return nil
}

func classPair(s OntologySignals, a, b string) *NearDuplicateClasses {
	if s.NearDuplicates == nil {
		return nil
	}
	for i := range s.NearDuplicates.Classes {
		p := &s.NearDuplicates.Classes[i]
		if (p.Retire.Class == a && p.MergeInto.Class == b) || (p.Retire.Class == b && p.MergeInto.Class == a) {
			return p
		}
	}
	return nil
}

// TestOntologySignals_UndeclaredFieldIsCountedAndTyped — fields carried by enough of a
// class's sample, in enough documents, are listed with their counts and an inferred
// type; one below the chunk floor and one in a single document are not.
func TestOntologySignals_UndeclaredFieldIsCountedAndTyped(t *testing.T) {
	fieldsOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		a, b := f.plainDoc(), f.plainDoc()
		carried := map[string]any{"total": 5, "currency": fieldValueMark + " EUR", "issued_on": "2026-01-02",
			"ref_no": "12", "code": 7}
		f.typed(a, "Invoice", 3, carried)
		f.typed(b, "Invoice", 2, carried)
		f.typed(b, "Invoice", 1, map[string]any{"total": 1, "currency": "USD", "issued_on": "2026-02-03T10:00:00Z",
			"ref_no": 3.5, "code": "A1"})
		f.typed(a, "Invoice", 4, map[string]any{"total": 1, "note": "x"})
		f.typed(b, "Invoice", 6, map[string]any{"solo": "y"}) // 6 chunks, one document
		s, _ := f.maintain(signalUndeclaredFields)
		u := s.UndeclaredFields
		if u == nil || !u.Complete || u.Truncated {
			t.Fatalf("undeclared_fields = %+v, want a complete scan", u)
		}
		c := f.fieldClass(s, "Invoice")
		if c == nil || c.Rows != 16 || c.Sampled != 16 || c.ChunkID != f.ontologyChunk("Invoice") {
			t.Fatalf("Invoice = %+v, want 16 rows sampled under its entry", c)
		}
		for name, typ := range map[string]string{"currency": "text", "issued_on": "date", "ref_no": "number", "code": "text"} {
			got := undeclaredField(c, name)
			if got == nil || got.Type != typ || got.Chunks != 6 || got.Documents != 2 {
				t.Errorf("%s = %+v, want a %s field on 6 chunks in 2 documents (%+v)", name, got, typ, c.Fields)
			}
		}
		for _, name := range []string{"note", "solo"} {
			if undeclaredField(c, name) != nil {
				t.Errorf("%s is listed below the floor: %+v", name, c.Fields)
			}
		}
		if len(c.Fields) != 4 {
			t.Errorf("fields = %+v, want the four carried ones", c.Fields)
		}
	})
}

// TestOntologySignals_DeclaredFieldIsNotListed — a field the class declares (in any
// case), and one a subclass inherits, are not listed; a field the subclass does not
// declare beside them is.
func TestOntologySignals_DeclaredFieldIsNotListed(t *testing.T) {
	fieldsOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		a, b := f.plainDoc(), f.plainDoc()
		for _, doc := range []string{a, b} {
			f.typed(doc, "Invoice", 3, map[string]any{"total": 1, "Total": 2})
			f.typed(doc, "CreditNote", 3, map[string]any{"total": 1, "reason": "r", "memo_ref": "m"})
		}
		s, _ := f.maintain(signalUndeclaredFields)
		if c := f.fieldClass(s, "Invoice"); c != nil {
			t.Errorf("Invoice lists its own declared field: %+v", c)
		}
		c := f.fieldClass(s, "CreditNote")
		if c == nil || len(c.Fields) != 1 || c.Fields[0].Name != "memo_ref" {
			t.Errorf("CreditNote = %+v, want memo_ref alone (total is inherited, reason its own)", c)
		}
	})
}

// TestOntologySignals_ReservedFieldIsNotListed — the fields the runtime writes on a
// chunk itself are never listed, however many chunks carry them; a field beside them
// is.
func TestOntologySignals_ReservedFieldIsNotListed(t *testing.T) {
	fieldsOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		fields := map[string]any{"currency": "c"}
		for _, name := range RuntimeChunkFields {
			fields[name] = "kept"
		}
		raw, _ := json.Marshal(fields)
		_, mscope, err := f.d.ontologyTenantKey(f.op)
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range []string{f.plainDoc(), f.plainDoc()} {
			for _, id := range f.typed(doc, "Invoice", 3, nil) {
				// As the runtime writes them: past the tool's own guards on these fields.
				if err := f.d.writeBody(f.op, mscope, f.key("tenant"), id, "Invoice", signalsBodyMark, raw); err != nil {
					t.Fatal(err)
				}
			}
		}
		s, _ := f.maintain(signalUndeclaredFields)
		c := f.fieldClass(s, "Invoice")
		if c == nil || len(c.Fields) != 1 || c.Fields[0].Name != "currency" || c.Fields[0].Chunks != 6 {
			t.Errorf("Invoice = %+v, want currency alone on 6 chunks", c)
		}
		for _, name := range []string{"classification", "principal", "provenance", "merged_into", "_remote", "aliases"} {
			if !runtimeChunkField(name) {
				t.Errorf("%s is not a runtime field", name)
			}
		}
	})
}

// TestOntologySignals_DocumentColorFieldsAreNotListed — color_enabled and
// color_scheme are a document's display palette (RFC BN): the runtime reads them off
// the root chunk and returns them, the Web UI and doc/colorizer write them. A class
// whose documents carry a palette is not asked to declare it; a field beside it
// still is. The live maintain report on a tenant with colorized documents listed the
// pair on every class and nothing else.
func TestOntologySignals_DocumentColorFieldsAreNotListed(t *testing.T) {
	fieldsOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		fields := map[string]any{
			"currency":      "c",
			"color_enabled": true,
			"color_scheme":  map[string]any{"doc.Invoice.draft": "#f5e6a8"},
		}
		for _, doc := range []string{f.plainDoc(), f.plainDoc()} {
			f.typed(doc, "Invoice", 3, fields)
		}
		s, _ := f.maintain(signalUndeclaredFields)
		c := f.fieldClass(s, "Invoice")
		if c == nil || len(c.Fields) != 1 || c.Fields[0].Name != "currency" || c.Fields[0].Chunks != 6 {
			t.Errorf("Invoice = %+v, want currency alone on 6 chunks", c)
		}
	})
}

// TestOntologySignals_ImageAssetFieldsAreNotListed — the fields set_asset writes on
// a chunk (kind, media_type, size, filename) are the runtime's, so a class whose
// chunks carry them, here through an image re-typed to the class, is not asked to
// declare them; a field beside them still is.
func TestOntologySignals_ImageAssetFieldsAreNotListed(t *testing.T) {
	fieldsOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		png := base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0xff, 0xfe, 0x01})
		for _, doc := range []string{f.plainDoc(), f.plainDoc()} {
			for _, id := range f.typed(doc, "Invoice", 3, map[string]any{"currency": "c"}) {
				f.exec(f.op, map[string]any{"op": "set_asset", "scope": "tenant", "id": id,
					"media_type": "image/png", "data": png, "filename": "scan.png"})
				got := f.exec(f.op, map[string]any{"op": "get_chunk", "scope": "tenant", "id": id})
				f.exec(f.op, map[string]any{"op": "update_chunk", "scope": "tenant", "id": id,
					"type": "Invoice", "revision": got["revision"]})
			}
		}
		s, _ := f.maintain(signalUndeclaredFields)
		c := f.fieldClass(s, "Invoice")
		if c == nil || len(c.Fields) != 1 || c.Fields[0].Name != "currency" || c.Fields[0].Chunks != 6 {
			t.Errorf("Invoice = %+v, want currency alone on 6 chunks", c)
		}
		for _, name := range []string{"kind", "media_type", "size", "filename"} {
			if !runtimeChunkField(name) {
				t.Errorf("%s is not a runtime field", name)
			}
		}
	})
}

// TestOntologySignals_ScanReadsAtMostTheSample — of a class with more chunks than the
// sample, only the newest are read: a field on older chunks is counted only where the
// newest carry it.
func TestOntologySignals_ScanReadsAtMostTheSample(t *testing.T) {
	fieldsOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		a, b := f.plainDoc(), f.plainDoc()
		// Ten older chunks, then the sample: a quarter carrying legacy, in both documents.
		f.typed(a, "Invoice", 5, map[string]any{"legacy": "x"})
		f.typed(b, "Invoice", 5, map[string]any{"legacy": "x"})
		quarter := fieldScanSample / 4
		f.typed(a, "Invoice", quarter/2, map[string]any{"legacy": "x", "recent": "y"})
		f.typed(b, "Invoice", quarter-quarter/2, map[string]any{"legacy": "x", "recent": "y"})
		f.typed(b, "Invoice", fieldScanSample-quarter, map[string]any{"recent": "y"})
		s, _ := f.maintain(signalUndeclaredFields)
		c := f.fieldClass(s, "Invoice")
		if c == nil || c.Rows != fieldScanSample+10 || c.Sampled != fieldScanSample {
			t.Fatalf("Invoice = %+v, want %d rows of which %d sampled", c, fieldScanSample+10, fieldScanSample)
		}
		if got := undeclaredField(c, "legacy"); got == nil || got.Chunks != quarter || got.Documents != 2 {
			t.Errorf("legacy = %+v, want %d chunks in 2 documents: the older ten are past the sample", got, quarter)
		}
		if got := undeclaredField(c, "recent"); got == nil || got.Chunks != fieldScanSample {
			t.Errorf("recent = %+v, want on all %d sampled chunks", got, fieldScanSample)
		}
	})
}

// TestOntologySignals_ReturnsNoFieldValue — with both P7.8 signals, the answer carries
// no field value, identity values included, and no title or body.
func TestOntologySignals_ReturnsNoFieldValue(t *testing.T) {
	fieldsOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		a, b := f.plainDoc(), f.plainDoc()
		marked := map[string]any{"currency": fieldValueMark + "-1", "issued_on": fieldValueMark + "-2"}
		f.typed(a, "Invoice", 3, marked)
		f.typed(b, "Invoice", 3, marked)
		f.typed(a, "Contract", 1, map[string]any{"number": fieldValueMark + "-ID", "party": fieldValueMark + "-P"})
		f.typed(b, "Contracts", 1, map[string]any{"number": fieldValueMark + "-ID", "region": fieldValueMark + "-R"})
		s, text := f.maintain(signalUndeclaredFields, signalNearDuplicates)
		if undeclaredField(f.fieldClass(s, "Invoice"), "currency") == nil || classPair(s, "Contract", "Contracts") == nil {
			t.Fatalf("the fixture lists nothing to look at: %s", text)
		}
		low := strings.ToLower(text)
		for _, mark := range []string{fieldValueMark, signalsTitleMark, signalsBodyMark} {
			if strings.Contains(low, strings.ToLower(mark)) {
				t.Errorf("the answer carries %s: %s", mark, text)
			}
		}
	})
}

// TestOntologySignals_NearDuplicateClassesAreListedWithCollisions — two classes of one
// word whose field sets barely overlap are not a pair until they share an identity
// value; then they are, with the collision counted and the class more rests on as the
// survivor. A class and the one whose @alt is its plural are a pair by alt. Relation
// and instance pairs are listed by name.
func TestOntologySignals_NearDuplicateClassesAreListedWithCollisions(t *testing.T) {
	fieldsOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		a, b := f.plainDoc(), f.plainDoc()
		f.typed(a, "Contract", 1, map[string]any{"number": "A-1"})
		f.typed(b, "Contract", 1, map[string]any{"number": "A-2"})
		f.typed(b, "Contract", 1, map[string]any{"number": "A-3"})
		f.typed(b, "Contracts", 1, map[string]any{"number": "B-1"})
		s, _ := f.maintain(signalNearDuplicates)
		if p := classPair(s, "Contract", "Contracts"); p != nil {
			t.Fatalf("Contract and Contracts overlap by a fifth and share no identity, and are listed: %+v", p)
		}
		f.typed(a, "Contracts", 1, map[string]any{"number": "a-1"})
		f.typed(a, "Ticket", 1, nil)
		f.typed(b, "Issue", 1, nil)
		s, text := f.maintain(signalNearDuplicates)
		n := s.NearDuplicates
		if n == nil || !n.Complete {
			t.Fatalf("near_duplicates = %+v, want a complete count", n)
		}
		p := classPair(s, "Contract", "Contracts")
		if p == nil || p.IdentityCollisions != 1 || p.Match != "name" || p.FieldOverlap != 0.2 {
			t.Fatalf("Contract/Contracts = %+v, want a name pair with one collision and overlap 0.2 (%s)", p, text)
		}
		if p.MergeInto.Class != "Contract" || p.MergeInto.ChunkID != f.ontologyChunk("Contract") ||
			p.Retire.ChunkID != f.ontologyChunk("Contracts") || p.MergeInto.Rows != 3 || p.Retire.Rows != 2 {
			t.Errorf("pair = %+v, want Contracts (2 rows) retired into Contract (3 rows)", p)
		}
		if p.MergeInto.Dependents <= p.Retire.Dependents || p.Retire.Dependents == 0 {
			t.Errorf("dependents = %d into %d, want the survivor to have more, and both some", p.Retire.Dependents, p.MergeInto.Dependents)
		}
		if q := classPair(s, "Ticket", "Issue"); q == nil || q.Match != "alt" || q.FieldOverlap != 1 || q.IdentityCollisions != 0 {
			t.Errorf("Ticket/Issue = %+v, want an alt pair overlapping wholly", q)
		}
		over, apart := f.ontologyChunk("oversees"), f.ontologyChunk("over_sees")
		if len(n.Relations) != 1 || !samePair(n.Relations[0], over, apart) {
			t.Errorf("relations = %+v, want oversees and over_sees", n.Relations)
		}
		one, two := f.ontologyChunk("Main Office"), f.ontologyChunk("MainOffice")
		if len(n.Instances) != 1 || !samePair(n.Instances[0], one, two) {
			t.Errorf("instances = %+v, want the two Main Offices", n.Instances)
		}
	})
}

func samePair(p NearDuplicatePair, a, b string) bool {
	return p.Match == "name" && ((p.A == a && p.B == b) || (p.A == b && p.B == a))
}

// TestOntologySignals_SameNameDifferentFieldsIsNotListed — two classes of one word
// with no field in common and no shared identity are not a pair, nor is a pair of
// which one side has no tenant row; a pair overlapping by half beside them is.
func TestOntologySignals_SameNameDifferentFieldsIsNotListed(t *testing.T) {
	fieldsOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		a, b := f.plainDoc(), f.plainDoc()
		f.typed(a, "Memo", 2, map[string]any{"to": "x"})
		f.typed(b, "Memos", 2, map[string]any{"sku": "y"})
		f.typed(a, "Ticket", 1, nil) // Issue has no row
		f.typed(a, "Note", 1, nil)
		f.typed(b, "Notes", 1, nil)
		s, text := f.maintain(signalNearDuplicates)
		for _, pair := range [][2]string{{"Memo", "Memos"}, {"Ticket", "Issue"}} {
			if p := classPair(s, pair[0], pair[1]); p != nil {
				t.Errorf("%s/%s is listed: %+v", pair[0], pair[1], p)
			}
		}
		if p := classPair(s, "Note", "Notes"); p == nil || p.FieldOverlap != 0.5 {
			t.Errorf("Note/Notes = %+v, want listed at overlap 0.5 (%s)", p, text)
		}
		if len(s.NearDuplicates.Classes) != 1 {
			t.Errorf("classes = %+v, want Note/Notes alone", s.NearDuplicates.Classes)
		}
	})
}
