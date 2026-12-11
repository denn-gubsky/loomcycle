package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A cursor per subscriber (RFC HL §1.1). The shared subscriber ("") is the
// cursor every reader used before; a listening run reads under its own, so
// neither takes the other's messages.

// channelSubscriberTests are Run's entries for this file, kept out of Run's
// table so that function stays inside its funclen allowance. Each still gets
// a store of its own.
func channelSubscriberTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"ChannelCursorReaderGetsEveryConcurrentPublish", testChannelCursorReaderGetsEveryConcurrentPublish},
		{"ChannelSubscribersAdvanceApart", testChannelSubscribersAdvanceApart},
		{"ChannelSharedSubscriberIsTheOldCursor", testChannelSharedSubscriberIsTheOldCursor},
		{"ChannelSubscriberRegressionIsPerSubscriber", testChannelSubscriberRegressionIsPerSubscriber},
		{"ChannelNamedSubscriberHasNoOperatorFallback", testChannelNamedSubscriberHasNoOperatorFallback},
		{"ChannelTailCursorStartsAfterTheNewest", testChannelTailCursorStartsAfterTheNewest},
		{"ChannelDeleteSubscriberLeavesOthers", testChannelDeleteSubscriberLeavesOthers},
		{"ChannelSubscriberCursorSurvivesASnapshot", testChannelSubscriberCursorSurvivesASnapshot},
		{"ChannelsDeleteRemovesEverySubscribersCursor", testChannelsDeleteRemovesEverySubscribersCursor},
		{"ChannelSweepRunCursorsKeepsLiveRuns", testChannelSweepRunCursorsKeepsLiveRuns},
	}
}

// pubN publishes n messages to an agent-scoped channel and returns their
// cursors in publish order.
func pubN(t *testing.T, s store.Store, tenant, channel string, n int) []string {
	t.Helper()
	ctx := context.Background()
	var cursors []string
	for i := 0; i < n; i++ {
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
			Channel: channel, TenantID: tenant, Scope: store.MemoryScopeAgent, ScopeID: "x",
			Payload: json.RawMessage(`{"i":` + strconv.Itoa(i) + `}`),
		}, 0); err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
		time.Sleep(time.Millisecond) // distinct visible_at, so the order is the publish order
	}
	msgs, err := s.ChannelPeek(ctx, tenant, channel, store.MemoryScopeAgent, "x", "", n+10)
	if err != nil || len(msgs) != n {
		t.Fatalf("peek after publish: %d messages, err %v; want %d", len(msgs), err, n)
	}
	for _, m := range msgs {
		cursors = append(cursors, store.EncodeChannelCursor(m.VisibleAt, m.ID))
	}
	return cursors
}

func subKey(tenant, channel, subscriber string) store.ChannelCursorKey {
	return store.ChannelCursorKey{TenantID: tenant, Channel: channel, Scope: store.MemoryScopeAgent, ScopeID: "x", Subscriber: subscriber}
}

