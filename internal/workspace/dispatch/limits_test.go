package dispatch_test

import (
	"context"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// probeStreams is the review's probe (G-1): what one worker token opens.
const probeStreams = 5000

// bounded gives f's streams a deadline: on a core that holds every stream,
// opening one past the connection's stream bound waits for good.
func bounded(t *testing.T, f *fakeWorker) {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 60*time.Second)
	t.Cleanup(cancel)
	f.ctx = ctx
}

// A worker that opens Op streams it was never asked for gets the idle streams
// its Hello declared and a small slack; every stream past them is refused at
// once, so the core's goroutines stay bounded however many it opens.
func TestOpStreams_AWorkerHoldsNoMoreIdleStreamsThanItDeclared(t *testing.T) {
	d, target := core(t, newMemStore(), dispatch.Options{})
	f := dialFake(t, target, tokAcme)
	bounded(t, f)
	if _, err := f.hello(&workspacepb.Hello{WorkerId: "f1", ProtocolVersion: workspace.ProtocolVersion, Engine: workspace.EngineHost, Capacity: 4, IdleStreams: 4}); err != nil {
		t.Fatal(err)
	}
	f.heartbeat(100 * time.Millisecond)
	base := runtime.NumGoroutine()

	for range probeStreams - 1 {
		f.stream("f1")
	}
	// The last stream is past any bound: refused with a status that says so.
	_, err := lastOp(t, f, &workspacepb.Ready{WorkerId: "f1"}).Recv()
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("stream %d: %v, want ResourceExhausted", probeStreams, err)
	}
	const bound = 4 + 8 // declared idle streams + slack
	// The last stream's refusal does not say the core has handled every
	// stream opened before it: gRPC serves them concurrently, so on a loaded
	// host some are still on their way, and some meet the grant's bound on
	// streams yet to send a first frame (op/pending) before the worker's
	// own (op/over_limit). Wait until each one is held or refused at some
	// bound, then judge the counts.
	refused := func() (n uint64) {
		for k, v := range d.Stats().StreamsRefused {
			if strings.HasPrefix(k, "op/") {
				n += v
			}
		}
		return n
	}
	accounted := func() int { return int(refused()) + dispatch.OpStreamsOf(d, acmeID("f1")) }
	for deadline := time.Now().Add(30 * time.Second); accounted() < probeStreams; {
		if time.Now().After(deadline) {
			t.Fatalf("after %d Op streams, %d were held or refused", probeStreams, accounted())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := dispatch.OpStreamsOf(d, acmeID("f1")); n > bound {
		t.Fatalf("the core holds %d Op streams of one worker, want at most %d", n, bound)
	}
	// Each client stream keeps a goroutine of its own here; the core's side
	// must not add one per stream as well (the probe saw two per stream).
	if grew := runtime.NumGoroutine() - base; grew > probeStreams+probeStreams/5 {
		t.Fatalf("goroutines grew by %d for %d streams", grew, probeStreams)
	}
	if got := refused(); got < probeStreams-bound {
		t.Fatalf("refused Op streams counted = %d (%v), want at least %d", got, d.Stats().StreamsRefused, probeStreams-bound)
	}
}

// A worker holds a bounded number of requests out at once, derived from its
// capacity; a request past it is refused at once and nothing is sent out.
func TestEgress_AWorkerHoldsABoundedNumberOfRequestsOut(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("w1"), "pypi"))
	d, target := core(t, st, dispatch.Options{})
	var live, peak atomic.Int64
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	d.SetEgress(func(ctx context.Context, _ store.WorkspaceRow, _ egress.Request) (*egress.Response, error) {
		n := live.Add(1)
		defer live.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		select {
		case <-ctx.Done():
		case <-release:
		}
		return nil, errors.New("upstream gone")
	})
	f := dialFake(t, target, tokAcme)
	bounded(t, f)
	f.attach("w1") // capacity 4
	f.heartbeat(100 * time.Millisecond)

	open := func(ctx context.Context) workspacepb.WorkspaceService_EgressClient {
		s, err := f.client.Egress(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(&workspacepb.EgressFromWorker{Msg: &workspacepb.EgressFromWorker_Start{Start: egressStart("w1", "ws_a")}}); err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		return s
	}
	for range probeStreams - 1 {
		open(f.ctx)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	_, err := open(ctx).Recv()
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("request %d: %v, want ResourceExhausted", probeStreams, err)
	}
	const bound = 64 // the floor of the per-worker bound
	waitFor(t, "the held requests to settle", func() bool { return live.Load() > 0 })
	if p := peak.Load(); p > bound {
		t.Fatalf("the core held %d requests out of one worker at once, want at most %d", p, bound)
	}
	if got := d.Stats().StreamsRefused["egress/over_limit"]; got == 0 {
		t.Fatal("no refused Egress stream was counted")
	}
}

