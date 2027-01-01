package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC HL P2, PR 1: the drop of a workspace's channels by prefix at its
// release (B15).

// dropChan is one channel of one scope; a zero scope is the tenant scope,
// where a workspace's channels are stored.
type dropChan struct {
	tenant, channel string
	scope           store.MemoryScope
	scopeID         string
}

func (c dropChan) memScope() store.MemoryScope {
	if c.scope == "" {
		return store.MemoryScopeTenant
	}
	return c.scope
}

// seedDropChannel publishes two messages on the channel and acks the first
// under the shared subscriber and two named ones.
func seedDropChannel(t *testing.T, s store.Store, c dropChan) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{TenantID: c.tenant, Channel: c.channel,
			Scope: c.memScope(), ScopeID: c.scopeID, Payload: json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))}, 0); err != nil {
			t.Fatalf("publish %v: %v", c, err)
		}
	}
	msgs, cursor, err := s.ChannelSubscribe(ctx, c.tenant, c.channel, c.memScope(), c.scopeID, "", 1)
	if err != nil || len(msgs) != 1 || cursor == "" {
		t.Fatalf("subscribe %v: %d, %q, %v", c, len(msgs), cursor, err)
	}
	for _, sub := range dropSubscribers {
		if err := s.ChannelAckAs(ctx, dropKey(c, sub), cursor); err != nil {
			t.Fatalf("ack %v as %q: %v", c, sub, err)
		}
	}
}

// dropSubscribers are the shared subscriber and two named ones: the
// workspace's own read cursor and a listening run's.
var dropSubscribers = []string{"", "ws:ws_1", store.ChannelRunSubscriber("run-1")}

func dropKey(c dropChan, sub string) store.ChannelCursorKey {
	return store.ChannelCursorKey{TenantID: c.tenant, Channel: c.channel, Scope: c.memScope(), ScopeID: c.scopeID, Subscriber: sub}
}

// dropChannelState reports how many messages the channel holds and how many
// of its subscribers hold a cursor.
func dropChannelState(t *testing.T, s store.Store, c dropChan) (msgs, cursors int) {
	t.Helper()
	ctx := context.Background()
	got, err := s.ChannelPeek(ctx, c.tenant, c.channel, c.memScope(), c.scopeID, "", 10)
	if err != nil {
		t.Fatalf("peek %v: %v", c, err)
	}
	for _, sub := range dropSubscribers {
		cur, err := s.ChannelCommittedCursorAs(ctx, dropKey(c, sub))
		if err != nil {
			t.Fatalf("cursor %v as %q: %v", c, sub, err)
		}
		if cur != "" {
			cursors++
		}
	}
	return len(got), cursors
}

