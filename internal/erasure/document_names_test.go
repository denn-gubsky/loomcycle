package erasure_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// A shared document's history names who wrote, deleted, ruled on, annotated and
// released it. An erasure keeps every row and clears the name from each, in the
// tenant's scopes only, and says how many copies inside releases still have it.
func TestService_ErasureClearsTheSubjectFromDocumentHistory(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	ctx := context.Background()
	dp := mgr.DocPlane()
	// table, column, how it holds the subject, what is left of it.
	names := []struct{ table, column, stored, want string }{
		{"chunk_revisions", "actor", "alice", erasure.ErasedName},
		{"documents", "deleted_by", "alice", ""},
		{"chunks", "deleted_by", "alice", ""},
		{"chunk_edges", "actor", "alice", ""},
		{"chunk_edges", "ruled_by", "operator:alice", "operator"},
		{"chunk_annotations", "written_by", "principal:alice", "operator"},
		{"statement_rulings", "actor", "alice", ""},
		{"statement_rulings", "ruled_by", "operator:alice", "operator"},
		{"statement_ruling_items", "prior", `{"status":"asserted","ruled_by":"operator:alice"}`, `{"status":"asserted","ruled_by":"operator"}`},
		{"document_releases", "actor", "alice", ""},
		{"ontology_releases", "actor", "alice", ""},
		{"document_leases", "owner", "principal:alice", ""},
	}
	columns := map[string]string{"document_leases": "expires_at BIGINT DEFAULT 5", "document_release_rows": "row_json TEXT"}
	for _, n := range names {
		if columns[n.table] != "" {
			columns[n.table] += ", "
		}
		columns[n.table] += n.column + " TEXT"
	}
	exec := func(key sqlmem.ScopeKey, stmt string, args ...any) {
		t.Helper()
		if _, err := dp.Exec(ctx, key, stmt, args, 0); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	shared := sqlmem.ScopeKey{Tenant: "acme", Scope: "tenant", ScopeID: "acme"}
	bobs := sqlmem.ScopeKey{Tenant: "acme", Scope: "user", ScopeID: "bob"}
	other := sqlmem.ScopeKey{Tenant: "evil", Scope: "tenant", ScopeID: "evil"}
	for _, key := range []sqlmem.ScopeKey{shared, bobs, other} {
		for table, cols := range columns {
			exec(key, `CREATE TABLE `+table+` (`+cols+`)`)
		}
		for _, n := range names {
			exec(key, `INSERT INTO `+n.table+` (`+n.column+`) VALUES (?)`, n.stored)
			exec(key, `INSERT INTO `+n.table+` (`+n.column+`) VALUES (?)`, strings.ReplaceAll(n.stored, "alice", "alice2"))
		}
		exec(key, `INSERT INTO document_release_rows (row_json) VALUES ('{"id":"c1","actor":"alice"}')`)
	}
	// A scope that predates every one of these tables.
	exec(sqlmem.ScopeKey{Tenant: "acme", Scope: "agent", ScopeID: "old"}, `CREATE TABLE anything (id TEXT)`)

	s := &erasure.Service{Store: st, SqlMem: mgr}
	want := 2 * len(names)
	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil || rep.Tier1.Counts["document_actor_names"] != int64(want) {
		t.Errorf("report counts %d names (%v %v), want %d", rep.Tier1.Counts["document_actor_names"], err, rep.Errors, want)
	}
	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil || dry.Deleted["document_actor_names"] != want {
		t.Errorf("dry run counts %d names (%v %v), want %d", dry.Deleted["document_actor_names"], err, dry.Errors, want)
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil || len(res.Errors) != 0 || res.Deleted["document_actor_names"] != want {
		t.Errorf("erasure cleared %d names (%v %v), want %d", res.Deleted["document_actor_names"], err, res.Errors, want)
	}
	if !strings.HasPrefix(res.Retained["document_release_actor_names"], "2 recorded row(s)") {
		t.Errorf("retained says %q of the names in release copies, want 2 rows", res.Retained["document_release_actor_names"])
	}
	count := func(key sqlmem.ScopeKey, table, column, value string) int64 {
		t.Helper()
		r, err := dp.Query(ctx, key, `SELECT COUNT(*) FROM `+table+` WHERE COALESCE(`+column+`, '') = ?`, []any{value})
		if err != nil {
			t.Fatal(err)
		}
		n, _ := r.Rows[0][0].(int64)
		return n
	}
	for _, n := range names {
		for _, key := range []sqlmem.ScopeKey{shared, bobs} {
			if left := count(key, n.table, n.column, n.stored); left != 0 {
				t.Errorf("%s.%s still names the subject in %s:%s", n.table, n.column, key.Scope, key.ScopeID)
			}
			if count(key, n.table, n.column, n.want) == 0 {
				t.Errorf("%s.%s: no row holds %q: the row was lost", n.table, n.column, n.want)
			}
			if count(key, n.table, n.column, strings.ReplaceAll(n.stored, "alice", "alice2")) != 1 {
				t.Errorf("%s.%s: another person's name was cleared", n.table, n.column)
			}
		}
		if count(other, n.table, n.column, n.stored) != 1 {
			t.Errorf("%s.%s of another tenant was changed", n.table, n.column)
		}
	}
}

// A folder's sync binding records whom it acts as, as a document's does.
func TestService_ErasureClearsTheSubjectFromFolderSyncBindings(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	ctx := context.Background()
	key := sqlmem.ScopeKey{Tenant: "acme", Scope: "tenant", ScopeID: "acme"}
	dp := mgr.DocPlane()
	for _, stmt := range []string{
		`CREATE TABLE document_sync_folders (path TEXT PRIMARY KEY, tenant_id TEXT, subject TEXT, subject_class TEXT, subject_token TEXT)`,
		`INSERT INTO document_sync_folders VALUES ('/a', 'acme', 'alice', 'member', 'tok'), ('/b', 'acme', 'bob', 'member', 'tok')`,
	} {
		if _, err := dp.Exec(ctx, key, stmt, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	res, err := (&erasure.Service{Store: st, SqlMem: mgr}).Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil || res.Deleted["document_sync_binding_subjects"] != 1 {
		t.Errorf("cleared %d bindings (%v %v), want 1", res.Deleted["document_sync_binding_subjects"], err, res.Errors)
	}
	r, err := dp.Query(ctx, key, `SELECT COUNT(*) FROM document_sync_folders WHERE (path = '/a' AND subject = '' AND subject_token IS NULL) OR (path = '/b' AND subject = 'bob')`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := r.Rows[0][0].(int64); n != 2 {
		t.Errorf("%d of 2 folder bindings are as they should be", n)
	}
}

// A dry run and the report name the stored snapshots, which no erasure edits,
// and how to delete them; the evaluations of the subject's runs go with the
// runs.
func TestService_NamesStoredSnapshotsAndDeletesEvaluations(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	sess, err := s.Store.CreateSession(ctx, "acme", "chat", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.Store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.EvaluationSubmit(ctx, store.EvaluationRow{EvalID: "e1", RunID: run.ID, Score: 1, Rationale: "about alice", EmitterRole: "operator"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SnapshotCreate(ctx, store.SnapshotRow{ID: "s1", SchemaVersion: 1, JSONContent: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Tier1.Counts["evaluations"] != 1 || !strings.Contains(strings.Join(rep.Notes, "\n"), "DELETE /v1/_snapshots/{id}") {
		t.Errorf("report = %v, notes %v", rep.Tier1.Counts, rep.Notes)
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil || len(res.Errors) > 0 {
		t.Fatalf("%v %v", err, res.Errors)
	}
	if res.Deleted["evaluations"] != 1 || res.Deleted["chats"] != 1 {
		t.Errorf("deleted = %v, want the chat and its evaluation", res.Deleted)
	}
	if !strings.Contains(res.Retained["stored_snapshots"], "DELETE /v1/_snapshots/{id}") || res.Retained["other_tenants"] == "" {
		t.Errorf("retained = %v, want the stored snapshots and the other tenants", res.Retained)
	}
	if evs, _ := s.Store.EvaluationListForRun(ctx, run.ID, 10); len(evs) != 0 {
		t.Error("the evaluation survived the erasure")
	}
}

// Snapshots and sign-in alarms belong to the whole deployment. A tenant
// operator reads the same report, dry run and erasure whether there are any or
// not; only an admin is given the numbers.
func TestService_DeploymentWideCountsGoToAnAdminOnly(t *testing.T) {
	st, db, tables := openCensusStore(t)
	s := &erasure.Service{Store: st}
	as := func(scopes ...string) context.Context {
		return auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "acme", Subject: "op", Scopes: scopes})
	}
	callers := map[string]context.Context{"a tenant operator": as(auth.ScopeTenant), "open mode": context.Background()}
	type answer struct {
		notes    []string // the report's, then the dry run's
		retained map[string]string
	}
	ask := func(ctx context.Context) answer {
		t.Helper()
		rep, err := s.Report(ctx, "acme", "alice")
		if err != nil || len(rep.Errors) > 0 {
			t.Fatalf("report: %v %v", err, rep.Errors)
		}
		dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
		if err != nil || len(dry.Errors) > 0 {
			t.Fatalf("dry run: %v %v", err, dry.Errors)
		}
		return answer{append(rep.Notes, dry.Notes...), dry.Retained}
	}
	before := map[string]answer{}
	for name, ctx := range callers {
		before[name] = ask(ctx)
	}
	for i := range 3 {
		if err := st.SnapshotCreate(context.Background(), store.SnapshotRow{ID: string(rune('a' + i)), SchemaVersion: 1, JSONContent: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	seedCensusRow(t, db, tables["auth_guard_alarms"], "auth_guard_alarms", "seen_by", "alice", nil, 1)
	for name, ctx := range callers {
		after := ask(ctx)
		if !reflect.DeepEqual(after, before[name]) {
			t.Errorf("%s learns that the deployment has snapshots or alarms:\n%v\n%v", name, before[name], after)
		}
		for _, f := range store.SubjectTraceDeploymentFamilies() {
			if after.retained[f] == "" {
				t.Errorf("%s is not told that %s are kept", name, f)
			}
		}
	}
	admin := ask(as(auth.ScopeAdmin))
	for _, want := range []string{"3 snapshot(s) are stored", "1 sign-in alarm(s) of this deployment"} {
		if n := strings.Count(strings.Join(admin.notes, "\n"), want); n != 2 {
			t.Errorf("an admin reads %q %d times, want it in the report's notes and the dry run's", want, n)
		}
	}
	// What the audit record copies is the same whoever erased: the subject's
	// tenant reads it.
	live := func(ctx context.Context) *erasure.Result {
		t.Helper()
		res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
		if err != nil || len(res.Errors) > 0 {
			t.Fatalf("erasure: %v %v", err, res.Errors)
		}
		return &res
	}
	byAdmin, byOperator := live(as(auth.ScopeAdmin)), live(as(auth.ScopeTenant))
	for _, f := range store.SubjectTraceDeploymentFamilies() {
		if byAdmin.Retained[f] == "" || byAdmin.Retained[f] != byOperator.Retained[f] || byAdmin.Retained[f] != admin.retained[f] {
			t.Errorf("retained %s = %q for an admin and %q for a tenant operator, want one text", f, byAdmin.Retained[f], byOperator.Retained[f])
		}
	}
	if !strings.Contains(strings.Join(byAdmin.Notes, "\n"), "3 snapshot(s) are stored") {
		t.Errorf("a live erasure's notes %v do not give an admin the number", byAdmin.Notes)
	}
}

// failOnce is a store whose first live trace step fails.
type failOnce struct {
	store.Store
	failed bool
}

func (f *failOnce) SubjectTraceErase(ctx context.Context, tenant, subject string) (map[string]int, error) {
	if !f.failed {
		f.failed = true
		return nil, errors.New("database is locked")
	}
	return f.Store.SubjectTraceErase(ctx, tenant, subject)
}

// Evaluations and queued memory are found through the subject's chats. When
// their step fails the chats stay, so the re-run the error asks for finds and
// removes them, instead of reporting a clean erasure over what is left.
func TestService_AFailedTraceStepKeepsTheChatsForTheRerun(t *testing.T) {
	s := newSvc(t)
	s.Store = &failOnce{Store: s.Store}
	ctx := context.Background()
	sess, err := s.Store.CreateSession(ctx, "acme", "chat", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.Store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "alice", TenantID: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.EvaluationSubmit(ctx, store.EvaluationRow{EvalID: "e1", RunID: run.ID, Score: 1, Rationale: "about alice", EmitterRole: "operator"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{ID: "m1", TenantID: "acme", Scope: store.MemoryScopeAgent, ScopeID: "chat",
		Payload: json.RawMessage(`{"said":"by alice"}`), SourceSessionID: sess.ID, SourceRunID: run.ID}); err != nil {
		t.Fatal(err)
	}
	erase := func() erasure.Result {
		t.Helper()
		res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := erase()
	if first.Deleted["chats"] != 0 || !strings.Contains(strings.Join(first.Errors, "\n"), "the chats were left in place") {
		t.Errorf("the failed erasure deleted %d chats with errors %v, want them left and said so", first.Deleted["chats"], first.Errors)
	}
	second := erase()
	if len(second.Errors) > 0 || second.Deleted["evaluations"] != 1 || second.Deleted["memory_queue_from_chats"] != 1 || second.Deleted["chats"] != 1 {
		t.Errorf("the re-run deleted %v with errors %v, want the evaluation, the queued memory and the chat", second.Deleted, second.Errors)
	}
}

// The response says it is the only record of what was not reached, so the
// places no erasure reads are named every time, by a dry run and a report too.
func TestService_AlwaysNamesThePlacesItDoesNotRead(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	rep, err := s.Report(ctx, "acme", "nobody")
	if err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "nobody", DryRun: dry, Confirm: "nobody"})
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"written_text", "volume_files", "definition_text", "evaluations_written", "rows_of_deleted_chats",
			"outside_deployment", "other_tenants"} {
			if text := res.Retained[key]; text == "" || !slices.Contains(rep.Notes, text) {
				t.Errorf("dry run %v: retained[%q] = %q, want it said here and in the report's notes", dry, key, text)
			}
		}
	}
}
