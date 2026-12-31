package grpc

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	googlegrpc "google.golang.org/grpc"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	lchttp "github.com/denn-gubsky/loomcycle/internal/api/http"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/streamwrite/grpcsend"
)

// A hang guard for each test here, not a time bound.
const detachedTestGuard = 30 * time.Second

// startedRun is what the agent frame of a started run says.
type startedRun struct {
	AgentID   string `json:"agent_id"`
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
}

type eventStream interface {
	Recv() (*loomcyclepb.Event, error)
}

// recvUntil reads s up to its first frame of type typ.
func recvUntil(t *testing.T, s eventStream, typ string) *loomcyclepb.Event {
	t.Helper()
	for {
		ev, err := s.Recv()
		if err != nil {
			t.Fatalf("the stream ended before a %q frame: %v", typ, err)
		}
		if ev.GetType() == typ {
			return ev
		}
	}
}

func recvStarted(t *testing.T, s eventStream) startedRun {
	t.Helper()
	var ids startedRun
	if err := json.Unmarshal([]byte(recvUntil(t, s, "agent").GetError()), &ids); err != nil || ids.RunID == "" {
		t.Fatalf("agent frame carries no run id (%+v, err %v)", ids, err)
	}
	return ids
}

// handlerReturns reports each return of a Run or Continue handler, by which
// time a run that ends with its client has ended.
func handlerReturns() (googlegrpc.StreamServerInterceptor, <-chan struct{}) {
	returned := make(chan struct{}, 8)
	return func(srv any, ss googlegrpc.ServerStream, info *googlegrpc.StreamServerInfo, h googlegrpc.StreamHandler) error {
		if strings.HasSuffix(info.FullMethod, "/Run") || strings.HasSuffix(info.FullMethod, "/Continue") {
			defer func() { returned <- struct{}{} }()
		}
		return h(srv, ss)
	}, returned
}

func waitReturn(t *testing.T, returned <-chan struct{}) {
	t.Helper()
	select {
	case <-returned:
	case <-time.After(detachedTestGuard):
		t.Fatal("the handler did not return after its client left")
	}
}

// endAtCleanup stops the run and waits for its goroutine, before the store it
// writes to closes.
func endAtCleanup(t *testing.T, srv *lchttp.Server, agentID string) {
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), detachedTestGuard)
		defer cancel()
		_, _ = srv.CancelRun(ctx, agentID, "test over")
		if err := srv.WaitDetached(ctx); err != nil {
			t.Errorf("the run's goroutine did not end: %v", err)
		}
	})
}

func assertLive(t *testing.T, st store.Store, runID string) {
	t.Helper()
	if run, err := st.GetRun(context.Background(), runID); err != nil || store.IsTerminalRunStatus(run.Status) {
		t.Fatalf("after its client left, the run is (%q, %q), err %v; want it still going", run.Status, run.StopReason, err)
	}
}

func waitCancelled(t *testing.T, st store.Store, runID string) store.Run {
	t.Helper()
	for deadline := time.Now().Add(detachedTestGuard); ; time.Sleep(20 * time.Millisecond) {
		run, err := st.GetRun(context.Background(), runID)
		if err == nil && store.IsTerminalRunStatus(run.Status) {
			if run.Status != store.RunCancelled {
				t.Errorf("run status = %q, want cancelled", run.Status)
			}
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s did not end (status %q, err %v)", runID, run.Status, err)
		}
	}
}

// reattachAndCancel follows the run from fromSeq with StreamRun, where parked
// is still to be replayed. An interactive run then takes a turn the operator
// sends it, seen live. CancelAgent ends the run, and with it the stream.
func reattachAndCancel(ctx context.Context, t *testing.T, client loomcyclepb.LoomcycleClient, st store.Store, ids startedRun, fromSeq int64, parked string) {
	t.Helper()
	tail, err := client.StreamRun(ctx, &loomcyclepb.StreamRunRequest{RunId: ids.RunID, FromSeq: fromSeq})
	if err != nil {
		t.Fatalf("StreamRun: %v", err)
	}
	recvUntil(t, tail, parked)
	if parked == string(providers.EventAwaitingInput) {
		in, err := client.RunInput(ctx, &loomcyclepb.RunInputRequest{RunId: ids.RunID, Text: "keep going"})
		if err != nil || !in.GetDelivered() {
			t.Fatalf("RunInput = %+v, %v; want it delivered", in, err)
		}
		recvUntil(t, tail, parked)
	}

	res, err := client.CancelAgent(ctx, &loomcyclepb.CancelAgentRequest{AgentId: ids.AgentID})
	if err != nil || res.GetCancelledCount() != 1 {
		t.Fatalf("CancelAgent = %+v, %v; want 1 cancelled", res, err)
	}
	waitCancelled(t, st, ids.RunID)
	for {
		if _, err := tail.Recv(); errors.Is(err, io.EOF) {
			return
		} else if err != nil {
			t.Fatalf("the re-attached stream ended with %v, want a clean end with the run", err)
		}
	}
}