// Two subscribers of one channel each read every message and advance apart;
// the shared cursor does not move for either.
func testChannelSubscribersAdvanceApart(t *testing.T, s store.Store) {
	ctx := context.Background()
	cur := pubN(t, s, "t1", "ch", 3)
	a, b := subKey("t1", "ch", store.ChannelRunSubscriber("a")), subKey("t1", "ch", store.ChannelRunSubscriber("b"))

	msgs, next, err := s.ChannelReadAs(ctx, a, "", 1)
	if err != nil || len(msgs) != 1 || next != cur[0] {
		t.Fatalf("a's first read: %d messages, next %q, err %v; want 1 and %q", len(msgs), next, err, cur[0])
	}
	if err := s.ChannelAckAs(ctx, a, next); err != nil {
		t.Fatalf("a ack: %v", err)
	}
	if got, _ := s.ChannelCommittedCursorAs(ctx, a); got != cur[0] {
		t.Errorf("a's cursor = %q, want %q", got, cur[0])
	}
	if got, _ := s.ChannelCommittedCursorAs(ctx, b); got != "" {
		t.Errorf("b's cursor = %q after a acked, want none", got)
	}
	if got, _ := s.ChannelCommittedCursor(ctx, "t1", "ch", store.MemoryScopeAgent, "x"); got != "" {
		t.Errorf("the shared cursor = %q after a acked, want none", got)
	}
	if msgs, _, _ := s.ChannelReadAs(ctx, b, "", 10); len(msgs) != 3 {
		t.Errorf("b reads %d messages, want all 3", len(msgs))
	}

	// The shared reader takes everything; the subscribers keep theirs.
	_, sharedNext, _ := s.ChannelSubscribe(ctx, "t1", "ch", store.MemoryScopeAgent, "x", "", 10)
	if err := s.ChannelAck(ctx, "t1", "ch", store.MemoryScopeAgent, "x", sharedNext); err != nil {
		t.Fatalf("shared ack: %v", err)
	}
	from, _ := s.ChannelCommittedCursorAs(ctx, a)
	if msgs, _, _ := s.ChannelReadAs(ctx, a, from, 10); len(msgs) != 2 {
		t.Errorf("a reads %d after the shared reader took all, want its remaining 2", len(msgs))
	}
}

// With the shared subscriber the As methods are the old ones: an ack through
// one is read back through the other.
func testChannelSharedSubscriberIsTheOldCursor(t *testing.T, s store.Store) {
	ctx := context.Background()
	cur := pubN(t, s, "t1", "ch", 2)
	shared := subKey("t1", "ch", store.ChannelSharedSubscriber)
	if err := s.ChannelAckAs(ctx, shared, cur[0]); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChannelCommittedCursor(ctx, "t1", "ch", store.MemoryScopeAgent, "x"); got != cur[0] {
		t.Errorf("ChannelCommittedCursor = %q after ChannelAckAs(shared), want %q", got, cur[0])
	}
	if err := s.ChannelAck(ctx, "t1", "ch", store.MemoryScopeAgent, "x", cur[1]); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChannelCommittedCursorAs(ctx, shared); got != cur[1] {
		t.Errorf("ChannelCommittedCursorAs(shared) = %q after ChannelAck, want %q", got, cur[1])
	}
	viaOld, _, _ := s.ChannelSubscribe(ctx, "t1", "ch", store.MemoryScopeAgent, "x", cur[0], 10)
	viaNew, _, _ := s.ChannelReadAs(ctx, shared, cur[0], 10)
	if len(viaOld) != 1 || len(viaNew) != 1 || viaOld[0].ID != viaNew[0].ID {
		t.Errorf("reads from one cursor differ: Subscribe %d, ReadAs(shared) %d", len(viaOld), len(viaNew))
	}
	// Listing reports the shared cursor only.
	if err := s.ChannelAckAs(ctx, subKey("t1", "ch", store.ChannelRunSubscriber("r")), cur[0]); err != nil {
		t.Fatal(err)
	}
	list, err := s.ChannelListCursorsForScope(ctx, "t1", store.MemoryScopeAgent, "x")
	if err != nil || len(list) != 1 || list[0].Cursor != cur[1] || list[0].Subscriber != "" {
		t.Errorf("ChannelListCursorsForScope = %+v (err %v), want the shared cursor %q alone", list, err, cur[1])
	}
}

// A regression is judged against the subscriber's own cursor: one subscriber
// behind another may ack, but none may go back on itself.
func testChannelSubscriberRegressionIsPerSubscriber(t *testing.T, s store.Store) {
	ctx := context.Background()
	cur := pubN(t, s, "t1", "ch", 3)
	a, b := subKey("t1", "ch", store.ChannelRunSubscriber("a")), subKey("t1", "ch", store.ChannelRunSubscriber("b"))
	if err := s.ChannelAckAs(ctx, a, cur[2]); err != nil {
		t.Fatal(err)
	}
	if err := s.ChannelAckAs(ctx, b, cur[0]); err != nil {
		t.Errorf("b acking behind a = %v, want accepted", err)
	}
	if err := s.ChannelAckAs(ctx, a, cur[1]); !errors.Is(err, store.ErrChannelCursorRegression) {
		t.Errorf("a acking behind itself = %v, want ErrChannelCursorRegression", err)
	}
	if err := s.ChannelAckAs(ctx, a, cur[2]); err != nil {
		t.Errorf("a re-acking its cursor = %v, want a no-op", err)
	}
}

