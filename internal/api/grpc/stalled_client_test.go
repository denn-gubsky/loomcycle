package grpc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	googlegrpc "google.golang.org/grpc"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/streamwrite/grpcsend"
)

// floodProvider's turn is text without end: more than any flow-control window
// between a server and a client that does not read. Its messages are small: a
// stalled Send is given longer for a larger one (streamwrite.Allowance).
type floodProvider struct{ openTurnProvider }

func (floodProvider) Call(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	ch := make(chan providers.Event)
	go func() {
		defer close(ch)
		text := strings.Repeat("a word or two, ", (4<<10)/15)
		for {
			select {
			case ch <- providers.Event{Type: providers.EventText, Text: text}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

// A gRPC client that keeps its call open and stops reading is a client that
// left: its run ends cancelled and gives back its slot, instead of standing in
// the Send for as long as the connection stays up.
func TestRun_ClientThatStopsReadingEndsItsRun(t *testing.T) {
	client, st, httpSrv := providerGRPC(t, floodProvider{},
		googlegrpc.ChainStreamInterceptor(grpcsend.StreamInterceptor(300*time.Millisecond)))
	stream, err := client.Run(t.Context(), &loomcyclepb.RunRequest{Agent: "agent", UserId: "u1", Segments: userSegment("go")})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var ids struct {
		AgentID string `json:"agent_id"`
		RunID   string `json:"run_id"`
	}
	for ids.RunID == "" {
		ev, err := stream.Recv()
		if err != nil {
			t.Fatalf("no agent frame on the stream: %v", err)
		}
		if ev.GetType() == "agent" {
			_ = json.Unmarshal([]byte(ev.GetError()), &ids)
		}
	}

	// From here the client reads nothing. A hang guard, not a time bound.
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		run, err := st.GetRun(context.Background(), ids.RunID)
		if err == nil && store.IsTerminalRunStatus(run.Status) {
			if run.Status != store.RunCancelled || run.StopReason != "client disconnected" {
				t.Errorf("run row = (%q, %q), want cancelled, client disconnected", run.Status, run.StopReason)
			}
			return
		}
		if time.Now().After(deadline) {
			// An API cancel does not free the Send; ending the call does.
			_, _ = httpSrv.CancelRun(context.Background(), ids.AgentID, "test over")
			t.Fatalf("run %s is still held by a client that stopped reading (status %q, err %v)", ids.RunID, run.Status, err)
		}
	}
}
