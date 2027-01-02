package loop_test

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/codejs"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// channelFixture is a Channel tool over in-memory SQLite and a live bus, and a
// ctx that may subscribe to channel "inbox", which nothing ever publishes to.
func channelFixture(t *testing.T) (*builtin.Channel, context.Context) {
	t.Helper()
	teststore.OnFakeClock(t) // every caller is in a bubble
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	tool := &builtin.Channel{Store: s, Bus: channels.NewBus(), MaxValueBytes: 65536, LongPollCapMS: 30000}
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{UserID: "alice", AgentID: "a_orch"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Channel = tools.ChannelPolicyValue{
			Subscribe: []string{"inbox"},
			Channels:  map[string]tools.ChannelDef{"inbox": {Name: "inbox", Scope: "global", Semantic: "queue"}},
		}
	})
	return tool, ctx
}

// Waits do not spend a code agent's budget, so the budget alone cannot end a
// run that does nothing but wait. The wall limit — its whole lifetime, waits
// included — does, and it ends the run by cancelling it: whatever it is
// waiting on is stopped too, not just its next turn.
func TestCodeJSOrchestrator_TheWallLimitEndsAWaitingRun(t *testing.T) {
	const limit = 2 * time.Second
	// Each await lasts 30s, so a run that ends on the limit was cut inside one.
	const awaitLoop = `function run() { while (true) { Channel.await({channels: ["inbox"], wait_ms: 30000}); } }`
	for _, tc := range []struct {
		name  string
		js    string
		tweak func(*loop.RunOptions)
		lives time.Duration
	}{
		{"a loop of channel awaits", awaitLoop, nil, limit},
		{"children that never end", `function run() {
  Agent.spawn({op: "parallel_spawn", spawns: [{name: "kid", prompt: "a"}, {name: "kid", prompt: "b"}]});
  return { final_text: "never" };
}`, nil, limit},
		// The per-run and per-agent knobs set the BUDGET; none of them reaches
		// the operator's wall limit, so an agent author cannot lift it.
		{"a huge run_timeout_seconds does not lift it", awaitLoop, func(o *loop.RunOptions) { o.RunTimeoutSeconds = 1_000_000 }, limit},
		{"a resumed run continues its lifetime", awaitLoop, func(o *loop.RunOptions) {
			o.RunClockCarry = providers.RunClockState{Wall: limit - 300*time.Millisecond}
		}, 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ch, ctx := channelFixture(t)
				forever := &builtin.AgentTool{Run: func(ctx context.Context, _, _, _ string) (string, error) {
					<-ctx.Done() // a child the run does not cancel deadlocks the bubble
					return "", ctx.Err()
				}}
				_, lived, err := runCode(t, ctx, tc.js, func(c *codejs.Config, o *loop.RunOptions) {
					c.RunTimeout, c.MaxWall = time.Second, limit
					if tc.tweak != nil {
						tc.tweak(o)
					}
				}, ch, forever)
				if err == nil || !strings.HasPrefix(err.Error(), "code_agent_wall_limit") {
					t.Fatalf("a run that only waits must end with code_agent_wall_limit; got %v", err)
				}
				if lived != tc.lives {
					t.Errorf("the run lived %s, want %s", lived, tc.lives)
				}
			})
		})
	}
}
