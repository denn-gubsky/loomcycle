package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HX P3 — the outbox of outbound webhook sends
// (store.OutboundDeliveryStore).

// RunOutboundDeliveries asserts the outbound_webhook_deliveries contract
// against a backend, each case on a fresh store from factory. Its own runner
// beside Run, as RunOutboundWebhookDefs is.
func RunOutboundDeliveries(t *testing.T, factory Factory) {
	t.Helper()
	for name, fn := range map[string]func(*testing.T, store.Store){
		"EnqueueThenGetReadsTheRowBack":             testOutboundDeliveryEnqueueThenGet,
		"EnqueueOfAKnownIDReturnsTheExistingRow":    testOutboundDeliveryEnqueueKnownID,
		"IdempotencyKeyDedupesWithinRunTreeAndName": testOutboundDeliveryIdempotencyKey,
		"MaxPendingRefusesAtTheTenantsQueuedCap":    testOutboundDeliveryMaxPending,
		"ClaimLeasesDueUnleasedRowsOldestFirst":     testOutboundDeliveryClaim,
		"ConcurrentClaimsNeverShareARow":            testOutboundDeliveryClaimExclusive,
		"ClaimKeepsATenantToItsShare":               testOutboundDeliveryClaimShare,
		"ClaimServesATenantHoldingNothingFirst":     testOutboundDeliveryClaimNewcomerFirst,
		"ConcurrentSharedClaimsNeverShareARow":      testOutboundDeliveryClaimShareExclusive,
		"SettleIsACompareAndSetOnTheLease":          testOutboundDeliverySettle,
		"SettleQueuedRequeuesAtNextAttempt":         testOutboundDeliverySettleRequeue,
		"TenantsDoNotSeeEachOther":                  testOutboundDeliveryTenantIsolation,
		"ListFiltersAndPagesNewestFirst":            testOutboundDeliveryList,
		"PurgeFinishedDeletesOnlyOldTerminalRows":   testOutboundDeliveryPurge,
		"DeleteForUserDeletesOnlyThatUsersRows":     testOutboundDeliveryDeleteForUser,
		"BodyAndParamsKeepTheirBytes":               testOutboundDeliveryBytes,
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			fn(t, s)
		})
	}
}

// odBase is a fixed instant, truncated to the microsecond Postgres keeps.
var odBase = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func mkDelivery(tenant, id string, created time.Time) store.OutboundDelivery {
	return store.OutboundDelivery{
		DeliveryID: id, TenantID: tenant, UserID: "alice", RunID: "run_" + id, RootRunID: "root_1",
		Name: "crm", Scope: store.OutboundWebhookScopeTenant, DefID: "owd_1", Mode: store.OutboundDeliveryModeSend,
		Params: json.RawMessage(`{"id":7}`), Body: json.RawMessage(`{"event":"` + id + `"}`),
		MaxAttempts: 5, NextAttemptAt: created, ExpiresAt: created.Add(24 * time.Hour), CreatedAt: created,
	}
}

func mustEnqueue(t *testing.T, s store.Store, d store.OutboundDelivery, maxPending int) store.OutboundDelivery {
	t.Helper()
	row, created, err := s.OutboundDeliveryEnqueue(context.Background(), d, maxPending)
	if err != nil || !created {
		t.Fatalf("enqueue %s: created=%v err=%v", d.DeliveryID, created, err)
	}
	return row
}

func mustGetDelivery(t *testing.T, s store.Store, tenant, id string) store.OutboundDelivery {
	t.Helper()
	got, err := s.OutboundDeliveryGet(context.Background(), tenant, id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return got
}

func deliveryIDs(rows []store.OutboundDelivery) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.DeliveryID
	}
	return out
}

func sameDeliveryIDs(got []store.OutboundDelivery, want ...string) bool {
	return fmt.Sprint(deliveryIDs(got)) == fmt.Sprint(want)
}

