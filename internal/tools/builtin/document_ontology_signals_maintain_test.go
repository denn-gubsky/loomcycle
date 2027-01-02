package builtin

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// signalsGolden is the answer of ontology_signals with no signals over the P6.1 fixture
// (newSignalsFixture), ids and fingerprints replaced. It was taken from main before
// signals existed (0102852ef), so a change to the default answer, which every GET
// /v1/_ontology carries, shows here.
const signalsGolden = `{"ontology":{"document_id":"<id>","confirmed":true,"fingerprint":"<fingerprint>"},"complete":true,"scopes_counted":2,"scopes_skipped":0,` +
	`"undeclared_types":[{"type":"memo","population":"document","n":5,"tenant_scope":3,"other_scopes":2,"documents":5,"sample":[{"document_id":"<id>"},{"document_id":"<id>"},{"document_id":"<id>"}],"proposal":""},` +
	`{"type":"clause","population":"chunk","n":2,"tenant_scope":2,"other_scopes":0,"documents":1,"sample":[{"chunk_id":"<id>","document_id":"<id>"},{"chunk_id":"<id>","document_id":"<id>"}],"proposal":""},` +
	`{"type":"gadget","population":"fact","n":2,"tenant_scope":0,"other_scopes":2,"documents":1,"sample":[],"proposal":""}],` +
	`"undeclared_kinds":[{"kind":"supervises","n":7,"by_status":{"asserted":1,"proposed":6},"tenant_scope":3,"other_scopes":4,"ends":[{"from":"","to":"","n":4},{"from":"clause","to":"clause","n":2},{"from":"memo","to":"clause","n":1}],"sample":["<id>","<id>","<id>"],"proposal":""}],` +
	`"invalid_ends":[{"kind":"cites","from":"clause","to":"memo","n":2,"domain":["Provision"],"range":["Provision"],"sample":["<id>","<id>"]}],"truncated":[]}`

var signalsIDPattern = regexp.MustCompile(`[0-9a-f]{64}|[0-9a-f]{32}`)

// normaliseSignals replaces every id and fingerprint in an answer with a placeholder.
func normaliseSignals(text string) string {
	return signalsIDPattern.ReplaceAllStringFunc(text, func(s string) string {
		if len(s) == 64 {
			return "<fingerprint>"
		}
		return "<id>"
	})
}

// maintainOntologyMD has one instanced class (organization, by Head Office), classes
// and relation kinds nothing uses yet, a locked class, a class with a subclass, and a
// class named like a seed one (organization itself).
const maintainOntologyMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n" +
	"### organization\nAn organisation the tenant deals with.\n\n" +
	"### team\nA group of people; no instance is one.\n\n" +
	"### committee\nA standing committee.\n\n" +
	"### board\nA board.\n\n" +
	"### regulator\n@locked\nA regulator.\n\n" +
	"### Provision\nA rule.\n\n#### Article\n\n" +
	"## Relations\n@section relations\n\n" +
	"### oversees\nOne body oversees another.\n\n" +
	"### chairs\nA person chairs a body.\n\n" +
	"## Instances\n@section instances\n\n" +
	"### Head Office\n@a organization\n@alt HQ\n"

// newMaintainFixture is a tenant with maintainOntologyMD confirmed and no corpus.
func newMaintainFixture(t *testing.T, d *Document, base context.Context) *signalsFixture {
	t.Helper()
	grant := func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"tenant", "user", "agent"}}
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant", "user", "agent"}}
		rp.Tools = []string{"*"}
	}
	base = tools.UpdateRunPolicy(base, grant)
	op := tools.UpdateRunPolicy(installTenantOntology(t, d, base, maintainOntologyMD, memrank.OntologyConfirmedStatus), grant)
	return &signalsFixture{t: t, d: d, op: op, user: base, tenantID: sqlScopeTenant(op),
		tenantDocs: map[string]bool{}, tenantChunks: map[string]bool{}, tenantEdges: map[string]bool{}, otherIDs: map[string]bool{}}
}

