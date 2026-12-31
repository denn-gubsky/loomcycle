package grpc

import (
	"context"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func seedLabelledWalk(t *testing.T, st store.Store, tenant, user, team, project string) string {
	t.Helper()
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, tenant, "team:"+team, user)
	if err != nil {
		t.Fatal(err)
	}
	r, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "team:" + team, UserID: user, TenantID: tenant,
		ParentContext: &store.ParentContext{Labels: map[string]string{"project": project}}})
	if err != nil {
		t.Fatal(err)
	}
	return r.ID
}

func TestGrpcListWalks_FiltersAndShowsOnlyWalksTheCallerMayRead(t *testing.T) {
	adapter, st := tenantTestServer(t)
	alice := seedLabelledWalk(t, st, "acme", "alice", "dev", "p")
	bob := seedLabelledWalk(t, st, "acme", "bob", "docs", "p")
	seedLabelledWalk(t, st, "acme", "bob", "dev", "other")
	evil := seedLabelledWalk(t, st, "evil", "alice", "dev", "p")
	shared := seedLabelledWalk(t, st, "", "alice", "dev", "p")
	seedRunID(t, st, "acme", "alice", "writer")
	if err := st.FinishRun(context.Background(), alice, store.RunCompleted, "",
		store.Usage{Result: []byte(`{"final_text":"x","terminal":"done"}`)}, ""); err != nil {
		t.Fatal(err)
	}

	p := map[string]string{"project": "p"}
	restricted := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "acme", Subject: "alice",
		Scopes: []string{auth.ScopeRunsRead}, Restrictions: auth.Restrictions{Agents: []string{"writer"}}})
	for _, tc := range []struct {
		name string
		ctx  context.Context
		req  *loomcyclepb.ListWalksRequest
		want []string
	}{
		{"operator", scopedCtx("acme", "op", auth.ScopeTenant), &loomcyclepb.ListWalksRequest{Labels: p}, []string{bob, alice}},
		{"operator_cannot_name_another_tenant", scopedCtx("acme", "op", auth.ScopeTenant), &loomcyclepb.ListWalksRequest{Labels: p, Tenant: "evil"}, []string{bob, alice}},
		{"team", scopedCtx("acme", "op", auth.ScopeTenant), &loomcyclepb.ListWalksRequest{Labels: p, Team: "docs"}, []string{bob}},
		{"member", scopedCtx("acme", "alice", auth.ScopeUser), &loomcyclepb.ListWalksRequest{}, []string{alice}},
		{"member_with_no_subject", scopedCtx("acme", "", auth.ScopeUser), &loomcyclepb.ListWalksRequest{}, nil},
		{"operator_of_the_shared_tenant", scopedCtx("", "op", auth.ScopeTenant), &loomcyclepb.ListWalksRequest{}, []string{shared}},
		{"token_limited_to_an_agent", restricted, &loomcyclepb.ListWalksRequest{}, nil},
		{"admin", scopedCtx("", "root", auth.ScopeAdmin), &loomcyclepb.ListWalksRequest{Labels: p}, []string{shared, evil, bob, alice}},
		{"admin_one_tenant", scopedCtx("", "root", auth.ScopeAdmin), &loomcyclepb.ListWalksRequest{Tenant: "evil"}, []string{evil}},
	} {
		resp, err := adapter.ListWalks(tc.ctx, tc.req)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		var got []string
		for _, w := range resp.GetWalks() {
			got = append(got, w.GetRunId())
			if w.GetRunId() == alice && (w.GetTeam() != "dev" || w.GetTerminal() != "done" || w.GetParentContext().GetLabels()["project"] != "p") {
				t.Errorf("%s: row = %v, want team dev, terminal done and the label", tc.name, w)
			}
		}
		slices.Sort(got)
		slices.Sort(tc.want)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: listed %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestGrpcListWalks_FindsTheWalksOfABoardChunk(t *testing.T) {
	adapter, st := tenantTestServer(t)
	ctx := context.Background()
	seedLabelledWalk(t, st, "acme", "alice", "dev", "p")
	sess, err := st.CreateSession(ctx, "acme", "team:dev", "alice")
	if err != nil {
		t.Fatal(err)
	}
	bound, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "team:dev", UserID: "alice", TenantID: "acme",
		RunConfig: []byte(`{"team":{"board":{"scope":"tenant","chunk_id":"c1"}}}`)})
	if err != nil {
		t.Fatal(err)
	}
	op := scopedCtx("acme", "op", auth.ScopeTenant)
	for scope, want := range map[string]int{"": 1, "tenant": 1, "user": 0} {
		resp, err := adapter.ListWalks(op, &loomcyclepb.ListWalksRequest{BoardChunkId: "c1", BoardScope: scope})
		if err != nil || len(resp.GetWalks()) != want || (want == 1 && resp.GetWalks()[0].GetRunId() != bound.ID) {
			t.Errorf("scope %q: %v, %v; want %d walk", scope, resp.GetWalks(), err, want)
		}
	}
}

func TestGrpcListWalks_RefusesMalformedArguments(t *testing.T) {
	adapter, _ := tenantTestServer(t)
	for name, req := range map[string]*loomcyclepb.ListWalksRequest{
		"label name": {Labels: map[string]string{"Project": "p"}}, "status": {Statuses: []string{"done"}},
		"limit": {Limit: 101}, "negative limit": {Limit: -1}, "cursor": {Cursor: "x"},
		"scope without a chunk": {BoardScope: "tenant"},
	} {
		if _, err := adapter.ListWalks(context.Background(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: err = %v, want InvalidArgument", name, err)
		}
	}
	if got := requiredScopeForRPC(grpcMethodPrefix + "ListWalks"); got != auth.ScopeRunsRead {
		t.Errorf("ListWalks scope = %q, want %q", got, auth.ScopeRunsRead)
	}
}

// A walk's row says who waits for a person, in the listing and in GetRun.
func TestGrpcWalkRead_CarriesNeedsPerson(t *testing.T) {
	adapter, st := tenantTestServer(t)
	ctx := context.Background()
	walk := seedLabelledWalk(t, st, "acme", "alice", "dev", "p")
	if _, err := st.InterruptCreate(ctx, store.InterruptRow{InterruptID: "intr_1", RunID: walk, Kind: store.InterruptKindQuestion, Status: store.InterruptStatusPending,
		Priority: "normal", Question: "?", CreatedAt: time.Now(), WalkPause: &store.WalkPause{Type: store.WalkPauseIterationCap, State: "qa"}}); err != nil {
		t.Fatal(err)
	}
	op := scopedCtx("acme", "op", auth.ScopeTenant)
	list, err := adapter.ListWalks(op, &loomcyclepb.ListWalksRequest{})
	if err != nil {
		t.Fatal(err)
	}
	one, err := adapter.GetRun(op, &loomcyclepb.GetRunRequest{RunId: walk})
	if err != nil {
		t.Fatal(err)
	}
	for where, a := range map[string]*loomcyclepb.Agent{"ListWalks": list.GetWalks()[0], "GetRun": one} {
		n := a.GetNeedsPerson()
		if n.GetCount() != 1 || n.GetWaits()[0].GetKind() != "pause" || n.GetWaits()[0].GetInterruptId() != "intr_1" ||
			n.GetWaits()[0].GetPauseType() != "iteration_cap" || n.GetWaits()[0].GetState() != "qa" {
			t.Errorf("%s: needs_person = %v, want the walk's pause", where, n)
		}
	}
}