// claimOne claims every due row and returns id's. The lease ends at now, so
// the other rows it leased are claimable again at once.
func claimOne(t *testing.T, s store.Store, now time.Time, id string) store.OutboundDelivery {
	t.Helper()
	rows, err := s.OutboundDeliveryClaim(context.Background(), now, now, 100, store.OutboundDeliveryShare{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.DeliveryID == id {
			return r
		}
	}
	t.Fatalf("claim at %v did not return %s (got %v)", now, id, deliveryIDs(rows))
	return store.OutboundDelivery{}
}

// settleAs claims id at now and settles it with state.
func settleAs(t *testing.T, s store.Store, now time.Time, id, state string, finished time.Time) {
	t.Helper()
	r := claimOne(t, s, now, id)
	ok, err := s.OutboundDeliverySettle(context.Background(), id, r.LeaseToken,
		store.OutboundDeliverySettlement{State: state, Attempts: 1, LastStatus: 200, FinishedAt: finished})
	if err != nil || !ok {
		t.Fatalf("settle %s as %s: %v %v", id, state, ok, err)
	}
}

func testOutboundDeliveryEnqueueThenGet(t *testing.T, s store.Store) {
	d := mkDelivery("t1", "od_1", odBase)
	d.IdempotencyKey = "k1"
	// Fields a caller cannot set at enqueue are reset by the store.
	d.State, d.Attempts, d.LeaseToken, d.LastError = store.OutboundDeliveryDead, 3, "stolen", "x"
	row := mustEnqueue(t, s, d, 0)
	got := mustGetDelivery(t, s, "t1", "od_1")
	if got.State != store.OutboundDeliveryQueued || got.Attempts != 0 || got.LeaseToken != "" || got.LastError != "" ||
		!got.LeaseUntil.IsZero() || !got.FinishedAt.IsZero() {
		t.Errorf("a new row is not plainly queued: %+v", got)
	}
	if got.TenantID != "t1" || got.UserID != "alice" || got.RunID != "run_od_1" || got.RootRunID != "root_1" ||
		got.Name != "crm" || got.Scope != store.OutboundWebhookScopeTenant || got.ScopeID != "" || got.DefID != "owd_1" ||
		got.Mode != store.OutboundDeliveryModeSend || got.MaxAttempts != 5 || got.IdempotencyKey != "k1" ||
		!got.CreatedAt.Equal(odBase) || !got.NextAttemptAt.Equal(odBase) || !got.ExpiresAt.Equal(odBase.Add(24*time.Hour)) {
		t.Errorf("read back %+v", got)
	}
	if row.State != got.State || row.DeliveryID != got.DeliveryID {
		t.Errorf("enqueue returned %+v, get %+v", row, got)
	}
	if _, err := s.OutboundDeliveryGet(context.Background(), "t1", "od_missing"); !isNotFound(err) {
		t.Errorf("a missing delivery: %v, want *ErrNotFound", err)
	}
	bad := mkDelivery("t1", "od_bad", odBase)
	bad.Mode = "push"
	if _, _, err := s.OutboundDeliveryEnqueue(context.Background(), bad, 0); err == nil {
		t.Error("an unknown mode was queued")
	}
}

func testOutboundDeliveryEnqueueKnownID(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustEnqueue(t, s, mkDelivery("t1", "od_1", odBase), 0)
	again := mkDelivery("t1", "od_1", odBase.Add(time.Hour))
	again.Body = json.RawMessage(`{"event":"other"}`)
	row, created, err := s.OutboundDeliveryEnqueue(ctx, again, 0)
	if err != nil || created {
		t.Fatalf("re-enqueue: created=%v err=%v", created, err)
	}
	if string(row.Body) != `{"event":"od_1"}` || !row.CreatedAt.Equal(odBase) {
		t.Errorf("re-enqueue returned %+v, want the first row", row)
	}
	// The id is global: another tenant's enqueue under it neither sees nor
	// replaces the row.
	if _, created, err := s.OutboundDeliveryEnqueue(ctx, mkDelivery("t2", "od_1", odBase), 0); err == nil || created {
		t.Errorf("another tenant reused an id: created=%v err=%v", created, err)
	}
	if n, _ := s.OutboundDeliveryCountPending(ctx, "t1"); n != 1 {
		t.Errorf("pending = %d, want 1", n)
	}
}

func testOutboundDeliveryIdempotencyKey(t *testing.T, s store.Store) {
	ctx := context.Background()
	first := mkDelivery("t1", "od_1", odBase)
	first.IdempotencyKey = "k"
	mustEnqueue(t, s, first, 0)

	dup := mkDelivery("t1", "od_2", odBase)
	dup.IdempotencyKey = "k"
	dup.RunID = "run_child" // another run of the same tree
	row, created, err := s.OutboundDeliveryEnqueue(ctx, dup, 0)
	if err != nil || created || row.DeliveryID != "od_1" {
		t.Fatalf("same key, tree and name: row=%s created=%v err=%v, want od_1 not created", row.DeliveryID, created, err)
	}

	otherTree := mkDelivery("t1", "od_3", odBase)
	otherTree.IdempotencyKey, otherTree.RootRunID = "k", "root_2"
	otherName := mkDelivery("t1", "od_4", odBase)
	otherName.IdempotencyKey, otherName.Name = "k", "slack"
	noKey := mkDelivery("t1", "od_5", odBase)
	noKeyAgain := mkDelivery("t1", "od_6", odBase)
	otherTenant := mkDelivery("t2", "od_7", odBase)
	otherTenant.IdempotencyKey = "k"
	for _, d := range []store.OutboundDelivery{otherTree, otherName, noKey, noKeyAgain, otherTenant} {
		mustEnqueue(t, s, d, 0)
	}
	if n, _ := s.OutboundDeliveryCountPending(ctx, "t1"); n != 5 {
		t.Errorf("t1 pending = %d, want 5", n)
	}
}

func testOutboundDeliveryMaxPending(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustEnqueue(t, s, mkDelivery("t1", "od_1", odBase), 2)
	mustEnqueue(t, s, mkDelivery("t1", "od_2", odBase.Add(time.Second)), 2)
	if _, created, err := s.OutboundDeliveryEnqueue(ctx, mkDelivery("t1", "od_3", odBase), 2); !errors.Is(err, store.ErrOutboundQueueFull) || created {
		t.Fatalf("at the cap: created=%v err=%v, want ErrOutboundQueueFull", created, err)
	}
	if _, err := s.OutboundDeliveryGet(ctx, "t1", "od_3"); !isNotFound(err) {
		t.Errorf("a refused enqueue left a row: %v", err)
	}
	// A duplicate at the cap is still answered with its row, not refused.
	if row, created, err := s.OutboundDeliveryEnqueue(ctx, mkDelivery("t1", "od_1", odBase), 2); err != nil || created || row.DeliveryID != "od_1" {
		t.Errorf("a known id at the cap: %s %v %v", row.DeliveryID, created, err)
	}
	// Another tenant has its own count.
	mustEnqueue(t, s, mkDelivery("t2", "od_4", odBase), 2)
	// No cap at all.
	mustEnqueue(t, s, mkDelivery("t1", "od_5", odBase), 0)
	// A delivered row frees its slot: only queued rows count.
	settleAs(t, s, odBase.Add(time.Hour), "od_1", store.OutboundDeliveryDelivered, time.Time{})
	settleAs(t, s, odBase.Add(time.Hour), "od_5", store.OutboundDeliveryDelivered, time.Time{})
	mustEnqueue(t, s, mkDelivery("t1", "od_6", odBase), 2)
	if n, _ := s.OutboundDeliveryCountPending(ctx, "t1"); n != 2 {
		t.Errorf("t1 pending = %d, want 2", n)
	}
}

func testOutboundDeliveryClaim(t *testing.T, s store.Store) {
	ctx := context.Background()
	now := odBase.Add(time.Hour)
	for id, at := range map[string]time.Time{
		"od_c": odBase.Add(30 * time.Minute), "od_a": odBase.Add(10 * time.Minute),
		"od_b": odBase.Add(20 * time.Minute), "od_later": now.Add(time.Minute),
	} {
		d := mkDelivery("t1", id, odBase)
		d.NextAttemptAt = at
		mustEnqueue(t, s, d, 0)
	}
	got, err := s.OutboundDeliveryClaim(ctx, now, now.Add(time.Minute), 2, store.OutboundDeliveryShare{})
	if err != nil || !sameDeliveryIDs(got, "od_a", "od_b") {
		t.Fatalf("claim limit 2: %v %v, want [od_a od_b]", deliveryIDs(got), err)
	}
	firstA := got[0].LeaseToken
	if got[0].LeaseToken == "" || got[0].LeaseToken == got[1].LeaseToken || !got[0].LeaseUntil.Equal(now.Add(time.Minute)) {
		t.Errorf("leases %q %q until %v", got[0].LeaseToken, got[1].LeaseToken, got[0].LeaseUntil)
	}
	if stored := mustGetDelivery(t, s, "t1", "od_a"); stored.LeaseToken != got[0].LeaseToken {
		t.Errorf("stored lease %q, claim returned %q", stored.LeaseToken, got[0].LeaseToken)
	}
	// The leased rows are skipped; the not-yet-due one too.
	got, err = s.OutboundDeliveryClaim(ctx, now, now.Add(time.Minute), 10, store.OutboundDeliveryShare{})
	if err != nil || !sameDeliveryIDs(got, "od_c") {
		t.Fatalf("second claim: %v %v, want [od_c]", deliveryIDs(got), err)
	}
	if got, _ := s.OutboundDeliveryClaim(ctx, now, now.Add(time.Minute), 10, store.OutboundDeliveryShare{}); len(got) != 0 {
		t.Errorf("everything due is leased, yet claimed %v", deliveryIDs(got))
	}
	// After the leases lapse every due row is claimable again, with a new
	// token.
	later := now.Add(2 * time.Minute)
	again, err := s.OutboundDeliveryClaim(ctx, later, later.Add(time.Minute), 10, store.OutboundDeliveryShare{})
	if err != nil || !sameDeliveryIDs(again, "od_a", "od_b", "od_c", "od_later") {
		t.Fatalf("after the lease: %v %v", deliveryIDs(again), err)
	}
	tokens := map[string]bool{firstA: true}
	for _, r := range again {
		if r.LeaseToken == "" || tokens[r.LeaseToken] {
			t.Errorf("%s: lease token %q is not fresh", r.DeliveryID, r.LeaseToken)
		}
		tokens[r.LeaseToken] = true
	}
}

func testOutboundDeliveryClaimExclusive(t *testing.T, s store.Store) {
	ctx := context.Background()
	const rows, claimers = 40, 6
	for i := 0; i < rows; i++ {
		mustEnqueue(t, s, mkDelivery("t1", fmt.Sprintf("od_%02d", i), odBase), 0)
	}
	now := odBase.Add(time.Hour)
	var (
		mu   sync.Mutex
		seen = map[string]int{}
		wg   sync.WaitGroup
		errs []error
	)
	for c := 0; c < claimers; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				got, err := s.OutboundDeliveryClaim(ctx, now, now.Add(time.Hour), 3, store.OutboundDeliveryShare{})
				mu.Lock()
				if err != nil {
					errs = append(errs, err)
					mu.Unlock()
					return
				}
				for _, r := range got {
					seen[r.DeliveryID]++
				}
				mu.Unlock()
				if len(got) == 0 {
					return
				}
			}
		}()
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("claim errors: %v", errs)
	}
	if len(seen) != rows {
		t.Errorf("claimed %d distinct rows, want %d", len(seen), rows)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("%s claimed %d times", id, n)
		}
	}
}

