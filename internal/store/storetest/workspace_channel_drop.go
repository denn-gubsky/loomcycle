package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC HL P2, PR 1: the drop of a workspace's channels by prefix at its
// release (B15).

type dropChan struct {
	tenant, channel string
}

// seedDropChannel publishes two messages on a tenant-scope channel and acks
// the first under the shared subscriber and two named ones.
func seedDropChannel(t *testing.T, s store.Store, c dropChan) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, _, err := s.ChannelPublish(ctx, store.ChannelMessage{TenantID: c.tenant, Channel: c.channel,
			Scope: store.MemoryScopeTenant, Payload: json.RawMessage(fmt.Sprintf(`{"i":%d}`, i))}, 0); err != nil {
			t.Fatalf("publish %v: %v", c, err)
		}
	}
	msgs, cursor, err := s.ChannelSubscribe(ctx, c.tenant, c.channel, store.MemoryScopeTenant, "", "", 1)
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
	return store.ChannelCursorKey{TenantID: c.tenant, Channel: c.channel, Scope: store.MemoryScopeTenant, Subscriber: sub}
}

// dropChannelState reports how many messages the channel holds and how many
// of its subscribers hold a cursor.
func dropChannelState(t *testing.T, s store.Store, c dropChan) (msgs, cursors int) {
	t.Helper()
	ctx := context.Background()
	got, err := s.ChannelPeek(ctx, c.tenant, c.channel, store.MemoryScopeTenant, "", "", 10)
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
// _ws/ws_1/ removes that workspace's messages and every subscriber's cursors,
// and leaves another workspace's, a workspace whose id merely starts with
// ws_1, one whose id "_" would match as a LIKE wildcard, an unrelated
// channel and another tenant's same-named channel alone.
func testWorkspaceChannelDropPrefixTakesOnlyItsWorkspace(t *testing.T, s store.Store) {
	ctx := context.Background()
	prefix := wsspec.WorkspaceChannelPrefix("ws_1")
	dropped := []dropChan{{"acme", prefix + "done"}, {"acme", prefix + "progress"}, {"acme", prefix + "_runtime"}}
	kept := []dropChan{
		{"acme", "_ws/ws_2/done"},
		{"acme", "_ws/ws_1x/done"},
		{"acme", "_ws/wsX1/done"}, // "_ws/ws_1/" as a LIKE pattern matches it
		{"acme", "_ws/ws_1"},      // the prefix without its slash
		{"acme", "done"},
		{"acme", "_team/t/done"},
		{"other", prefix + "done"},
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
	c := dropChan{"acme", "_ws/ws_1/done"}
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