// A named subscriber on a global channel never takes the operator layer's
// cursor as its own, and reads both layers as one stream after its cursor —
// unlike the shared subscriber, which re-reads its own layer from the start
// when it has only the operator's position.
func testChannelNamedSubscriberHasNoOperatorFallback(t *testing.T, s store.Store) {
	ctx := context.Background()
	g := store.MemoryScopeGlobal
	pub := func(tenant, body string) {
		t.Helper()
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: "g", TenantID: tenant, Scope: g, Payload: json.RawMessage(body)}, 0); err != nil {
			t.Fatalf("publish: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	pub("t1", `{"n":0}`)
	pub("", `{"n":1}`)
	pub("", `{"n":2}`)
	all, err := s.ChannelPeek(ctx, "t1", "g", g, "", "", 10)
	if err != nil || len(all) != 3 {
		t.Fatalf("t1 peeks %d (err %v), want 3", len(all), err)
	}
	c1 := store.EncodeChannelCursor(all[1].VisibleAt, all[1].ID)
	c2 := store.EncodeChannelCursor(all[2].VisibleAt, all[2].ID)
	if err := s.ChannelAck(ctx, "", "g", g, "", c2); err != nil {
		t.Fatalf("operator ack: %v", err)
	}

	named := store.ChannelCursorKey{TenantID: "t1", Channel: "g", Scope: g, Subscriber: store.ChannelRunSubscriber("r")}
	if got, _ := s.ChannelCommittedCursorAs(ctx, named); got != "" {
		t.Errorf("a named subscriber's cursor = %q, want none (no operator fallback)", got)
	}
	if got, _ := s.ChannelCommittedCursor(ctx, "t1", "g", g, ""); got != c2 {
		t.Errorf("the shared subscriber's cursor = %q, want the operator's %q (the fallback, unchanged)", got, c2)
	}
	msgs, _, err := s.ChannelReadAs(ctx, named, c1, 10)
	if err != nil || len(msgs) != 1 || msgs[0].ID != all[2].ID {
		t.Errorf("named read after n1 = %d messages (err %v), want n2 alone", len(msgs), err)
	}
	shared, _, err := s.ChannelSubscribe(ctx, "t1", "g", g, "", c1, 10)
	if err != nil || len(shared) != 2 {
		t.Errorf("shared read after n1 = %d messages (err %v), want t1's own n0 and n2", len(shared), err)
	}
}

// The tail cursor is the newest visible message's: a read from it returns
// only what is published after, and a message not yet visible is still
// delivered once it is.
func testChannelTailCursorStartsAfterTheNewest(t *testing.T, s store.Store) {
	ctx := context.Background()
	if tail, err := s.ChannelTailCursor(ctx, "t1", "ch", store.MemoryScopeAgent, "x"); err != nil || tail != "" {
		t.Fatalf("an empty channel's tail = %q (err %v), want none", tail, err)
	}
	cur := pubN(t, s, "t1", "ch", 2)
	// A deferred message is not the tail: it is delivered once visible.
	deferTo := time.Now().Add(2 * time.Second)
	if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", TenantID: "t1", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Payload: json.RawMessage(`{"deferred":true}`), VisibleAt: deferTo,
	}, 0); err != nil {
		t.Fatal(err)
	}
	tail, err := s.ChannelTailCursor(ctx, "t1", "ch", store.MemoryScopeAgent, "x")
	if err != nil || tail != cur[1] {
		t.Fatalf("tail = %q (err %v), want the newest visible %q", tail, err, cur[1])
	}
	key := subKey("t1", "ch", store.ChannelRunSubscriber("r"))
	if err := s.ChannelAckAs(ctx, key, tail); err != nil {
		t.Fatal(err)
	}
	if msgs, _, _ := s.ChannelReadAs(ctx, key, tail, 10); len(msgs) != 0 {
		t.Errorf("a read from the tail returns %d messages, want none", len(msgs))
	}
	if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{
		Channel: "ch", TenantID: "t1", Scope: store.MemoryScopeAgent, ScopeID: "x", Payload: json.RawMessage(`{"after":true}`),
	}, 0); err != nil {
		t.Fatal(err)
	}
	if msgs, _, _ := s.ChannelReadAs(ctx, key, tail, 10); len(msgs) != 1 {
		t.Errorf("after one more publish, a read from the tail returns %d, want 1", len(msgs))
	}
	time.Sleep(time.Until(deferTo) + 50*time.Millisecond)
	if msgs, _, _ := s.ChannelReadAs(ctx, key, tail, 10); len(msgs) != 2 {
		t.Errorf("once the deferred message is visible, a read from the tail returns %d, want 2", len(msgs))
	}
	// Another tenant's messages are not its tail.
	if other, _ := s.ChannelTailCursor(ctx, "t2", "ch", store.MemoryScopeAgent, "x"); other != "" {
		t.Errorf("t2's tail of t1's channel = %q, want none", other)
	}
}

