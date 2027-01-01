package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Channel hooks: a message awaiting its channel's hooks is stored at the hook
// instant, invisible to every read, until a hook chain releases or drops it
// with a compare-and-set; its chain's lease and progress live beside it.

// publishAwaitingHook stores one message awaiting hooks on (ch, agent, "x")
// and returns its key.
func publishAwaitingHook(t *testing.T, s store.Store, ch string, payload string, mut func(*store.ChannelMessage)) store.ChannelMessageKey {
	t.Helper()
	m := store.ChannelMessage{
		Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(payload), VisibleAt: store.ChannelHookHeldVisibleAt(),
	}
	if mut != nil {
		mut(&m)
	}
	id, _, err := s.ChannelPublish(context.Background(), m, 0)
	if err != nil {
		t.Fatalf("publish awaiting hook: %v", err)
	}
	return store.ChannelMessageKey{TenantID: m.TenantID, Channel: ch, Scope: m.Scope, ScopeID: m.ScopeID, ID: id}
}

// leased takes the lease on every message awaiting hooks for owner "w", as
// the worker that settles them would hold it, and returns the claim's lease
// token ("" when there was nothing to claim).
func leased(t *testing.T, s store.Store) string {
	t.Helper()
	now := time.Now()
	w, err := s.ChannelHookClaim(context.Background(), "w", now, now.Add(time.Hour), 100, store.ChannelHookShare{})
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(w) == 0 {
		return ""
	}
	return w[0].Lease
}

func readAll(t *testing.T, s store.Store, ch, cursor string) ([]store.ChannelMessage, string) {
	t.Helper()
	msgs, next, err := s.ChannelSubscribe(context.Background(), "", ch, store.MemoryScopeAgent, "x", cursor, 100)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	return msgs, next
}

func testChannelHookHeldIsInvisibleToReads(t *testing.T, s store.Store) {
	publishAwaitingHook(t, s, "hk-inv", `{"a":1}`, nil)
	if msgs, _ := readAll(t, s, "hk-inv", ""); len(msgs) != 0 {
		t.Errorf("subscribe delivered %d message(s) awaiting hooks", len(msgs))
	}
	peek, err := s.ChannelPeek(context.Background(), "", "hk-inv", store.MemoryScopeAgent, "x", "cur_0", 100)
	if err != nil || len(peek) != 0 {
		t.Errorf("peek delivered %d message(s) awaiting hooks (err %v)", len(peek), err)
	}
}

// The operator's release takes held messages only: a message no hook has
// decided cannot be released past its hooks.
func testChannelReleaseNeverTouchesHookHeld(t *testing.T, s store.Store) {
	ctx := context.Background()
	publishAwaitingHook(t, s, "hk-rel", `"hooked"`, nil)
	if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "hk-rel", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`"held"`), VisibleAt: store.ChannelHeldVisibleAt(),
	}, 0); err != nil {
		t.Fatalf("publish held: %v", err)
	}
	released, stillHeld, err := s.ChannelRelease(ctx, "", "hk-rel", store.MemoryScopeAgent, "x", 10)
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if len(released) != 1 || stillHeld != 0 {
		t.Errorf("released %d, %d still held; want the 1 held message and nothing else", len(released), stillHeld)
	}
	msgs, _ := readAll(t, s, "hk-rel", "")
	if len(msgs) != 1 || string(msgs[0].Payload) != `"held"` {
		t.Errorf("delivered %v, want only the held message", msgs)
	}
}

// A released message lands after anything a subscriber has already read —
// even when asked for a time in the past — so no cursor has to rewind.
func testChannelReleaseHookHeldLandsAfterAProgressedCursor(t *testing.T, s store.Store) {
	ctx := context.Background()
	key := publishAwaitingHook(t, s, "hk-cur", `"late"`, nil)
	lease := leased(t, s)
	time.Sleep(time.Millisecond)
	if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "hk-cur", Scope: store.MemoryScopeAgent, ScopeID: "x", Payload: json.RawMessage(`"early"`),
	}, 0); err != nil {
		t.Fatalf("publish: %v", err)
	}
	first, cursor := readAll(t, s, "hk-cur", "")
	if len(first) != 1 {
		t.Fatalf("first read got %d, want 1", len(first))
	}
	ok, err := s.ChannelReleaseHookHeld(ctx, key, lease, nil, time.Unix(1, 0))
	if err != nil || !ok {
		t.Fatalf("release: ok=%v err=%v", ok, err)
	}
	next, _ := readAll(t, s, "hk-cur", cursor)
	if len(next) != 1 || string(next[0].Payload) != `"late"` {
		t.Errorf("after the cursor: %v, want the released message", next)
	}
}

// A decision takes effect once: a second release, or a drop after a release,
// changes nothing.
func testChannelReleaseHookHeldIsCompareAndSet(t *testing.T, s store.Store) {
	ctx := context.Background()
	key := publishAwaitingHook(t, s, "hk-cas", `"x"`, nil)
	lease := leased(t, s)
	for i, want := range []bool{true, false} {
		ok, err := s.ChannelReleaseHookHeld(ctx, key, lease, nil, time.Time{})
		if err != nil || ok != want {
			t.Fatalf("release %d: ok=%v err=%v, want %v", i, ok, err, want)
		}
	}
	if ok, err := s.ChannelDropHookHeld(ctx, key, lease); err != nil || ok {
		t.Errorf("drop after release: ok=%v err=%v, want false", ok, err)
	}
	if msgs, _ := readAll(t, s, "hk-cas", ""); len(msgs) != 1 {
		t.Errorf("delivered %d, want the 1 released message", len(msgs))
	}
}