// A stream that authenticates and never sends its first frame is held only
// up to a bound per token grant: past it, more are refused at once.
func TestStreams_StreamsWithoutAFirstFrameAreBoundedPerGrant(t *testing.T) {
	// A first-frame wait far past the test's own: no held stream gives its
	// place back while the test waits below.
	d, target := core(t, newMemStore(), dispatch.Options{FirstFrameWait: 5 * time.Minute})
	f := dialFake(t, target, tokAcme)
	bounded(t, f)
	const opened = 599
	for range opened {
		// gRPC sends a stream's headers when it opens it: the core sees each
		// stream, which then never sends a frame.
		if _, err := f.client.Op(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	// The core handles streams concurrently, not in the order they were
	// opened: until it has handled all of them, the next stream may be held
	// in one of the bound's places, and an earlier one refused instead (seen
	// in CI under -race). Wait until every stream is held or refused, then
	// the next is past the bound whatever the order.
	waitFor(t, "every stream to be held or refused", func() bool {
		return dispatch.PendingStreams(d)+int(d.Stats().StreamsRefused["op/pending"]) == opened
	})
	if n := dispatch.PendingStreams(d); n != dispatch.MaxPendingPerGrant {
		t.Fatalf("the core holds %d streams with no first frame, want %d", n, dispatch.MaxPendingPerGrant)
	}
	_, err := lastOp(t, f, nil).Recv()
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("the 600th stream with no first frame: %v, want ResourceExhausted", err)
	}
	if got := d.Stats().StreamsRefused["op/pending"]; got == 0 {
		t.Fatal("no stream refused for want of a first frame was counted")
	}
}

// Attaches are paced per token grant: a token that attaches over and over
// is refused past a burst, with a status that says so.
func TestAttach_AttachesArePacedPerGrant(t *testing.T) {
	_, target := core(t, newMemStore(), dispatch.Options{})
	f := dialFake(t, target, tokAcme)
	ok, paced := 0, 0
	for i := range 100 {
		att, err := f.client.Attach(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		h := &workspacepb.Hello{WorkerId: "w" + string(rune('a'+i%26)) + string(rune('a'+i/26)), ProtocolVersion: workspace.ProtocolVersion, Engine: workspace.EngineHost, Capacity: 1}
		if err := att.Send(&workspacepb.WorkerMessage{Msg: &workspacepb.WorkerMessage_Hello{Hello: h}}); err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		_, err = att.Recv()
		switch status.Code(err) {
		case codes.OK:
			ok++
		case codes.ResourceExhausted:
			paced++
		default:
			t.Fatalf("attach %d: %v", i, err)
		}
	}
	if ok > 25 || paced < 70 {
		t.Fatalf("100 attaches at once: %d accepted, %d paced; want at most 25 accepted", ok, paced)
	}
}

// lastOp opens one more Op stream, sending ready when it is not nil, under
// a deadline of its own: a stream the core wrongly holds ends the test
// rather than hanging it.
func lastOp(t *testing.T, f *fakeWorker, ready *workspacepb.Ready) workspacepb.WorkspaceService_OpClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	t.Cleanup(cancel)
	s, err := f.client.Op(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if ready != nil {
		if err := s.Send(&workspacepb.OpFromWorker{Msg: &workspacepb.OpFromWorker_Ready{Ready: ready}}); err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	}
	return s
}

// The dispatcher's view of a worker's idle streams follows the worker's own
// defaults: a drift here refuses a well-behaved worker's streams.
func TestOpStreams_IdleStreamBoundsMatchTheWorkers(t *testing.T) {
	def, max := dispatch.WorkerIdleStreams()
	if def != worker.DefaultIdleStreams || max != worker.MaxIdleStreams {
		t.Fatalf("dispatch assumes %d default and %d at most idle streams; the worker uses %d and %d", def, max, worker.DefaultIdleStreams, worker.MaxIdleStreams)
	}
}

// A stream that never sends its first frame does not keep its grant's
// pending place for good: it is ended at the first-frame deadline, which
// frees the place, so silent streams cannot starve the grant's own workers.
func TestStreams_AStreamWithoutAFirstFrameIsEndedAtItsDeadline(t *testing.T) {
	open := map[string]func(f *fakeWorker) (func() error, error){
		"attach": func(f *fakeWorker) (func() error, error) {
			s, err := f.client.Attach(f.ctx)
			if err != nil {
				return nil, err
			}
			return func() error { _, err := s.Recv(); return err }, nil
		},
		"op": func(f *fakeWorker) (func() error, error) {
			s, err := f.client.Op(f.ctx)
			if err != nil {
				return nil, err
			}
			return func() error { _, err := s.Recv(); return err }, nil
		},
		"egress": func(f *fakeWorker) (func() error, error) {
			s, err := f.client.Egress(f.ctx)
			if err != nil {
				return nil, err
			}
			return func() error { _, err := s.Recv(); return err }, nil
		},
		"link": func(f *fakeWorker) (func() error, error) {
			s, err := f.client.Link(f.ctx)
			if err != nil {
				return nil, err
			}
			return func() error { _, err := s.Recv(); return err }, nil
		},
	}
	// Attaches are paced (a burst of 20), so fewer of them fill nothing but
	// still show the deadline; Op, Egress and Link fill the grant's every place.
	counts := map[string]int{"attach": 5, "op": dispatch.MaxPendingPerGrant, "egress": dispatch.MaxPendingPerGrant, "link": dispatch.MaxPendingPerGrant}
	for kind, openOne := range open {
		t.Run(kind, func(t *testing.T) {
			d, target := core(t, newMemStore(), dispatch.Options{FirstFrameWait: 200 * time.Millisecond})
			f := dialFake(t, target, tokAcme)
			bounded(t, f)
			n := counts[kind]
			var ended atomic.Int64
			for range n {
				recv, err := openOne(f)
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					if status.Code(recv()) == codes.DeadlineExceeded {
						ended.Add(1)
					}
				}()
			}
			deadline := time.Now().Add(10 * time.Second)
			for ended.Load() < int64(n) {
				if time.Now().After(deadline) {
					t.Fatalf("%d of %d %s streams with no first frame ended at their deadline", ended.Load(), n, kind)
				}
				time.Sleep(10 * time.Millisecond)
			}
			waitFor(t, "the pending places to be given back", func() bool { return dispatch.PendingStreams(d) == 0 })
			if got := d.Stats().StreamsRefused[kind+"/no_first_frame"]; got != uint64(n) {
				t.Errorf("StreamsRefused[%s/no_first_frame] = %d, want %d", kind, got, n)
			}
			// The grant's places are free: one more silent stream is held
			// (and ended at its deadline), not refused, and a worker attaches.
			recv, err := openOne(f)
			if err != nil {
				t.Fatal(err)
			}
			if err := recv(); status.Code(err) != codes.DeadlineExceeded {
				t.Fatalf("a %s stream after the silent ones ended: %v, want DeadlineExceeded", kind, err)
			}
			f.attach("after")
		})
	}
}

// A worker holds a bounded number of Link calls at once, derived from its
// capacity as its requests out are (G-N1): a read may wait a minute, and a
// call past the bound is refused at once and never reaches the link function,
// so the core's goroutines stay bounded however many streams the worker's
// token opens.
func TestLink_AWorkerHoldsABoundedNumberOfCalls(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("w1")))
	d, target := core(t, st, dispatch.Options{})
	var live, peak atomic.Int64
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	d.SetLink(func(ctx context.Context, _ store.WorkspaceRow, _ dispatch.LinkCall) dispatch.LinkAnswer {
		n := live.Add(1)
		defer live.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		select {
		case <-ctx.Done():
		case <-release:
		}
		return dispatch.LinkAnswer{Status: 202}
	})
	f := dialFake(t, target, tokAcme)
	bounded(t, f)
	f.attach("w1") // capacity 4
	f.heartbeat(100 * time.Millisecond)

	const streams = 1000
	open := func(ctx context.Context) workspacepb.WorkspaceService_LinkClient {
		s, err := f.client.Link(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(linkStart("w1", "ws_a")); err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
		return s
	}
	for range streams - 1 {
		open(f.ctx)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	_, err := open(ctx).Recv()
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("call %d: %v, want ResourceExhausted", streams, err)
	}
	const bound = 64 // the floor of the per-worker bound
	waitFor(t, "the held calls to settle", func() bool { return live.Load() > 0 })
	if p := peak.Load(); p > bound {
		t.Fatalf("the core held %d Link calls of one worker at once, want at most %d", p, bound)
	}
	if got := d.Stats().StreamsRefused["link/over_limit"]; got == 0 {
		t.Fatal("no refused Link stream was counted")
	}
}