// tenantsOf counts the claimed rows of each tenant.
func tenantsOf(rows []store.OutboundDelivery) map[string]int {
	out := map[string]int{}
	for _, r := range rows {
		out[r.TenantID]++
	}
	return out
}

func testOutboundDeliveryClaimShare(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := range 40 {
		mustEnqueue(t, s, mkDelivery("t1", fmt.Sprintf("od_a%02d", i), odBase.Add(time.Duration(i)*time.Second)), 0)
	}
	// Newer than the whole backlog of t1.
	mustEnqueue(t, s, mkDelivery("t2", "od_b0", odBase.Add(30*time.Minute)), 0)
	mustEnqueue(t, s, mkDelivery("t2", "od_b1", odBase.Add(31*time.Minute)), 0)
	now := odBase.Add(time.Hour)

	// t1 is at its bound: its backlog is passed over, not waited behind.
	got, err := s.OutboundDeliveryClaim(ctx, now, now.Add(time.Minute), 4,
		store.OutboundDeliveryShare{PerTenant: 4, InFlight: map[string]int{"t1": 4}})
	if err != nil || !sameDeliveryIDs(got, "od_b0", "od_b1") {
		t.Fatalf("t1 at its bound: %v %v, want t2's rows", deliveryIDs(got), err)
	}
	// Alone in the queue, t1 gets what is left of its bound, oldest first.
	got, err = s.OutboundDeliveryClaim(ctx, now, now.Add(time.Minute), 8,
		store.OutboundDeliveryShare{PerTenant: 4, InFlight: map[string]int{"t1": 1, "t2": 2}})
	if err != nil || !sameDeliveryIDs(got, "od_a00", "od_a01", "od_a02") {
		t.Fatalf("t1 holding 1 of 4: %v %v", deliveryIDs(got), err)
	}
	// The rows passed over were not leased.
	got, err = s.OutboundDeliveryClaim(ctx, now, now.Add(time.Minute), 100, store.OutboundDeliveryShare{})
	if err != nil || len(got) != 37 {
		t.Fatalf("rows left: %d %v, want 37", len(got), err)
	}
	// Leases that end at once would let one claim take a row twice.
	if _, err := s.OutboundDeliveryClaim(ctx, now, now, 1, store.OutboundDeliveryShare{PerTenant: 1}); err == nil {
		t.Error("a shared claim accepted a lease that has already ended")
	}
}