func testChannelReleaseHookHeldRewritesThePayload(t *testing.T, s store.Store) {
	ctx := context.Background()
	key := publishAwaitingHook(t, s, "hk-rw", `{"secret":"s3"}`, nil)
	lease := leased(t, s)
	if ok, err := s.ChannelReleaseHookHeld(ctx, key, lease, json.RawMessage(`{"secret":"***"}`), time.Time{}); err != nil || !ok {
		t.Fatalf("release: ok=%v err=%v", ok, err)
	}
	msgs, _ := readAll(t, s, "hk-rw", "")
	if len(msgs) != 1 {
		t.Fatalf("delivered %d, want 1", len(msgs))
	}
	var got map[string]string
	if err := json.Unmarshal(msgs[0].Payload, &got); err != nil || got["secret"] != "***" {
		t.Errorf("delivered %s, want the rewritten body", msgs[0].Payload)
	}
}

// A channel that holds as well as hooks: the hooks release to the Hold
// instant, where the operator's release takes over.
func testChannelReleaseHookHeldToTheHoldInstant(t *testing.T, s store.Store) {
	ctx := context.Background()
	key := publishAwaitingHook(t, s, "hk-hold", `"x"`, nil)
	lease := leased(t, s)
	if ok, err := s.ChannelReleaseHookHeld(ctx, key, lease, nil, store.ChannelHeldVisibleAt()); err != nil || !ok {
		t.Fatalf("release: ok=%v err=%v", ok, err)
	}
	if msgs, _ := readAll(t, s, "hk-hold", ""); len(msgs) != 0 {
		t.Fatalf("delivered %d past the hold", len(msgs))
	}
	released, _, err := s.ChannelRelease(ctx, "", "hk-hold", store.MemoryScopeAgent, "x", 10)
	if err != nil || len(released) != 1 {
		t.Errorf("the operator's release got %d (err %v), want the message", len(released), err)
	}
}

func testChannelReleaseHookHeldSkipsExpired(t *testing.T, s store.Store) {
	key := publishAwaitingHook(t, s, "hk-exp", `"x"`, func(m *store.ChannelMessage) {
		leased(t, s)
		m.ExpiresAt = time.Now().Add(-time.Minute)
	})
	if ok, err := s.ChannelReleaseHookHeld(context.Background(), key, "w", nil, time.Time{}); err != nil || ok {
		t.Errorf("released an expired message: ok=%v err=%v", ok, err)
	}
}

// A drop deletes only a message still awaiting a decision.
func testChannelDropHookHeldOnlyDropsUndecided(t *testing.T, s store.Store) {
	ctx := context.Background()
	id, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "hk-drop", Scope: store.MemoryScopeAgent, ScopeID: "x", Payload: json.RawMessage(`"delivered"`),
	}, 0)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	delivered := store.ChannelMessageKey{Channel: "hk-drop", Scope: store.MemoryScopeAgent, ScopeID: "x", ID: id}
	if ok, err := s.ChannelDropHookHeld(ctx, delivered, "w"); err != nil || ok {
		t.Errorf("dropped a delivered message: ok=%v err=%v", ok, err)
	}
	key := publishAwaitingHook(t, s, "hk-drop", `"spam"`, nil)
	lease := leased(t, s)
	if ok, err := s.ChannelDropHookHeld(ctx, key, lease); err != nil || !ok {
		t.Errorf("drop: ok=%v err=%v", ok, err)
	}
	msgs, _ := readAll(t, s, "hk-drop", "")
	if len(msgs) != 1 || string(msgs[0].Payload) != `"delivered"` {
		t.Errorf("after the drop: %v, want only the delivered message", msgs)
	}
	if ok, _ := s.ChannelReleaseHookHeld(ctx, key, lease, nil, time.Time{}); ok {
		t.Errorf("released a dropped message")
	}
}

// A message is leased to one owner at a time, oldest first; an expired lease
// can be taken over.
func testChannelHookClaimLeasesEachMessageOnce(t *testing.T, s store.Store) {
	ctx := context.Background()
	var keys []store.ChannelMessageKey
	for i := 0; i < 3; i++ {
		keys = append(keys, publishAwaitingHook(t, s, "hk-claim", fmt.Sprintf(`%d`, i), nil))
		time.Sleep(time.Millisecond)
	}
	now := time.Now()
	a, err := s.ChannelHookClaim(ctx, "a", now, now.Add(time.Minute), 10, store.ChannelHookShare{})
	if err != nil || len(a) != 3 {
		t.Fatalf("first claim: %d (err %v), want 3", len(a), err)
	}
	for i, w := range a {
		if w.Message.ID != keys[i].ID {
			t.Errorf("claim order: #%d is %s, want %s (oldest first)", i, w.Message.ID, keys[i].ID)
		}
	}
	if b, err := s.ChannelHookClaim(ctx, "b", now, now.Add(time.Minute), 10, store.ChannelHookShare{}); err != nil || len(b) != 0 {
		t.Errorf("a second owner claimed %d leased message(s) (err %v)", len(b), err)
	}
	later := now.Add(2 * time.Minute)
	if b, err := s.ChannelHookClaim(ctx, "b", later, later.Add(time.Minute), 10, store.ChannelHookShare{}); err != nil || len(b) != 3 {
		t.Errorf("after the leases expired: claimed %d (err %v), want 3", len(b), err)
	}
}

