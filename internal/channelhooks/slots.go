package channelhooks

import (
	"maps"
	"slices"
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// slots counts the messages a worker is deciding: in all, of each tenant and
// of each channel. Each count has a bound, and nothing holds a slot while it
// waits for another: a claim passes over what is at its bound, and a job back
// from a person's answer takes its whole slot or none.
//
// The tenant bound is half of the worker. A hook that hangs holds its message
// for the hook's whole timeout, so without a bound one tenant's backlog would
// hold the whole worker, and every other tenant's messages would wait behind
// it. It holds even when nobody else is waiting: a slot lent to a hanging hook
// cannot be taken back when another tenant's message arrives.
type slots struct {
	total, perTenant, perChannel int

	mu       sync.Mutex
	n        int
	tenants  map[string]int
	channels map[store.ChannelHookChannel]int
	waiting  []*slot // jobs back from a person's answer, in order
	claiming bool
}

// slot is one message's place among them.
type slot struct {
	s       *slots
	tenant  string
	channel store.ChannelHookChannel
	held    bool
	ended   bool
	ready   chan struct{} // closed once the slot is held again, or ended
}

func newSlots(total, perChannel int) *slots {
	return &slots{total: total, perTenant: max(1, total/2), perChannel: perChannel,
		tenants: map[string]int{}, channels: map[store.ChannelHookChannel]int{}}
}

func (s *slots) inUse() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

// startClaim returns how many messages a claim may take, and the share they
// must fit in. Until endClaim, no waiting job takes a slot, so what the claim
// was promised stays free.
func (s *slots) startClaim() (free int, share store.ChannelHookShare) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claiming = true
	return s.total - s.n, store.ChannelHookShare{PerTenant: s.perTenant, PerChannel: s.perChannel,
		Tenants: maps.Clone(s.tenants), Channels: maps.Clone(s.channels)}
}

func (s *slots) endClaim() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claiming = false
	s.grant()
}

// begin takes a slot for a message just claimed.
func (s *slots) begin(m store.ChannelMessage) *slot {
	sl := &slot{s: s, tenant: m.TenantID, channel: store.ChannelHookChannel{HookTenant: m.HookTenant, Channel: m.Channel}}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold(sl)
	return sl
}

// giveUp frees the slot while a person is asked; takeBack waits for it again.
func (sl *slot) giveUp() {
	sl.s.mu.Lock()
	defer sl.s.mu.Unlock()
	sl.s.free(sl)
}

func (sl *slot) takeBack() {
	s := sl.s
	s.mu.Lock()
	if sl.held || sl.ended {
		s.mu.Unlock()
		return
	}
	ready := make(chan struct{})
	sl.ready = ready
	s.waiting = append(s.waiting, sl)
	s.grant()
	s.mu.Unlock()
	<-ready
}

// end frees the slot for good. A hook body abandoned at its timeout may still
// come back from its ask after this; it is then given nothing.
func (sl *slot) end() {
	s := sl.s
	s.mu.Lock()
	defer s.mu.Unlock()
	sl.ended = true
	if i := slices.Index(s.waiting, sl); i >= 0 {
		s.waiting = slices.Delete(s.waiting, i, i+1)
		close(sl.ready)
	}
	s.free(sl)
}

// hold, free and grant run under mu.

func (s *slots) hold(sl *slot) {
	sl.held = true
	s.n++
	s.tenants[sl.tenant]++
	s.channels[sl.channel]++
}

func (s *slots) free(sl *slot) {
	if !sl.held {
		return
	}
	sl.held = false
	s.n--
	if s.tenants[sl.tenant]--; s.tenants[sl.tenant] == 0 {
		delete(s.tenants, sl.tenant)
	}
	if s.channels[sl.channel]--; s.channels[sl.channel] == 0 {
		delete(s.channels, sl.channel)
	}
	s.grant()
}

// grant gives free slots to the waiting jobs that fit, ahead of any claim.
func (s *slots) grant() {
	if s.claiming {
		return
	}
	s.waiting = slices.DeleteFunc(s.waiting, func(sl *slot) bool {
		if s.n >= s.total || s.tenants[sl.tenant] >= s.perTenant || s.channels[sl.channel] >= s.perChannel {
			return false
		}
		s.hold(sl)
		close(sl.ready)
		return true
	})
}
