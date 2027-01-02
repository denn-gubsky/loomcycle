package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

type load struct {
	o       options
	client  *client
	targets *targets
	tokens  map[int]string // by user; nil when nobody signs in

	whole *measure
	after atomic.Pointer[measure] // set once the disturbances may begin
	step  atomic.Pointer[measure] // nil while users arrive

	waits              []hist // by tenant: every turn's wait for a slot
	allWaits, recovery hist
	parked, idleLost   atomic.Int64
	answers            keeper
}

// record gives what happened to the whole run, or to the time after it, and to
// its present step.
func (l *load) record(fn func(*measure)) {
	if m := l.after.Load(); m != nil {
		fn(m)
	} else {
		fn(l.whole)
	}
	if m := l.step.Load(); m != nil {
		fn(m)
	}
}

func (l *load) fail(err error) { l.record(func(m *measure) { m.fail(err) }) }

// chat is one agent's conversation with a user.
type chat struct {
	session string
	turns   int
	lostAt  time.Time // when its replica went away; zero again once it answers
}

// busyAfterLoss is how long a chat may be refused as busy after its replica
// died: the dead one's hold on it lasts up to a minute
// (docs/MULTI-REPLICA.md, "Session locks").
const busyAfterLoss = 90 * time.Second

// user works through turns until stop is done, and then ends the one it is in.
func (l *load) user(ctx context.Context, stop <-chan struct{}, n int) {
	who := l.who(n, l.o.runs, "load-user")
	chats := map[string]*chat{}
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		default:
		}
		agent := "load-chat"
		if r := rand.IntN(100); r < l.o.fanout {
			agent = "load-fanout"
		} else if r < l.o.fanout+l.o.docs {
			agent = "load-docwrite"
		}
		c := chats[agent]
		if c == nil || c.turns >= l.o.chatLen {
			c = &chat{}
			chats[agent] = c
		}
		if !l.oneTurn(ctx, who, agent, c) {
			if ctx.Err() != nil {
				return
			}
			// A refused start must not become a busy loop.
			time.Sleep(time.Second)
		}
	}
}

// oneTurn sends a chat's next message to any replica, and says whether it was
// answered.
func (l *load) oneTurn(ctx context.Context, who identity, agent string, c *chat) bool {
	base := l.targets.pick()
	tctx, done := context.WithTimeout(ctx, l.o.turnMax)
	defer done()
	t, err := l.client.turn(tctx, base, agent, who, c.session, func(d time.Duration) {
		l.record(func(m *measure) { m.gap.add(d) })
	})
	timedOut := tctx.Err() != nil
	if ctx.Err() != nil {
		return false
	}
	if t.session != "" {
		c.session = t.session
	}
	if err == nil {
		if !c.lostAt.IsZero() {
			l.recovery.add(t.answer.firstAt.Sub(c.lostAt))
			c.lostAt = time.Time{}
		}
		c.turns++
		l.answers.add(t.run, t.text.String(), l.after.Load() != nil)
		if l.step.Load() != nil && l.after.Load() == nil { // not while users arrive
			l.waits[who.tenant].add(t.queueWait)
			l.allWaits.add(t.queueWait)
		}
		l.record(func(m *measure) { m.turn(agent, t, l.o.tokens) })
		return true
	}
	var refused *refusal
	isRefusal := errors.As(err, &refused)
	switch {
	case timedOut:
		err = fmt.Errorf("a turn did not end within %s", l.o.turnMax)
	case isRefusal && refused.status == http.StatusConflict && time.Since(c.lostAt) < busyAfterLoss:
		return false // the dead replica still holds the chat; try again
	case isRefusal && refused.status < 500:
	case l.targets.lost(ctx, base, t.answer.sent):
		if c.lostAt.IsZero() {
			c.lostAt = time.Now()
		}
		l.record((*measure).addLost)
		return false
	}
	if isRefusal {
		*c = chat{} // a chat that is refused for good is left
	}
	l.fail(err)
	return false
}

// arrive starts n workers spread over the ramp.
func (l *load) arrive(ctx context.Context, wg *sync.WaitGroup, n int, work func(i int)) {
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-time.After(l.o.ramp * time.Duration(i) / time.Duration(n)):
				work(i)
			case <-ctx.Done():
			}
		}()
	}
}

// climb brings in the users of each step, measures the step once they are
// there, and stops at the first one that fails: more users would only bury a
// server that already has too many.
func (l *load) climb(ctx context.Context, wg *sync.WaitGroup, stop <-chan struct{}) []stepReport {
	var out []stepReport
	// Shuffled, the same way each time: taken in order, the first step's users
	// would all be the largest tenant's.
	order := rand.New(rand.NewPCG(1, 1)).Perm(l.o.runs)
	here := 0
	for _, users := range l.o.steps {
		first := here // the steps before brought order[:first]
		l.arrive(ctx, wg, users-here, func(i int) { l.user(ctx, stop, order[first+i]) })
		here = users
		if !sleep(ctx, l.o.ramp) {
			return out
		}
		m := newMeasure()
		l.step.Store(m)
		from := time.Now()
		if users == l.o.steps[0] {
			l.announce()
		}
		whole := sleep(ctx, l.o.duration)
		l.step.Store(nil)
		r := stepReport{Users: users, From: from, To: time.Now(), measured: m.report()}
		r.Failures = r.judge(l.o)
		out = append(out, r)
		if !whole || len(l.o.steps) > 1 && len(r.Failures) > 0 {
			break
		}
	}
	return out
}

// announce tells run.sh that the measured time begins: its disturbances count
// from here.
func (l *load) announce() {
	if l.o.out == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(l.o.out, "measuring"), nil, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "scale:", err)
	}
}

// goOn keeps the users at work for --then, in which things may break. It
// returns what happened in all of it, and in its last fifth, by when the
// service must be well again.
func (l *load) goOn(ctx context.Context) (all, end measured) {
	a := newMeasure()
	l.after.Store(a)
	sleep(ctx, l.o.then*4/5)
	e := newMeasure()
	l.step.Store(e)
	sleep(ctx, l.o.then/5)
	l.step.Store(nil)
	return a.report(), e.report()
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

// tenantReports lists the tenants with a user at work, largest first.
func (l *load) tenantReports() []tenantReport {
	users := make([]int, l.o.tenants)
	for i := range l.o.runs {
		users[l.who(i, l.o.runs, "load-user").tenant]++
	}
	var out []tenantReport
	for t, n := range users {
		if n > 0 {
			out = append(out, tenantReport{Tenant: tenantName(t), Users: n, Wait: l.waits[t].summary()})
		}
	}
	return out
}