// Concurrent claimers never both take a message.
func testChannelHookClaimIsExclusiveUnderConcurrency(t *testing.T, s store.Store) {
	ctx := context.Background()
	const (
		n        = 20
		claimers = 8
		rounds   = 5
	)
	var (
		mu   sync.Mutex
		seen = map[string]int{}
	)
	// Each round publishes a fresh batch, then starts every claimer at once
	// asking for all of it, so their candidate reads overlap: a claim that
	// re-checked nothing at write time would hand one message to two of
	// them. Later rounds run on connections the first one opened, which is
	// when the claimers truly race.
	for r := 0; r < rounds; r++ {
		for i := 0; i < n; i++ {
			publishAwaitingHook(t, s, "hk-conc", fmt.Sprintf(`%d`, r*n+i), nil)
		}
		now := time.Now()
		start := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < claimers; g++ {
			wg.Add(1)
			go func(owner string) {
				defer wg.Done()
				<-start
				for tries := 0; tries < 5; tries++ {
					got, err := s.ChannelHookClaim(ctx, owner, now, now.Add(time.Hour), n, store.ChannelHookShare{})
					if err != nil {
						continue // a busy backend: try again
					}
					mu.Lock()
					for _, w := range got {
						seen[w.Message.ID]++
					}
					mu.Unlock()
				}
			}(fmt.Sprintf("w%d", g))
		}
		close(start)
		wg.Wait()
	}
	if len(seen) != n*rounds {
		t.Errorf("claimed %d distinct messages, want all %d", len(seen), n*rounds)
	}
	for id, c := range seen {
		if c != 1 {
			t.Errorf("message %s claimed %d times", id, c)
		}
	}
}

// Progress is the lease owner's to write; it round-trips through a claim.
func testChannelHookProgressIsOwnerChecked(t *testing.T, s store.Store) {
	ctx := context.Background()
	key := publishAwaitingHook(t, s, "hk-prog", `"x"`, nil)
	now := time.Now()
	claimed, err := s.ChannelHookClaim(ctx, "a", now, now.Add(time.Minute), 1, store.ChannelHookShare{})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %d (err %v)", len(claimed), err)
	}
	lease := claimed[0].Lease
	p := store.ChannelHookProgress{
		RunID: "r_1", ChainPos: 2, Body: json.RawMessage(`{"b":1}`), Journal: json.RawMessage(`[{"q":"?"}]`),
		Attempts: 1, LastError: "timeout",
	}
	if ok, err := s.ChannelHookSaveProgress(ctx, key, "b", p, now.Add(time.Minute)); err != nil || ok {
		t.Errorf("a non-owner saved progress: ok=%v err=%v", ok, err)
	}
	if ok, err := s.ChannelHookRenew(ctx, key, "b", now.Add(time.Hour)); err != nil || ok {
		t.Errorf("a non-owner renewed: ok=%v err=%v", ok, err)
	}
	if ok, err := s.ChannelHookRenew(ctx, key, lease, now.Add(time.Hour)); err != nil || !ok {
		t.Errorf("the owner could not renew: ok=%v err=%v", ok, err)
	}
	// Saving with a lease already past gives it up.
	if ok, err := s.ChannelHookSaveProgress(ctx, key, lease, p, now.Add(-time.Second)); err != nil || !ok {
		t.Fatalf("the owner could not save progress: ok=%v err=%v", ok, err)
	}
	w, err := s.ChannelHookClaim(ctx, "b", now, now.Add(time.Minute), 1, store.ChannelHookShare{})
	if err != nil || len(w) != 1 {
		t.Fatalf("reclaim: %d (err %v)", len(w), err)
	}
	got := w[0].Progress
	if got.RunID != "r_1" || got.ChainPos != 2 || got.Attempts != 1 || got.LastError != "timeout" ||
		!jsonEqual(got.Body, `{"b":1}`) || !jsonEqual(got.Journal, `[{"q":"?"}]`) {
		t.Errorf("progress round-trip: %+v", got)
	}
}