// maintainOnBothTiers runs a check against newMaintainFixture on sqlite and, where the
// aux database is set, on postgres.
func maintainOnBothTiers(t *testing.T, check func(t *testing.T, f *signalsFixture)) {
	t.Run("sqlite", func(t *testing.T) {
		d, ctx, _ := documentFixture(t)
		check(t, newMaintainFixture(t, d, ctx))
	})
	t.Run("postgres", func(t *testing.T) {
		d, ctx := pgDocumentOrSkip(t)
		check(t, newMaintainFixture(t, d, tools.WithAgentName(tools.WithRunIdentity(ctx,
			tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt"}), "doc-agent")))
	})
}

// subject creates a tenant-scope subject document: its root is the entity.
func (f *signalsFixture) subject(title, class, naturalKey string) (id, root string) {
	f.t.Helper()
	out := f.exec(f.op, map[string]any{"op": "create_document", "scope": "tenant", "title": title, "type": class,
		"subject": title, "natural_key": naturalKey, "path": "/facts/" + memrank.ConsolidatorSlug(naturalKey)})
	return out["document_id"].(string), out["root_chunk_id"].(string)
}

// pointAt adds n tenant documents, each holding one live statement to the chunk.
func (f *signalsFixture) pointAt(to string, n int) {
	f.t.Helper()
	for i := 0; i < n; i++ {
		_, root := f.doc(f.op, "tenant", "Provision")
		f.edge("tenant", root, to, "related", edgeStatusAsserted, "", false)
	}
}

// maintain runs ontology_signals as the operator with these signals.
func (f *signalsFixture) maintain(signals ...string) (OntologySignals, string) {
	f.t.Helper()
	return f.signals(f.op, f.d, map[string]any{"signals": signals})
}

// backdate makes the chunk older than the unused-entry age.
func (f *signalsFixture) backdate(id string) {
	f.t.Helper()
	at := time.Now().Add(-unusedEntryAge - 10*24*time.Hour).UnixNano()
	if _, err := f.d.docSQL().Exec(context.Background(), f.key("tenant"), f.d.docSQL().Rebind(`UPDATE chunks SET created_at = ? WHERE id = ?`),
		[]any{at, id}, 0); err != nil {
		f.t.Fatalf("backdate %s: %v", id, err)
	}
}

func listedSubject(s OntologySignals, docID string) *RecurringSubject {
	if s.RecurringSubjects == nil {
		return nil
	}
	for i := range s.RecurringSubjects.Subjects {
		if s.RecurringSubjects.Subjects[i].DocumentID == docID {
			return &s.RecurringSubjects.Subjects[i]
		}
	}
	return nil
}

func listedEntry(s OntologySignals, chunkID string) *UnusedEntry {
	if s.UnusedEntries == nil {
		return nil
	}
	for i := range s.UnusedEntries.Entries {
		if s.UnusedEntries.Entries[i].ChunkID == chunkID {
			return &s.UnusedEntries.Entries[i]
		}
	}
	return nil
}

// TestOntologySignals_WithoutTheNewSignalsAnswersAsBefore — with no signals, or an
// empty list, the answer is the P6.1 answer byte for byte; with them, the P6.1 lists
// are unchanged and the new ones sit beside them; an unknown name is refused.
func TestOntologySignals_WithoutTheNewSignalsAnswersAsBefore(t *testing.T) {
	signalsOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		_, plain := f.signals(f.op, f.d, nil)
		if got := normaliseSignals(plain); got != signalsGolden {
			t.Fatalf("the default answer changed:\ngot  %s\nwant %s", got, signalsGolden)
		}
		if _, empty := f.signals(f.op, f.d, map[string]any{"signals": []string{}}); empty != plain {
			t.Errorf("signals: [] answered differently:\n%s\n%s", empty, plain)
		}
		_, both := f.maintain(signalRecurringSubjects, signalUnusedEntries)
		var a, b map[string]any
		if err := json.Unmarshal([]byte(plain), &a); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(both), &b); err != nil {
			t.Fatal(err)
		}
		if b[signalRecurringSubjects] == nil || b[signalUnusedEntries] == nil {
			t.Errorf("the asked lists are missing: %s", both)
		}
		delete(b, signalRecurringSubjects)
		delete(b, signalUnusedEntries)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("asking for the new signals changed the others:\nplain %s\nwith  %s", plain, both)
		}
		for _, name := range []string{"bogus", "near_duplicate", "Undeclared_Fields"} {
			body, _ := json.Marshal(map[string]any{"op": ontologySignalsOp, "signals": []string{signalUnusedEntries, name}})
			if _, r := docExec(t, f.d, f.op, string(body)); !r.IsError || !strings.Contains(r.Text, "unknown signal") || !strings.Contains(r.Text, name) {
				t.Errorf("signals %s: %q, want a refusal naming the unknown signal", name, r.Text)
			}
		}
	})
}