// testWorkspaceChannelDropPrefixTakesOnlyItsWorkspace: a drop under
// _ws/ws_1/ removes that workspace's messages and every subscriber's cursors
// in every scope of the tenant, and leaves another workspace's, a workspace
// whose id merely starts with ws_1, one whose id "_" would match as a LIKE
// wildcard, an unrelated channel and another tenant's same-named channel
// alone.
func testWorkspaceChannelDropPrefixTakesOnlyItsWorkspace(t *testing.T, s store.Store) {
	ctx := context.Background()
	prefix := wsspec.WorkspaceChannelPrefix("ws_1")
	dropped := []dropChan{
		{tenant: "acme", channel: prefix + "done"},
		{tenant: "acme", channel: prefix + "progress"},
		{tenant: "acme", channel: prefix + "_runtime"},
		// Stored in another scope of the same tenant: the drop takes every
		// scope.
		{tenant: "acme", channel: prefix + "done", scope: store.MemoryScopeUser, scopeID: "alice"},
		{tenant: "acme", channel: prefix + "done", scope: store.MemoryScopeAgent, scopeID: "ag_1"},
	}
	kept := []dropChan{
		{tenant: "acme", channel: "_ws/ws_2/done"},
		{tenant: "acme", channel: "_ws/ws_1x/done"},
		{tenant: "acme", channel: "_ws/wsX1/done"}, // "_ws/ws_1/" as a LIKE pattern matches it
		{tenant: "acme", channel: "_ws/ws_1"},      // the prefix without its slash
		{tenant: "acme", channel: "done"},
		{tenant: "acme", channel: "_team/t/done"},
		{tenant: "other", channel: prefix + "done"},
		{tenant: "other", channel: prefix + "done", scope: store.MemoryScopeUser, scopeID: "alice"},
		// A global message is stored under the shared tenant: not acme's.
		// (A global read of acme's falls back to this layer, so global is
		// seeded only here, where the readback is unambiguous.)
		{tenant: "", channel: prefix + "done", scope: store.MemoryScopeGlobal},
	}
	for _, c := range append(append([]dropChan{}, dropped...), kept...) {
		seedDropChannel(t, s, c)
	}
	n, err := s.ChannelDropPrefix(ctx, "acme", prefix)
	if err != nil {
		t.Fatalf("drop: %v", err)
	}
	if n != 2*len(dropped) {
		t.Errorf("drop deleted %d messages, want %d", n, 2*len(dropped))
	}
	for _, c := range dropped {
		if m, cur := dropChannelState(t, s, c); m != 0 || cur != 0 {
			t.Errorf("%v after the drop: %d messages, %d cursors; want none", c, m, cur)
		}
	}
	for _, c := range kept {
		if m, cur := dropChannelState(t, s, c); m != 2 || cur != len(dropSubscribers) {
			t.Errorf("%v after the drop: %d messages, %d cursors; want 2 and %d", c, m, cur, len(dropSubscribers))
		}
	}
	// Idempotent.
	if n, err := s.ChannelDropPrefix(ctx, "acme", prefix); err != nil || n != 0 {
		t.Errorf("a second drop = %d, %v; want 0, nil", n, err)
	}
	// A "%" in the id is a character, not "anything": nothing is named
	// _ws/ws%/..., so nothing goes.
	if n, err := s.ChannelDropPrefix(ctx, "acme", "_ws/ws%/"); err != nil || n != 0 {
		t.Errorf("a drop under _ws/ws%%/ = %d, %v; want 0, nil", n, err)
	}
	for _, c := range kept {
		if m, _ := dropChannelState(t, s, c); m != 2 {
			t.Errorf("%v after a wildcard drop: %d messages, want 2", c, m)
		}
	}
}

// testWorkspaceChannelDropPrefixRefusesABadPrefix: anything but one
// workspace's whole prefix is refused and deletes nothing.
func testWorkspaceChannelDropPrefixRefusesABadPrefix(t *testing.T, s store.Store) {
	ctx := context.Background()
	c := dropChan{tenant: "acme", channel: "_ws/ws_1/done"}
	seedDropChannel(t, s, c)
	for _, p := range []string{"", "_", "_ws", "_ws/", "_ws//", "_ws/ws_1", "_ws/ws_1/done", "_ws/ws_1/done/",
		"_ws/ws/1/", "_team/t/", "done", "%", "_ws/%"} {
		if n, err := s.ChannelDropPrefix(ctx, "acme", p); err == nil {
			t.Errorf("drop under %q = %d, nil; want refused", p, n)
		}
	}
	if m, cur := dropChannelState(t, s, c); m != 2 || cur != len(dropSubscribers) {
		t.Errorf("after the refusals: %d messages, %d cursors; want 2 and %d", m, cur, len(dropSubscribers))
	}
}

// testWorkspaceChannelDropPrefixCountsCharacters: an id outside ASCII is
// matched by its characters, as substr counts them, not by its bytes.
func testWorkspaceChannelDropPrefixCountsCharacters(t *testing.T, s store.Store) {
	ctx := context.Background()
	prefix := wsspec.WorkspaceChannelPrefix("wš")
	dropped := []dropChan{{tenant: "acme", channel: prefix + "done"}, {tenant: "acme", channel: prefix + "ü"}}
	kept := []dropChan{{tenant: "acme", channel: "_ws/wšx/done"}, {tenant: "acme", channel: "_ws/ws/done"}}
	for _, c := range append(append([]dropChan{}, dropped...), kept...) {
		seedDropChannel(t, s, c)
	}
	if n, err := s.ChannelDropPrefix(ctx, "acme", prefix); err != nil || n != 2*len(dropped) {
		t.Errorf("drop under %q = %d, %v; want %d", prefix, n, err, 2*len(dropped))
	}
	for _, c := range dropped {
		if m, cur := dropChannelState(t, s, c); m != 0 || cur != 0 {
			t.Errorf("%v after the drop: %d messages, %d cursors; want none", c, m, cur)
		}
	}
	for _, c := range kept {
		if m, cur := dropChannelState(t, s, c); m != 2 || cur != len(dropSubscribers) {
			t.Errorf("%v after the drop: %d messages, %d cursors; want 2 and %d", c, m, cur, len(dropSubscribers))
		}
	}
}