// Deleting a subscriber removes its cursors on every channel and in every
// tenant, and nobody else's; the shared subscriber cannot be deleted.
func testChannelDeleteSubscriberLeavesOthers(t *testing.T, s store.Store) {
	ctx := context.Background()
	c1 := pubN(t, s, "t1", "ch1", 1)
	c2 := pubN(t, s, "t2", "ch2", 1)
	run, other := store.ChannelRunSubscriber("gone"), store.ChannelRunSubscriber("stays")
	for _, k := range []store.ChannelCursorKey{subKey("t1", "ch1", run), subKey("t1", "ch1", other), subKey("t1", "ch1", "")} {
		if err := s.ChannelAckAs(ctx, k, c1[0]); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ChannelAckAs(ctx, subKey("t2", "ch2", run), c2[0]); err != nil {
		t.Fatal(err)
	}
	n, err := s.ChannelDeleteSubscriber(ctx, run)
	if err != nil || n != 2 {
		t.Fatalf("delete %q = %d (err %v), want its 2 cursors", run, n, err)
	}
	if got, _ := s.ChannelCommittedCursorAs(ctx, subKey("t1", "ch1", run)); got != "" {
		t.Errorf("the deleted subscriber still has %q", got)
	}
	if got, _ := s.ChannelCommittedCursorAs(ctx, subKey("t1", "ch1", other)); got != c1[0] {
		t.Errorf("another subscriber's cursor = %q, want %q", got, c1[0])
	}
	if got, _ := s.ChannelCommittedCursor(ctx, "t1", "ch1", store.MemoryScopeAgent, "x"); got != c1[0] {
		t.Errorf("the shared cursor = %q, want %q", got, c1[0])
	}
	if _, err := s.ChannelDeleteSubscriber(ctx, store.ChannelSharedSubscriber); !errors.Is(err, store.ErrChannelSharedSubscriber) {
		t.Errorf("deleting the shared subscriber = %v, want ErrChannelSharedSubscriber", err)
	}
}

// A snapshot carries each cursor's subscriber, and a restore puts a named
// subscriber's cursor back beside the shared one without rewinding a live one.
func testChannelSubscriberCursorSurvivesASnapshot(t *testing.T, s store.Store) {
	ctx := context.Background()
	cur := pubN(t, s, "t1", "ch", 2)
	named := subKey("t1", "ch", store.ChannelRunSubscriber("r"))
	if err := s.ChannelAckAs(ctx, named, cur[0]); err != nil {
		t.Fatal(err)
	}
	if err := s.ChannelAck(ctx, "t1", "ch", store.MemoryScopeAgent, "x", cur[1]); err != nil {
		t.Fatal(err)
	}
	rows, err := s.SnapshotReadChannelCursors(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, r := range rows {
		if r.Channel == "ch" && r.TenantID == "t1" {
			seen = append(seen, r.Subscriber+"="+r.Cursor)
		}
	}
	if len(seen) != 2 || seen[0] != "="+cur[1] || seen[1] != named.Subscriber+"="+cur[0] {
		t.Fatalf("snapshot cursors = %v, want the shared then the named one", seen)
	}
	// Restoring onto the live rows inserts nothing.
	for _, r := range rows {
		if ins, err := s.SnapshotRestoreChannelCursor(ctx, r); err != nil || ins {
			t.Errorf("re-restore of %+v: inserted %v err %v, want neither", r, ins, err)
		}
	}
	// Restoring a named cursor that is not here puts it back.
	moved := store.ChannelCursorEntry{Channel: "ch", TenantID: "t1", Scope: store.MemoryScopeAgent, ScopeID: "x",
		Subscriber: store.ChannelRunSubscriber("restored"), Cursor: cur[1], UpdatedAt: time.Now()}
	if ins, err := s.SnapshotRestoreChannelCursor(ctx, moved); err != nil || !ins {
		t.Fatalf("restore of a new subscriber: inserted %v err %v", ins, err)
	}
	if got, _ := s.ChannelCommittedCursorAs(ctx, subKey("t1", "ch", moved.Subscriber)); got != cur[1] {
		t.Errorf("restored cursor = %q, want %q", got, cur[1])
	}
}

// Deleting a runtime channel removes every subscriber's cursor on it.
func testChannelsDeleteRemovesEverySubscribersCursor(t *testing.T, s store.Store) {
	ctx := context.Background()
	if err := s.ChannelsCreate(ctx, store.ChannelRow{Name: "del", TenantID: "t1", Scope: "agent", Semantic: "queue"}); err != nil {
		t.Fatal(err)
	}
	cur := pubN(t, s, "t1", "del", 1)
	named := subKey("t1", "del", store.ChannelRunSubscriber("r"))
	if err := s.ChannelAckAs(ctx, named, cur[0]); err != nil {
		t.Fatal(err)
	}
	if err := s.ChannelsDelete(ctx, "t1", "del"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.ChannelCommittedCursorAs(ctx, named); got != "" {
		t.Errorf("a deleted channel's subscriber cursor = %q, want none", got)
	}
}

// The sweep removes the cursors of a run that ended and of one that no longer
// exists, and keeps a live run's and the shared cursor.
func testChannelSweepRunCursorsKeepsLiveRuns(t *testing.T, s store.Store) {
	ctx := context.Background()
	cur := pubN(t, s, "t1", "ch", 1)
	sess, err := s.CreateSession(ctx, "t1", "lead", "alice")
	if err != nil {
		t.Fatal(err)
	}
	live, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "live", UserID: "alice", TenantID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	ended, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "ended", UserID: "alice", TenantID: "t1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, ended.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{store.ChannelRunSubscriber(live.ID), store.ChannelRunSubscriber(ended.ID), store.ChannelRunSubscriber("gone"), store.ChannelSharedSubscriber} {
		if err := s.ChannelAckAs(ctx, subKey("t1", "ch", sub), cur[0]); err != nil {
			t.Fatalf("ack as %q: %v", sub, err)
		}
	}
	n, err := s.ChannelSweepRunCursors(ctx)
	if err != nil || n != 2 {
		t.Fatalf("sweep: %d removed, err %v; want 2 (the ended run's and the missing run's)", n, err)
	}
	for sub, want := range map[string]string{
		store.ChannelRunSubscriber(live.ID):  cur[0],
		store.ChannelSharedSubscriber:        cur[0],
		store.ChannelRunSubscriber(ended.ID): "",
		store.ChannelRunSubscriber("gone"):   "",
	} {
		got, err := s.ChannelCommittedCursorAs(ctx, subKey("t1", "ch", sub))
		if err != nil || got != want {
			t.Errorf("after the sweep, %q's cursor = %q (err %v), want %q", sub, got, err, want)
		}
	}
}
