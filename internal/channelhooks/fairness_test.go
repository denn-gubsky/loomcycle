package channelhooks

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// shareFixture runs a worker whose hooks never answer for a message that says
// so, until release is sent to.
type shareFixture struct {
	*fixture
	release chan struct{} // one receive lets one hanging hook answer
	url     string

	mu    sync.Mutex
	calls map[string]int // what the message names -> hook calls begun
}

// hookedPayload is a message of these tests: who it is counted under, and
// whether its hook hangs.
type hookedPayload struct {
	Who  string `json:"who"`
	Hang bool   `json:"hang"`
}

func newShareFixture(t *testing.T) *shareFixture {
	t.Helper()
	f := &shareFixture{fixture: newFixture(t), release: make(chan struct{}), calls: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var call hooks.ChannelHookCall
		var p hookedPayload
		_ = json.NewDecoder(r.Body).Decode(&call)
		_ = json.Unmarshal(call.Body, &p)
		f.mu.Lock()
		f.calls[p.Who]++
		f.mu.Unlock()
		if p.Hang {
			select {
			case <-f.release:
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	f.w.cfg.Poll = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.w.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return f
}

// queue publishes n messages of tenant on ch, whose one hook may take a minute.
func (f *shareFixture) queue(tenant, ch string, n int, hang bool) {
	f.t.Helper()
	f.setDef("", ch, Def{Hooks: chain(hooks.Entry{Inline: &hooks.Inline{
		Name: "screen", URL: f.url, FailMode: hooks.FailClosed, TimeoutMs: 60_000}})})
	body, _ := json.Marshal(hookedPayload{Who: tenant, Hang: hang})
	for range n {
		f.publish(ch, tenant, store.MemoryScopeTenant, string(body), nil)
	}
}

func (f *shareFixture) called(who string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[who]
}

func (f *shareFixture) waitFor(what string, ok func() bool) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.t.Fatalf("%s: did not happen; hook calls begun: %v", what, maps.Clone(f.calls))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// One channel's backlog behind a hook that hangs used to take every slot: four
// messages being decided, and the rest holding a slot while they waited for
// the channel.
func TestWorker_AFullChannelHoldsNoSlotWhileItWaits(t *testing.T) {
	f := newShareFixture(t)
	f.queue("slow", "slow-inbox", 200, true)
	f.waitFor("the channel's four calls", func() bool { return f.called("slow") == 4 })
	time.Sleep(50 * time.Millisecond) // the worker claims what else it will

	f.queue("quick", "quick-inbox", 1, false)
	f.waitFor("the other tenant's message", func() bool { return f.called("quick") == 1 })
	// Nor does it hold back another channel of the same tenant.
	f.queue("slow", "slow-other", 1, true)
	f.waitFor("the tenant's other channel", func() bool { return f.called("slow") == 5 })
}

// A tenant with enough busy channels to fill the worker leaves half of it.
func TestWorker_AHangingTenantDoesNotHoldBackAnother(t *testing.T) {
	f := newShareFixture(t)
	for i := range 12 {
		f.queue("slow", fmt.Sprintf("slow-%d", i), 6, true)
	}
	// A tenant alone on the worker decides 16 at once, as before the bound.
	f.waitFor("the lone tenant's 16 calls", func() bool { return f.called("slow") == 16 })

	f.queue("quick", "quick-inbox", 1, false)
	f.waitFor("the other tenant's message", func() bool { return f.called("quick") == 1 })
	if n := f.called("slow"); n != 16 {
		t.Errorf("the hanging tenant has %d calls, want its share of 16", n)
	}
}

// Two tenants share a channel the operator declared, and its four calls are
// all one tenant's: the next one goes to the other, whose message is newest.
func TestWorker_AFreedSlotGoesToTheTenantHoldingNone(t *testing.T) {
	f := newShareFixture(t)
	f.queue("slow", "shared", 30, true)
	f.waitFor("the channel's four calls", func() bool { return f.called("slow") == 4 })
	f.queue("quick", "shared", 1, false)
	f.release <- struct{}{}
	f.waitFor("the other tenant's message", func() bool { return f.called("quick") == 1 })
}