// testWorkspaceChannelDropPrefixTakesHookProgress: a message awaiting its
// channel's hooks goes with its hook progress row; a neighbour workspace's
// message keeps its own, so its lease still holds it.
func testWorkspaceChannelDropPrefixTakesHookProgress(t *testing.T, s store.Store) {
	ctx := context.Background()
	awaiting := func(ch string) {
		t.Helper()
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{TenantID: "acme", Channel: ch, Scope: store.MemoryScopeTenant,
			Payload: json.RawMessage(`"x"`), VisibleAt: store.ChannelHookHeldVisibleAt()}, 0); err != nil {
			t.Fatalf("publish awaiting hooks on %s: %v", ch, err)
		}
	}
	awaiting("_ws/ws_1/done")
	awaiting("_ws/ws_2/done")
	now := time.Now()
	work, err := s.ChannelHookClaim(ctx, "w", now, now.Add(time.Hour), 10, store.ChannelHookShare{})
	if err != nil || len(work) != 2 {
		t.Fatalf("claim = %d, %v; want 2", len(work), err)
	}
	if _, err := s.ChannelDropPrefix(ctx, "acme", wsspec.WorkspaceChannelPrefix("ws_1")); err != nil {
		t.Fatalf("drop: %v", err)
	}
	// The dropped message's progress row went with it: no orphan is left
	// for GC, and the neighbour's live row is not one.
	if n, err := s.ChannelHookGC(ctx, 100); err != nil || n != 0 {
		t.Errorf("after the drop GC found %d progress row(s) (err %v); want 0", n, err)
	}
	for _, w := range work {
		key := store.ChannelMessageKey{TenantID: w.Message.TenantID, Channel: w.Message.Channel, Scope: w.Message.Scope,
			ScopeID: w.Message.ScopeID, ID: w.Message.ID}
		ok, err := s.ChannelHookRenew(ctx, key, w.Lease, now.Add(2*time.Hour))
		if err != nil {
			t.Fatalf("renew %s: %v", key.Channel, err)
		}
		if want := key.Channel == "_ws/ws_2/done"; ok != want {
			t.Errorf("renew of %s after the drop = %v, want %v", key.Channel, ok, want)
		}
	}
}

// testWorkspaceChannelDropOneChannelTakesOnlyThatName: dropping one workspace
// channel (RFC HL P2, ruling 12) removes its messages and every subscriber's
// cursor in every scope of the tenant, and leaves the workspace's other
// channels, names it is a prefix of or that are a prefix of it, and another
// tenant's channel of the same name alone.
func testWorkspaceChannelDropOneChannelTakesOnlyThatName(t *testing.T, s store.Store) {
	ctx := context.Background()
	name := wsspec.StoredName("ws_1", "done")
	dropped := []dropChan{
		{tenant: "acme", channel: name},
		{tenant: "acme", channel: name, scope: store.MemoryScopeUser, scopeID: "alice"},
	}
	kept := []dropChan{
		{tenant: "acme", channel: wsspec.StoredName("ws_1", "done2")},
		{tenant: "acme", channel: wsspec.StoredName("ws_1", "don")},
		{tenant: "acme", channel: wsspec.StoredName("ws_1", "progress")},
		{tenant: "acme", channel: wsspec.StoredName("ws_1", wsspec.RuntimeChannel)},
		{tenant: "acme", channel: wsspec.StoredName("ws_2", "done")},
		{tenant: "acme", channel: "done"},
		{tenant: "other", channel: name},
	}
	for _, c := range append(append([]dropChan{}, dropped...), kept...) {
		seedDropChannel(t, s, c)
	}
	n, err := s.ChannelDropWorkspaceChannel(ctx, "acme", name)
	if err != nil || n != 2*len(dropped) {
		t.Fatalf("drop = %d, %v; want %d", n, err, 2*len(dropped))
	}
	for _, c := range dropped {
		if m, cur := dropChannelState(t, s, c); m != 0 || cur != 0 {
			t.Errorf("%v after the drop: %d messages, %d cursors; want none", c, m, cur)
		}
	}
	for _, c := range kept {
		if m, cur := dropChannelState(t, s, c); m != 2 || cur != len(dropSubscribers) {
			t.Errorf("%v after the drop: %d messages, %d cursors; want 2 and %d", c, m, cur, len(dropSubscribers))
		}
	}
	if n, err := s.ChannelDropWorkspaceChannel(ctx, "acme", name); err != nil || n != 0 {
		t.Errorf("a second drop = %d, %v; want 0, nil", n, err)
	}
	for _, bad := range []string{"", "done", "_ws/ws_1/", "_ws/ws_1", "_ws//done", "_ws/ws_1/_x", "_ws/ws_1/a/b",
		"_ws/ws_1/Done", "_team/t/done", "_ws/ws_1/do%", "@ws/done"} {
		if n, err := s.ChannelDropWorkspaceChannel(ctx, "acme", bad); err == nil {
			t.Errorf("drop of %q = %d, nil; want refused", bad, n)
		}
	}
	for _, c := range kept {
		if m, _ := dropChannelState(t, s, c); m != 2 {
			t.Errorf("%v after the refusals: %d messages, want 2", c, m)
		}
	}
}

