package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// gatedCaller is a server whose initialize waits for gate, when it has one.
type gatedCaller struct {
	*fakeCaller
	gate chan struct{}
}

func (c *gatedCaller) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if method == "initialize" && c.gate != nil {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.fakeCaller.Call(ctx, method, params)
}

// recordingPool is a pool of gatedCallers that keeps what was built and what
// was torn down.
type recordingPool struct {
	*Pool
	mu    sync.Mutex
	gates []chan struct{} // the gate of the nth build; none past the end
	built []*gatedCaller
	torn  map[Caller]int
}

func newRecordingPool(t *testing.T, gates ...chan struct{}) *recordingPool {
	r := &recordingPool{gates: gates, torn: map[Caller]int{}}
	r.Pool = NewPool(func(_, name string) (Caller, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		c := &gatedCaller{fakeCaller: newFakeCaller(name, []ToolDescriptor{{Name: "t"}})}
		if len(r.built) < len(r.gates) {
			c.gate = r.gates[len(r.built)]
		}
		r.built = append(r.built, c)
		return c, nil
	}, func(c Caller) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.torn[c]++
	}, func(ctx context.Context) string { return tools.RunIdentity(ctx).TenantID })
	t.Cleanup(r.Close)
	return r
}

// waitBuilt waits until n connections have been started.
func (r *recordingPool) waitBuilt(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		r.mu.Lock()
		got := len(r.built)
		r.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d connections started, want %d", got, n)
		}
	}
}

func (r *recordingPool) tornCount(i int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.torn[r.built[i]]
}

func user(name string) context.Context {
	return tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "acme", UserID: name})
}

func mustGet(t *testing.T, p *recordingPool, ctx context.Context) Caller {
	t.Helper()
	c, _, err := p.Get(ctx, "jobs")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type got struct {
	caller Caller
	err    error
}

func getAsync(p *recordingPool, ctx context.Context) chan got {
	ch := make(chan got, 1)
	go func() {
		c, _, err := p.Get(ctx, "jobs")
		ch <- got{c, err}
	}()
	return ch
}

// Evict leaves no caller's connection, and no other tenant's or server's goes.
func TestPool_EvictDropsEveryCallersConnection(t *testing.T) {
	p := newRecordingPool(t)
	mustGet(t, p, user("alice"))
	mustGet(t, p, user("bob"))
	mustGet(t, p, tools.WithMCPDiscovery(user("alice")))
	other := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "globex", UserID: "alice"})
	mustGet(t, p, other)
	if !p.Evict("acme", "jobs") {
		t.Error("Evict reported nothing evicted")
	}
	for i, want := range []int{1, 1, 1, 0} {
		if n := p.tornCount(i); n != want {
			t.Errorf("connection %d torn down %d times, want %d", i, n, want)
		}
	}
	mustGet(t, p, user("alice"))
	mustGet(t, p, other)
	if len(p.built) != 5 {
		t.Errorf("%d connections made, want 5: alice's again, the other tenant's kept", len(p.built))
	}
}

// A connection whose handshake ends after the eviction was made to the old
// definition: it is torn down, and its caller gets one made since.
func TestPool_EvictDropsAConnectionStillBeingOpened(t *testing.T) {
	gate := make(chan struct{})
	p := newRecordingPool(t, gate)
	first := getAsync(p, user("alice"))
	p.waitBuilt(t, 1)
	p.Evict("acme", "jobs")
	close(gate)
	g := <-first
	if g.err != nil || g.caller != Caller(p.built[1]) {
		t.Fatalf("Get = %v, %v, want the connection made after the eviction", g.caller, g.err)
	}
	if n := p.tornCount(0); n != 1 {
		t.Errorf("the evicted connection was torn down %d times, want once", n)
	}
	if c := mustGet(t, p, user("alice")); c != g.caller {
		t.Error("the next Get did not reuse the new connection")
	}
}

func TestPool_CloseDropsAConnectionStillBeingOpened(t *testing.T) {
	gate := make(chan struct{})
	p := newRecordingPool(t, gate)
	first := getAsync(p, user("alice"))
	p.waitBuilt(t, 1)
	p.Close()
	close(gate)
	if g := <-first; g.err == nil {
		t.Error("Get answered a connection of a closed pool")
	}
	if n := p.tornCount(0); n != 1 {
		t.Errorf("torn down %d times, want once", n)
	}
}

