package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// createBarrierStore holds every token insert until want inserts have
// arrived or wait has passed, so mints that each passed the audit-stream
// check before any of them stored its row all reach the insert together:
// the interleaving the check has to survive.
type createBarrierStore struct {
	store.Store
	want    int32
	wait    time.Duration
	arrived atomic.Int32
	all     chan struct{}
	once    sync.Once
}

func (b *createBarrierStore) OperatorTokenDefCreate(ctx context.Context, row store.OperatorTokenDefRow) (store.OperatorTokenDefRow, error) {
	if b.arrived.Add(1) >= b.want {
		b.once.Do(func() { close(b.all) })
	}
	select {
	case <-b.all:
	case <-time.After(b.wait):
	}
	return b.Store.OperatorTokenDefCreate(ctx, row)
}

// Concurrent mints of distinct names on a server that did not open the
// store-backed audit stream, with no principal yet, leave exactly one live
// token, whichever path mints: the per-user mint route and the
// OperatorTokenDef tool (every transport reaches the tool) share one guard,
// whose posture check and insert are one step, so a second mint sees the
// first one's row and is refused (review of #3195: mints that all counted
// before any stored ran the server multi-principal with no audit stream).
func TestMintUserToken_ConcurrentMintsLeaveOnePrincipalWithoutTheAuditStream(t *testing.T) {
	s, st := tokenAuthServer(t, "") // no legacy token: one mint is allowed
	s.SetAuditStreamRunning(false)
	seedUser(t, st, "acme", "alice", "tenant", "active")
	const routeMints, toolMints = 3, 3
	s.store = &createBarrierStore{Store: st, want: routeMints + toolMints, wait: 500 * time.Millisecond, all: make(chan struct{})}
	hasher, err := s.hasher()
	if err != nil {
		t.Fatal(err)
	}
	tool := &builtin.OperatorTokenDef{Store: s.store, Hasher: hasher, Audit: audit.NopSink{},
		MintNeedsAuditStream: s.AuditStreamMintGuard}
	toolCtx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_admin", UserID: "ops"})
	toolCtx = tools.WithOperatorTokenDefPolicy(toolCtx, tools.OperatorTokenDefPolicyValue{Admin: true})

	routeCodes := make([]int, routeMints)
	toolRes := make([]tools.Result, toolMints)
	var wg sync.WaitGroup
	for i := range routeMints {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			s.handleMintUserToken(rec, bodyReq("POST", "/v1/_users/alice/tokens",
				fmt.Sprintf(`{"name":"m%d"}`, i), tenantOp, "subject", "alice"))
			routeCodes[i] = rec.Code
		})
	}
	for i := range toolMints {
		wg.Go(func() {
			res, err := tool.Execute(toolCtx, json.RawMessage(fmt.Sprintf(
				`{"op":"create","name":"t%d","tenant_id":"acme","subject":"bob","scopes":["runs:read"]}`, i)))
			if err != nil {
				res = tools.Result{IsError: true, Text: err.Error()}
			}
			toolRes[i] = res
		})
	}
	wg.Wait()

	created := 0
	for _, c := range routeCodes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
		default:
			t.Fatalf("route mint answered %d, want 201 or 409 (codes %v)", c, routeCodes)
		}
	}
	for _, r := range toolRes {
		switch {
		case !r.IsError:
			created++
		case !strings.Contains(r.Text, "LOOMCYCLE_SECRET_KEY"):
			t.Fatalf("tool create refused for another reason: %s", r.Text)
		}
	}
	names, err := st.OperatorTokenDefListNames(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if created != 1 || len(names) != 1 {
		t.Fatalf("%d concurrent mints: %d created, %d live token names %v; want exactly 1 (route codes %v)",
			routeMints+toolMints, created, len(names), names, routeCodes)
	}
}
