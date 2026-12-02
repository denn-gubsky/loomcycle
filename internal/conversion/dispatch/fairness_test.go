package dispatch_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/conversion/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/conversion/wire"
	"github.com/denn-gubsky/loomcycle/internal/conversion/workerpb"
	"github.com/denn-gubsky/loomcycle/internal/convert"
	"github.com/denn-gubsky/loomcycle/internal/files/extract"
	"github.com/denn-gubsky/loomcycle/internal/runident"
)

// asTenant is ctx as a run of tenant would carry it.
func asTenant(tenant string) context.Context {
	return runident.With(context.Background(), runident.Identity{TenantID: tenant})
}

// extractAs runs one CSV extraction of body as tenant.
func extractAs(d *dispatch.Dispatcher, tenant, body string) error {
	_, err := d.Client().Extract(asTenant(tenant), "text/csv", bytes.NewReader([]byte(body)), int64(len(body)), &recSink{}, extract.Options{Name: "x.csv"})
	return err
}

func waitWaiting(t *testing.T, d *dispatch.Dispatcher, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for d.Stats().Waiting != n {
		if time.Now().After(deadline) {
			t.Fatalf("pool has %d jobs waiting, want %d", d.Stats().Waiting, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// finish answers the job on s: Accept, the whole input read, Done.
func (s *fakeSlot) finish(t *testing.T) []byte {
	t.Helper()
	s.send(t, &workerpb.WorkerFrame{Msg: &workerpb.WorkerFrame_Accept{Accept: &workerpb.Accept{}}})
	in := s.readInput(t)
	s.send(t, &workerpb.WorkerFrame{Msg: &workerpb.WorkerFrame_Done{Done: &workerpb.Done{Report: &workerpb.Report{}}}})
	return in
}

// A tenant holding half the pool's slots does not get the next free one
// while another tenant waits, however early its own jobs queued: the slot
// goes to the tenant below its share (ruling R17).
func TestPool_ATenantAtItsShareYieldsTheNextSlotToAnotherTenant(t *testing.T) {
	d, target := pool(t, dispatch.Options{QueueWait: 30 * time.Second})
	f1 := attachFake(t, target, "f1", wire.ProtocolVersion)
	f2 := attachFake(t, target, "f2", wire.ProtocolVersion)
	s1, s2 := f1.openSlot(t), f2.openSlot(t)
	waitIdle(t, d, 2)

	errc := make(chan error, 5)
	run := func(tenant, body string) { go func() { errc <- extractAs(d, tenant, body) }() }
	// Tenant a takes both slots (no one else waits), then queues two more.
	run("a", "a1\n")
	run("a", "a2\n")
	s1.recvStart(t)
	s2.recvStart(t)
	run("a", "a3\n")
	waitWaiting(t, d, 1)
	run("a", "a4\n")
	waitWaiting(t, d, 2)
	// Tenant b queues last.
	run("b", "b1\n")
	waitWaiting(t, d, 3)

	s1.finish(t)
	s3 := f1.openSlot(t)
	s3.recvStart(t)
	if got := string(s3.finish(t)); got != "b1\n" {
		t.Fatalf("the freed slot ran %q; want tenant b's job, a holding its share", got)
	}
	s2.finish(t)
	for range 3 {
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
	}
	// Every finished job gave its slot back: no tenant is left counted
	// against its share (a3 and a4 still wait, holding nothing).
	deadline := time.Now().Add(10 * time.Second)
	for {
		held := dispatch.Held(d)
		if len(held) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slots still counted as held: %v", held)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A tenant whose jobs kill a conversion worker three times within ten
// minutes is refused conversion, with a refusal that says so, while another
// tenant is still served.
func TestPool_ATenantThatKillsWorkersThreeTimesIsRefusedForAWhile(t *testing.T) {
	d, target := pool(t, dispatch.Options{})
	clock := &fakeClock{at: time.Now()}
	dispatch.SetClock(d, clock.now)
	crash(t, d, target, 0, "p1\n", "p2\n", "p3\n")
	realWorker(t, target, "healthy")
	waitIdle(t, d, 1)
	err := extractAs(d, "a", "fresh,file\n1,2\n")
	if !errors.Is(err, convert.ErrTenantQuarantined) || !strings.Contains(err.Error(), "3 times in 10 minutes") {
		t.Fatalf("tenant a after three crashes: %v, want ErrTenantQuarantined saying why", err)
	}
	if err := extractAs(d, "b", "fresh,file\n1,2\n"); err != nil {
		t.Fatalf("tenant b: %v", err)
	}
	if got := d.Stats().Jobs["extract/tenant_quarantined"]; got != 1 {
		t.Fatalf("tenant refusals counted = %d, want 1", got)
	}
	// The refusal ends by itself after ten minutes.
	clock.add(10*time.Minute + time.Second)
	if err := extractAs(d, "a", "fresh,file\n1,2\n"); err != nil {
		t.Fatalf("tenant a ten minutes on: %v", err)
	}
}

// Crashes further apart than the window do not add up to a refusal.
func TestPool_CrashesOutsideTheWindowDoNotRefuseATenant(t *testing.T) {
	d, target := pool(t, dispatch.Options{})
	clock := &fakeClock{at: time.Now()}
	dispatch.SetClock(d, clock.now)
	crash(t, d, target, 0, "q1\n", "q2\n")
	clock.add(10*time.Minute + time.Second)
	crash(t, d, target, 2, "q3\n")
	realWorker(t, target, "healthy")
	waitIdle(t, d, 1)
	if err := extractAs(d, "a", "fresh,file\n1,2\n"); err != nil {
		t.Fatalf("two crashes, then one more eleven minutes later: %v, want served", err)
	}
}

type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// crash runs each body as tenant a on a fresh worker that is killed mid-job.
func crash(t *testing.T, d *dispatch.Dispatcher, target string, first int, bodies ...string) {
	t.Helper()
	crashAs(t, d, target, "a", first, bodies...)
}

// crashAs runs each body as tenant on a fresh worker that is killed mid-job.
func crashAs(t *testing.T, d *dispatch.Dispatcher, target, tenant string, first int, bodies ...string) {
	t.Helper()
	for i, body := range bodies {
		f := attachFake(t, target, "doomed"+string(rune('0'+first+i)), wire.ProtocolVersion)
		s := f.openSlot(t)
		waitIdle(t, d, 1)
		errc := make(chan error, 1)
		go func() { errc <- extractAs(d, tenant, body) }()
		s.recvStart(t)
		s.send(t, &workerpb.WorkerFrame{Msg: &workerpb.WorkerFrame_Accept{Accept: &workerpb.Accept{}}})
		s.readInput(t)
		s.cancel() // the worker is killed mid-job
		if err := <-errc; !errors.Is(err, convert.ErrQuarantined) {
			t.Fatalf("crash %d: %v, want ErrQuarantined", first+i+1, err)
		}
	}
}

// A job with no tenant (off a run, or a workspace worker's conversion child,
// which serves every tenant of a shared worker alike) is never refused for
// crashes: refusing the empty tenant would stop them all. Its files' own
// quarantine still holds.
func TestPool_JobsWithNoTenantAreNeverRefusedForCrashes(t *testing.T) {
	d, target := pool(t, dispatch.Options{})
	crashAs(t, d, target, "", 0, "n1\n", "n2\n", "n3\n")
	realWorker(t, target, "healthy")
	waitIdle(t, d, 1)
	if err := extractAs(d, "", "fresh,file\n1,2\n"); err != nil {
		t.Fatalf("no tenant after three crashes: %v, want served", err)
	}
}