func testOutboundDeliveryClaimNewcomerFirst(t *testing.T, s store.Store) {
	ctx := context.Background()
	for i := range 20 {
		mustEnqueue(t, s, mkDelivery("t1", fmt.Sprintf("od_a%02d", i), odBase), 0)
		mustEnqueue(t, s, mkDelivery("t2", fmt.Sprintf("od_b%02d", i), odBase), 0)
	}
	mustEnqueue(t, s, mkDelivery("t3", "od_c0", odBase.Add(30*time.Minute)), 0)
	now := odBase.Add(time.Hour)
	// One slot is free, and t1 is under its bound with much older rows.
	got, err := s.OutboundDeliveryClaim(ctx, now, now.Add(time.Minute), 1,
		store.OutboundDeliveryShare{PerTenant: 8, InFlight: map[string]int{"t1": 7, "t2": 8}})
	if err != nil || !sameDeliveryIDs(got, "od_c0") {
		t.Fatalf("one free slot: %v %v, want [od_c0]", deliveryIDs(got), err)
	}
	// With nothing in flight, two backlogs of the same age fill the slots
	// within their bounds.
	got, err = s.OutboundDeliveryClaim(ctx, now, now.Add(time.Minute), 16, store.OutboundDeliveryShare{PerTenant: 8})
	if n := tenantsOf(got); err != nil || n["t1"] != 8 || n["t2"] != 8 {
		t.Fatalf("16 free slots: %v %v, want 8 each", n, err)
	}
}

