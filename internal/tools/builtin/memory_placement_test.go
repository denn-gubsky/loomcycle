package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// placementFixture builds a Memory tool over a store with SQL Memory, an ontology
// document authored the way an operator authors one, and the grants named by scopes.
func placementFixture(t *testing.T, confirmed bool, scopes ...string) (*Memory, context.Context) {
	t.Helper()
	d, base, _ := documentFixture(t)
	// Authoring the ontology is an OPERATOR act and needs tenant grants on both planes.
	// The agent ctx built below is separate and deliberately narrower — the point of the
	// op is what an agent gets to know, not what an operator can write.
	base = tools.UpdateRunPolicy(base, func(rp *tools.RunPolicy) { rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"tenant"}} })
	base = tools.UpdateRunPolicy(base, func(rp *tools.RunPolicy) { rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"tenant"}} })
	dctx := tools.WithCallerTier(base, tools.TierOperatorPlane)

	// The ontology lives in the TENANT scope at a fixed path, which is where the reader
	// looks — authoring it anywhere else would test nothing.
	md := strings.Join([]string{
		"# Tenant Ontology",
		"",
		"## service",
		"- `@memory_scope` tenant",
		"- `name`",
		"",
		"## person",
		"- `@memory_scope` user",
		"- `name`",
		"",
		"## location",
		"- `name`",
		"",
	}, "\n")
	mj, _ := json.Marshal(md)
	out, r := docExec(t, d, dctx, `{"op":"import_md","scope":"tenant","markdown":`+string(mj)+`}`)
	if r.IsError {
		t.Fatalf("import_md: %s", r.Text)
	}
	docID, _ := out["document_id"].(string)
	pj, _ := json.Marshal(memrank.OntologyPath)
	if _, r := docExec(t, d, dctx, `{"op":"set_path","scope":"tenant","id":"`+docID+`","path":`+string(pj)+`}`); r.IsError {
		t.Fatalf("set_path: %s", r.Text)
	}
	if confirmed {
		root, _ := out["root_chunk_id"].(string)
		got, r := docExec(t, d, dctx, `{"op":"get_chunk","scope":"tenant","id":"`+root+`"}`)
		if r.IsError {
			t.Fatalf("get_chunk: %s", r.Text)
		}
		rev := int(got["revision"].(float64))
		if _, r := docExec(t, d, dctx, fmt.Sprintf(
			`{"op":"update_chunk","scope":"tenant","id":"%s","revision":%d,"status":"%s"}`,
			root, rev, memrank.OntologyConfirmedStatus)); r.IsError {
			t.Fatalf("confirm: %s", r.Text)
		}
	}

	if len(scopes) == 0 {
		scopes = []string{"agent", "user", "tenant"}
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "consolidator")
	// SAME TENANT as the fixture that authored the ontology ("tnt"). The reader keys the
	// ontology on the run's tenant, so a mismatch here would read an empty plane and
	// every assertion below would pass or fail for the wrong reason.
	// A RUN ID, because a consolidation pass HAS one and the curator gate keys on its
	// absence. Without it the fixture modelled an operator acting by hand, so every
	// test below would take the curator path and silently stop exercising the gate it
	// is named for — passing for a reason unrelated to its assertion.
	ctx = tools.WithRunID(ctx, "run-placement")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a", UserID: "u_alice", TenantID: "tnt"})
	// And the fixture's subjects are ADOPTED — the tenant registry already holds them —
	// so each test reports the guard it is about rather than the curator gate.
	// TestMemoryPlacement_AnUnadoptedSubjectStaysHome covers the gate itself.
	adoptTenantSubjects(t, d, dctx, "checkout-api", "Cluj-Napoca", "Maria", "Ada Lovelace", "ada", "user", "u_alice", "s")
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Memory = tools.MemoryPolicyValue{AllowedScopes: scopes} })
	// sql_scopes mirrors memory_scopes here: a tenant placement needs both, because the
	// fact's chunk mirror is a Document write. The both-grants case has its own test.
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: scopes} })
	return &Memory{Store: d.Store, SqlMem: d.SqlMem}, ctx
}

