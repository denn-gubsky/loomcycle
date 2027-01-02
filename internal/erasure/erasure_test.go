package erasure_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

func newSvc(t *testing.T) *erasure.Service {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &erasure.Service{Store: st}
}

func seed(t *testing.T, s *erasure.Service, tenant, subject string) {
	t.Helper()
	ctx := context.Background()
	st := s.Store
	sess, err := st.CreateSession(ctx, tenant, "chat", subject)
	if err != nil {
		t.Fatal(err)
	}
	prov := store.MemoryProvenance{Origin: "consolidator", SourceSessionID: sess.ID}
	v := json.RawMessage(`{"text":"x"}`)
	for _, w := range []struct {
		scope   store.MemoryScope
		scopeID string
	}{
		{store.MemoryScopeUser, subject},
		{store.MemoryScopeAgent, "curator"},
	} {
		if err := st.MemorySetProvenance(ctx, tenant, w.scope, w.scopeID, "memory/fact/a", v, 0, prov); err != nil {
			t.Fatalf("seed %s: %v", w.scope, err)
		}
	}
}

// TestService_ConfirmGuardLivesInTheService is the reason the logic was
// extracted rather than copied.
//
// The confirm requirement is a property of the ERASURE, not of HTTP. If each
// transport enforced it, the newest transport would be the one missing it — and
// the failure mode is deleting the wrong person, silently and irreversibly.
// Asserting it at the service means MCP, gRPC and every adapter inherit it
// without being able to opt out.
func TestService_ConfirmGuardLivesInTheService(t *testing.T) {
	s := newSvc(t)
	seed(t, s, "acme", "alice")
	ctx := context.Background()

	for _, tc := range []struct{ name, confirm string }{
		{"absent", ""},
		{"mismatched", "alicia"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.Execute(ctx, erasure.ExecuteRequest{
				Tenant: "acme", Subject: "alice", DryRun: false, Confirm: tc.confirm,
			})
			if err != erasure.ErrConfirmMismatch {
				t.Fatalf("err = %v, want ErrConfirmMismatch — a transport must not be able "+
					"to reach a live erasure without it", err)
			}
		})
	}
	// And the refusals were inert.
	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tier1.Counts["memory_rows"] != 1 {
		t.Errorf("a refused erasure deleted data: memory_rows = %d, want 1",
			rep.Tier1.Counts["memory_rows"])
	}
}

