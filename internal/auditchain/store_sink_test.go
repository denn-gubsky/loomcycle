package auditchain_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auditchain"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

func sinkStore(t *testing.T) teststore.Store {
	t.Helper()
	s, err := teststore.Open(t, filepath.Join(t.TempDir(), "audit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// slowAppender serializes appends behind one lock and makes each take a
// while, as a contended head lock on a busy database does.
type slowAppender struct {
	teststore.Store
	mu    sync.Mutex
	delay time.Duration
}

func (a *slowAppender) AuditAppend(ctx context.Context, rows []store.AuditEventRow, seal store.AuditSealFunc, opened *store.AuditEventRow) ([]store.AuditEventRow, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	time.Sleep(a.delay)
	return a.Store.AuditAppend(ctx, rows, seal, opened)
}

// TestStoreSink_AFloodOfFailedSignInsDoesNotBlockATokenMint: failed
// sign-ins are observations — queued, written by one writer, never waited
// for — so a flood of them neither slows its own callers nor holds up a
// state change (a token mint) recorded at the same time.
func TestStoreSink_AFloodOfFailedSignInsDoesNotBlockATokenMint(t *testing.T) {
	st := &slowAppender{Store: sinkStore(t), delay: 50 * time.Millisecond}
	sink, err := auditchain.NewStoreSink(st, testKeys)
	if err != nil {
		t.Fatal(err)
	}
	sink.StartAsync(256)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var slowest time.Duration
	for g := 0; g < 40; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				start := time.Now()
				_ = sink.Record(audit.Event{Action: "auth_login_failed", AuthGate: "pw", SourceAddr: fmt.Sprintf("10.0.%d.%d", g, i)})
				if d := time.Since(start); d > 0 {
					mu.Lock()
					if d > slowest {
						slowest = d
					}
					mu.Unlock()
				}
			}
		}(g)
	}
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	if err := sink.Record(audit.Event{Action: "create", TargetTenant: "acme", TargetName: "ops-token"}); err != nil {
		t.Fatalf("the token mint's record: %v", err)
	}
	mint := time.Since(start)
	wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatal(err)
	}
	// The mint waits for at most the writer's batch in flight (one append
	// of up to 64 rows), not for the flood: 40 callers queued at 50ms each
	// would be ~2s. The bounds leave room for -race and a loaded machine.
	if mint > time.Second {
		t.Errorf("the token mint's record took %s behind the flood, want under 1s", mint)
	}
	if slowest > 250*time.Millisecond {
		t.Errorf("a failed sign-in's record took %s, want under 250ms (never waited for)", slowest)
	}
	rows, err := st.AuditEventsList(context.Background(), "acme", 0, 0)
	if err != nil || len(rows) != 1 || rows[0].Action != "create" {
		t.Errorf("acme's chain = %v, %v; want the mint", rows, err)
	}
}

// gatedAppender blocks every append until the gate opens.
type gatedAppender struct {
	teststore.Store
	gate chan struct{}
}

func (a *gatedAppender) AuditAppend(ctx context.Context, rows []store.AuditEventRow, seal store.AuditSealFunc, opened *store.AuditEventRow) ([]store.AuditEventRow, error) {
	<-a.gate
	return a.Store.AuditAppend(ctx, rows, seal, opened)
}