// The per-caller connections of one server are bounded: the one unused
// longest goes, never one still being opened.
func TestPool_CallerConnectionsAreBounded(t *testing.T) {
	gate := make(chan struct{})
	p := newRecordingPool(t, gate)
	slow := getAsync(p, user("slow")) // the oldest of all, not open yet
	p.waitBuilt(t, 1)
	for i := range DefaultMaxCallerConns {
		mustGet(t, p, user(fmt.Sprint("u", i)))
	}
	mustGet(t, p, user("u0")) // used again: u1 is now the oldest
	mustGet(t, p, user("one more"))
	if len(p.torn) != 1 || p.tornCount(2) != 1 {
		t.Errorf("torn down: %d, u1's %d times; want u1's only", len(p.torn), p.tornCount(2))
	}
	close(gate)
	if g := <-slow; g.err != nil || g.caller != Caller(p.built[0]) {
		t.Errorf("the slow caller got %v, %v, want its own connection", g.caller, g.err)
	}
	if live := len(p.built) - len(p.torn); live != DefaultMaxCallerConns {
		t.Errorf("%d connections kept, want %d", live, DefaultMaxCallerConns)
	}
}

func TestPool_AnIdleCallersConnectionExpires(t *testing.T) {
	p := newRecordingPool(t)
	mustGet(t, p, user("alice"))
	mustGet(t, p, tools.WithMCPDiscovery(user("alice")))
	p.Pool.mu.Lock()
	for _, e := range p.servers {
		e.used = e.used.Add(-callerConnIdle - time.Minute)
	}
	p.Pool.mu.Unlock()
	mustGet(t, p, user("bob"))
	if p.tornCount(0) != 1 || p.tornCount(1) != 0 {
		t.Errorf("torn down: alice's %d times, the discovery's %d; want alice's only", p.tornCount(0), p.tornCount(1))
	}
}

func TestPool_ADeadSessionIsReplacedForItsCallerOnly(t *testing.T) {
	p := newRecordingPool(t)
	alice, bob := mustGet(t, p, user("alice")), mustGet(t, p, user("bob"))
	alice.(*gatedCaller).healthyFlag.Store(false)
	if mustGet(t, p, user("alice")) == alice {
		t.Error("alice got her dead session back")
	}
	if mustGet(t, p, user("bob")) != bob || p.tornCount(1) != 0 {
		t.Error("bob's session was replaced for alice's")
	}
}

// A handshake given up by whoever started it says nothing about the server:
// one who waited for it and still has time makes another.
func TestPool_AWaiterOutlivesTheInitiatorsCancellation(t *testing.T) {
	p := newRecordingPool(t, make(chan struct{}))
	ctx, cancel := context.WithCancel(tools.WithMCPDiscovery(user("alice")))
	first := getAsync(p, ctx)
	p.waitBuilt(t, 1)
	second := getAsync(p, tools.WithMCPDiscovery(user("bob")))
	time.Sleep(50 * time.Millisecond) // let it wait; arriving later, it would pass without the retry
	cancel()
	if g := <-first; g.err == nil {
		t.Error("the cancelled caller got a connection")
	}
	if g := <-second; g.err != nil {
		t.Errorf("the waiter got the other's cancellation: %v (%s)", g.err, DiscoveryReason(g.err))
	}
}

// A list one caller's own connection fetched is never the tenant's, and a
// server listed once stays listed when the connection behind it goes.
func TestPool_PeekToolsShowsOnlyWhatWasListedForTheTenant(t *testing.T) {
	p := newRecordingPool(t)
	alice := mustGet(t, p, user("alice"))
	if l := p.PeekTools("acme", "jobs"); l != nil {
		t.Errorf("alice's own list is shown: %v", l)
	}
	mustGet(t, p, tools.WithMCPDiscovery(user("alice")))
	alice.(*gatedCaller).healthyFlag.Store(false)
	mustGet(t, p, user("alice"))
	if p.tornCount(1) != 1 {
		t.Fatal("setup: the dead session was to retire the discovery's")
	}
	if l := p.PeekTools("acme", "jobs"); len(l) != 1 {
		t.Errorf("the server is no longer listed: %v", l)
	}
	mustGet(t, p, tools.WithMCPDiscovery(user("alice")))
	if len(p.built) != 4 {
		t.Errorf("%d connections, want 4: the next discovery asks again", len(p.built))
	}
	p.Evict("acme", "jobs")
	if l := p.PeekTools("acme", "jobs"); l != nil {
		t.Errorf("an evicted server is still listed: %v", l)
	}
}

func TestPool_TheBoundOnCallerConnectionsIsASetting(t *testing.T) {
	p := newRecordingPool(t)
	p.SetMaxCallerConns(2)
	for _, name := range []string{"a", "b", "c"} {
		mustGet(t, p, user(name))
	}
	if live := len(p.built) - len(p.torn); live != 2 || p.tornCount(0) != 1 {
		t.Errorf("%d kept, the oldest torn down %d times; want 2 and 1", live, p.tornCount(0))
	}
}