// TestService_ResidueSurvivesAndIsReported pins the tier-3 contract every
// transport now shares: the residue is found, reported, and NOT deleted.
func TestService_ResidueSurvivesAndIsReported(t *testing.T) {
	s := newSvc(t)
	seed(t, s, "acme", "alice")
	ctx := context.Background()

	res, err := s.Execute(ctx, erasure.ExecuteRequest{
		Tenant: "acme", Subject: "alice", DryRun: false, Confirm: "alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Residue.Rows != 1 || len(res.Residue.Scopes) != 1 {
		t.Errorf("residue = %+v, want 1 row in one scope", res.Residue)
	}
	if _, ok := res.Retained["tier3_residue"]; !ok {
		t.Errorf("residue counted but not named in retained: %v", res.Retained)
	}
	// The agent-scope fact must still be there — residue is real, not bookkeeping.
	rows, _, _ := s.Store.MemoryList(ctx, "acme", store.MemoryScopeAgent, "curator", "", 0)
	if len(rows) != 1 {
		t.Errorf("agent-scope rows = %d, want 1 (must NOT be deleted)", len(rows))
	}
}

// TestService_PostErasureReportIsUndeterminableNotZero pins the one-shot
// property at the shared layer, so no transport can present the post-erasure
// zero as a clean result.
func TestService_PostErasureReportIsUndeterminableNotZero(t *testing.T) {
	s := newSvc(t)
	seed(t, s, "acme", "alice")
	ctx := context.Background()
	if _, err := s.Execute(ctx, erasure.ExecuteRequest{
		Tenant: "acme", Subject: "alice", DryRun: false, Confirm: "alice",
	}); err != nil {
		t.Fatal(err)
	}
	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tier3.Rows != 0 || rep.Tier3.SessionsExamined != 0 {
		t.Fatalf("precondition: want an untraceable post-erasure state, got %+v", rep.Tier3)
	}
	var warned bool
	for _, n := range rep.Notes {
		if contains(n, "UNDETERMINABLE") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("post-erasure report rendered residue 0 with no undeterminable warning — "+
			"a false all-clear while the fact is still stored; notes: %v", rep.Notes)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// newSvcWithSQL builds a service with a real SQL Memory manager.
func newSvcWithSQL(t *testing.T) *erasure.Service {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	return &erasure.Service{Store: st, SqlMem: mgr}
}

// TestService_DefaultTenantSQLScopeIsActuallyDropped is the regression for the
// nastiest shape this subsystem produces: the same tenant spelled two ways.
//
// SQL Memory REJECTS an empty tenant and stores the default one as "default";
// the k/v plane and the Path tree keep the RAW "". An erasure that built its
// DropScope key from the raw tenant therefore matched nothing on a
// single-tenant deployment — the most common install — and left the subject's
// ENTIRE SQL Memory database (documents, entity graph) in place while reporting
// success.
//
// The live deployment test could not catch this: its tenant was "test-mem",
// where raw and canonical are identical. Only the default tenant diverges.
func TestService_DefaultTenantSQLScopeIsActuallyDropped(t *testing.T) {
	s := newSvcWithSQL(t)
	ctx := context.Background()
	const subject = "alice"
	// The raw tenant is "" — SQL Memory stores it as "default".
	key := sqlmem.ScopeKey{Tenant: "default", Scope: "user", ScopeID: subject}
	if _, err := s.SqlMem.Exec(ctx, key, `CREATE TABLE notes (body TEXT)`, nil, 0); err != nil {
		t.Fatalf("provision scope: %v", err)
	}

	rep, err := s.Report(ctx, "", subject)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tier1.Counts["sql_memory_scopes"] != 1 {
		t.Fatalf("report missed the default-tenant SQL scope: counts=%v", rep.Tier1.Counts)
	}

	res, err := s.Execute(ctx, erasure.ExecuteRequest{
		Tenant: "", Subject: subject, DryRun: false, Confirm: subject,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted["sql_memory_scopes"] != 1 {
		t.Errorf("deleted sql_memory_scopes = %d, want 1; deleted=%v errors=%v",
			res.Deleted["sql_memory_scopes"], res.Deleted, res.Errors)
	}
	// Proven independently of the erasure's own account of itself.
	scopes, err := s.SqlMem.ListScopes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, sk := range scopes {
		if sk.Tenant == "default" && sk.Scope == "user" && sk.ScopeID == subject {
			t.Errorf("the subject's SQL Memory database SURVIVED the erasure (%+v) — "+
				"documents and entity graph still readable", sk)
		}
	}
}

// TestService_SQLScopeLookupIsTenantScoped closes the cross-tenant oracle.
//
// ListScopes spans every tenant, so matching on scope+scope_id alone let tenant
// A learn that tenant B has a user named X — and produced a dry run promising to
// delete a database the live path could never reach.
func TestService_SQLScopeLookupIsTenantScoped(t *testing.T) {
	s := newSvcWithSQL(t)
	ctx := context.Background()
	const subject = "alice"
	// alice exists ONLY in globex.
	key := sqlmem.ScopeKey{Tenant: "globex", Scope: "user", ScopeID: subject}
	if _, err := s.SqlMem.Exec(ctx, key, `CREATE TABLE notes (body TEXT)`, nil, 0); err != nil {
		t.Fatalf("provision: %v", err)
	}

	rep, err := s.Report(ctx, "acme", subject)
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.Tier1.Counts["sql_memory_scopes"]; got != 0 {
		t.Errorf("acme's report saw globex's SQL scope for the same subject id (got %d) — "+
			"a cross-tenant existence oracle, and a dry run the live path cannot honour", got)
	}

	// And the dry run agrees with the live path.
	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: subject, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Deleted["sql_memory_scopes"] != 0 {
		t.Errorf("dry run promised to delete another tenant's scope: %v", dry.Deleted)
	}
	// globex's database is untouched.
	scopes, _ := s.SqlMem.ListScopes(ctx)
	var still bool
	for _, sk := range scopes {
		if sk.Tenant == "globex" && sk.ScopeID == subject {
			still = true
		}
	}
	if !still {
		t.Error("globex's SQL Memory scope was destroyed by acme's erasure")
	}
}

// TestService_ErasureReachesIndexedTurns — RFC CI §6, the first admission criterion.
//
// Indexing raw turns copies personal data into a SECOND place. An index that survived
// a deletion request would be the worst outcome available to this feature: the
// transcript is gone, the facts are gone, and the person's own words are still
// searchable. So this is an admission criterion rather than a follow-up.
//
// It holds BY CONSTRUCTION rather than by enumeration, and that is why it needs a
// test: a trace row lives in the speaker's own user scope, and tier 1 deletes that
// whole scope. Nothing in the erasure code mentions traces, so nothing in the erasure
// code will remind anyone that moving the index elsewhere — a shared scope, a
// dedicated keyspace, a second table — silently breaks this.
func TestService_ErasureReachesIndexedTurns(t *testing.T) {
	svc := newSvc(t)
	ctx := context.Background()
	const tenant, subject = "acme", "u1"
	seed(t, svc, tenant, subject)

	traceKey := store.TraceTurnKeyPrefix + "sess-a:1700000000000000000"
	if err := svc.Store.MemorySet(ctx, tenant, store.MemoryScopeUser, subject, traceKey,
		json.RawMessage(`{"text":"my card is 4111 1111 1111 1111","speaker":"user"}`), 0); err != nil {
		t.Fatalf("seed trace row: %v", err)
	}
	// Establish the premise: asserting a row is gone proves nothing if it was never there.
	if _, err := svc.Store.MemoryGet(ctx, tenant, store.MemoryScopeUser, subject, traceKey); err != nil {
		t.Fatalf("the seeded trace row is not readable: %v", err)
	}

	if _, err := svc.Execute(ctx, erasure.ExecuteRequest{
		Tenant: tenant, Subject: subject, Confirm: subject,
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	if _, err := svc.Store.MemoryGet(ctx, tenant, store.MemoryScopeUser, subject, traceKey); err == nil {
		t.Error("the subject's indexed turns survived their own erasure — their words stay " +
			"searchable after the transcript and the facts are gone")
	}
}

// A draft run lives in its own session, which chat listings leave out — but it
// holds the subject's prompt, so erasure must find and delete it.
func TestService_ErasureDeletesTheSubjectsDrafts(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	sess, err := s.Store.CreateSession(ctx, "acme", "chat", "alice")
	if err != nil {
		t.Fatal(err)
	}
	draft, err := s.Store.CreateConfiguredRun(ctx, sess.ID,
		store.RunIdentity{AgentID: "a_draft", UserID: "alice", TenantID: "acme"},
		json.RawMessage(`{"agent":"chat","segments":[{"role":"user","content":[{"type":"trusted-text","text":"alice's plan"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tier1.Counts["chats"] != 1 {
		t.Errorf("report chats = %d, want 1 (the draft's session)", rep.Tier1.Counts["chats"])
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted["chats"] != 1 {
		t.Errorf("deleted chats = %d, want 1", res.Deleted["chats"])
	}
	if _, err := s.Store.GetRunDraft(ctx, draft.ID); err == nil {
		t.Error("the draft (and the prompt it holds) survived the subject's erasure")
	}
}

// An archived chat is hidden from the default chat listing, not deleted: it
// still holds the subject's conversation, so erasure must reach it.
func TestService_ErasureDeletesTheSubjectsArchivedChats(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	sess, err := s.Store.CreateSession(ctx, "acme", "chat", "alice")
	if err != nil {
		t.Fatal(err)
	}
	archived := true
	if err := s.Store.SetSessionMeta(ctx, sess.ID, store.SessionMetaPatch{Archived: &archived}); err != nil {
		t.Fatal(err)
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted["chats"] != 1 {
		t.Errorf("deleted chats = %d, want 1 (the archived chat)", res.Deleted["chats"])
	}
	if _, err := s.Store.GetSession(ctx, sess.ID); err == nil {
		t.Error("the archived chat survived the subject's erasure")
	}
}

// TestService_DryRunCountsWhatTheErasureDeletes is the regression for a preview that
// could not be trusted. The report and the dry run counted memory by LISTING it, with a
// limit of 0 that the store reads as 100, and the listing skips expired and superseded
// rows. The erasure itself deletes the whole scope. So a subject with document bodies
// or indexed turns (thousands of rows) was previewed as "100", and even a small scope
// under-counted by its superseded history. The three numbers must now agree.
func TestService_DryRunCountsWhatTheErasureDeletes(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	st := s.Store
	v := json.RawMessage(`{"text":"x"}`)
	const live = 150
	for i := 0; i < live; i++ {
		if err := st.MemorySet(ctx, "acme", store.MemoryScopeUser, "alice", fmt.Sprintf("memory/fact/%03d", i), v, 0); err != nil {
			t.Fatal(err)
		}
	}
	// A superseded row is retained history: the erasure deletes it, so it counts.
	if err := st.MemorySet(ctx, "acme", store.MemoryScopeUser, "alice", "memory/fact/old", v, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.MemorySupersede(ctx, "acme", store.MemoryScopeUser, "alice", "memory/fact/old"); err != nil {
		t.Fatal(err)
	}
	// An expired row stays in the table until something deletes it — this erasure does.
	if err := st.MemorySet(ctx, "acme", store.MemoryScopeUser, "alice", "memory/fact/expired", v, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	const want = live + 2

	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.Tier1.Counts["memory_rows"]; got != want {
		t.Errorf("report memory_rows = %d, want %d", got, want)
	}
	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := dry.Deleted["memory_rows"]; got != want {
		t.Errorf("dry run memory_rows = %d, want %d", got, want)
	}
	real, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: false, Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if got := real.Deleted["memory_rows"]; got != dry.Deleted["memory_rows"] {
		t.Errorf("the erasure deleted %d rows but its dry run promised %d", got, dry.Deleted["memory_rows"])
	}
}

// TestService_ErasureDeletesTheSubjectsCarriedUsage: month-to-date usage a
// snapshot restore carried in for a subject is subject data. The report counts
// it, a dry run previews it without touching it, and the erasure deletes every
// month of it — and nobody else's, including the same subject name in
// another tenant.
func TestService_ErasureDeletesTheSubjectsCarriedUsage(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	sep := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []store.UsageCarryRow{
		{TenantID: "acme", UserID: "alice", Month: sep, Tokens: 900},
		{TenantID: "acme", UserID: "alice", Month: sep.AddDate(0, -1, 0), Tokens: 50},
		{TenantID: "acme", UserID: "bob", Month: sep, Tokens: 7},
		{TenantID: "other", UserID: "alice", Month: sep, Tokens: 3},
	} {
		if _, err := s.Store.UsageCarryRaise(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.Tier2.Counts["usage_carry"]; got != 2 {
		t.Errorf("report usage_carry = %d, want 2", got)
	}

	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Deleted["usage_carry"] != 2 {
		t.Errorf("dry run usage_carry = %d, want 2", dry.Deleted["usage_carry"])
	}
	if n, _ := s.Store.UsageCarryCountSubject(ctx, "acme", "alice"); n != 2 {
		t.Fatalf("a dry run deleted carried usage (left %d of 2)", n)
	}

	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted["usage_carry"] != 2 {
		t.Errorf("erasure usage_carry = %d, want 2", res.Deleted["usage_carry"])
	}
	for _, c := range []struct {
		tenant, user string
		want         int
	}{{"acme", "alice", 0}, {"acme", "bob", 1}, {"other", "alice", 1}} {
		if n, err := s.Store.UsageCarryCountSubject(ctx, c.tenant, c.user); err != nil || n != c.want {
			t.Errorf("carry rows for %s/%s after the erasure = %d (err %v), want %d", c.tenant, c.user, n, err, c.want)
		}
	}
}

// TestService_TelemetryContentExportIsNamedAsResidue: content a tenant's
// capture sent to its own collector is outside the erasure, and both the
// report and the erasure say when it left; a tenant whose content never left
// gets no such line.
func TestService_TelemetryContentExportIsNamedAsResidue(t *testing.T) {
	s := newSvc(t)
	seed(t, s, "acme", "alice")
	seed(t, s, "beta", "bob")
	ctx := context.Background()
	first := time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{first, first.Add(90 * time.Minute)} {
		if err := s.Store.TenantTelemetryContentExportMark(ctx, "acme", at); err != nil {
			t.Fatal(err)
		}
	}
	want := "content exported to the tenant telemetry destination between 2026-11-11T09:00:00Z and 2026-11-11T10:30:00Z"

	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !containsPrefix(rep.Notes, want) {
		t.Errorf("report notes = %q, want a line starting %q", rep.Notes, want)
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Retained["tenant_telemetry_content"]; len(got) < len(want) || got[:len(want)] != want {
		t.Errorf("retained = %q, want a line starting %q", got, want)
	}

	rep, err = s.Report(ctx, "beta", "bob")
	if err != nil {
		t.Fatal(err)
	}
	if containsPrefix(rep.Notes, "content exported to the tenant telemetry destination") {
		t.Errorf("a tenant whose content never left is told it did: %q", rep.Notes)
	}
}

func containsPrefix(lines []string, p string) bool {
	for _, l := range lines {
		if len(l) >= len(p) && l[:len(p)] == p {
			return true
		}
	}
	return false
}

// A chat that retention deleted first leaves an erasure nothing it cannot find:
// the questions, the evaluations and the queued memory of the chat's user are
// all gone once both have run.
func TestService_ErasureAfterChatRetentionLeavesNoRowOfTheSubject(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	sess, err := s.Store.CreateSession(ctx, "acme", "chat", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.Store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.InterruptCreate(ctx, store.InterruptRow{InterruptID: store.MintInterruptID(time.Now()), RunID: run.ID, UserID: "alice",
		Question: "canary", Priority: store.InterruptPriorityNormal, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.EvaluationSubmit(ctx, store.EvaluationRow{EvalID: "ev", RunID: run.ID, Score: 1, Rationale: "canary", EmitterRole: "external"}); err != nil {
		t.Fatal(err)
	}
	for scope, id := range map[store.MemoryScope]string{store.MemoryScopeUser: "alice", store.MemoryScopeAgent: "chat"} {
		if err := s.Store.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{ID: "mp-" + string(scope), TenantID: "acme", Scope: scope, ScopeID: id,
			Payload: json.RawMessage(`{"m":"canary"}`), SourceSessionID: sess.ID, SourceRunID: run.ID, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Store.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}

	if deleted, err := s.Store.DeleteAgedSession(ctx, sess.ID, time.Now().Add(time.Hour)); err != nil || !deleted {
		t.Fatalf("DeleteAgedSession = %v, %v", deleted, err)
	}
	queued, err := s.Store.SnapshotReadMemoryPending(ctx)
	if err != nil || len(queued) != 1 || queued[0].Scope != store.MemoryScopeUser {
		t.Fatalf("after retention the queue holds %+v, %v; want alice's own row", queued, err)
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil || len(res.Errors) != 0 {
		t.Fatalf("Execute: %v, %v", err, res.Errors)
	}
	ints, err := s.Store.InterruptListByRun(ctx, run.ID, "")
	if err != nil || len(ints) != 0 {
		t.Errorf("%d interrupts left, %v", len(ints), err)
	}
	evals, err := s.Store.EvaluationListForRun(ctx, run.ID, 10)
	if err != nil || len(evals) != 0 {
		t.Errorf("%d evaluations left, %v", len(evals), err)
	}
	if queued, err = s.Store.SnapshotReadMemoryPending(ctx); err != nil || len(queued) != 0 {
		t.Errorf("%d queued rows left, %v", len(queued), err)
	}
}