// TestStoreSink_OverflowIsCountedInADropSummaryRow: when the queue is full
// an observation is dropped, never waited for, and the drops are written as
// one signed summary row per action once the writer can.
func TestStoreSink_OverflowIsCountedInADropSummaryRow(t *testing.T) {
	st := &gatedAppender{Store: sinkStore(t), gate: make(chan struct{})}
	sink, err := auditchain.NewStoreSink(st, testKeys)
	if err != nil {
		t.Fatal(err)
	}
	sink.StartAsync(4)
	const sent = 50
	returned := make(chan struct{})
	go func() {
		for i := 0; i < sent; i++ {
			_ = sink.Record(audit.Event{Action: "auth_login_failed", AuthGate: "pw", SourceAddr: fmt.Sprint(i)})
		}
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Error("recording observations blocked on a stalled store")
	}
	// What a shutdown that ran out of time would log.
	if pending, dropped := sink.Backlog(); pending == 0 || dropped["auth_login_failed"] == 0 {
		t.Errorf("Backlog = %d pending, %v dropped; want both counted while the store stalls", pending, dropped)
	}
	close(st.gate)
	<-returned
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := st.AuditEventsList(context.Background(), "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	stored, dropped, sources := 0, 0, 0
	for _, r := range rows {
		switch r.Action {
		case "auth_login_failed":
			stored++
		case auditchain.ActionEventsDropped:
			var ev audit.Event
			if err := json.Unmarshal([]byte(r.Payload), &ev); err != nil {
				t.Fatal(err)
			}
			dropped += ev.DroppedCounts["auth_login_failed"]
			sources = max(sources, len(ev.DroppedSources))
		}
	}
	if sources == 0 || sources > 10 {
		t.Errorf("the drop summaries name %d sources, want between 1 and 10", sources)
	}
	if dropped == 0 || stored+dropped != sent {
		t.Errorf("stored %d and counted %d dropped of %d sent; want some dropped and every one accounted for", stored, dropped, sent)
	}
	if rep := verify(t, st.Store, testKeys); !rep.OK {
		t.Errorf("t1 after the overflow: %+v", rep)
	}
}

// TestStoreSink_ObservationsLandInOrderPerTenant: the single writer keeps
// each tenant's observations in the order they were recorded.
func TestStoreSink_ObservationsLandInOrderPerTenant(t *testing.T) {
	st := sinkStore(t)
	sink, err := auditchain.NewStoreSink(st, testKeys)
	if err != nil {
		t.Fatal(err)
	}
	sink.StartAsync(1024)
	for i := 0; i < 200; i++ {
		tenant := []string{"t1", "t2"}[i%2]
		if err := sink.Record(audit.Event{Action: "acl_denied", ActorTenant: tenant, TargetName: fmt.Sprintf("doc:%03d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tenant := range []string{"t1", "t2"} {
		rows, err := st.AuditEventsList(ctx, tenant, 0, 0)
		if err != nil || len(rows) != 100 {
			t.Fatalf("%s: %d rows, %v", tenant, len(rows), err)
		}
		for i := 1; i < len(rows); i++ {
			if rows[i].Subject <= rows[i-1].Subject {
				t.Fatalf("%s: row %d (%s) after %s: out of order", tenant, rows[i].Seq, rows[i].Subject, rows[i-1].Subject)
			}
		}
		if rep, err := auditchain.Verify(ctx, st, testKeys, tenant); err != nil || !rep.OK {
			t.Errorf("%s: %+v, %v", tenant, rep, err)
		}
	}
}

// actionGatedAppender blocks the appends of rows with one action until the
// gate opens, and lets every other append through.
type actionGatedAppender struct {
	teststore.Store
	action string
	gate   chan struct{}
}

func (a *actionGatedAppender) AuditAppend(ctx context.Context, rows []store.AuditEventRow, seal store.AuditSealFunc, opened *store.AuditEventRow) ([]store.AuditEventRow, error) {
	for _, r := range rows {
		if r.Action == a.action {
			<-a.gate
			break
		}
	}
	return a.Store.AuditAppend(ctx, rows, seal, opened)
}

// An unauthenticated flood (failed sign-ins anyone can send) fills its own
// queue only: an authenticated tenant's denial still lands, and a
// high-signal event (a refresh token replayed) is written at once.
func TestStoreSink_AnUnauthenticatedFloodSuppressesNoAuthenticatedEvent(t *testing.T) {
	st := &actionGatedAppender{Store: sinkStore(t), action: "auth_login_failed", gate: make(chan struct{})}
	sink, err := auditchain.NewStoreSink(st, testKeys)
	if err != nil {
		t.Fatal(err)
	}
	sink.StartAsync(4)
	for i := 0; i < 100; i++ {
		_ = sink.Record(audit.Event{Action: "auth_login_failed", AuthGate: "pw", SourceAddr: fmt.Sprint("203.0.113.", i)})
	}
	if err := sink.Record(audit.Event{Action: "acl_denied", ActorTenant: "acme", ActorSubject: "alice", TargetName: "doc:/x"}); err != nil {
		t.Fatal(err)
	}
	if err := sink.Record(audit.Event{Action: "oauth_refresh_reuse", TargetTenant: "acme", TargetSubject: "bob"}); err != nil {
		t.Fatal(err)
	}
	// The replay is a high-signal event: written before Record returned,
	// while the flood is still stuck.
	rows, err := st.AuditEventsList(context.Background(), "acme", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	replay := false
	for _, r := range rows {
		replay = replay || r.Action == "oauth_refresh_reuse"
	}
	if !replay {
		t.Error("a replayed refresh token was not written while the queue was full")
	}
	close(st.gate)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatal(err)
	}
	rows, _ = st.AuditEventsList(ctx, "acme", 0, 0)
	denied := false
	for _, r := range rows {
		denied = denied || r.Action == "acl_denied"
	}
	if !denied {
		t.Error("an unauthenticated flood dropped an authenticated tenant's acl_denied")
	}
}

// Drops of a tenant's observations are summarized in that tenant's own
// chain, naming who sent them.
func TestStoreSink_ATenantsDropsAreSummarizedInItsOwnChain(t *testing.T) {
	st := &gatedAppender{Store: sinkStore(t), gate: make(chan struct{})}
	sink, err := auditchain.NewStoreSink(st, testKeys)
	if err != nil {
		t.Fatal(err)
	}
	sink.StartAsync(2)
	for i := 0; i < 30; i++ {
		_ = sink.Record(audit.Event{Action: "acl_denied", ActorTenant: "acme", ActorSubject: "mallory", TargetName: fmt.Sprint("doc:", i)})
	}
	close(st.gate)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := st.AuditEventsList(ctx, "acme", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var summary *audit.Event
	for _, r := range rows {
		if r.Action == auditchain.ActionEventsDropped {
			var ev audit.Event
			if err := json.Unmarshal([]byte(r.Payload), &ev); err != nil {
				t.Fatal(err)
			}
			summary = &ev
		}
	}
	if summary == nil || summary.DroppedCounts["acl_denied"] == 0 || summary.DroppedSources["acme/mallory"] == 0 {
		t.Errorf("acme's drop summary = %+v; want acl_denied counted and acme/mallory named", summary)
	}
}

// One tenant flooding its observations (a member's denials) takes only its
// own share of the authenticated queue: another tenant's still land.
func TestStoreSink_OneTenantsFloodDropsNoOtherTenantsObservations(t *testing.T) {
	st := &gatedAppender{Store: sinkStore(t), gate: make(chan struct{})}
	sink, err := auditchain.NewStoreSink(st, testKeys)
	if err != nil {
		t.Fatal(err)
	}
	sink.StartAsync(16)
	for i := 0; i < 100; i++ {
		_ = sink.Record(audit.Event{Action: "acl_denied", ActorTenant: "acme", ActorSubject: "mallory", TargetName: fmt.Sprint("doc:", i)})
	}
	if err := sink.Record(audit.Event{Action: "crypto_op", ActorTenant: "globex", ActorSubject: "gina", TargetTenant: "globex"}); err != nil {
		t.Fatal(err)
	}
	close(st.gate)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := st.AuditEventsList(ctx, "globex", 0, 0)
	if err != nil || len(rows) != 1 || rows[0].Action != "crypto_op" {
		t.Errorf("globex's chain = %v, %v; want its crypto_op despite acme's flood", rows, err)
	}
	// Refused privileged attempts by authenticated callers are rare and
	// worth keeping: written at once, never queued.
	for _, a := range []string{"auth_manage_refused", "auth_gate_sync_refused"} {
		if auditchain.IsObservation(a) {
			t.Errorf("%s is queued (droppable); want it written at once", a)
		}
	}
	if !auditchain.IsObservation("git_submodule_update") {
		t.Error("git_submodule_update is written at once; it is a fetch, queued like git_fetch")
	}
	if !auditchain.IsObservation("workspace_egress") {
		t.Error("workspace_egress is written at once; it is one line per request out, queued like git_fetch")
	}
}

// failingSummaryAppender refuses every drop-summary row; other appends wait
// for the gate.
type failingSummaryAppender struct {
	teststore.Store
	gate chan struct{}
}

func (a *failingSummaryAppender) AuditAppend(ctx context.Context, rows []store.AuditEventRow, seal store.AuditSealFunc, opened *store.AuditEventRow) ([]store.AuditEventRow, error) {
	for _, r := range rows {
		if r.Action == auditchain.ActionEventsDropped {
			return nil, fmt.Errorf("store unavailable")
		}
	}
	<-a.gate
	return a.Store.AuditAppend(ctx, rows, seal, opened)
}

type collectingSink struct {
	mu     sync.Mutex
	events []audit.Event
}

func (c *collectingSink) Record(ev audit.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
	return nil
}

// A drop summary the store refuses at shutdown — no later pass to retry it —
// goes to the fallback (the JSONL mirror), so the count is not lost.
func TestStoreSink_AFinalDropSummaryFallsBackToTheMirror(t *testing.T) {
	st := &failingSummaryAppender{Store: sinkStore(t), gate: make(chan struct{})}
	sink, err := auditchain.NewStoreSink(st, testKeys)
	if err != nil {
		t.Fatal(err)
	}
	mirror := &collectingSink{}
	sink.SetFallback(mirror)
	sink.StartAsync(4)
	for i := 0; i < 30; i++ {
		_ = sink.Record(audit.Event{Action: "auth_login_failed", SourceAddr: fmt.Sprint(i)})
	}
	close(st.gate)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := sink.Close(ctx); err != nil {
		t.Fatal(err)
	}
	mirror.mu.Lock()
	defer mirror.mu.Unlock()
	dropped := 0
	for _, ev := range mirror.events {
		if ev.Action == auditchain.ActionEventsDropped {
			dropped += ev.DroppedCounts["auth_login_failed"]
		}
	}
	if dropped == 0 {
		t.Errorf("the mirror got %d events and no drop summary; want the final tally there", len(mirror.events))
	}
}
