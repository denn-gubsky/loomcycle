package builtin

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// Channel.broadcast — the symmetric fan-OUT to await's fan-in: publish one
// payload to N channels in a single call. These fail on a tree without the
// op (unknown op).

// broadcastFixture: c1/c2/c3 are publish+subscribe globals; "readonly" is
// subscribe-only (publish denied) for the atomic-ACL test; "_system/sig" is
// on the publish allowlist, but its prefix is reserved.
func broadcastFixture(t *testing.T) (*Channel, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	tool := &Channel{
		Store:         s,
		Bus:           channels.NewBus(),
		MaxValueBytes: 65536,
		LongPollCapMS: 30000,
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "orchestrator")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "alice", AgentID: "a_test"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Channel = tools.ChannelPolicyValue{
			Publish:   []string{"c1", "c2", "c3", "_system/sig"},
			Subscribe: []string{"c1", "c2", "c3", "readonly"},
			Channels: map[string]tools.ChannelDef{
				"c1":          {Name: "c1", Scope: "global", Semantic: "queue"},
				"c2":          {Name: "c2", Scope: "global", Semantic: "queue"},
				"c3":          {Name: "c3", Scope: "global", Semantic: "queue"},
				"readonly":    {Name: "readonly", Scope: "global", Semantic: "queue"},
				"_system/sig": {Name: "_system/sig", Scope: "global", Semantic: "broadcast"},
			},
		}
	})
	return tool, ctx, func() { _ = s.Close() }
}

func peekCount(t *testing.T, tool *Channel, ctx context.Context, channel string) int {
	t.Helper()
	return len(messagesIn(mustDef(t, tool, ctx, `{"op":"peek","channel":"`+channel+`","from_cursor":"cur_0","max_messages":10}`)))
}

func TestChannelBroadcast_ReachesEachChannelOnce(t *testing.T) {
	for _, tc := range []struct {
		rule, channels string
		published      int
		got            map[string]int
	}{
		{"every channel named", `["c1","c2","c3"]`, 3, map[string]int{"c1": 1, "c2": 1, "c3": 1}},
		{"a channel named twice counts once", `["c1","c1","c2"]`, 2, map[string]int{"c1": 1, "c2": 1, "c3": 0}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			tool, ctx, cleanup := broadcastFixture(t)
			defer cleanup()
			out := mustDef(t, tool, ctx, `{"op":"broadcast","channels":`+tc.channels+`,"value":{"go":1}}`)
			if out["published"] != float64(tc.published) || out["failed"] != float64(0) {
				t.Errorf("published %v, failed %v; want %d, 0", out["published"], out["failed"], tc.published)
			}
			for ch, want := range tc.got {
				if n := peekCount(t, tool, ctx, ch); n != want {
					t.Errorf("%s has %d messages, want %d", ch, n, want)
				}
			}
		})
	}
}

// The headline symmetric-to-await rule: everything is checked before the first
// write, so a refusal for one channel publishes to none.
func TestChannelBroadcast_RefusedAsAWhole(t *testing.T) {
	tool, ctx, cleanup := broadcastFixture(t)
	defer cleanup()
	wantCallsRefused(t, tool, ctx, []refusedCall{
		{"a channel the agent may only read", `{"op":"broadcast","channels":["c1","readonly"],"value":{"x":1}}`, `publish not allowed on channel "readonly"`},
		{"a _system/ channel", `{"op":"broadcast","channels":["c1","_system/sig"],"value":{"x":1}}`, "reserved prefix"},
		{"no value", `{"op":"broadcast","channels":["c1","c2"]}`, "missing required field: value"},
		{"no channels", `{"op":"broadcast","channels":[],"value":{"x":1}}`, "missing required field: channels"},
	})
	if n := peekCount(t, tool, ctx, "c1"); n != 0 {
		t.Errorf("the refused broadcasts left %d messages in c1", n)
	}
}

func TestChannelBroadcast_Deferred(t *testing.T) {
	tool, ctx, cleanup := broadcastFixture(t)
	defer cleanup()
	out := mustDef(t, tool, ctx, `{"op":"broadcast","channels":["c1","c2"],"value":{"x":1},"deliver_at":"2099-01-01T00:00:00Z"}`)
	results, _ := out["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("results = %v, want 2", out["results"])
	}
	for _, r := range results {
		if _, ok := atPath(r, "visible_at").(string); !ok {
			t.Errorf("deferred result missing visible_at: %v", r)
		}
	}
	// peek respects visibility.
	if n := peekCount(t, tool, ctx, "c1"); n != 0 {
		t.Errorf("c1 has %d visible messages, want 0 (deferred to 2099)", n)
	}
}
