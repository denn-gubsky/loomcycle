package grpc

import (
	"context"
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func TestWalkGroup_DelegatesToTheConnector(t *testing.T) {
	mc := &mockConnector{walkGroupRes: connector.WalkGroupResult{Groups: []connector.WalkGroup{
		{Tenant: "acme", Name: "dev", MaxRunning: 3, Running: 2, Queued: 1, UpdatedAt: "2027-01-02T10:00:00Z", UpdatedBy: "ops"}}}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()
	resp, err := client.WalkGroup(context.Background(), &loomcyclepb.WalkGroupRequest{Op: "set", Tenant: "globex", Name: "dev", MaxRunning: 3})
	if err != nil {
		t.Fatal(err)
	}
	if want := (connector.WalkGroupRequest{Op: "set", Tenant: "globex", Name: "dev", MaxRunning: 3}); mc.walkGroupReq != want {
		t.Errorf("connector got %+v, want %+v", mc.walkGroupReq, want)
	}
	if len(resp.GetGroups()) != 1 {
		t.Fatalf("response = %+v", resp)
	}
	if g := resp.GetGroups()[0]; g.GetTenant() != "acme" || g.GetName() != "dev" || g.GetMaxRunning() != 3 || g.GetRunning() != 2 ||
		g.GetQueued() != 1 || g.GetUpdatedAt() != "2027-01-02T10:00:00Z" || g.GetUpdatedBy() != "ops" {
		t.Errorf("entry = %+v", g)
	}
	for sentinel, want := range map[error]codes.Code{
		connector.ErrWalkGroupInvalid:          codes.InvalidArgument,
		connector.ErrWalkGroupForbidden:        codes.PermissionDenied,
		connector.ErrWalkGroupNotFound:         codes.NotFound,
		connector.ErrWalkGroupInUse:            codes.FailedPrecondition,
		connector.ErrWalkGroupStoreUnavailable: codes.FailedPrecondition,
		errors.New("boom"):                     codes.Internal,
	} {
		mc.walkGroupErr = connector.WithMessage(sentinel, "why")
		if _, err := client.WalkGroup(context.Background(), &loomcyclepb.WalkGroupRequest{Op: "list"}); status.Code(err) != want {
			t.Errorf("%v maps to %v, want %v", sentinel, status.Code(err), want)
		}
	}
}

// A walk that waits for its group says where it stands, in the single-run read
// and in the listing, as over HTTP.
func TestWalkReads_ShowAWaitingWalksPlace(t *testing.T) {
	adapter, st := tenantTestServer(t)
	ctx := context.Background()
	if err := st.WalkGroupPut(ctx, store.WalkGroupRow{TenantID: "acme", Name: "dev", MaxRunning: 1}); err != nil {
		t.Fatal(err)
	}
	want := map[string]int32{}
	for i := range 3 {
		placed, err := st.CreateWalkInGroup(ctx, store.RunIdentity{AgentID: "team:dev", UserID: "alice", TenantID: "acme"},
			store.WalkPlaceRequest{Group: "dev", MaxQueued: 10, Input: []byte(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		want[placed.Run.ID] = int32(i) // the first runs, the next two wait
	}
	as := scopedCtx("acme", "op", auth.ScopeTenant)
	list, err := adapter.ListWalks(as, &loomcyclepb.ListWalksRequest{})
	if err != nil || len(list.GetWalks()) != len(want) {
		t.Fatalf("ListWalks: %v, %d walks", err, len(list.GetWalks()))
	}
	for _, w := range list.GetWalks() {
		one, err := adapter.GetRun(as, &loomcyclepb.GetRunRequest{RunId: w.GetRunId()})
		if err != nil {
			t.Fatal(err)
		}
		reason := ""
		if want[w.GetRunId()] > 0 {
			reason = "walk_limit"
		}
		for from, a := range map[string]*loomcyclepb.Agent{"ListWalks": w, "GetRun": one} {
			if a.GetQueuePosition() != want[w.GetRunId()] || a.GetQueueReason() != reason {
				t.Errorf("%s: position %d reason %q, want %d %q", from, a.GetQueuePosition(), a.GetQueueReason(), want[w.GetRunId()], reason)
			}
		}
	}
}
