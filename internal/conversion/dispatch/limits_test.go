package dispatch_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/conversion/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/conversion/wire"
	"github.com/denn-gubsky/loomcycle/internal/conversion/workerpb"
	"github.com/denn-gubsky/loomcycle/internal/workerlink"
)

// A worker that declared one slot and opens hundreds of Work streams has the
// core hold only a few of them: the rest are refused with ResourceExhausted
// and counted, so a worker token cannot make the core keep a handler per
// stream it opens (review finding G-1, the conversion endpoint).
func TestWorkStreams_AWorkerHoldsNoMoreThanItsSlotsAndSlack(t *testing.T) {
	d, target := pool(t, dispatch.Options{})
	f := attachFake(t, target, "flood", wire.ProtocolVersion) // declares Slots: 1
	const n = 300
	var refused atomic.Int64
	var wg sync.WaitGroup
	for range n {
		s := f.openSlot(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A held slot blocks here until the test ends; a refused one
			// returns its status at once.
			if _, err := s.st.Recv(); status.Code(err) == codes.ResourceExhausted {
				refused.Add(1)
			}
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		held := d.Stats().Idle
		if int(refused.Load())+held == n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after %d Work streams of a one-slot worker: %d held idle, %d refused; want at most %d held and the rest refused",
				n, held, refused.Load(), 1+dispatch.WorkStreamSlack)
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := d.Stats()
	if st.Idle < 1 || st.Idle > 1+dispatch.WorkStreamSlack {
		t.Errorf("%d idle slots held, want 1 to %d", st.Idle, 1+dispatch.WorkStreamSlack)
	}
	if got := st.StreamsRefused["work/over_limit"]; got != uint64(refused.Load()) {
		t.Errorf("StreamsRefused[work/over_limit] = %d, want %d", got, refused.Load())
	}
}

// Streams that authenticate and never send their first frame name no
// worker, so no worker's bound holds them; the endpoint holds at most
// dispatch.MaxPendingStreams of them, Attach and Work alike, and refuses the
// rest.
func TestStreams_StreamsWithoutAFirstFrameAreBounded(t *testing.T) {
	for _, tc := range []struct {
		stream string
		open   func(workerpb.WorkerServiceClient, context.Context) (interface{ RecvMsg(any) error }, error)
	}{
		{"work", func(c workerpb.WorkerServiceClient, ctx context.Context) (interface{ RecvMsg(any) error }, error) {
			return c.Work(ctx)
		}},
		{"attach", func(c workerpb.WorkerServiceClient, ctx context.Context) (interface{ RecvMsg(any) error }, error) {
			return c.Attach(ctx)
		}},
	} {
		t.Run(tc.stream, func(t *testing.T) {
			d, target := pool(t, dispatch.Options{})
			client := workerpb.NewWorkerServiceClient(dial(t, target))
			const extra = 40
			n := dispatch.MaxPendingStreams + extra
			var refused atomic.Int64
			for range n {
				ctx, cancel := context.WithCancel(outgoing(context.Background(), token, ""))
				t.Cleanup(cancel)
				st, err := tc.open(client, ctx)
				if err != nil {
					t.Fatal(err)
				}
				go func() {
					// A held stream blocks here until the test ends.
					if err := st.RecvMsg(new(workerpb.JobFrame)); status.Code(err) == codes.ResourceExhausted {
						refused.Add(1)
					}
				}()
			}
			deadline := time.Now().Add(10 * time.Second)
			for refused.Load() < extra {
				if time.Now().After(deadline) {
					t.Fatalf("%d %s streams with no first frame: %d refused, want %d", n, tc.stream, refused.Load(), extra)
				}
				time.Sleep(10 * time.Millisecond)
			}
			// None of the held ones is refused later.
			time.Sleep(100 * time.Millisecond)
			if got := refused.Load(); got != extra {
				t.Errorf("%d refused, want %d", got, extra)
			}
			if got := d.Stats().StreamsRefused[tc.stream+"/pending"]; got != extra {
				t.Errorf("StreamsRefused[%s/pending] = %d, want %d", tc.stream, got, extra)
			}
		})
	}
}

// A stream that never sends its first frame does not keep its place among
// the pending ones for good: it is ended at the first-frame deadline, which
// frees its place, so a stalled set of streams cannot starve the endpoint
// of new workers.
func TestStreams_AStreamWithoutAFirstFrameIsEndedAtItsDeadline(t *testing.T) {
	d, target := pool(t, dispatch.Options{FirstFrameWait: 200 * time.Millisecond})
	client := workerpb.NewWorkerServiceClient(dial(t, target))
	n := dispatch.MaxPendingStreams
	var ended atomic.Int64
	for range n {
		ctx, cancel := context.WithCancel(outgoing(context.Background(), token, ""))
		t.Cleanup(cancel)
		st, err := client.Work(ctx)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			if _, err := st.Recv(); status.Code(err) == codes.DeadlineExceeded {
				ended.Add(1)
			}
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for ended.Load() < int64(n) {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d streams with no first frame ended at their deadline", ended.Load(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Their places are free: a worker attaches and its slot is held.
	attachFake(t, target, "after", wire.ProtocolVersion).openSlot(t)
	waitIdle(t, d, 1)
	if got := d.Stats().StreamsRefused["work/no_first_frame"]; got != uint64(n) {
		t.Errorf("StreamsRefused[work/no_first_frame] = %d, want %d", got, n)
	}
}

// attachHeld attaches a worker named id on conn and returns the status the
// dispatcher answered with and a detach that ends the worker's stream.
func attachHeld(t *testing.T, conn *grpc.ClientConn, id string) (codes.Code, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(outgoing(context.Background(), token, id))
	t.Cleanup(cancel)
	st, err := workerpb.NewWorkerServiceClient(conn).Attach(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Send(&workerpb.WorkerStatus{Msg: &workerpb.WorkerStatus_Hello{Hello: &workerpb.Hello{
		WorkerId: id, ProtocolVersion: wire.ProtocolVersion, Labels: []string{wire.LabelExtract}, Slots: 1,
	}}}); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	_, err = st.Recv()
	return status.Code(err), cancel
}

// waitWorkers waits until n workers are attached.
func waitWorkers(t *testing.T, d *dispatch.Dispatcher, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for d.Stats().Workers != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d workers attached, want %d", d.Stats().Workers, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The one worker token cannot attach any number of distinct workers, each
// with its slots and their streams: past the endpoint's bound an attach is
// refused with ResourceExhausted and counted.
func TestAttach_DistinctWorkersPastTheBoundAreRefused(t *testing.T) {
	const bound = 3
	d, target := pool(t, dispatch.Options{MaxWorkers: bound})
	conn := dial(t, target)
	for i := range bound {
		if code, _ := attachHeld(t, conn, fmt.Sprintf("w%d", i)); code != codes.OK {
			t.Fatalf("worker %d of %d: %v, want OK", i+1, bound, code)
		}
	}
	if code, _ := attachHeld(t, conn, "one-too-many"); code != codes.ResourceExhausted {
		t.Fatalf("worker %d with %d attached: %v, want ResourceExhausted", bound+1, bound, code)
	}
	st := d.Stats()
	if st.Workers != bound {
		t.Errorf("%d workers attached, want %d", st.Workers, bound)
	}
	if got := st.StreamsRefused["attach/over_workers"]; got != 1 {
		t.Errorf("StreamsRefused[attach/over_workers] = %d, want 1", got)
	}
}

// Attaches are paced: a token that attaches distinct workers over and over
// is refused past a burst, with ResourceExhausted, which a worker retries
// after its backoff.
func TestAttach_AttachesArePaced(t *testing.T) {
	d, target := pool(t, dispatch.Options{})
	conn := dial(t, target)
	ok, paced := 0, 0
	for i := range 100 {
		switch code, _ := attachHeld(t, conn, fmt.Sprintf("w%d", i)); code {
		case codes.OK:
			ok++
		case codes.ResourceExhausted:
			paced++
		default:
			t.Fatalf("attach %d: %v", i, code)
		}
	}
	// The burst, plus what refilled while the test ran.
	if ok > dispatch.AttachBurst+5 || paced < 70 {
		t.Fatalf("100 attaches at once: %d accepted, %d paced; want at most %d accepted", ok, paced, dispatch.AttachBurst+5)
	}
	if got := d.Stats().StreamsRefused["attach/paced"]; got != uint64(paced) {
		t.Errorf("StreamsRefused[attach/paced] = %d, want %d", got, paced)
	}
}

// A worker that drops and attaches again is not locked out by either bound:
// its detach frees its place, and an attach again soon after is within the
// burst. A worker past the bound gets in once another one has left.
func TestAttach_AWorkerThatDetachesFreesItsPlace(t *testing.T) {
	d, target := pool(t, dispatch.Options{MaxWorkers: 2})
	conn := dial(t, target)
	if code, _ := attachHeld(t, conn, "a"); code != codes.OK {
		t.Fatalf("a: %v", code)
	}
	code, detachB := attachHeld(t, conn, "b")
	if code != codes.OK {
		t.Fatalf("b: %v", code)
	}
	// b drops and comes back, as a worker whose connection broke does.
	detachB()
	waitWorkers(t, d, 1)
	code, detachB = attachHeld(t, conn, "b")
	if code != codes.OK {
		t.Fatalf("b attaching again after its detach: %v, want OK", code)
	}
	if code, _ := attachHeld(t, conn, "c"); code != codes.ResourceExhausted {
		t.Fatalf("c with a and b attached: %v, want ResourceExhausted", code)
	}
	detachB()
	waitWorkers(t, d, 1)
	if code, _ := attachHeld(t, conn, "c"); code != codes.OK {
		t.Fatalf("c after b left: %v, want OK", code)
	}
	if got := d.Stats().StreamsRefused["attach/paced"]; got != 0 {
		t.Errorf("StreamsRefused[attach/paced] = %d, want 0", got)
	}
}

// localPool serves d's service for its local children on a socket of its
// own, as the runtime serves its private socket, and returns its address.
func localPool(t *testing.T, d *dispatch.Dispatcher) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "w.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(workerlink.ServerOptions()...)
	d.RegisterLocal(srv)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)
	return "unix://" + sock
}

// The runtime's own children attach on its private socket, so their
// attaches are not paced: a local pool of any size the configuration allows
// fills at once, even when attaches from the network have spent the pace.
// The network's attaches still are paced.
func TestAttach_LocalAttachesAreNotPaced(t *testing.T) {
	d, target := pool(t, dispatch.Options{})
	remote := dial(t, target)
	spendPace(t, remote, "r", dispatch.AttachBurst)
	spent := time.Now()
	local := dial(t, localPool(t, d))
	for i := range dispatch.AttachBurst + 5 {
		if code, _ := attachHeld(t, local, fmt.Sprintf("l%d", i)); code != codes.OK {
			t.Fatalf("local attach %d with the pace spent: %v, want OK", i, code)
		}
	}
	// The pace gave back one attach a second meanwhile, however slow the
	// machine; the local attaches must have added nothing to that.
	spendPaceSince(t, remote, "after", 1, spent)
}

// spendPace attaches on conn until the pace refuses, and fails when more get
// in than the allowance and what it gains while they do.
func spendPace(t *testing.T, conn *grpc.ClientConn, prefix string, allowance int) {
	t.Helper()
	spendPaceSince(t, conn, prefix, allowance, time.Now())
}

func spendPaceSince(t *testing.T, conn *grpc.ClientConn, prefix string, allowance int, since time.Time) {
	t.Helper()
	for n := 1; ; n++ {
		code, _ := attachHeld(t, conn, fmt.Sprintf("%s%d", prefix, n))
		if code == codes.ResourceExhausted {
			return
		}
		if code != codes.OK {
			t.Fatalf("network attach %d: %v", n, code)
		}
		if limit := allowance + int(time.Since(since)/dispatch.AttachEvery); n > limit {
			t.Fatalf("%d network attaches got in, want at most %d", n, limit)
		}
	}
}
