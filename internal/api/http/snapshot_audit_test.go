package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func snapshotAdmin() auth.Principal {
	return auth.Principal{TenantID: "ops", Subject: "root", TokenSuffix: "abcd", Scopes: []string{auth.ScopeAdmin}}
}

func seedSnapshot(t *testing.T, s *Server) string {
	t.Helper()
	d, err := s.CreateSnapshot(context.Background(), connector.CreateSnapshotRequest{})
	if err != nil {
		t.Fatalf("create snapshot: %v", err)
	}
	return d.SnapshotID
}

// A snapshot holds every tenant's data: making one, reading it out and
// deleting it each leave a record of who did it to which snapshot, over HTTP
// and over the connector gRPC and MCP share.
func TestSnapshotAudit_CreateReadExportAndDeleteAreRecorded(t *testing.T) {
	s, _ := tokenAuthServer(t, "legacy")
	sink := &recordingSink{}
	s.tokenAudit = sink
	admin := snapshotAdmin()
	ctx := auth.WithPrincipal(context.Background(), admin)

	check := func(what, action, id string) {
		t.Helper()
		if len(sink.events) != 1 {
			t.Fatalf("%s: %d audit records, want 1: %+v", what, len(sink.events), sink.events)
		}
		ev := sink.events[0]
		if ev.Action != action || ev.TargetName != id || id == "" || ev.ActorSubject != "root" ||
			ev.ActorTenant != "ops" || ev.ActorTokenSuffix != "abcd" || ev.ChangeStatus != "intent" {
			t.Errorf("%s: record = %+v; want action %s on %q by ops/root", what, ev, action, id)
		}
		sink.events = nil
	}

	rec := httptest.NewRecorder()
	s.handleCreateSnapshot(rec, bodyReq("POST", "/v1/_snapshots", "", admin, "", ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var created snapshotCreateResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	check("HTTP create", "snapshot_created", created.ID)

	rec = httptest.NewRecorder()
	s.handleGetSnapshot(rec, bodyReq("GET", "/v1/_snapshots/"+created.ID, "", admin, "id", created.ID))
	check("HTTP get", "snapshot_read", created.ID)

	rec = httptest.NewRecorder()
	s.handleExportSnapshot(rec, bodyReq("GET", "/v1/_snapshots/"+created.ID+"/export", "", admin, "id", created.ID))
	check("HTTP export", "snapshot_exported", created.ID)

	rec = httptest.NewRecorder()
	s.handleDeleteSnapshot(rec, bodyReq("DELETE", "/v1/_snapshots/"+created.ID, "", admin, "id", created.ID))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	check("HTTP delete", "snapshot_deleted", created.ID)

	d, err := s.CreateSnapshot(ctx, connector.CreateSnapshotRequest{})
	if err != nil {
		t.Fatalf("connector create: %v", err)
	}
	check("connector create", "snapshot_created", d.SnapshotID)
	if _, err := s.GetSnapshot(ctx, d.SnapshotID); err != nil {
		t.Fatalf("connector get: %v", err)
	}
	check("connector get", "snapshot_read", d.SnapshotID)
	if _, err := s.ExportSnapshot(ctx, d.SnapshotID); err != nil {
		t.Fatalf("connector export: %v", err)
	}
	check("connector export", "snapshot_exported", d.SnapshotID)
	if err := s.DeleteSnapshot(ctx, d.SnapshotID); err != nil {
		t.Fatalf("connector delete: %v", err)
	}
	check("connector delete", "snapshot_deleted", d.SnapshotID)

	// A delete of a snapshot that is not there is idempotent, and the trail
	// does not say one was removed.
	if err := s.DeleteSnapshot(ctx, "snap_missing"); err != nil {
		t.Fatalf("delete of a missing snapshot: %v", err)
	}
	if len(sink.events) != 2 || sink.events[1].ChangeStatus != "failed" {
		t.Errorf("delete of a missing snapshot: %+v; want an intent then a failed row", sink.events)
	}
}

// failingSnapshotStore cannot store or delete a snapshot.
type failingSnapshotStore struct{ store.Store }

func (failingSnapshotStore) SnapshotCreate(context.Context, store.SnapshotRow) error {
	return errors.New("disk full")
}

func (failingSnapshotStore) SnapshotDelete(context.Context, string) (bool, error) {
	return false, errors.New("disk full")
}

// A create or delete the store refuses is marked failed, so the trail never
// reads as a snapshot made or removed.
func TestSnapshotAudit_AStoreFailureIsRecordedAsFailed(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	id := seedSnapshot(t, s)
	sink := &recordingSink{}
	s.tokenAudit = sink
	s.store = failingSnapshotStore{st}
	admin := snapshotAdmin()
	ctx := auth.WithPrincipal(context.Background(), admin)

	check := func(what, action string) {
		t.Helper()
		if len(sink.events) != 2 || sink.events[0].Action != action || sink.events[0].ChangeStatus != "intent" ||
			sink.events[1].Action != action || sink.events[1].ChangeStatus != "failed" {
			t.Errorf("%s: records = %+v; want an intent then a failed %s", what, sink.events, action)
		}
		sink.events = nil
	}

	rec := httptest.NewRecorder()
	s.handleCreateSnapshot(rec, bodyReq("POST", "/v1/_snapshots", "", admin, "", ""))
	check("HTTP create", "snapshot_created")
	rec = httptest.NewRecorder()
	s.handleDeleteSnapshot(rec, bodyReq("DELETE", "/v1/_snapshots/"+id, "", admin, "id", id))
	check("HTTP delete", "snapshot_deleted")
	if _, err := s.CreateSnapshot(ctx, connector.CreateSnapshotRequest{}); err == nil {
		t.Error("connector create with the store failing succeeded")
	}
	check("connector create", "snapshot_created")
	if err := s.DeleteSnapshot(ctx, id); err == nil {
		t.Error("connector delete with the store failing succeeded")
	}
	check("connector delete", "snapshot_deleted")
}

// As with restore, a snapshot is not made, handed out or deleted when the
// record of it cannot be written.
func TestSnapshotAudit_RefusedWhenItsRecordCannotBeWritten(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	id := seedSnapshot(t, s)
	s.tokenAudit = failingSink{errAuditDown}
	admin := snapshotAdmin()
	ctx := auth.WithPrincipal(context.Background(), admin)

	for what, h := range map[string]struct {
		method string
		fn     http.HandlerFunc
	}{
		"create": {"POST", s.handleCreateSnapshot},
		"get":    {"GET", s.handleGetSnapshot},
		"export": {"GET", s.handleExportSnapshot},
		"delete": {"DELETE", s.handleDeleteSnapshot},
	} {
		rec := httptest.NewRecorder()
		h.fn(rec, bodyReq(h.method, "/v1/_snapshots/"+id, "", admin, "id", id))
		wantAuditUnavailable(t, what, rec.Code, rec.Body.String())
		if strings.Contains(rec.Body.String(), "schema_version") {
			t.Errorf("%s: the refusal carries snapshot content: %s", what, rec.Body.String())
		}
	}

	_, createErr := s.CreateSnapshot(ctx, connector.CreateSnapshotRequest{})
	got, getErr := s.GetSnapshot(ctx, id)
	out, exportErr := s.ExportSnapshot(ctx, id)
	for what, err := range map[string]error{
		"connector create": createErr,
		"connector get":    getErr,
		"connector export": exportErr,
		"connector delete": s.DeleteSnapshot(ctx, id),
	} {
		if err == nil || !strings.Contains(err.Error(), "audit_unavailable") {
			t.Errorf("%s with the audit sink failing: %v; want audit_unavailable", what, err)
		}
	}
	if len(got.JSONContent) != 0 || len(out.RawJSON) != 0 {
		t.Errorf("a refused read returned snapshot content")
	}

	rows, err := st.SnapshotList(context.Background(), "", 10)
	if err != nil || len(rows) != 1 || rows[0].ID != id {
		t.Errorf("snapshots after the refusals = %+v, %v; want only %s", rows, err, id)
	}
}

// cancellingSink records, then ends the caller's request: a client that hangs
// up right after the intent is written.
type cancellingSink struct {
	recordingSink
	cancel context.CancelFunc
}

func (c *cancellingSink) Record(ev audit.Event) error {
	err := c.recordingSink.Record(ev)
	c.cancel()
	return err
}

// Once recorded, a create or delete runs to its end whether or not the caller
// is still there, so the record matches the store.
func TestSnapshotAudit_ACallerThatHangsUpDoesNotSplitTheRecordFromTheStore(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	admin := snapshotAdmin()
	ids := func() []string {
		t.Helper()
		rows, err := st.SnapshotList(context.Background(), "", 10)
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return out
	}
	hangUp := func() (context.Context, *cancellingSink) {
		ctx, cancel := context.WithCancel(auth.WithPrincipal(context.Background(), admin))
		t.Cleanup(cancel)
		sink := &cancellingSink{cancel: cancel}
		s.tokenAudit = sink
		return ctx, sink
	}
	onlyIntent := func(what string, sink *cancellingSink) {
		t.Helper()
		if len(sink.events) != 1 || sink.events[0].ChangeStatus != "intent" {
			t.Errorf("%s: records = %+v; want the intent alone", what, sink.events)
		}
	}

	ctx, sink := hangUp()
	s.handleCreateSnapshot(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/_snapshots", strings.NewReader("")).WithContext(ctx))
	made := ids()
	if len(made) != 1 {
		t.Fatalf("HTTP create after a hang-up stored %v, want one snapshot", made)
	}
	onlyIntent("HTTP create", sink)

	ctx, sink = hangUp()
	req := httptest.NewRequest("DELETE", "/v1/_snapshots/"+made[0], nil).WithContext(ctx)
	req.SetPathValue("id", made[0])
	s.handleDeleteSnapshot(httptest.NewRecorder(), req)
	if left := ids(); len(left) != 0 {
		t.Errorf("HTTP delete after a hang-up left %v", left)
	}
	onlyIntent("HTTP delete", sink)

	ctx, sink = hangUp()
	d, err := s.CreateSnapshot(ctx, connector.CreateSnapshotRequest{})
	if err != nil {
		t.Fatalf("connector create after a hang-up: %v", err)
	}
	onlyIntent("connector create", sink)

	ctx, sink = hangUp()
	if err := s.DeleteSnapshot(ctx, d.SnapshotID); err != nil {
		t.Errorf("connector delete after a hang-up: %v", err)
	}
	if left := ids(); len(left) != 0 {
		t.Errorf("connector delete after a hang-up left %v", left)
	}
	onlyIntent("connector delete", sink)
}

// lostAnswerSnapshotStore commits and then reports an error, as a connection
// lost after the commit does.
type lostAnswerSnapshotStore struct{ store.Store }

func (l lostAnswerSnapshotStore) SnapshotCreate(ctx context.Context, row store.SnapshotRow) error {
	if err := l.Store.SnapshotCreate(ctx, row); err != nil {
		return err
	}
	return errors.New("connection lost")
}

func (l lostAnswerSnapshotStore) SnapshotDelete(ctx context.Context, id string) (bool, error) {
	if _, err := l.Store.SnapshotDelete(ctx, id); err != nil {
		return false, err
	}
	return false, errors.New("connection lost")
}

// An error that left the change made is not recorded as a failed change.
func TestSnapshotAudit_ALostAnswerIsNotRecordedAsFailed(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	sink := &recordingSink{}
	s.tokenAudit = sink
	s.store = lostAnswerSnapshotStore{st}
	ctx := auth.WithPrincipal(context.Background(), snapshotAdmin())

	if _, err := s.CreateSnapshot(ctx, connector.CreateSnapshotRequest{}); err == nil {
		t.Fatal("create succeeded")
	}
	if len(sink.events) != 1 {
		t.Fatalf("create: records = %+v; want the intent alone", sink.events)
	}
	id := sink.events[0].TargetName
	sink.events = nil
	if err := s.DeleteSnapshot(ctx, id); err == nil {
		t.Fatal("delete succeeded")
	}
	if len(sink.events) != 1 {
		t.Errorf("delete: records = %+v; want the intent alone", sink.events)
	}
}
