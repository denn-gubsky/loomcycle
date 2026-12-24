package http

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// engineQueue bounds the engine requests one audio route has in flight,
// server-wide. A self-hosted speech engine serves a few requests at a time
// and answers the rest slowly or not at all, so the runtime holds the excess
// back itself. A request over the bound WAITS for a slot rather than being
// refused (decision P-D5 under G30): a read-aloud that starts a few seconds
// late is better than one a client has to retry. A slot is taken per engine
// request, not per HTTP request, so a long text or recording cut into pieces
// takes turns with shorter ones instead of holding the engine throughout.
//
// Requests to a tenant's own provider wait in a queue of that tenant's instead
// (ownQueues): its endpoint may hang, and must not hold up everyone else.
type engineQueue struct {
	slots   chan struct{}
	waiting atomic.Int64
}

func newEngineQueue(n int) *engineQueue {
	if n <= 0 {
		n = 1
	}
	return &engineQueue{slots: make(chan struct{}, n)}
}

// take waits for a slot until ctx ends. The returned release gives the slot
// back and is safe to call more than once; a caller that hangs up leaves the
// queue with ctx's error and holds nothing.
func (q *engineQueue) take(ctx context.Context) (func(), error) {
	select {
	case q.slots <- struct{}{}:
		return q.releaser(), nil
	default:
	}
	q.waiting.Add(1)
	defer q.waiting.Add(-1)
	select {
	case q.slots <- struct{}{}:
		return q.releaser(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (q *engineQueue) releaser() func() {
	var once sync.Once
	return func() { once.Do(func() { <-q.slots }) }
}

// inflight and queued are the queue's state for the metrics endpoint.
func (q *engineQueue) inflight() int { return len(q.slots) }
func (q *engineQueue) queued() int64 { return q.waiting.Load() }

// audioQueues are the two routes' queues, both sized from the one setting
// the first time either is needed: a change of LOOMCYCLE_AUDIO_MAX_INFLIGHT
// takes a restart. They stay two queues so a long transcription cannot hold
// up a read-aloud.
type audioQueues struct {
	once          sync.Once
	speech, trans *engineQueue

	ownSpeech, ownTrans ownQueues
}

// ownQueues are the queues of tenants calling their own providers, each there
// only while a request holds or waits for a slot.
type ownQueues struct {
	mu   sync.Mutex
	size int
	of   map[string]*ownQueue
}

type ownQueue struct {
	*engineQueue
	users int
}

func (o *ownQueues) take(ctx context.Context, tenant string) (func(), error) {
	o.mu.Lock()
	q := o.of[tenant]
	if q == nil {
		if o.of == nil {
			o.of = map[string]*ownQueue{}
		}
		q = &ownQueue{engineQueue: newEngineQueue(o.size)}
		o.of[tenant] = q
	}
	q.users++
	o.mu.Unlock()
	leave := func() {
		o.mu.Lock()
		defer o.mu.Unlock()
		if q.users--; q.users == 0 {
			delete(o.of, tenant)
		}
	}
	release, err := q.take(ctx)
	if err != nil {
		leave()
		return nil, err
	}
	return sync.OnceFunc(func() { release(); leave() }), nil
}

// audioSlot takes a slot for one engine request to a provider: of the
// operator's queue, or of the tenant's own where the provider is its own.
func (s *Server) audioSlot(operators *engineQueue, own *ownQueues) func(context.Context, string) (func(), error) {
	return func(ctx context.Context, provider string) (func(), error) {
		tenant := tools.RunIdentity(ctx).TenantID
		if s.ownProviderOwner(ctx, tenant, provider) != "" {
			return own.take(ctx, tenant)
		}
		return operators.take(ctx)
	}
}

func (s *Server) audioQueues() (speech, transcription *engineQueue) {
	s.audioQ.once.Do(func() {
		env := s.cfg().Env
		s.audioQ.speech = newEngineQueue(env.AudioMaxInflight)
		s.audioQ.trans = newEngineQueue(env.AudioMaxInflight)
		s.audioQ.ownSpeech.size, s.audioQ.ownTrans.size = env.AudioMaxInflight, env.AudioMaxInflight
	})
	return s.audioQ.speech, s.audioQ.trans
}
