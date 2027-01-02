package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auditchain"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// errDiskFull stands in for whatever stops a sink writing — a full disk, a read-only
// mount, a path the process cannot open.
var errDiskFull = errors.New("no space left on device")

func memStoreForTest(t *testing.T) store.Store {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// failingSink refuses every record, standing in for a full disk, a read-only mount, or a
// path the process cannot write.
type failingSink struct{ err error }

func (f failingSink) Record(audit.Event) error { return f.err }

// recordingSink keeps what was written, in order. Record locks, as the real
// sinks do, for the tests whose requests run at once; they read events after.
type recordingSink struct {
	mu     sync.Mutex
	events []audit.Event
}

func (r *recordingSink) Record(ev audit.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

// TestErasure_RefusesWithoutAnAuditSink.
//
// Every other consumer of the audit sink treats recording as best-effort — audit is
// observability, not a transaction participant. Erasure is the deliberate exception: it
// is the one operation nothing can undo, so a deployment that cannot record WHO erased
// WHICH subject does not get to perform the deletion.
//
// Refusing is recoverable (configure the sink, retry). An unrecorded erasure is not.
func TestErasure_RefusesWithoutAnAuditSink(t *testing.T) {
	s := &Server{store: memStoreForTest(t)}
	// No SetEraseAudit call at all — the shape a deployment with no audit path has.

	rec := httptest.NewRecorder()
	body := `{"subject":"alice","dry_run":false,"confirm":"alice"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/_erasure?tenant=t1", strings.NewReader(body))
	s.handleErasureExecute(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 — an erasure with nowhere to record it must refuse", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "audit") {
		t.Errorf("the refusal does not say why: %s", rec.Body.String())
	}
}

// TestErasure_RefusesWhenTheRecordCannotBeWritten. A configured sink that fails is the
// same situation as none: the deletion must not happen unrecorded.
func TestErasure_RefusesWhenTheRecordCannotBeWritten(t *testing.T) {
	s := &Server{store: memStoreForTest(t)}
	s.SetEraseAudit(failingSink{err: errDiskFull})

	rec := httptest.NewRecorder()
	body := `{"subject":"alice","dry_run":false,"confirm":"alice"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/_erasure?tenant=t1", strings.NewReader(body))
	s.handleErasureExecute(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

// TestErasure_RecordsIntentBeforeDeletingAndOutcomeAfter.
//
// The ORDER is the point. An intent record written first means a crash mid-erasure still
// leaves evidence that one was attempted, by whom, against which subject — which a single
// after-the-fact record cannot promise for an operation nothing can undo.
func TestErasure_RecordsIntentBeforeDeletingAndOutcomeAfter(t *testing.T) {
	sink := &recordingSink{}
	s := &Server{store: memStoreForTest(t)}
	s.SetEraseAudit(sink)

	rec := httptest.NewRecorder()
	body := `{"subject":"alice","dry_run":false,"confirm":"alice"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/_erasure?tenant=t1", strings.NewReader(body))
	s.handleErasureExecute(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if len(sink.events) != 2 {
		t.Fatalf("wrote %d records, want intent + result: %+v", len(sink.events), sink.events)
	}
	if sink.events[0].Action != "erase_intent" {
		t.Errorf("first record is %q — the intent must be written BEFORE the deletion",
			sink.events[0].Action)
	}
	if sink.events[1].Action != "erase_result" {
		t.Errorf("second record is %q, want erase_result", sink.events[1].Action)
	}
	for i, ev := range sink.events {
		if ev.TargetSubject != "alice" || ev.TargetTenant != "t1" {
			t.Errorf("record %d does not identify the subject/tenant: %+v", i, ev)
		}
	}
	// The outcome carries what went, including what was deliberately kept — a record
	// listing only deletions would read as complete when it is not.
	if sink.events[1].ErasePlanes == nil && sink.events[1].EraseRetained == nil {
		t.Errorf("the result record carries neither planes nor retentions: %+v", sink.events[1])
	}
}

// TestErasure_DryRunWritesNoRecord. A preview removes nothing, and an audit log full of
// previews is one an auditor stops reading.
func TestErasure_DryRunWritesNoRecord(t *testing.T) {
	sink := &recordingSink{}
	s := &Server{store: memStoreForTest(t)}
	s.SetEraseAudit(sink)

	rec := httptest.NewRecorder()
	body := `{"subject":"alice","dry_run":true,"confirm":"alice"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/_erasure?tenant=t1", strings.NewReader(body))
	s.handleErasureExecute(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if len(sink.events) != 0 {
		t.Errorf("a dry run wrote %d audit record(s): %+v", len(sink.events), sink.events)
	}
	var res map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if dry, _ := res["dry_run"].(bool); !dry {
		t.Errorf("the response does not report itself as a dry run: %v", res)
	}
}

// TestErasureConnector_RecordsTheSameAuditAsHTTP: MCP and gRPC reach erasure
// through the connector method, not the HTTP handler. Before the audit moved
// into that shared path, a live erasure over either wrote no record at all —
// the one operation nothing can undo, unrecorded on two of three transports.
func TestErasureConnector_RecordsTheSameAuditAsHTTP(t *testing.T) {
	sink := &recordingSink{}
	s := &Server{store: memStoreForTest(t)}
	s.SetEraseAudit(sink)
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "t1", Subject: "ops", TokenSuffix: "abc123"})

	if _, err := s.ErasureExecute(ctx, erasure.ExecuteRequest{Tenant: "t1", Subject: "alice", Confirm: "alice"}); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(sink.events) != 2 || sink.events[0].Action != "erase_intent" || sink.events[1].Action != "erase_result" {
		t.Fatalf("records = %+v, want erase_intent then erase_result", sink.events)
	}
	for i, ev := range sink.events {
		if ev.TargetTenant != "t1" || ev.TargetSubject != "alice" ||
			ev.ActorTenant != "t1" || ev.ActorSubject != "ops" || ev.ActorTokenSuffix != "abc123" {
			t.Errorf("record %d does not name the target and the actor: %+v", i, ev)
		}
	}
	if sink.events[1].ErasePlanes == nil {
		t.Errorf("the result record carries no planes: %+v", sink.events[1])
	}

	// A dry run over the connector writes nothing, as over HTTP.
	sink.events = nil
	if _, err := s.ErasureExecute(ctx, erasure.ExecuteRequest{Tenant: "t1", Subject: "alice", DryRun: true}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if len(sink.events) != 0 {
		t.Errorf("a dry run wrote %d record(s)", len(sink.events))
	}
}

// TestErasureConnector_RefusesWithoutAnAuditSink: the refusal HTTP gives (503)
// holds for the transports that call the connector too, and arrives as a
// sentinel each maps to its own status — nothing is deleted.
func TestErasureConnector_RefusesWithoutAnAuditSink(t *testing.T) {
	st := memStoreForTest(t)
	s := &Server{store: st}
	ctx := context.Background()
	if _, err := st.CreateSession(ctx, "t1", "chat", "alice"); err != nil {
		t.Fatal(err)
	}

	_, err := s.ErasureExecute(ctx, erasure.ExecuteRequest{Tenant: "t1", Subject: "alice", Confirm: "alice"})
	if !errors.Is(err, erasure.ErrAuditUnavailable) {
		t.Fatalf("err = %v, want ErrAuditUnavailable", err)
	}
	rows, _, lerr := st.ListSessions(ctx, store.SessionFilter{TenantID: "t1", UserID: "alice"}, 10, 0)
	if lerr != nil || len(rows) != 1 {
		t.Errorf("sessions after a refused erasure = %d (%v), want 1 — nothing may be deleted unrecorded", len(rows), lerr)
	}
	// A rejected request still never reaches the audit question.
	if _, err := s.ErasureExecute(ctx, erasure.ExecuteRequest{Tenant: "t1", Subject: "alice", Confirm: "bob"}); !errors.Is(err, erasure.ErrConfirmMismatch) {
		t.Errorf("confirm mismatch err = %v, want ErrConfirmMismatch", err)
	}
}

// Snapshots and sign-in alarms belong to the whole deployment. An admin who
// erases a tenant's user is told how many there are, and the erasure's record
// goes to that tenant's audit chain, which its operator exports: the record
// says they are kept and never how many.
func TestErasure_AnAdminsDeploymentCountsStayOutOfTheTenantsAuditExport(t *testing.T) {
	s, ts, st := overrideFixture(t)
	sink, err := auditchain.NewStoreSink(st, auditchain.ChainKeys{Current: []byte("export-test-chain-key-32-bytes!!")})
	if err != nil {
		t.Fatal(err)
	}
	s.SetEraseAudit(sink)
	for _, id := range []string{"s1", "s2", "s3"} {
		if err := st.SnapshotCreate(context.Background(), store.SnapshotRow{ID: id, SchemaVersion: 1, JSONContent: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	code, body := bearerCall(t, ts, adminBearer, "POST", "/v1/_erasure?tenant=acme", `{"subject":"zoe","dry_run":false,"confirm":"zoe"}`)
	if code != 200 || !strings.Contains(body, "3 snapshot(s) are stored") {
		t.Fatalf("the admin's erasure: %d %s, want the number of snapshots in its notes", code, body)
	}
	code, body = bearerCall(t, ts, opsBearer, "GET", "/v1/_audit", "")
	if code != 200 || !strings.Contains(body, "erase_result") || !strings.Contains(body, store.SubjectTraceKeptStoredSnapshots) {
		t.Fatalf("the tenant's export: %d %s, want the erasure's record", code, body)
	}
	for _, r := range exportLines(t, body) {
		var ev audit.Event
		if err := json.Unmarshal([]byte(r.Payload), &ev); err != nil {
			t.Fatal(err)
		}
		for _, f := range store.SubjectTraceDeploymentFamilies() {
			// The text's only digits are in its /v1/ routes.
			if text := strings.ReplaceAll(ev.EraseRetained[f], "/v1/", "/"); strings.ContainsAny(text, "0123456789") {
				t.Errorf("the tenant's audit record gives a deployment-wide number: %q", text)
			}
		}
	}
	if strings.Contains(body, "snapshot(s) are stored") {
		t.Errorf("the tenant's audit export carries the admin's note: %s", body)
	}
}