// A retry's backoff: the message is not claimable before its next attempt.
func testChannelHookClaimHonoursTheNextAttempt(t *testing.T, s store.Store) {
	ctx := context.Background()
	key := publishAwaitingHook(t, s, "hk-next", `"x"`, nil)
	now := time.Now()
	claimed, _ := s.ChannelHookClaim(ctx, "a", now, now.Add(time.Minute), 1, store.ChannelHookShare{})
	if len(claimed) != 1 {
		t.Fatalf("claim: %d", len(claimed))
	}
	retryAt := now.Add(10 * time.Minute)
	if ok, err := s.ChannelHookSaveProgress(ctx, key, claimed[0].Lease, store.ChannelHookProgress{Attempts: 1, NextAttemptAt: retryAt}, now); err != nil || !ok {
		t.Fatalf("save: ok=%v err=%v", ok, err)
	}
	soon := now.Add(time.Minute)
	if w, _ := s.ChannelHookClaim(ctx, "b", soon, soon.Add(time.Minute), 1, store.ChannelHookShare{}); len(w) != 0 {
		t.Errorf("claimed before the next attempt")
	}
	after := retryAt.Add(time.Second)
	if w, _ := s.ChannelHookClaim(ctx, "b", after, after.Add(time.Minute), 1, store.ChannelHookShare{}); len(w) != 1 {
		t.Errorf("not claimable after the next attempt")
	}
}

func testChannelHookClaimSkipsExpired(t *testing.T, s store.Store) {
	publishAwaitingHook(t, s, "hk-cexp", `"x"`, func(m *store.ChannelMessage) {
		m.ExpiresAt = time.Now().Add(-time.Minute)
	})
	now := time.Now()
	if w, err := s.ChannelHookClaim(context.Background(), "a", now, now.Add(time.Minute), 10, store.ChannelHookShare{}); err != nil || len(w) != 0 {
		t.Errorf("claimed %d expired message(s) (err %v)", len(w), err)
	}
}

// A message carries its hook context — origin, the governing tenant, the
// requested delivery time — into a claim and through a snapshot.
func testChannelHookContextRoundTrips(t *testing.T, s store.Store) {
	ctx := context.Background()
	requested := time.Now().Add(time.Hour).Truncate(time.Microsecond)
	publishAwaitingHook(t, s, "hk-meta", `"x"`, func(m *store.ChannelMessage) {
		m.Origin, m.HookTenant, m.RequestedVisibleAt = "starter_sink", "t-owner", requested
	})
	check := func(where string, m store.ChannelMessage) {
		t.Helper()
		if m.Origin != "starter_sink" || m.HookTenant != "t-owner" || !m.RequestedVisibleAt.Equal(requested) {
			t.Errorf("%s: origin=%q hook_tenant=%q requested=%v", where, m.Origin, m.HookTenant, m.RequestedVisibleAt)
		}
	}
	snap, err := s.SnapshotReadChannelMessages(ctx)
	if err != nil {
		t.Fatalf("snapshot read: %v", err)
	}
	found := false
	for _, m := range snap {
		if m.Channel == "hk-meta" {
			found = true
			check("snapshot read", m)
			m.ID = store.MintChannelMessageID(time.Now())
			if ok, err := s.SnapshotRestoreChannelMessage(ctx, m); err != nil || !ok {
				t.Fatalf("snapshot restore: ok=%v err=%v", ok, err)
			}
		}
	}
	if !found {
		t.Fatal("the snapshot read did not return the message")
	}
	now := time.Now()
	w, err := s.ChannelHookClaim(ctx, "a", now, now.Add(time.Minute), 10, store.ChannelHookShare{})
	if err != nil || len(w) != 2 {
		t.Fatalf("claim: %d (err %v), want the original and the restored copy", len(w), err)
	}
	for _, x := range w {
		check("claim", x.Message)
	}
}

// Purging a channel takes its hook progress with it.
func testChannelPurgeCascadesHookState(t *testing.T, s store.Store) {
	ctx := context.Background()
	publishAwaitingHook(t, s, "hk-purge", `"x"`, nil)
	now := time.Now()
	if w, _ := s.ChannelHookClaim(ctx, "a", now, now.Add(time.Minute), 1, store.ChannelHookShare{}); len(w) != 1 {
		t.Fatalf("claim: %d", len(w))
	}
	if _, err := s.ChannelPurge(ctx, "", "hk-purge", ""); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if n, err := s.ChannelHookGC(ctx, 100); err != nil || n != 0 {
		t.Errorf("after a purge, GC still found %d progress row(s) (err %v) — the purge left them", n, err)
	}
}