// adoptTenantSubjects records each name as an entity the TENANT already knows — what
// a curator does once, by hand, before a pass may place facts about it.
func adoptTenantSubjects(t *testing.T, d *Document, dctx context.Context, names ...string) {
	t.Helper()
	out, r := docExec(t, d, dctx, `{"op":"create_document","scope":"tenant","title":"Registry","path":"/facts/_registry"}`)
	if r.IsError {
		t.Fatalf("registry document: %s", r.Text)
	}
	docID, _ := out["document_id"].(string)
	for i, n := range names {
		nj, _ := json.Marshal(n)
		if _, r := docExec(t, d, dctx, fmt.Sprintf(
			`{"op":"upsert_chunk","scope":"tenant","document_id":%q,"natural_key":"seed:%d","title":%s,"type":"object","subject":%s}`,
			docID, i, string(nj), string(nj))); r.IsError {
			t.Fatalf("adopt %s: %s", n, r.Text)
		}
	}
}

func placements(t *testing.T, m *Memory, ctx context.Context, body string) []map[string]any {
	t.Helper()
	res := memExecJSON(t, m, ctx, body)
	if res.IsError {
		t.Fatalf("placement: %s", res.Text)
	}
	var out struct {
		Placements []map[string]any `json:"placements"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode %q: %v", res.Text, err)
	}
	return out.Placements
}

func TestMemoryPlacement_AnswersFromTheOperatorsDeclaration(t *testing.T) {
	m, ctx := placementFixture(t, true)
	got := placements(t, m, ctx, `{"op":"placement","scope":"user","items":[
		{"type":"service","subject":"checkout-api"},
		{"type":"person","subject":"Maria"},
		{"type":"location","subject":"Cluj-Napoca"}]}`)
	if len(got) != 3 {
		t.Fatalf("want 3 answers, got %d: %v", len(got), got)
	}
	// Declared tenant → moved. Declared user → the caller's own scope, not a move.
	// Undeclared → left alone.
	if got[0]["scope"] != "tenant" || got[0]["moved"] != true {
		t.Errorf("service should move to tenant: %v", got[0])
	}
	if got[1]["scope"] != "user" || got[1]["moved"] != false {
		t.Errorf("person declares user, which is where it was going: %v", got[1])
	}
	if got[2]["scope"] != "user" || got[2]["moved"] != false {
		t.Errorf("an undeclared type must be left alone: %v", got[2])
	}
	for i, row := range got {
		if s, _ := row["reason"].(string); s == "" {
			t.Errorf("row %d carries no reason", i)
		}
	}
}

// The op DECIDES and must never write. A placement call that created a chunk or a row
// would make asking about a fact indistinguishable from storing one.
func TestMemoryPlacement_WritesNothing(t *testing.T) {
	m, ctx := placementFixture(t, true)
	before := memExecJSON(t, m, ctx, `{"op":"list","scope":"user"}`)
	placements(t, m, ctx, `{"op":"placement","scope":"user","items":[{"type":"service","subject":"checkout-api"}]}`)
	after := memExecJSON(t, m, ctx, `{"op":"list","scope":"user"}`)
	if before.Text != after.Text {
		t.Errorf("placement changed the store.\nbefore: %s\nafter:  %s", before.Text, after.Text)
	}
}

// TestMemoryPlacement_DraftOntologyPlacesNothing: the confirm gate governs placement like
// it governs everything else the ontology says. A half-written document must not start
// moving facts between partitions.
func TestMemoryPlacement_DraftOntologyPlacesNothing(t *testing.T) {
	m, ctx := placementFixture(t, false)
	got := placements(t, m, ctx, `{"op":"placement","scope":"user","items":[{"type":"service","subject":"checkout-api"}]}`)
	if got[0]["moved"] != false || got[0]["scope"] != "user" {
		t.Errorf("a draft ontology must place nothing: %v", got[0])
	}
	if s, _ := got[0]["reason"].(string); !strings.Contains(s, "draft") {
		t.Errorf("the reason should name the draft gate, got %q", s)
	}
}

// The grant is the enable switch: declaring a scope changes nothing until the operator
// also grants the writer.
func TestMemoryPlacement_UngrantedTenantPlacesNothing(t *testing.T) {
	m, ctx := placementFixture(t, true, "agent", "user")
	got := placements(t, m, ctx, `{"op":"placement","scope":"user","items":[{"type":"service","subject":"checkout-api"}]}`)
	if got[0]["moved"] != false || got[0]["scope"] != "user" {
		t.Errorf("without the tenant grant nothing may be placed there: %v", got[0])
	}
	if s, _ := got[0]["reason"].(string); !strings.Contains(s, "not granted") {
		t.Errorf("the reason should name the missing grant, got %q", s)
	}
}

// A scope the run holds read-only (its caller may not write it) is no place to
// put a fact: the write that follows would be refused, so placement leaves the
// fact in the caller's scope and says the grant is missing.
func TestMemoryPlacement_ReadOnlyTenantPlacesNothing(t *testing.T) {
	m, ctx := placementFixture(t, true)
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory.ReadOnlyScopes = []string{"tenant"}
		rp.SqlMem.ReadOnlyScopes = []string{"tenant"}
	})
	got := placements(t, m, ctx, `{"op":"placement","scope":"user","items":[{"type":"service","subject":"checkout-api"}]}`)
	if got[0]["moved"] != false || got[0]["scope"] != "user" {
		t.Errorf("a read-only tenant scope must not receive a placement: %v", got[0])
	}
	if s, _ := got[0]["reason"].(string); !strings.Contains(s, "not granted") {
		t.Errorf("the reason should name the missing grant, got %q", s)
	}
}

func TestMemoryPlacement_RefusesAnEmptyOrOversizedBatch(t *testing.T) {
	m, ctx := placementFixture(t, true)
	if r := memExecJSON(t, m, ctx, `{"op":"placement","scope":"user"}`); !r.IsError {
		t.Error("an empty batch should be refused with guidance, not answered")
	}
	var b strings.Builder
	b.WriteString(`{"op":"placement","scope":"user","items":[`)
	for i := 0; i < placementBatchMax+1; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"type":"service","subject":"s"}`)
	}
	b.WriteString(`]}`)
	if r := memExecJSON(t, m, ctx, b.String()); !r.IsError {
		t.Errorf("a batch over %d should be refused", placementBatchMax)
	}
}

// The self guard, end to end through the op: a live store types the end-user's own
// entity as `location`, and that is what carries their home city.
func TestMemoryPlacement_NeverPlacesTheRunsOwnUser(t *testing.T) {
	m, ctx := placementFixture(t, true)
	got := placements(t, m, ctx, `{"op":"placement","scope":"user","items":[
		{"type":"service","subject":"user"},
		{"type":"service","subject":"u_alice"}]}`)
	for i, row := range got {
		if row["moved"] == true {
			t.Errorf("row %d placed a fact about the run's own user in %v: %v", i, row["scope"], row)
		}
	}
}

// authorUserProfile writes a user-root Document declaring the given identity bullets, at
// the well-known path the reader looks at.
func authorUserProfile(t *testing.T, m *Memory, ctx context.Context, identity string) {
	t.Helper()
	d := &Document{Store: m.Store, SqlMem: m.SqlMem}
	md := "# User Profile\n\n## Identity\n\n" + identity + "\n"
	mj, _ := json.Marshal(md)
	out, r := docExec(t, d, ctx, `{"op":"import_md","scope":"user","markdown":`+string(mj)+`}`)
	if r.IsError {
		t.Fatalf("import_md user profile: %s", r.Text)
	}
	id, _ := out["document_id"].(string)
	pj, _ := json.Marshal(memrank.UserRootPath)
	if _, r := docExec(t, d, ctx,
		`{"op":"set_path","scope":"user","id":"`+id+`","path":`+string(pj)+`}`); r.IsError {
		t.Fatalf("set_path user profile: %s", r.Text)
	}
}

// TestMemoryPlacement_ADeclaredNameKeepsTheUsersOwnFactsInTheirScope closes, end to end,
// the gap the placement resolver shipped with: a fact about the user under their own name
// used to be placed like a fact about a colleague.
func TestMemoryPlacement_ADeclaredNameKeepsTheUsersOwnFactsInTheirScope(t *testing.T) {
	m, ctx := placementFixture(t, true)

	// BEFORE the profile is filled in, the user's own name means nothing here.
	got := placements(t, m, ctx, `{"op":"placement","scope":"user","items":[{"type":"service","subject":"Ada Lovelace"}]}`)
	if got[0]["moved"] != true {
		t.Fatalf("precondition: with no profile the name should be treated like any other subject: %v", got[0])
	}

	authorUserProfile(t, m, ctx, "- `@name` Ada Lovelace\n- `@alias` Ada")

	// AFTER: the user's own facts stay put, under either declared spelling.
	got = placements(t, m, ctx, `{"op":"placement","scope":"user","items":[
		{"type":"service","subject":"Ada Lovelace"},
		{"type":"service","subject":"ada"},
		{"type":"service","subject":"checkout-api"}]}`)
	if got[0]["moved"] == true {
		t.Errorf("the declared name was still placed outside the user's scope: %v", got[0])
	}
	if got[1]["moved"] == true {
		t.Errorf("a declared alias was still placed outside the user's scope: %v", got[1])
	}
	// And a genuine third-party subject is still placed, or the profile would have turned
	// the whole feature off.
	if got[2]["moved"] != true || got[2]["scope"] != "tenant" {
		t.Errorf("an unrelated subject should still be placed in tenant: %v", got[2])
	}
}

// An unedited profile must declare nobody. This is the shipped-template guard again, but
// through the real document and the real reader rather than the parser alone.
func TestMemoryPlacement_AnUneditedProfileDeclaresNobody(t *testing.T) {
	m, ctx := placementFixture(t, true)
	d := &Document{Store: m.Store, SqlMem: m.SqlMem}
	mj, _ := json.Marshal(memrank.UserRootTemplate())
	out, r := docExec(t, d, ctx, `{"op":"import_md","scope":"user","markdown":`+string(mj)+`}`)
	if r.IsError {
		t.Fatalf("import_md template: %s", r.Text)
	}
	id, _ := out["document_id"].(string)
	pj, _ := json.Marshal(memrank.UserRootPath)
	if _, r := docExec(t, d, ctx,
		`{"op":"set_path","scope":"user","id":"`+id+`","path":`+string(pj)+`}`); r.IsError {
		t.Fatalf("set_path: %s", r.Text)
	}
	if names := m.selfNames(ctx); len(names) != 0 {
		t.Errorf("the shipped template, stored and read back, declared %v", names)
	}
}

// The reader must not create the profile. Provisioning is a side effect a person then sees
// and edits, and prompt rendering already owns it; a consolidation pass leaving an empty
// document in someone's Path tree is litter that still declares no names.
func TestMemoryPlacement_ReadingNamesDoesNotProvisionTheProfile(t *testing.T) {
	m, ctx := placementFixture(t, true)
	if names := m.selfNames(ctx); len(names) != 0 {
		t.Fatalf("precondition: no profile exists yet, got %v", names)
	}
	d := &Document{Store: m.Store, SqlMem: m.SqlMem}
	if _, r := docExec(t, d, ctx, `{"op":"get_document","scope":"user","path":"`+memrank.UserRootPath+`"}`); !r.IsError {
		t.Error("reading self names provisioned the user-root document; it must stay read-only")
	}
}

// TestMemoryPlacement_TenantNeedsSqlScopesToo is the half-placement guard through the op.
//
// The shipped consolidator holds `memory_scopes: [agent, user]` and NO sql_scopes at all —
// its bundle says the absence "is what keeps the consolidator unable to write the
// tenant-shared store at all". An operator enabling placement has to open both, and until
// they do the op must say so rather than answering "tenant" for a write that would only
// half-land.
func TestMemoryPlacement_TenantNeedsSqlScopesToo(t *testing.T) {
	m, ctx := placementFixture(t, true) // grants both
	// Re-stamp the SQL policy WITHOUT tenant, leaving memory_scopes as they are.
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"agent", "user"}}
	})

	got := placements(t, m, ctx, `{"op":"placement","scope":"user","items":[{"type":"service","subject":"checkout-api"}]}`)
	if got[0]["moved"] == true {
		t.Errorf("placed with only the k/v grant: %v", got[0])
	}
	if s, _ := got[0]["reason"].(string); !strings.Contains(s, "sql_scopes") {
		t.Errorf("the reason must name sql_scopes, got %q", s)
	}
}

