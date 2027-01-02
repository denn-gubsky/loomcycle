package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RunTeamWalkLimit is the contract of store.TeamWalkLimitStore.
func RunTeamWalkLimit(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		fn   func(*testing.T, *twlStore)
	}{
		{"CountsPerTenantTeamAndMessage", testTeamWalkLimitCounts},
		{"ConcurrentHitsAllCount", testTeamWalkLimitConcurrent},
		{"AnAckClearsWhatItPasses", testTeamWalkLimitAck},
		{"GoesWithItsTeam", testTeamWalkLimitTeamDelete},
		{"GoesWithItsChannel", testTeamWalkLimitChannelDelete},
		{"GoesWithItsMessage", testTeamWalkLimitMessageGone},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			c.fn(t, &twlStore{Store: s, t: t, ctx: context.Background()})
		})
	}
}

// twlStore is a store with the steps the cases share. Every count is read by
// recording one more hit, as the runtime does.
type twlStore struct {
	store.Store
	t   *testing.T
	ctx context.Context
}

// publish puts a message on a channel; i orders it, and it expires at once
// when ttl is negative.
func (s *twlStore) publish(tenant, channel string, scope store.MemoryScope, i int, ttl time.Duration) store.ChannelMessage {
	s.t.Helper()
	at := time.Now().Add(-time.Hour).Add(time.Duration(i) * time.Second)
	m := store.ChannelMessage{Channel: channel, TenantID: tenant, Scope: scope, Payload: json.RawMessage(`{}`), PublishedAt: at, VisibleAt: at}
	if ttl != 0 {
		m.ExpiresAt = time.Now().Add(ttl)
	}
	id, _, err := s.ChannelPublish(s.ctx, m, 0)
	if err != nil {
		s.t.Fatal(err)
	}
	m.ID = id
	// As a reader sees it: a backend may keep the time less precisely.
	if ttl >= 0 {
		got, err := s.ChannelPeek(s.ctx, tenant, channel, scope, "", "", 100)
		if err != nil {
			s.t.Fatal(err)
		}
		n := slices.IndexFunc(got, func(g store.ChannelMessage) bool { return g.ID == id })
		if n < 0 {
			s.t.Fatalf("%s is not on %s", id, channel)
		}
		m = got[n]
	}
	return m
}

func (s *twlStore) hit(tenant, team string, msgs ...store.ChannelMessage) []int {
	s.t.Helper()
	got, err := s.TeamWalkLimitRecord(s.ctx, store.TeamWalkLimitHit{TenantID: tenant, Team: team, Channel: msgs[0].Channel,
		Scope: msgs[0].Scope, Messages: msgs, At: time.Now()})
	if err != nil {
		s.t.Fatal(err)
	}
	return got
}

func (s *twlStore) want(what string, got []int, want ...int) {
	s.t.Helper()
	if !slices.Equal(got, want) {
		s.t.Errorf("%s: counts = %v, want %v", what, got, want)
	}
}

func testTeamWalkLimitCounts(t *testing.T, s *twlStore) {
	a := s.publish("acme", "in", store.MemoryScopeTenant, 1, 0)
	b := s.publish("acme", "in", store.MemoryScopeTenant, 2, 0)
	s.want("first", s.hit("acme", "wave", a), 1)
	s.want("a batch counts each message", s.hit("acme", "wave", a, b), 2, 1)
	s.want("another team", s.hit("acme", "other", a), 1)
	s.want("another tenant", s.hit("globex", "wave", a), 1)
	s.want("the first team again", s.hit("acme", "wave", a, b), 3, 2)
}

func testTeamWalkLimitConcurrent(t *testing.T, s *twlStore) {
	a := s.publish("acme", "in", store.MemoryScopeTenant, 1, 0)
	b := s.publish("acme", "in", store.MemoryScopeTenant, 2, 0)
	const n = 8
	seen := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			got, err := s.TeamWalkLimitRecord(s.ctx, store.TeamWalkLimitHit{TenantID: "acme", Team: "wave", Channel: "in",
				Scope: store.MemoryScopeTenant, Messages: []store.ChannelMessage{a, b}, At: time.Now()})
			if err != nil {
				t.Error(err)
				return
			}
			seen[i] = got[0]
		})
	}
	wg.Wait()
	slices.Sort(seen)
	if fmt.Sprint(seen) != "[1 2 3 4 5 6 7 8]" {
		t.Errorf("counts returned = %v, want each of 1 to 8 once", seen)
	}
}