// TestOntologySignals_RecurringSubjectOfAnInstancedClassIsListed — a subject of the
// class an instance names, pointed at by live statements from three other documents,
// is listed with those counts and no title; rejected and retired statements, and one
// from the subject's own document, do not count.
func TestOntologySignals_RecurringSubjectOfAnInstancedClassIsListed(t *testing.T) {
	maintainOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		id, root := f.subject(signalsTitleMark+" Northwind", "organization", "organization:northwind")
		f.pointAt(root, 3)
		_, other := f.doc(f.op, "tenant", "Provision")
		f.edge("tenant", other, root, "related", edgeStatusRejected, "", false)
		_, other = f.doc(f.op, "tenant", "Provision")
		f.edge("tenant", other, root, "related", edgeStatusAsserted, "", true)
		own := f.part(f.op, "tenant", id, "clause")
		f.edge("tenant", own, root, "related", edgeStatusAsserted, "", false)

		s, text := f.maintain(signalRecurringSubjects)
		got := listedSubject(s, id)
		want := RecurringSubject{DocumentID: id, RootChunkID: root, Class: "organization", Documents: 3, Statements: 3}
		if got == nil || *got != want || len(s.RecurringSubjects.Subjects) != 1 || s.RecurringSubjects.Truncated {
			t.Fatalf("recurring_subjects = %+v, want %+v alone", s.RecurringSubjects, want)
		}
		if s.UnusedEntries != nil {
			t.Errorf("unused_entries was not asked for and is in the answer: %s", text)
		}
		if strings.Contains(text, signalsTitleMark) || strings.Contains(text, "northwind") {
			t.Errorf("the answer names the subject: %s", text)
		}
	})
}

// TestOntologySignals_SubjectOfAClassWithNoInstanceIsNot — the same recurrence on a
// subject of a class no instance names is not listed.
func TestOntologySignals_SubjectOfAClassWithNoInstanceIsNot(t *testing.T) {
	maintainOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		team, teamRoot := f.subject("Platform Team", "team", "team:platform")
		f.pointAt(teamRoot, 4)
		org, orgRoot := f.subject("Northwind", "organization", "organization:northwind")
		f.pointAt(orgRoot, 3)
		s, _ := f.maintain(signalRecurringSubjects)
		if listedSubject(s, team) != nil {
			t.Errorf("a subject of team, which no instance names, is listed: %+v", s.RecurringSubjects)
		}
		if listedSubject(s, org) == nil {
			t.Errorf("the organization subject beside it is not listed: %+v", s.RecurringSubjects)
		}
	})
}

// TestOntologySignals_PairedSubjectIsNotListed — a subject an instance already stands
// for is not listed, however it is paired: tagged as an instance's subject, keyed by
// the instance's recorded registry key or by the key adoption would derive, or named
// as the instance or as its alt.
func TestOntologySignals_PairedSubjectIsNotListed(t *testing.T) {
	maintainOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		key, mscope, err := f.d.ontologyTenantKey(f.op)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.d.setInstanceRegistryKey(f.op, key, mscope, f.ontologyChunk("Head Office"), "organization:recorded-key"); err != nil {
			t.Fatalf("record the registry key: %v", err)
		}
		paired := map[string]string{}
		tagged, root := f.subject("Southwind", "organization", "organization:southwind")
		f.exec(f.op, map[string]any{"op": "add_tags", "scope": "tenant", "document_id": tagged, "tags": []string{instanceSubjectTag}})
		f.pointAt(root, 3)
		paired["tagged"] = tagged
		for name, s := range map[string][2]string{
			"named as the instance":   {"Head Office", "organization:head-office-2"},
			"named as its alt":        {"hq", "organization:hq"},
			"keyed by the derived":    {"Main Building", memrank.ConsolidatorEntityKey("organization", "Head Office")},
			"keyed by the registered": {"Annex", "organization:recorded-key"},
		} {
			id, root := f.subject(s[0], "organization", s[1])
			f.pointAt(root, 3)
			paired[name] = id
		}
		control, croot := f.subject("Northwind", "organization", "organization:northwind")
		f.pointAt(croot, 3)

		s, _ := f.maintain(signalRecurringSubjects)
		for name, id := range paired {
			if listedSubject(s, id) != nil {
				t.Errorf("the subject %s is listed: %+v", name, s.RecurringSubjects)
			}
		}
		if listedSubject(s, control) == nil || len(s.RecurringSubjects.Subjects) != 1 {
			t.Errorf("recurring_subjects = %+v, want the unpaired Northwind alone", s.RecurringSubjects)
		}
	})
}