// TestMemoryPlacement_AnUnadoptedSubjectStaysHome is the curator gate END TO END —
// the wiring, not the decision (internal/memory covers that).
//
// Two things are derived server-side and neither can be supplied by a caller: whether
// this is a curator (no run id ⇒ the operator plane, no transcript behind it) and
// whether the tenant registry already holds the subject. A pass that meets an unknown
// one leaves the fact in its own scope and says which subject to adopt.
func TestMemoryPlacement_AnUnadoptedSubjectStaysHome(t *testing.T) {
	m, ctx := placementFixture(t, true)

	// `payments-api` is declared `service` (→ tenant) but was never adopted.
	got := placements(t, m, ctx, `{"op":"placement","scope":"user","items":[
		{"type":"service","subject":"payments-api"}]}`)
	if len(got) != 1 {
		t.Fatalf("want one placement, got %v", got)
	}
	if got[0]["moved"] == true || got[0]["scope"] != "user" {
		t.Fatalf("a subject the tenant has never seen was minted from a pass: %v", got[0])
	}
	reason, _ := got[0]["reason"].(string)
	if !strings.Contains(reason, "payments-api") || !strings.Contains(reason, "adopts") {
		t.Errorf("the reason must name the subject and how to adopt it, got %q", reason)
	}

	// The ADOPTED sibling moves in the same call, which is what proves the registry
	// lookup is doing the deciding rather than something about this fixture.
	both := placements(t, m, ctx, `{"op":"placement","scope":"user","items":[
		{"type":"service","subject":"payments-api"},
		{"type":"service","subject":"checkout-api"}]}`)
	if len(both) != 2 {
		t.Fatalf("want two placements, got %v", both)
	}
	if both[0]["moved"] == true {
		t.Errorf("the unadopted subject moved: %v", both[0])
	}
	if both[1]["moved"] != true || both[1]["scope"] != "tenant" {
		t.Errorf("the adopted subject did not move: %v", both[1])
	}
}

