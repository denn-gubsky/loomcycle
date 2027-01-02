package builtin

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// channelAgent is the context of an agent's run with its channel grants.
func channelAgent(agent, user string, publish, subscribe []string, chans map[string]tools.ChannelDef) context.Context {
	return tools.UpdateRunPolicy(memCaller(agent, user, ""), func(rp *tools.RunPolicy) {
		rp.Channel = tools.ChannelPolicyValue{Publish: publish, Subscribe: subscribe, Channels: chans}
	})
}

// A researcher that may only publish and an analyst that may only subscribe
// share a user-scoped queue, which is how one hands work to the other. An
// agent-scoped queue is each agent's own: what the researcher writes there the
// analyst never sees.
func TestChannelIntegration_ScopeDecidesWhoSharesAQueue(t *testing.T) {
	for _, tc := range []struct {
		scope     string
		forReader int // of the 3 published
	}{{"agent", 0}, {"user", 3}} {
		t.Run(tc.scope, func(t *testing.T) {
			tool, _, cleanup := channelFixture(t)
			defer cleanup()
			chans := map[string]tools.ChannelDef{"findings": {Name: "findings", Scope: tc.scope, MaxMessages: 1000, Semantic: "queue"}}
			findings := []string{"findings"}
			researcher := channelAgent("researcher", "alice", findings, nil, chans)
			analyst := channelAgent("analyst", "alice", nil, findings, chans)
			publishN(t, tool, researcher, 3)

			for _, read := range []struct {
				name, call string
				ctx        context.Context
				want       int
			}{
				{"the analyst", drainFindings, analyst, tc.forReader},
				{"the analyst again, after the first read acknowledged", drainFindings, analyst, 0},
				{"the analyst from the start", `{"op":"subscribe","channel":"findings","from_cursor":"cur_0","max_messages":10}`, analyst, tc.forReader},
				{"another user's analyst", drainFindings, channelAgent("analyst", "bob", nil, findings, chans), 0},
			} {
				if got := len(messagesIn(mustDef(t, tool, read.ctx, read.call))); got != read.want {
					t.Errorf("%s read %d messages, want %d", read.name, got, read.want)
				}
			}
			wantRefused(t, execDef(t, tool, researcher, drainFindings), "the researcher subscribing", "no subscribe allowlist")
			wantRefused(t, execDef(t, tool, analyst, `{"op":"publish","channel":"findings","value":{}}`), "the analyst publishing", "no publish allowlist")
		})
	}
}

// A subscriber in a long poll is woken by a publish from another goroutine: it
// has the message long before its wait is over.
func TestChannelIntegration_LongPollWakesOnPublish(t *testing.T) {
	tool, _, cleanup := channelFixture(t)
	defer cleanup()
	chans := map[string]tools.ChannelDef{"live": {Name: "live", Scope: "user", MaxMessages: 100}}
	subscriber := channelAgent("sub", "alice", nil, []string{"live"}, chans)
	publisher := channelAgent("pub", "alice", []string{"live"}, nil, chans)

	read := make(chan tools.Result, 1)
	go func() {
		res, err := tool.Execute(subscriber, json.RawMessage(`{"op":"subscribe","channel":"live","max_messages":10,"wait_ms":30000}`))
		if err != nil {
			t.Errorf("subscribe: %v", err)
		}
		read <- res
	}()
	time.Sleep(50 * time.Millisecond) // let it start waiting
	mustDef(t, tool, publisher, `{"op":"publish","channel":"live","value":{"hot":true}}`)

	select {
	case res := <-read:
		if got := messagesIn(decodeResult(t, res.Text)); len(got) != 1 {
			t.Errorf("woken with %d messages, want the one published: %s", len(got), res.Text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the publish did not wake the subscriber")
	}
}