// TestOntologySignals_SubjectBoundToAUserIsNotListed — a subject listed until it is
// bound to a user account is not listed after.
func TestOntologySignals_SubjectBoundToAUserIsNotListed(t *testing.T) {
	maintainOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		id, root := f.subject("Ada Office", "organization", "organization:ada-office")
		f.pointAt(root, 3)
		control, croot := f.subject("Northwind", "organization", "organization:northwind")
		f.pointAt(croot, 3)
		if s, _ := f.maintain(signalRecurringSubjects); listedSubject(s, id) == nil {
			t.Fatalf("before binding the subject is not listed: %+v", s.RecurringSubjects)
		}
		if _, err := f.d.BindTenantSubjectPrincipal(f.op, id, "u-bound"); err != nil {
			t.Fatalf("bind: %v", err)
		}
		s, _ := f.maintain(signalRecurringSubjects)
		if listedSubject(s, id) != nil {
			t.Errorf("a subject bound to a user is listed: %+v", s.RecurringSubjects)
		}
		if listedSubject(s, control) == nil {
			t.Errorf("the unbound subject beside it is not listed: %+v", s.RecurringSubjects)
		}
	})
}

// TestOntologySignals_TwoReferringDocumentsAreBelowTheFloor — four statements from two
// other documents are below the floor of three documents; a third document lifts it.
func TestOntologySignals_TwoReferringDocumentsAreBelowTheFloor(t *testing.T) {
	maintainOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		id, root := f.subject("Northwind", "organization", "organization:northwind")
		for i := 0; i < 2; i++ {
			doc, from := f.doc(f.op, "tenant", "Provision")
			f.edge("tenant", from, root, "related", edgeStatusAsserted, "", false)
			f.edge("tenant", f.part(f.op, "tenant", doc, "clause"), root, "related", edgeStatusAsserted, "", false)
		}
		if s, _ := f.maintain(signalRecurringSubjects); listedSubject(s, id) != nil {
			t.Fatalf("two referring documents are listed: %+v", s.RecurringSubjects)
		}
		f.pointAt(root, 1)
		s, _ := f.maintain(signalRecurringSubjects)
		if got := listedSubject(s, id); got == nil || got.Documents != 3 || got.Statements != 5 {
			t.Errorf("after a third document: %+v, want 3 documents and 5 statements", s.RecurringSubjects)
		}
	})
}

// TestOntologySignals_UnusedEntryOlderThanTheAgeIsListed — an old class, relation and
// instance nothing uses are listed with their kind and age; an old class a tenant
// document is typed with is not.
func TestOntologySignals_UnusedEntryOlderThanTheAgeIsListed(t *testing.T) {
	maintainOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		team, oversees, office, board := f.ontologyChunk("team"), f.ontologyChunk("oversees"), f.ontologyChunk("Head Office"), f.ontologyChunk("board")
		for _, id := range []string{team, oversees, office, board} {
			f.backdate(id)
		}
		f.doc(f.op, "tenant", "board")
		s, text := f.maintain(signalUnusedEntries)
		u := s.UnusedEntries
		if u == nil || !u.Complete || u.Checked != 4 || u.Truncated {
			t.Fatalf("unused_entries = %+v, want a complete count of the four old entries", u)
		}
		for id, kind := range map[string]string{team: planKindClass, oversees: planKindRelation, office: planKindInstance} {
			if got := listedEntry(s, id); got == nil || got.Kind != kind || got.AgeDays < 90 {
				t.Errorf("%s %s: %+v, want it listed as unused and at least 90 days old (%+v)", kind, id, got, u)
			}
		}
		if listedEntry(s, board) != nil || len(u.Entries) != 3 {
			t.Errorf("entries = %+v, want team, oversees and Head Office; board types a document", u.Entries)
		}
		if s.RecurringSubjects != nil || strings.Contains(text, `"team"`) || strings.Contains(text, "Head Office") {
			t.Errorf("the answer carries what was not asked for, or a name: %s", text)
		}
	})
}