// TestMemoryPlacement_ACuratorMintsWhatAPassMayNot. Adoption has to be possible or the
// gate is a wall: an operator acting by hand carries no run, and that absence is what
// the server reads as "no transcript behind this".
func TestMemoryPlacement_ACuratorMintsWhatAPassMayNot(t *testing.T) {
	m, ctx := placementFixture(t, true)

	// The same unadopted subject, asked by an OPERATOR — same grants, no run.
	operator := tools.WithRunPolicy(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunPolicy{Memory: tools.MemoryPolicyValue{
		AllowedScopes: []string{"agent", "user", "tenant"}}})
	operator = tools.UpdateRunPolicy(operator, func(rp *tools.RunPolicy) {
		rp.SqlMem = tools.SqlMemPolicyValue{
			AllowedScopes: []string{"agent", "user", "tenant"}}
	})
	operator = tools.WithRunIdentity(operator, tools.RunIdentityValue{UserID: "u_alice", TenantID: "tnt"})

	got := placements(t, m, operator, `{"op":"placement","scope":"user","items":[
		{"type":"service","subject":"payments-api"}]}`)
	if len(got) != 1 || got[0]["moved"] != true || got[0]["scope"] != "tenant" {
		t.Fatalf("a curator could not place a subject the tenant does not know yet: %v", got)
	}

	// And the pass still cannot, so the difference really is the identity.
	if p := placements(t, m, ctx, `{"op":"placement","scope":"user","items":[
		{"type":"service","subject":"payments-api"}]}`); p[0]["moved"] == true {
		t.Errorf("the pass placed it too — the gate is not keying on the caller: %v", p[0])
	}
}