func testChannelsDeleteCascadesHookState(t *testing.T, s store.Store) {
	ctx := context.Background()
	if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: "hk-del", Scope: "agent", Semantic: "queue"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	publishAwaitingHook(t, s, "hk-del", `"x"`, nil)
	now := time.Now()
	if w, _ := s.ChannelHookClaim(ctx, "a", now, now.Add(time.Minute), 1, store.ChannelHookShare{}); len(w) != 1 {
		t.Fatalf("claim: %d", len(w))
	}
	if err := s.ChannelsDelete(ctx, "", "hk-del"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n, err := s.ChannelHookGC(ctx, 100); err != nil || n != 0 {
		t.Errorf("after a delete, GC still found %d progress row(s) (err %v)", n, err)
	}
}

// GC removes progress rows whose message is gone; it keeps live ones.
func testChannelHookGCRemovesOrphans(t *testing.T, s store.Store) {
	ctx := context.Background()
	publishAwaitingHook(t, s, "hk-gc", `"keep"`, nil)
	publishAwaitingHook(t, s, "hk-gc", `"expire"`, func(m *store.ChannelMessage) {
		// Long enough that a slow runner still claims it before it expires:
		// at 150ms the Postgres job claimed after expiry and saw 1 of 2.
		m.ExpiresAt = time.Now().Add(2 * time.Second)
	})
	now := time.Now()
	if w, _ := s.ChannelHookClaim(ctx, "a", now, now.Add(time.Minute), 10, store.ChannelHookShare{}); len(w) != 2 {
		t.Fatalf("claim: %d, want 2", len(w))
	}
	time.Sleep(2200 * time.Millisecond)
	if _, err := s.ChannelSweepExpired(ctx); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n, err := s.ChannelHookGC(ctx, 100); err != nil || n != 1 {
		t.Errorf("GC deleted %d (err %v), want the 1 orphaned row", n, err)
	}
	if n, err := s.ChannelHookGC(ctx, 100); err != nil || n != 0 {
		t.Errorf("a second GC deleted %d (err %v), want 0 — the live row must stay", n, err)
	}
}

// Overflow trims delivered messages first: a message awaiting hooks sorts at
// its reserved instant, after every delivered one, so it is trimmed only once
// the messages awaiting hooks alone exceed max_messages (oldest first).
func testChannelTrimTakesDeliveredBeforeAwaiting(t *testing.T, s store.Store) {
	ctx := context.Background()
	const ch = "hk-trim"
	pub := func(awaiting bool, body string) string {
		t.Helper()
		m := store.ChannelMessage{Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: "x", Payload: json.RawMessage(body)}
		if awaiting {
			m.VisibleAt = store.ChannelHookHeldVisibleAt()
		}
		id, _, err := s.ChannelPublish(ctx, m, 2)
		if err != nil {
			t.Fatalf("publish: %v", err)
		}
		return id
	}
	awaiting := func() map[string]bool {
		t.Helper()
		out := map[string]bool{}
		items, err := s.ChannelHookClaim(ctx, "probe", time.Now(), time.Now(), 10, store.ChannelHookShare{})
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		for _, it := range items {
			if it.Message.Channel == ch {
				out[it.Message.ID] = true
			}
		}
		return out
	}
	a := pub(true, `"a"`)
	pub(false, `"b"`)
	c := pub(false, `"c"`)
	if got := awaiting(); !got[a] {
		t.Fatalf("the message awaiting hooks was trimmed before the delivered ones: %v", got)
	}
	if msgs, _ := readAll(t, s, ch, ""); len(msgs) != 1 || msgs[0].ID != c {
		t.Fatalf("delivered %+v, want only the newest delivered one", msgs)
	}
	d := pub(true, `"d"`)
	e := pub(true, `"e"`)
	if got := awaiting(); got[a] || !got[d] || !got[e] {
		t.Fatalf("awaiting %v; want the two newest awaiting (the oldest trimmed once they alone overflow)", got)
	}
}

// A runtime channel's hooks round-trip through create, get and list; an
// update replaces them, a patch without them leaves them, and an empty value
// clears them (to none, however "none" was spelled).
func testChannelsHooksRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	hooksJSON := json.RawMessage(`{"channel_publish":["screen",{"name":"audit","url":"https://h.example/a"}]}`)
	if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: "hk-def", TenantID: "t1", Scope: "tenant", Semantic: "queue", Hooks: hooksJSON}); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.ChannelGet(ctx, "t1", "hk-def")
	if err != nil || !jsonEqual(got.Hooks, string(hooksJSON)) {
		t.Fatalf("get: hooks %s (err %v)", got.Hooks, err)
	}
	rows, err := s.ChannelsList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Name == "hk-def" && !jsonEqual(r.Hooks, string(hooksJSON)) {
			t.Errorf("list: hooks %s", r.Hooks)
		}
	}
	desc := "d"
	if err := s.ChannelsUpdate(ctx, "t1", "hk-def", store.ChannelPatch{Description: &desc}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChannelGet(ctx, "t1", "hk-def"); !jsonEqual(got.Hooks, string(hooksJSON)) {
		t.Errorf("a patch without hooks changed them: %s", got.Hooks)
	}
	replaced := json.RawMessage(`{"channel_publish":["other"]}`)
	if err := s.ChannelsUpdate(ctx, "t1", "hk-def", store.ChannelPatch{Hooks: &replaced}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChannelGet(ctx, "t1", "hk-def"); !jsonEqual(got.Hooks, string(replaced)) {
		t.Errorf("replaced hooks = %s", got.Hooks)
	}
	for _, none := range []string{`{}`, `null`, `{"channel_publish":[]}`, ``} {
		clear := json.RawMessage(none)
		if err := s.ChannelsUpdate(ctx, "t1", "hk-def", store.ChannelPatch{Hooks: &clear}); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.ChannelGet(ctx, "t1", "hk-def"); got.Hooks != nil {
			t.Errorf("clearing with %q left %s", none, got.Hooks)
		}
		if err := s.ChannelsUpdate(ctx, "t1", "hk-def", store.ChannelPatch{Hooks: &replaced}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: "hk-none", TenantID: "t1", Scope: "tenant", Semantic: "queue"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChannelGet(ctx, "t1", "hk-none"); got.Hooks != nil {
		t.Errorf("a channel created without hooks has %s", got.Hooks)
	}
}

// Stats count held messages and messages awaiting hooks separately, and the
// visible_at range spans only messages with a delivery time: a reserved
// instant in the year 2200 is a marker, not a time anything arrives.
func testChannelStatsCountHeldAndAwaitingSeparately(t *testing.T, s store.Store) {
	ctx := context.Background()
	const ch = "hk-stats"
	pub := func(at time.Time) {
		t.Helper()
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: ch, Scope: store.MemoryScopeAgent, ScopeID: "x",
			Payload: json.RawMessage(`{}`), VisibleAt: at}, 0); err != nil {
			t.Fatal(err)
		}
	}
	pub(time.Time{})
	pub(store.ChannelHeldVisibleAt())
	pub(store.ChannelHookHeldVisibleAt())
	pub(store.ChannelHookHeldVisibleAt())
	stats, err := s.ChannelStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range stats {
		if st.Channel != ch {
			continue
		}
		if st.MessageCount != 4 || st.Held != 1 || st.AwaitingHooks != 2 {
			t.Fatalf("stats = %+v, want 4 messages, 1 held, 2 awaiting hooks", st)
		}
		if store.IsChannelReservedVisibleAt(st.NewestVisibleAt) || st.NewestVisibleAt.Year() >= 2200 {
			t.Fatalf("newest_visible_at = %v: a reserved instant leaked into the range", st.NewestVisibleAt)
		}
		return
	}
	t.Fatal("no stats for the channel")
}

// Only the worker holding a message's lease settles it: once the lease has
// passed to another worker, the first one's release and drop change nothing.
func testChannelSettleNeedsTheLease(t *testing.T, s store.Store) {
	ctx := context.Background()
	key := publishAwaitingHook(t, s, "hk-own", `"x"`, nil)
	now := time.Now()
	a, _ := s.ChannelHookClaim(ctx, "a", now, now.Add(time.Millisecond), 1, store.ChannelHookShare{})
	if len(a) != 1 {
		t.Fatal("claim a")
	}
	later := now.Add(time.Second)
	b, _ := s.ChannelHookClaim(ctx, "b", later, later.Add(time.Hour), 1, store.ChannelHookShare{})
	if len(b) != 1 {
		t.Fatal("claim b after a's lease ran out")
	}
	if ok, err := s.ChannelReleaseHookHeld(ctx, key, a[0].Lease, nil, time.Time{}); err != nil || ok {
		t.Fatalf("the old owner released: ok=%v err=%v", ok, err)
	}
	if ok, err := s.ChannelDropHookHeld(ctx, key, a[0].Lease); err != nil || ok {
		t.Fatalf("the old owner dropped: ok=%v err=%v", ok, err)
	}
	if ok, err := s.ChannelReleaseHookHeld(ctx, key, b[0].Lease, nil, time.Time{}); err != nil || !ok {
		t.Fatalf("the owner's release: ok=%v err=%v", ok, err)
	}
}

// A lease names one claim, not the claimer: when a lease lapses and the SAME
// owner (one replica's worker) claims the message again, the first claim's
// token is refused by every call the second claim's passes — renew, progress,
// release and drop — and so is the bare owner. Two jobs of one replica then
// never both pass a compare-and-set on one message.
func testChannelHookReclaimBySameOwnerSupersedesTheLease(t *testing.T, s store.Store) {
	ctx := context.Background()
	key := publishAwaitingHook(t, s, "hk-same", `"x"`, nil)
	now := time.Now()
	first, _ := s.ChannelHookClaim(ctx, "r1", now, now.Add(time.Millisecond), 1, store.ChannelHookShare{})
	if len(first) != 1 {
		t.Fatal("first claim")
	}
	later := now.Add(time.Second)
	second, _ := s.ChannelHookClaim(ctx, "r1", later, later.Add(time.Hour), 1, store.ChannelHookShare{})
	if len(second) != 1 {
		t.Fatal("the same owner did not claim the message again after its lease ran out")
	}
	old, cur := first[0].Lease, second[0].Lease
	if old == cur || old == "r1" || cur == "r1" {
		t.Errorf("lease tokens %q then %q: want two distinct tokens, neither the bare owner", old, cur)
	}
	for _, stale := range []string{old, "r1"} {
		if ok, err := s.ChannelHookRenew(ctx, key, stale, later.Add(2*time.Hour)); err != nil || ok {
			t.Errorf("renew with %q: ok=%v err=%v, want refused", stale, ok, err)
		}
		if ok, err := s.ChannelHookSaveProgress(ctx, key, stale, store.ChannelHookProgress{ChainPos: 9}, later.Add(2*time.Hour)); err != nil || ok {
			t.Errorf("save progress with %q: ok=%v err=%v, want refused", stale, ok, err)
		}
		if ok, err := s.ChannelDropHookHeld(ctx, key, stale); err != nil || ok {
			t.Errorf("drop with %q: ok=%v err=%v, want refused", stale, ok, err)
		}
		if ok, err := s.ChannelReleaseHookHeld(ctx, key, stale, nil, time.Time{}); err != nil || ok {
			t.Errorf("release with %q: ok=%v err=%v, want refused", stale, ok, err)
		}
	}
	if ok, err := s.ChannelHookRenew(ctx, key, cur, later.Add(time.Hour)); err != nil || !ok {
		t.Errorf("the current claim could not renew: ok=%v err=%v", ok, err)
	}
	if ok, err := s.ChannelReleaseHookHeld(ctx, key, cur, nil, time.Time{}); err != nil || !ok {
		t.Errorf("the current claim could not release: ok=%v err=%v", ok, err)
	}
}

// channelWebhookTests are the contract's cases for a channel's outbound
// webhook bindings. Run appends them: its own table is at its length limit.
func channelWebhookTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"ChannelsWebhooksRoundTrip", testChannelsWebhooksRoundTrip},
		{"ChannelActiveScopeIDsListsStreamsWithNewMessages", testChannelActiveScopeIDsListsStreamsWithNewMessages},
	}
}