// TestOntologySignals_UsedOnlyInAUserScopeIsNot — a class used only by a document of a
// user scope, and a relation kind used only by a statement there, are not unused.
func TestOntologySignals_UsedOnlyInAUserScopeIsNot(t *testing.T) {
	maintainOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		board, chairs, team := f.ontologyChunk("board"), f.ontologyChunk("chairs"), f.ontologyChunk("team")
		for _, id := range []string{board, chairs, team} {
			f.backdate(id)
		}
		_, a := f.doc(f.user, "user", "board")
		_, b := f.doc(f.user, "user", "Provision")
		f.edge("user", a, b, "chairs", edgeStatusAsserted, "", false)
		s, _ := f.maintain(signalUnusedEntries)
		if !s.UnusedEntries.Complete || s.UnusedEntries.Checked != 3 {
			t.Fatalf("unused_entries = %+v, want a complete count of three entries", s.UnusedEntries)
		}
		for name, id := range map[string]string{"board": board, "chairs": chairs} {
			if listedEntry(s, id) != nil {
				t.Errorf("%s, used in a user scope, is listed: %+v", name, s.UnusedEntries)
			}
		}
		if listedEntry(s, team) == nil {
			t.Errorf("team, used nowhere, is not listed: %+v", s.UnusedEntries)
		}
	})
}

// TestOntologySignals_YoungerIsNot — an unused entry younger than the age is not
// listed, nor counted; an old one beside it is.
func TestOntologySignals_YoungerIsNot(t *testing.T) {
	maintainOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		team, committee := f.ontologyChunk("team"), f.ontologyChunk("committee")
		f.backdate(committee)
		s, _ := f.maintain(signalUnusedEntries)
		if listedEntry(s, team) != nil || s.UnusedEntries.Checked != 1 {
			t.Errorf("a young entry is listed or counted: %+v", s.UnusedEntries)
		}
		if listedEntry(s, committee) == nil {
			t.Errorf("the old entry beside it is not listed: %+v", s.UnusedEntries)
		}
	})
}

// TestOntologySignals_LockedOrSeedIsNot — old and unused, a locked class, a class
// named like a seed one, a retired class and a class with a subclass in force are not
// offered; a plain one beside them is listed.
func TestOntologySignals_LockedOrSeedIsNot(t *testing.T) {
	maintainOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		f.setStatus(f.ontologyChunk("committee"), memrank.OntologyStatusRetired, true)
		left := map[string]string{}
		for _, name := range []string{"regulator", "organization", "committee", "Provision"} {
			left[name] = f.ontologyChunk(name)
			f.backdate(left[name])
		}
		team := f.ontologyChunk("team")
		f.backdate(team)
		s, _ := f.maintain(signalUnusedEntries)
		for name, id := range left {
			if listedEntry(s, id) != nil {
				t.Errorf("%s is listed: %+v", name, s.UnusedEntries)
			}
		}
		if listedEntry(s, team) == nil || s.UnusedEntries.Checked != 1 {
			t.Errorf("unused_entries = %+v, want team alone counted and listed", s.UnusedEntries)
		}
	})
}

// TestOntologySignals_IncompleteCountListsNone — when the count cannot cover every
// scope, nothing is listed and the list says it is incomplete.
func TestOntologySignals_IncompleteCountListsNone(t *testing.T) {
	maintainOnBothTiers(t, func(t *testing.T, f *signalsFixture) {
		team := f.ontologyChunk("team")
		f.backdate(team)
		f.doc(f.user, "user", "Provision") // a scope the cut budget cannot reach
		if s, _ := f.maintain(signalUnusedEntries); !s.UnusedEntries.Complete || listedEntry(s, team) == nil {
			t.Fatalf("whole count: %+v, want team listed", s.UnusedEntries)
		}
		f.d.planScopeBudget = time.Nanosecond
		s, _ := f.maintain(signalUnusedEntries)
		f.d.planScopeBudget = 0
		if s.UnusedEntries.Complete || len(s.UnusedEntries.Entries) != 0 {
			t.Errorf("cut count: %+v, want incomplete and nothing listed", s.UnusedEntries)
		}
	})
}

