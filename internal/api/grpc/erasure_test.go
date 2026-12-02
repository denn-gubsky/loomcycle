package grpc

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	lchttp "github.com/denn-gubsky/loomcycle/internal/api/http"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/erasure"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// TestErasureExecute_AuditRefusalIsUnavailable: the connector refuses a live
// erasure whose intent record cannot be written. Over HTTP that is a 503; over
// gRPC it must be Unavailable, naming the reason, not an opaque Internal.
func TestErasureExecute_AuditRefusalIsUnavailable(t *testing.T) {
	mc := &mockConnector{erasureErr: fmt.Errorf("%w: no audit sink configured", erasure.ErrAuditUnavailable)}
	srv := &Server{connector: mc}
	f := false
	_, err := srv.ErasureExecute(context.Background(), &loomcyclepb.ErasureExecuteRequest{
		Subject: "alice", DryRun: &f, Confirm: "alice",
	})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v (%v), want Unavailable", status.Code(err), err)
	}
}

// TestErasureExecute_AnUnevaluableLockIsUnavailable: a lock check that could
// not run is HTTP's 503 acl_unavailable; over gRPC it is Unavailable, not the
// PermissionDenied a lock that holds gets.
func TestErasureExecute_AnUnevaluableLockIsUnavailable(t *testing.T) {
	for cause, want := range map[error]codes.Code{erasure.ErrACLUnavailable: codes.Unavailable, erasure.ErrLocked: codes.PermissionDenied} {
		mc := &mockConnector{erasureErr: fmt.Errorf("access control: %w", cause)}
		srv := &Server{connector: mc}
		_, err := srv.ErasureExecute(context.Background(), &loomcyclepb.ErasureExecuteRequest{Subject: "alice"})
		if status.Code(err) != want {
			t.Errorf("%v: code = %v (%v), want %v", cause, status.Code(err), err, want)
		}
	}
}

// TestErasureExecute_WritesTheEraseAuditPair drives a live erasure over gRPC
// against the REAL HTTP server as the connector, and asserts the same two
// records an HTTP erasure writes. Before the audit moved into the connector
// path, a gRPC erasure deleted the subject and recorded nothing.
func TestErasureExecute_WritesTheEraseAuditPair(t *testing.T) {
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "grpc-erasure.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4}}
	httpSrv := lchttp.New(cfg, oneProvider{&answerProvider{}}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	sink := &eraseSink{}
	httpSrv.SetEraseAudit(sink)
	adapter := New(Config{Store: st, CancelReg: cancel.NewRegistry(), Connector: httpSrv, Runner: httpSrv})
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{
		TenantID: "acme", Subject: "ops", Scopes: []string{auth.ScopeTenant},
	})

	f := false
	if _, err := adapter.ErasureExecute(ctx, &loomcyclepb.ErasureExecuteRequest{
		Subject: "alice", DryRun: &f, Confirm: "alice",
	}); err != nil {
		t.Fatalf("erasure: %v", err)
	}
	if len(sink.events) != 2 || sink.events[0].Action != "erase_intent" || sink.events[1].Action != "erase_result" {
		t.Fatalf("audit = %+v, want erase_intent then erase_result", sink.events)
	}
	for i, ev := range sink.events {
		if ev.TargetTenant != "acme" || ev.TargetSubject != "alice" || ev.ActorSubject != "ops" {
			t.Errorf("record %d does not name the target and the actor: %+v", i, ev)
		}
	}
}

type eraseSink struct{ events []audit.Event }

func (s *eraseSink) Record(ev audit.Event) error {
	s.events = append(s.events, ev)
	return nil
}

// TestErasure_CarriesTheAccessField: the structured access field — groups,
// lists and tokens by def id and name — reaches a gRPC client on both RPCs,
// as it does the HTTP and MCP JSON.
func TestErasure_CarriesTheAccessField(t *testing.T) {
	access := erasure.Access{
		Groups: []string{"ops"}, Lists: []string{"readers"},
		Tokens: []erasure.TokenRef{{DefID: "def_1", Name: "u-alice"}},
	}
	mc := &mockConnector{erasureReport: erasure.Report{Access: access}, erasureResult: erasure.Result{Access: access}}
	srv := &Server{connector: mc}
	check := func(what string, got *loomcyclepb.ErasureAccess) {
		t.Helper()
		if len(got.GetGroups()) != 1 || got.GetGroups()[0] != "ops" ||
			len(got.GetLists()) != 1 || got.GetLists()[0] != "readers" ||
			len(got.GetTokens()) != 1 || got.GetTokens()[0].GetDefId() != "def_1" || got.GetTokens()[0].GetName() != "u-alice" {
			t.Errorf("%s access = %v", what, got)
		}
	}
	rep, err := srv.ErasureReport(context.Background(), &loomcyclepb.ErasureReportRequest{Subject: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	check("report", rep.GetAccess())
	res, err := srv.ErasureExecute(context.Background(), &loomcyclepb.ErasureExecuteRequest{Subject: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	check("execute", res.GetAccess())
}

// TestErasure_CarriesTheBoundSubjects: the subjects bound to the erased principal
// reach a gRPC caller as they reach an HTTP one — named when readable, the rest only
// counted — and an execute says why `erased` was not announced.
func TestErasure_CarriesTheBoundSubjects(t *testing.T) {
	bound := []erasure.BoundSubject{{DocumentID: "d1", NaturalKey: "person:ada", Path: "/facts/ada", RootChunkID: "r1", Readable: true}}
	mc := &mockConnector{
		erasureReport: erasure.Report{BoundSubjects: bound, BoundSubjectsWithheld: 2},
		erasureResult: erasure.Result{BoundSubjects: bound, BoundSubjectsWithheld: 2, NotAnnounced: "why"},
	}
	srv := &Server{connector: mc}
	check := func(what string, got []*loomcyclepb.ErasureBoundSubject, withheld int32) {
		t.Helper()
		if len(got) != 1 || got[0].GetDocumentId() != "d1" || got[0].GetNaturalKey() != "person:ada" || got[0].GetPath() != "/facts/ada" || withheld != 2 {
			t.Errorf("%s bound_subjects = %v withheld %d", what, got, withheld)
		}
	}
	rep, err := srv.ErasureReport(context.Background(), &loomcyclepb.ErasureReportRequest{Subject: "u-ada"})
	if err != nil {
		t.Fatal(err)
	}
	check("report", rep.GetBoundSubjects(), rep.GetBoundSubjectsWithheld())
	res, err := srv.ErasureExecute(context.Background(), &loomcyclepb.ErasureExecuteRequest{Subject: "u-ada"})
	if err != nil {
		t.Fatal(err)
	}
	check("execute", res.GetBoundSubjects(), res.GetBoundSubjectsWithheld())
	if res.GetNotAnnounced() != "why" {
		t.Errorf("execute not_announced = %q", res.GetNotAnnounced())
	}
}
