package dispatch_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/conversion/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/conversion/wire"
	"github.com/denn-gubsky/loomcycle/internal/conversion/workerpb"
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