// A runtime channel's webhooks (RFC HX §5A) round-trip through create, get and
// list with a large integer param kept exact; a patch that does not name them
// leaves an operator's binding in place, and an empty value clears them.
func testChannelsWebhooksRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	webhooks := json.RawMessage(`[{"name":"crm","params":{"topic":"orders","id":12345678901234567890}}]`)
	if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: "wh-def", TenantID: "t1", Scope: "tenant", Semantic: "queue", Webhooks: webhooks}); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.ChannelGet(ctx, "t1", "wh-def")
	if err != nil || !jsonEqual(got.Webhooks, string(webhooks)) || !strings.Contains(string(got.Webhooks), "12345678901234567890") {
		t.Fatalf("get: webhooks %s (err %v)", got.Webhooks, err)
	}
	rows, err := s.ChannelsList(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Name == "wh-def" && !jsonEqual(r.Webhooks, string(webhooks)) {
			t.Errorf("list: webhooks %s", r.Webhooks)
		}
	}
	desc, hold := "d", true
	hooksJSON := json.RawMessage(`{"channel_publish":["screen"]}`)
	if err := s.ChannelsUpdate(ctx, "t1", "wh-def", store.ChannelPatch{Description: &desc, Hold: &hold, Hooks: &hooksJSON}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChannelGet(ctx, "t1", "wh-def"); !jsonEqual(got.Webhooks, string(webhooks)) {
		t.Errorf("a patch without webhooks changed them: %s", got.Webhooks)
	}
	replaced := json.RawMessage(`[{"name":"other"}]`)
	if err := s.ChannelsUpdate(ctx, "t1", "wh-def", store.ChannelPatch{Webhooks: &replaced}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChannelGet(ctx, "t1", "wh-def"); !jsonEqual(got.Webhooks, string(replaced)) {
		t.Errorf("replaced webhooks = %s", got.Webhooks)
	}
	for _, none := range []string{`[]`, `null`, ``} {
		clear := json.RawMessage(none)
		if err := s.ChannelsUpdate(ctx, "t1", "wh-def", store.ChannelPatch{Webhooks: &clear}); err != nil {
			t.Fatal(err)
		}
		if got, _ := s.ChannelGet(ctx, "t1", "wh-def"); got.Webhooks != nil {
			t.Errorf("clearing with %q left %s", none, got.Webhooks)
		}
		if err := s.ChannelsUpdate(ctx, "t1", "wh-def", store.ChannelPatch{Webhooks: &replaced}); err != nil {
			t.Fatal(err)
		}
	}
}

// ChannelActiveScopeIDs names the streams of one tenant's user-scope channel
// with a message visible after a watermark, in scope_id order and pageable;
// a held, hook-held or expired message names no stream, and neither does
// another tenant's message or another scope's.
func testChannelActiveScopeIDsListsStreamsWithNewMessages(t *testing.T, s store.Store) {
	ctx := context.Background()
	const ch = "active-ids"
	pub := func(tenant, user string, scope store.MemoryScope, mut func(*store.ChannelMessage)) {
		t.Helper()
		m := store.ChannelMessage{Channel: ch, TenantID: tenant, Scope: scope, ScopeID: user, Payload: json.RawMessage(`{}`)}
		if mut != nil {
			mut(&m)
		}
		if _, _, err := s.ChannelPublish(ctx, m, 0); err != nil {
			t.Fatal(err)
		}
	}
	tick := func() time.Time {
		time.Sleep(5 * time.Millisecond)
		at := time.Now()
		time.Sleep(5 * time.Millisecond)
		return at
	}
	start := tick()
	pub("t1", "u1", store.MemoryScopeUser, nil)
	pub("t1", "u2", store.MemoryScopeUser, nil)
	mid := tick()
	pub("t1", "u3", store.MemoryScopeUser, nil)
	pub("t1", "u3", store.MemoryScopeUser, nil)
	pub("t1", "u4", store.MemoryScopeUser, func(m *store.ChannelMessage) { m.VisibleAt = store.ChannelHeldVisibleAt() })
	pub("t1", "u5", store.MemoryScopeUser, func(m *store.ChannelMessage) { m.VisibleAt = store.ChannelHookHeldVisibleAt() })
	pub("t1", "u6", store.MemoryScopeUser, func(m *store.ChannelMessage) { m.ExpiresAt = time.Now().Add(-time.Minute) })
	pub("t2", "u7", store.MemoryScopeUser, nil)
	pub("t1", "a1", store.MemoryScopeAgent, nil)

	list := func(after time.Time, afterID string, limit int) []string {
		t.Helper()
		got, err := s.ChannelActiveScopeIDs(ctx, "t1", ch, store.MemoryScopeUser, after, afterID, limit)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := list(start, "", 10); fmt.Sprint(got) != "[u1 u2 u3]" {
		t.Errorf("since start = %v, want [u1 u2 u3]", got)
	}
	if got := list(mid, "", 10); fmt.Sprint(got) != "[u3]" {
		t.Errorf("since mid = %v, want [u3]", got)
	}
	if got := list(start, "", 2); fmt.Sprint(got) != "[u1 u2]" {
		t.Errorf("first page = %v, want [u1 u2]", got)
	}
	if got := list(start, "u2", 2); fmt.Sprint(got) != "[u3]" {
		t.Errorf("second page = %v, want [u3]", got)
	}
	if got := list(tick(), "", 10); len(got) != 0 {
		t.Errorf("since now = %v, want none", got)
	}
}

// publishHooked stores n messages of tenant on ch awaiting the hooks that
// hookTenant's definition carries.
func publishHooked(t *testing.T, s store.Store, tenant, hookTenant, ch string, n int) {
	t.Helper()
	for range n {
		publishAwaitingHook(t, s, ch, `{}`, func(m *store.ChannelMessage) { m.TenantID, m.HookTenant = tenant, hookTenant })
	}
}

// claimShared claims within share and counts what came by "tenant/channel".
func claimShared(t *testing.T, s store.Store, limit int, share store.ChannelHookShare) map[string]int {
	t.Helper()
	now := time.Now()
	w, err := s.ChannelHookClaim(context.Background(), "w", now, now.Add(time.Hour), limit, share)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	out := map[string]int{}
	for i, it := range w {
		if it.Lease == "" || (i > 0 && w[i-1].Message.ID >= it.Message.ID) {
			t.Errorf("claimed message %d: lease %q, not oldest first", i, it.Lease)
		}
		out[it.Message.TenantID+"/"+it.Message.Channel]++
	}
	return out
}

func testChannelHookClaimShare(t *testing.T, s store.Store) {
	// t1's backlog is older than everything else, and longer than any limit
	// below. "ops" is one channel of the operator's that both tenants use.
	publishHooked(t, s, "t1", "t1", "a", 30)
	publishHooked(t, s, "t1", "", "ops", 30)
	publishHooked(t, s, "t2", "", "ops", 3)
	publishHooked(t, s, "t2", "t2", "a", 3)
	own := store.ChannelHookChannel{HookTenant: "t1", Channel: "a"}
	ops := store.ChannelHookChannel{Channel: "ops"}

	// t1 is at its bound, and the operator's channel one short of its own.
	got := claimShared(t, s, 10, store.ChannelHookShare{PerTenant: 6, PerChannel: 4,
		Tenants: map[string]int{"t1": 6}, Channels: map[store.ChannelHookChannel]int{own: 3, ops: 3}})
	if want := map[string]int{"t2/ops": 1, "t2/a": 3}; !maps.Equal(got, want) {
		t.Fatalf("t1 at its bound: %v, want %v", got, want)
	}
	// A channel reaches its bound within the claim, and the tenant's next
	// channel is found behind its backlog. t2's channel of the same name is
	// another channel.
	got = claimShared(t, s, 10, store.ChannelHookShare{PerTenant: 6, PerChannel: 4,
		Tenants: map[string]int{"t2": 6}, Channels: map[store.ChannelHookChannel]int{{HookTenant: "t2", Channel: "a"}: 4}})
	if want := map[string]int{"t1/a": 4, "t1/ops": 2}; !maps.Equal(got, want) {
		t.Fatalf("t1 alone: %v, want %v", got, want)
	}
	// What was passed over was not leased.
	if got := claimShared(t, s, 100, store.ChannelHookShare{}); !maps.Equal(got, map[string]int{"t1/a": 26, "t1/ops": 28, "t2/ops": 2}) {
		t.Fatalf("messages left: %v", got)
	}
}

func testChannelHookClaimNewcomerFirst(t *testing.T, s store.Store) {
	publishHooked(t, s, "t1", "t1", "a", 20)
	publishHooked(t, s, "t2", "t2", "a", 20)
	publishHooked(t, s, "t3", "t3", "a", 1)
	// One slot is free, and t1 is under its bound with much older messages.
	got := claimShared(t, s, 1, store.ChannelHookShare{PerTenant: 8, Tenants: map[string]int{"t1": 7, "t2": 8}})
	if want := map[string]int{"t3/a": 1}; !maps.Equal(got, want) {
		t.Fatalf("one free slot: %v, want %v", got, want)
	}
	// With nothing held, two backlogs fill the slots within their bounds.
	got = claimShared(t, s, 16, store.ChannelHookShare{PerTenant: 8})
	if want := map[string]int{"t1/a": 8, "t2/a": 8}; !maps.Equal(got, want) {
		t.Fatalf("16 free slots: %v, want %v", got, want)
	}
}