func testOutboundDeliveryClaimShareExclusive(t *testing.T, s store.Store) {
	ctx := context.Background()
	const perTenant, claimers = 20, 6
	for i := range perTenant {
		for _, tenant := range []string{"t1", "t2", "t3"} {
			mustEnqueue(t, s, mkDelivery(tenant, fmt.Sprintf("od_%s_%02d", tenant, i), odBase), 0)
		}
	}
	now := odBase.Add(time.Hour)
	var (
		mu   sync.Mutex
		seen = map[string]int{}
		wg   sync.WaitGroup
	)
	for range claimers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				got, err := s.OutboundDeliveryClaim(ctx, now, now.Add(time.Hour), 4, store.OutboundDeliveryShare{PerTenant: 2})
				mu.Lock()
				if err != nil {
					t.Errorf("claim: %v", err)
				}
				for tenant, n := range tenantsOf(got) {
					if n > 2 {
						t.Errorf("one claim took %d rows of %s, want at most 2", n, tenant)
					}
				}
				for _, r := range got {
					seen[r.DeliveryID]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	for id, n := range seen {
		if n != 1 {
			t.Errorf("%s claimed %d times", id, n)
		}
	}
	if len(seen) == 0 {
		t.Error("nothing was claimed")
	}
}

func testOutboundDeliverySettle(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustEnqueue(t, s, mkDelivery("t1", "od_1", odBase), 0)
	now := odBase.Add(time.Hour)
	r := claimOne(t, s, now, "od_1")
	ok, err := s.OutboundDeliverySettle(ctx, "od_1", "owl_stale", store.OutboundDeliverySettlement{State: store.OutboundDeliveryDelivered, Attempts: 1})
	if err != nil || ok {
		t.Fatalf("a stale token settled: %v %v", ok, err)
	}
	if ok, err := s.OutboundDeliverySettle(ctx, "od_1", "", store.OutboundDeliverySettlement{State: store.OutboundDeliveryDelivered}); err != nil || ok {
		t.Errorf("an empty token settled: %v %v", ok, err)
	}
	if got := mustGetDelivery(t, s, "t1", "od_1"); got.State != store.OutboundDeliveryQueued || got.Attempts != 0 || got.LeaseToken != r.LeaseToken {
		t.Errorf("a refused settle changed the row: %+v", got)
	}
	finished := now.Add(time.Second)
	ok, err = s.OutboundDeliverySettle(ctx, "od_1", r.LeaseToken, store.OutboundDeliverySettlement{
		State: store.OutboundDeliveryFailed, Attempts: 1, LastStatus: 400, LastError: "bad request", FinishedAt: finished})
	if err != nil || !ok {
		t.Fatalf("settle: %v %v", ok, err)
	}
	got := mustGetDelivery(t, s, "t1", "od_1")
	if got.State != store.OutboundDeliveryFailed || got.Attempts != 1 || got.LastStatus != 400 || got.LastError != "bad request" ||
		!got.FinishedAt.Equal(finished) || got.LeaseToken != "" || !got.LeaseUntil.IsZero() {
		t.Errorf("settled row %+v", got)
	}
	if ok, err := s.OutboundDeliverySettle(ctx, "od_1", r.LeaseToken, store.OutboundDeliverySettlement{State: store.OutboundDeliveryDelivered, Attempts: 2}); err != nil || ok {
		t.Errorf("a second settle: %v %v", ok, err)
	}
	if got := mustGetDelivery(t, s, "t1", "od_1"); got.State != store.OutboundDeliveryFailed {
		t.Errorf("a second settle changed the state to %s", got.State)
	}
	// A terminal row is never claimed again.
	if got, _ := s.OutboundDeliveryClaim(ctx, now.Add(time.Hour), now.Add(2*time.Hour), 10, store.OutboundDeliveryShare{}); len(got) != 0 {
		t.Errorf("a terminal row was claimed: %v", deliveryIDs(got))
	}
	// A terminal settle with no FinishedAt is stamped by the store.
	mustEnqueue(t, s, mkDelivery("t1", "od_2", odBase), 0)
	settleAs(t, s, now, "od_2", store.OutboundDeliveryDead, time.Time{})
	if got := mustGetDelivery(t, s, "t1", "od_2"); got.FinishedAt.IsZero() {
		t.Error("a dead row has no finished_at")
	}
}

func testOutboundDeliverySettleRequeue(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustEnqueue(t, s, mkDelivery("t1", "od_1", odBase), 0)
	now := odBase.Add(time.Hour)
	r := claimOne(t, s, now, "od_1")
	retryAt := now.Add(10 * time.Minute)
	ok, err := s.OutboundDeliverySettle(ctx, "od_1", r.LeaseToken, store.OutboundDeliverySettlement{
		State: store.OutboundDeliveryQueued, Attempts: 1, NextAttemptAt: retryAt, LastStatus: 503, LastError: "unavailable"})
	if err != nil || !ok {
		t.Fatalf("requeue: %v %v", ok, err)
	}
	got := mustGetDelivery(t, s, "t1", "od_1")
	if got.State != store.OutboundDeliveryQueued || got.Attempts != 1 || !got.NextAttemptAt.Equal(retryAt) ||
		got.LeaseToken != "" || !got.FinishedAt.IsZero() || got.LastStatus != 503 {
		t.Errorf("requeued row %+v", got)
	}
	// The old token no longer settles it.
	if ok, _ := s.OutboundDeliverySettle(ctx, "od_1", r.LeaseToken, store.OutboundDeliverySettlement{State: store.OutboundDeliveryDelivered}); ok {
		t.Error("the released lease settled the row")
	}
	if got, _ := s.OutboundDeliveryClaim(ctx, retryAt.Add(-time.Second), retryAt, 10, store.OutboundDeliveryShare{}); len(got) != 0 {
		t.Errorf("claimed before its next attempt: %v", deliveryIDs(got))
	}
	if got, _ := s.OutboundDeliveryClaim(ctx, retryAt, retryAt.Add(time.Minute), 10, store.OutboundDeliveryShare{}); !sameDeliveryIDs(got, "od_1") {
		t.Errorf("not claimable at its next attempt: %v", deliveryIDs(got))
	}
}

func testOutboundDeliveryTenantIsolation(t *testing.T, s store.Store) {
	ctx := context.Background()
	mustEnqueue(t, s, mkDelivery("t1", "od_1", odBase), 0)
	mustEnqueue(t, s, mkDelivery("t2", "od_2", odBase), 0)
	if _, err := s.OutboundDeliveryGet(ctx, "t2", "od_1"); !isNotFound(err) {
		t.Errorf("t2 read t1's delivery: %v", err)
	}
	if got, err := s.OutboundDeliveryList(ctx, "t2", store.OutboundDeliveryFilter{}, 10); err != nil || !sameDeliveryIDs(got, "od_2") {
		t.Errorf("t2's list: %v %v", deliveryIDs(got), err)
	}
	if n, _ := s.OutboundDeliveryCountPending(ctx, "t1"); n != 1 {
		t.Errorf("t1 pending = %d", n)
	}
	if n, _ := s.OutboundDeliveryCountPending(ctx, "t3"); n != 0 {
		t.Errorf("t3 pending = %d", n)
	}
}

func testOutboundDeliveryList(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := func(id string, minute int, edit func(*store.OutboundDelivery)) {
		d := mkDelivery("t1", id, odBase.Add(time.Duration(minute)*time.Minute))
		if edit != nil {
			edit(&d)
		}
		mustEnqueue(t, s, d, 0)
	}
	mk("od_1", 1, nil)
	mk("od_2", 2, func(d *store.OutboundDelivery) { d.Name = "slack" })
	mk("od_3", 3, func(d *store.OutboundDelivery) {
		d.Scope, d.ScopeID = store.OutboundWebhookScopeUser, "alice"
	})
	mk("od_4", 4, func(d *store.OutboundDelivery) { d.RootRunID = "root_2" })
	mk("od_5a", 5, nil)
	mk("od_5b", 5, nil) // same created_at: delivery_id breaks the tie
	settleAs(t, s, odBase.Add(time.Hour), "od_1", store.OutboundDeliveryDelivered, time.Time{})

	for name, c := range map[string]struct {
		f    store.OutboundDeliveryFilter
		want []string
	}{
		"all":                  {store.OutboundDeliveryFilter{}, []string{"od_5b", "od_5a", "od_4", "od_3", "od_2", "od_1"}},
		"one tenant webhook":   {store.OutboundDeliveryFilter{Scope: store.OutboundWebhookScopeTenant, Name: "crm"}, []string{"od_5b", "od_5a", "od_4", "od_1"}},
		"one user's webhook":   {store.OutboundDeliveryFilter{Scope: store.OutboundWebhookScopeUser, ScopeID: "alice", Name: "crm"}, []string{"od_3"}},
		"by name":              {store.OutboundDeliveryFilter{Name: "slack"}, []string{"od_2"}},
		"by state":             {store.OutboundDeliveryFilter{State: store.OutboundDeliveryDelivered}, []string{"od_1"}},
		"by run tree":          {store.OutboundDeliveryFilter{RootRunID: "root_2"}, []string{"od_4"}},
		"after a tied cursor":  {store.OutboundDeliveryFilter{BeforeCreatedAt: odBase.Add(5 * time.Minute), BeforeID: "od_5b"}, []string{"od_5a", "od_4", "od_3", "od_2", "od_1"}},
		"after an older one":   {store.OutboundDeliveryFilter{BeforeCreatedAt: odBase.Add(3 * time.Minute), BeforeID: "od_3"}, []string{"od_2", "od_1"}},
		"filter and cursor":    {store.OutboundDeliveryFilter{Name: "crm", BeforeCreatedAt: odBase.Add(4 * time.Minute), BeforeID: "od_4"}, []string{"od_3", "od_1"}},
		"nothing in the state": {store.OutboundDeliveryFilter{State: store.OutboundDeliveryDead}, nil},
	} {
		got, err := s.OutboundDeliveryList(ctx, "t1", c.f, 100)
		if err != nil || fmt.Sprint(deliveryIDs(got)) != fmt.Sprint(append([]string{}, c.want...)) {
			t.Errorf("%s: %v %v, want %v", name, deliveryIDs(got), err, c.want)
		}
	}
	// Paging by the last row of each page walks everything once.
	var (
		walked []string
		f      store.OutboundDeliveryFilter
	)
	for i := 0; i < 10; i++ {
		page, err := s.OutboundDeliveryList(ctx, "t1", f, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) > 2 {
			t.Fatalf("page of %d over the limit", len(page))
		}
		if len(page) == 0 {
			break
		}
		walked = append(walked, deliveryIDs(page)...)
		last := page[len(page)-1]
		f.BeforeCreatedAt, f.BeforeID = last.CreatedAt, last.DeliveryID
	}
	if fmt.Sprint(walked) != "[od_5b od_5a od_4 od_3 od_2 od_1]" {
		t.Errorf("paged walk %v", walked)
	}
}

func testOutboundDeliveryPurge(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, id := range []string{"od_old_ok", "od_old_dead", "od_new_ok", "od_queued", "od_old_fail"} {
		mustEnqueue(t, s, mkDelivery("t1", id, odBase), 0)
	}
	mustEnqueue(t, s, mkDelivery("t2", "od_t2_old", odBase), 0)
	now := odBase.Add(time.Hour)
	old, recent := odBase.Add(10*time.Minute), odBase.Add(50*time.Minute)
	settleAs(t, s, now, "od_old_ok", store.OutboundDeliveryDelivered, old)
	settleAs(t, s, now, "od_old_dead", store.OutboundDeliveryDead, old.Add(time.Minute))
	settleAs(t, s, now, "od_old_fail", store.OutboundDeliveryFailed, old.Add(2*time.Minute))
	settleAs(t, s, now, "od_new_ok", store.OutboundDeliveryDelivered, recent)
	settleAs(t, s, now, "od_t2_old", store.OutboundDeliveryDelivered, old)

	cutoff := odBase.Add(30 * time.Minute)
	if n, err := s.OutboundDeliveryPurgeFinished(ctx, cutoff, 2); err != nil || n != 2 {
		t.Fatalf("purge limit 2: %d %v", n, err)
	}
	if n, err := s.OutboundDeliveryPurgeFinished(ctx, cutoff, 100); err != nil || n != 2 {
		t.Fatalf("purge the rest: %d %v", n, err)
	}
	if n, _ := s.OutboundDeliveryPurgeFinished(ctx, cutoff, 100); n != 0 {
		t.Errorf("a third purge deleted %d", n)
	}
	left, _ := s.OutboundDeliveryList(ctx, "t1", store.OutboundDeliveryFilter{}, 100)
	if fmt.Sprint(deliveryIDs(left)) != "[od_queued od_new_ok]" {
		t.Errorf("left after purge: %v", deliveryIDs(left))
	}
	if n, _ := s.OutboundDeliveryCountPending(ctx, "t1"); n != 1 {
		t.Errorf("the queued row was purged")
	}
}

func testOutboundDeliveryDeleteForUser(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := func(tenant, id, user string) {
		d := mkDelivery(tenant, id, odBase)
		d.UserID = user
		mustEnqueue(t, s, d, 0)
	}
	mk("t1", "od_1", "alice")
	mk("t1", "od_2", "alice")
	mk("t1", "od_3", "bob")
	mk("t1", "od_4", "")
	mk("t2", "od_5", "alice")
	settleAs(t, s, odBase.Add(time.Hour), "od_2", store.OutboundDeliveryDelivered, time.Time{})
	// The count is DeleteForUser's predicate: every state, one tenant.
	if n, err := s.OutboundDeliveryCountForUser(ctx, "t1", "alice"); err != nil || n != 2 {
		t.Fatalf("count alice in t1: %d %v, want 2", n, err)
	}
	if n, err := s.OutboundDeliveryCountForUser(ctx, "t1", "carol"); err != nil || n != 0 {
		t.Errorf("count a user with none: %d %v, want 0", n, err)
	}
	if _, err := s.OutboundDeliveryCountForUser(ctx, "t1", ""); err == nil {
		t.Error("an empty user id was counted")
	}
	if n, err := s.OutboundDeliveryDeleteForUser(ctx, "t1", "alice"); err != nil || n != 2 {
		t.Fatalf("delete alice in t1: %d %v", n, err)
	}
	if _, err := s.OutboundDeliveryDeleteForUser(ctx, "t1", ""); err == nil {
		t.Error("an empty user id deleted the rows of runs with no user")
	}
	left, _ := s.OutboundDeliveryList(ctx, "t1", store.OutboundDeliveryFilter{}, 100)
	if fmt.Sprint(deliveryIDs(left)) != "[od_4 od_3]" {
		t.Errorf("t1 left: %v", deliveryIDs(left))
	}
	mustGetDelivery(t, s, "t2", "od_5")
	if n, _ := s.OutboundDeliveryCountForUser(ctx, "t1", "alice"); n != 0 {
		t.Errorf("count after the delete: %d, want 0", n)
	}
}

func testOutboundDeliveryBytes(t *testing.T, s store.Store) {
	ctx := context.Background()
	d := mkDelivery("t1", "od_1", odBase)
	// Key order, whitespace, escapes and non-ASCII exactly as the caller
	// wrote them: a JSONB column would rewrite all of these.
	d.Body = json.RawMessage("{\"z\": 1,  \"a\":[ true ],\n\"s\":\"\\u00e9 é \\\"q\\\" 💡\"}")
	d.Params = json.RawMessage(`{ "b":2, "a":1 }`)
	mustEnqueue(t, s, d, 0)
	got := mustGetDelivery(t, s, "t1", "od_1")
	if string(got.Body) != string(d.Body) || string(got.Params) != string(d.Params) {
		t.Errorf("bytes changed:\n body %q\n want %q\n params %q\n want %q", got.Body, d.Body, got.Params, d.Params)
	}
	none := mkDelivery("t1", "od_2", odBase)
	none.Params, none.Body = nil, nil
	mustEnqueue(t, s, none, 0)
	if got := mustGetDelivery(t, s, "t1", "od_2"); len(got.Params) != 0 || len(got.Body) != 0 {
		t.Errorf("empty params/body read back as %q %q", got.Params, got.Body)
	}
	bad := mkDelivery("t1", "od_3", odBase)
	bad.Body = []byte{'"', 0xff, '"'}
	if _, _, err := s.OutboundDeliveryEnqueue(ctx, bad, 0); err == nil {
		t.Error("invalid UTF-8 was queued")
	}
	// A remote's error text with bytes TEXT cannot hold still settles.
	r := claimOne(t, s, odBase.Add(time.Hour), "od_1")
	ok, err := s.OutboundDeliverySettle(ctx, "od_1", r.LeaseToken, store.OutboundDeliverySettlement{
		State: store.OutboundDeliveryQueued, Attempts: 1, NextAttemptAt: odBase.Add(2 * time.Hour), LastError: "bad\x00\xffbytes"})
	if err != nil || !ok {
		t.Errorf("settle with unstorable error text: %v %v", ok, err)
	}
}