// A run that parks for its operator, or is held for a verdict, outlives the
// client that started it, as on HTTP: it is still there to re-attach to, takes
// the operator's next turn, and ends when it is cancelled.
func TestRun_InteractiveOrHeldRunOutlivesItsClient(t *testing.T) {
	type start func(context.Context, *testing.T, loomcyclepb.LoomcycleClient) (eventStream, error)
	run := func(req *loomcyclepb.RunRequest) start {
		return func(ctx context.Context, _ *testing.T, c loomcyclepb.LoomcycleClient) (eventStream, error) {
			req.Agent, req.UserId, req.Segments = "agent", "u1", userSegment("go")
			return c.Run(ctx, req)
		}
	}
	for _, tc := range []struct {
		name   string
		start  start
		parked providers.EventType
	}{
		{"Run interactive", run(&loomcyclepb.RunRequest{Interactive: true}), providers.EventAwaitingInput},
		{"Run review", run(&loomcyclepb.RunRequest{Review: true}), providers.EventAwaitingReview},
		{"Continue interactive", func(ctx context.Context, t *testing.T, c loomcyclepb.LoomcycleClient) (eventStream, error) {
			first, err := c.Run(ctx, &loomcyclepb.RunRequest{Agent: "agent", UserId: "u1", Segments: userSegment("first")})
			if err != nil {
				return nil, err
			}
			sessionID := recvStarted(t, first).SessionID
			for err == nil {
				_, err = first.Recv()
			}
			if !errors.Is(err, io.EOF) {
				return nil, err
			}
			return c.Continue(ctx, &loomcyclepb.ContinueRequest{SessionId: sessionID, Segments: userSegment("go"), Interactive: true})
		}, providers.EventAwaitingInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			watch, returned := handlerReturns()
			client, st, httpSrv := providerGRPC(t, &answerProvider{}, googlegrpc.ChainStreamInterceptor(watch))
			httpSrv.SetSteerRegistry(steer.NewRegistry(0))
			ctx, stop := context.WithTimeout(t.Context(), detachedTestGuard)
			defer stop()

			callCtx, disconnect := context.WithCancel(ctx)
			defer disconnect()
			stream, err := tc.start(callCtx, t, client)
			if err != nil {
				t.Fatalf("start: %v", err)
			}
			ids := recvStarted(t, stream)
			endAtCleanup(t, httpSrv, ids.AgentID)
			recvUntil(t, stream, string(tc.parked))
			if strings.HasPrefix(tc.name, "Continue") {
				waitReturn(t, returned) // the session's first run
			}

			disconnect()
			waitReturn(t, returned)
			assertLive(t, st, ids.RunID)
			reattachAndCancel(ctx, t, client, st, ids, 0, string(tc.parked))
		})
	}
}

// floodUntilProvider's turn is text without end until enough is closed; then
// it, and every later turn, ends.
type floodUntilProvider struct {
	openTurnProvider
	enough <-chan struct{}
}

func (p floodUntilProvider) Call(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	ch := make(chan providers.Event)
	go func() {
		defer close(ch)
		text := strings.Repeat("a word or two, ", (64<<10)/15)
		for done := false; !done; {
			ev := providers.Event{Type: providers.EventText, Text: text}
			select {
			case <-p.enough:
				done = true
				ev = providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}}
			default:
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

// An interactive run outlives the client that stopped reading, as it does one
// that disconnected: the call ends, the turn goes on without it and finishes,
// and the run parks for the next.
func TestRun_InteractiveRunOutlivesAClientThatStopsReading(t *testing.T) {
	watch, returned := handlerReturns()
	enough := make(chan struct{})
	client, st, httpSrv := providerGRPC(t, floodUntilProvider{enough: enough},
		googlegrpc.ChainStreamInterceptor(watch, grpcsend.StreamInterceptor(300*time.Millisecond)))
	httpSrv.SetSteerRegistry(steer.NewRegistry(0))
	ctx, stop := context.WithTimeout(t.Context(), detachedTestGuard)
	defer stop()
	stream, err := client.Run(ctx, &loomcyclepb.RunRequest{Agent: "agent", UserId: "u1", Segments: userSegment("go"), Interactive: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	ids := recvStarted(t, stream)
	endAtCleanup(t, httpSrv, ids.AgentID)

	// From here the client reads nothing, and its call stays open.
	waitReturn(t, returned)
	assertLive(t, st, ids.RunID)
	close(enough)

	var cursor, parkedAt int64
	for deadline := time.Now().Add(detachedTestGuard); parkedAt == 0; time.Sleep(20 * time.Millisecond) {
		evs, err := st.GetRunEventsSince(ctx, ids.RunID, cursor, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			cursor = ev.Seq
			if ev.Type == string(providers.EventAwaitingInput) {
				parkedAt = ev.Seq
			}
		}
		if parkedAt == 0 && time.Now().After(deadline) {
			t.Fatalf("the run did not park after its turn (last event seq %d)", cursor)
		}
	}
	// From just before the park: the flood is not worth replaying, and this
	// reader has the same short deadline.
	reattachAndCancel(ctx, t, client, st, ids, parkedAt-1, string(providers.EventAwaitingInput))
}

// A run that is neither interactive nor held still ends with its client.
func TestRun_ClientThatDisconnectsEndsAPlainRun(t *testing.T) {
	client, st, _ := callerCancelGRPC(t)
	ctx, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	stream, err := client.Run(ctx, &loomcyclepb.RunRequest{Agent: "agent", UserId: "u1", Segments: userSegment("go")})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	ids := recvStarted(t, stream)
	recvUntil(t, stream, "text")
	disconnect()
	if run := waitCancelled(t, st, ids.RunID); run.StopReason != "client disconnected" {
		t.Errorf("stop reason = %q, want client disconnected", run.StopReason)
	}
}