// testWorkspaceChannelOrphanPrefixesNamesOnlyRowlessWorkspaces: a prefix is
// an orphan when the tenant its channels are stored under has no workspace
// row of its id, whether a message or only a cursor is left; a live
// workspace's prefix, and a channel outside _ws/, never are. Bounded by
// limit, in tenant then prefix order.
func testWorkspaceChannelOrphanPrefixesNamesOnlyRowlessWorkspaces(t *testing.T, s store.Store) {
	ctx := context.Background()
	createWorkspace(t, s, mkWorkspace("ws_live", "acme", "run-1", "work", "w1"))
	for _, c := range []dropChan{
		{tenant: "acme", channel: "_ws/ws_live/done"},
		{tenant: "acme", channel: "_ws/ws_live/_runtime"},
		{tenant: "acme", channel: "_ws/ws_gone/done"},
		{tenant: "acme", channel: "_ws/ws_gone/progress"},
		{tenant: "acme", channel: "_ws/ws_cur/done"},
		{tenant: "acme", channel: "done"},
		{tenant: "acme", channel: "_team/t/done"},
		// The row is acme's: in another tenant the id names no workspace.
		{tenant: "other", channel: "_ws/ws_live/done"},
	} {
		seedDropChannel(t, s, c)
	}
	// Only cursors left on ws_cur's channel.
	if _, err := s.ChannelPurge(ctx, "acme", "_ws/ws_cur/done", ""); err != nil {
		t.Fatal(err)
	}
	want := []store.ChannelPrefixRef{
		{TenantID: "acme", Prefix: "_ws/ws_cur/"},
		{TenantID: "acme", Prefix: "_ws/ws_gone/"},
		{TenantID: "other", Prefix: "_ws/ws_live/"},
	}
	got, err := s.ChannelOrphanWorkspacePrefixes(ctx, 10)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("orphans = %v, %v; want %v", got, err, want)
	}
	if got, err := s.ChannelOrphanWorkspacePrefixes(ctx, 2); err != nil || !reflect.DeepEqual(got, want[:2]) {
		t.Errorf("orphans, limit 2 = %v, %v; want %v", got, err, want[:2])
	}
	if got, err := s.ChannelOrphanWorkspacePrefixes(ctx, 0); err != nil || len(got) != 0 {
		t.Errorf("orphans, limit 0 = %v, %v; want none", got, err)
	}
	// Each answer is a prefix the drop takes; dropped, it is no orphan.
	for _, o := range want {
		if _, err := s.ChannelDropPrefix(ctx, o.TenantID, o.Prefix); err != nil {
			t.Fatalf("drop %v: %v", o, err)
		}
	}
	if got, err := s.ChannelOrphanWorkspacePrefixes(ctx, 10); err != nil || len(got) != 0 {
		t.Errorf("orphans after the drops = %v, %v; want none", got, err)
	}
	if m, cur := dropChannelState(t, s, dropChan{tenant: "acme", channel: "_ws/ws_live/done"}); m != 2 || cur != len(dropSubscribers) {
		t.Errorf("the live workspace's channel: %d messages, %d cursors", m, cur)
	}
}