func testTeamWalkLimitAck(t *testing.T, s *twlStore) {
	a := s.publish("acme", "in", store.MemoryScopeTenant, 1, 0)
	b := s.publish("acme", "in", store.MemoryScopeTenant, 2, 0)
	s.hit("acme", "wave", a, b)
	s.hit("acme", "other", a, b)
	s.hit("globex", "wave", a, b)
	cursor := store.EncodeChannelCursor(a.VisibleAt, a.ID)

	// A named subscriber's ack is of its own reading, not the teams'.
	must0(t, s.ChannelAckAs(s.ctx, store.ChannelCursorKey{TenantID: "acme", Channel: "in", Scope: store.MemoryScopeTenant, Subscriber: "run:r1"}, cursor))
	s.want("a named subscriber's ack", s.hit("acme", "wave", a, b), 2, 2)

	must0(t, s.ChannelAck(s.ctx, "acme", "in", store.MemoryScopeTenant, "", cursor))
	s.want("the acked message starts over, the next one stays", s.hit("acme", "wave", a, b), 1, 3)
	s.want("for every team that reads it", s.hit("acme", "other", a, b), 1, 2)
	s.want("not for another tenant", s.hit("globex", "wave", a, b), 2, 2)
}

func testTeamWalkLimitTeamDelete(t *testing.T, s *twlStore) {
	a := s.publish("acme", "in", store.MemoryScopeTenant, 1, 0)
	for _, tenant := range []string{"acme", "globex"} {
		if _, err := s.TeamDefCreate(s.ctx, store.TeamDefRow{DefID: "tdf_" + tenant, TenantID: tenant, Name: "wave", Definition: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	s.hit("acme", "wave", a)
	s.hit("acme", "other", a)
	s.hit("globex", "wave", a)
	if ok, err := s.TeamDefDelete(s.ctx, "acme", "wave"); !ok || err != nil {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	s.want("the deleted team", s.hit("acme", "wave", a), 1)
	s.want("another team", s.hit("acme", "other", a), 2)
	s.want("another tenant's of the same name", s.hit("globex", "wave", a), 2)
}

func testTeamWalkLimitChannelDelete(t *testing.T, s *twlStore) {
	for _, tenant := range []string{"acme", "globex"} {
		must0(t, s.ChannelsCreate(s.ctx, store.ChannelRow{TenantID: tenant, Name: "in", Scope: "tenant", Semantic: "queue"}))
	}
	a := s.publish("acme", "in", store.MemoryScopeTenant, 1, 0)
	s.hit("acme", "wave", a)
	s.hit("globex", "wave", a)
	must0(t, s.ChannelsDelete(s.ctx, "acme", "in"))
	s.want("the deleted channel", s.hit("acme", "wave", a), 1)
	s.want("another tenant's of the same name", s.hit("globex", "wave", a), 2)
	if _, err := s.ChannelPurge(s.ctx, "globex", "in", ""); err != nil {
		t.Fatal(err)
	}
	s.want("a purged channel", s.hit("globex", "wave", a), 1)
}

func testTeamWalkLimitMessageGone(t *testing.T, s *twlStore) {
	kept := s.publish("acme", "in", store.MemoryScopeTenant, 1, 0)
	// A tenant's team reads the operator's layer of a global channel too.
	operators := s.publish("", "news", store.MemoryScopeGlobal, 1, 0)
	expired := s.publish("acme", "in", store.MemoryScopeTenant, 2, -time.Minute)
	s.hit("acme", "wave", kept, expired)
	s.hit("acme", "reader", operators)
	if n, err := s.ChannelSweepExpired(s.ctx); n != 1 || err != nil {
		t.Fatalf("sweep = %d, %v; want the one expired message", n, err)
	}
	s.want("the expired message's count is gone", s.hit("acme", "wave", kept, expired), 2, 1)
	s.want("an operator message's stays", s.hit("acme", "reader", operators), 2)
}