// TestOntologySignals_NewSignalsWriteAndProvisionNothing — both new signals, through
// Execute, from a process that has provisioned nothing, leave the ontology's
// fingerprint, every document table's row count, the set of scopes and the scopes' own
// state as they were, for the operator and for a granted run.
func TestOntologySignals_NewSignalsWriteAndProvisionNothing(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		root := t.TempDir()
		d, ctx, _ := documentFixture(t)
		mgr, err := sqlmemtest.New(sqlmem.Config{Root: root})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mgr.Close() })
		d.SqlMem = mgr
		fresh, err := sqlmemtest.New(sqlmem.Config{Root: root, ScopeTTLMS: 3600_000})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = fresh.Close() })
		prepare, traces := sqliteScopeTraces(t, root)
		assertMaintainSignalsWriteNothing(t, d, ctx, fresh, prepare, traces)
	})
	t.Run("postgres", func(t *testing.T) {
		d, ctx := pgDocumentOrSkip(t)
		dsn := os.Getenv("LOOMCYCLE_TEST_SQLMEM_PG_DSN")
		fresh, err := sqlmem.NewPostgres(context.Background(),
			sqlmem.Config{PgDSN: dsn, StatementTimeoutMS: 30000, MaxRows: 1000, ScopeTTLMS: 3600_000})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = fresh.Close() })
		raw, err := sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		prepare, traces := pgScopeTraces(t, raw)
		assertMaintainSignalsWriteNothing(t, d, tools.WithAgentName(tools.WithRunIdentity(ctx,
			tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt"}), "doc-agent"), fresh, prepare, traces)
	})
}

func assertMaintainSignalsWriteNothing(t *testing.T, d *Document, base context.Context, fresh *sqlmem.Manager, prepare func(), traces func() string) {
	f := newMaintainFixture(t, d, base)
	subject, root := f.subject("Northwind", "organization", "organization:northwind")
	f.pointAt(root, 3)
	team := f.ontologyChunk("team")
	f.backdate(team)
	f.doc(f.user, "user", "Provision")
	docID, err := d.resolveOntologyID(f.op, f.key("tenant"))
	if err != nil || docID == "" {
		t.Fatalf("ontology id: %q %v", docID, err)
	}
	snapshot := func() string {
		fp, err := d.ontologyFingerprint(f.op, f.key("tenant"), docID)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		b.WriteString(fp)
		scopes, err := d.SqlMem.ListScopes(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "|scopes=%d", len(scopes))
		for _, scope := range []string{"tenant", "user"} {
			for _, table := range documentTableNames {
				res, err := d.docSQL().Query(context.Background(), f.key(scope), `SELECT count(*) FROM `+table, nil)
				if err != nil {
					continue // an index name, or a table this scope never made
				}
				fmt.Fprintf(&b, "|%s.%s=%d", scope, table, asInt(res.Rows[0][0]))
			}
		}
		return b.String()
	}
	was := snapshot()
	if !strings.Contains(was, "tenant.chunk_edges=") || !strings.Contains(was, "user.documents=") {
		t.Fatalf("the snapshot reads no tables: %s", was)
	}
	prepare()
	wasTraces := traces()
	caller := tools.WithRunIdentity(f.op, tools.RunIdentityValue{AgentID: "a", UserID: "nobody", TenantID: f.tenantID})
	granted := tools.WithRunID(tools.WithRunPolicy(caller, tools.RunPolicy{Tools: []string{"*"},
		Memory: tools.MemoryPolicyValue{AllowedScopes: []string{"tenant"}}, SqlMem: tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}},
		StatementMethods: []string{"ontology"}}), "run-ontologist")
	for name, c := range map[string]context.Context{"operator": caller, "granted run": granted} {
		s, _ := f.signals(c, &Document{Store: d.Store, SqlMem: fresh, Bus: d.Bus},
			map[string]any{"signals": knownMaintainSignals})
		if now := traces(); now != wasTraces {
			t.Errorf("%s: the read left a trace on the scopes (a last-use stamp or provisioning DDL):\nbefore %s\nafter  %s", name, wasTraces, now)
		}
		if now := snapshot(); now != was {
			t.Errorf("%s: the read wrote:\nbefore %s\nafter  %s", name, was, now)
		}
		if s.UndeclaredFields == nil || s.NearDuplicates == nil {
			t.Errorf("%s: the P7.8 lists are missing", name)
		}
		if listedSubject(s, subject) == nil || listedEntry(s, team) == nil || !s.UnusedEntries.Complete {
			t.Errorf("%s: recurring %+v unused %+v; want the subject and team listed", name, s.RecurringSubjects, s.UnusedEntries)
		}
	}
}
