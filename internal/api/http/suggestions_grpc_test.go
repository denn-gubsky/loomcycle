package http

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	lcgrpc "github.com/denn-gubsky/loomcycle/internal/api/grpc"
	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
)

// RFC IS over gRPC: the RPCs run with this package's Server as connector and
// runner, so the admission rule, the live event and the re-attach relay are
// the code the HTTP routes run.

func suggestionsGRPC(t *testing.T, srv *Server) loomcyclepb.LoomcycleClient {
	t.Helper()
	adapter := lcgrpc.New(lcgrpc.Config{
		Store: srv.store, CancelReg: cancel.NewRegistry(), Connector: srv, Runner: srv,
		Limits: srv.LimitsTracker(), PrincipalResolver: srv.ResolvePrincipal, AuthConfigured: srv.AuthConfigured,
	})
	gs := googlegrpc.NewServer(
		googlegrpc.UnaryInterceptor(adapter.UnaryAuthInterceptor()),
		googlegrpc.StreamInterceptor(adapter.StreamAuthInterceptor()),
	)
	loomcyclepb.RegisterLoomcycleServer(gs, adapter)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := googlegrpc.NewClient(lis.Addr().String(), googlegrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return loomcyclepb.NewLoomcycleClient(conn)
}

func suggestionsHi() []*loomcyclepb.PromptSegment {
	return []*loomcyclepb.PromptSegment{{Role: "user", Content: []*loomcyclepb.PromptContentBlock{{Type: "trusted-text", Text: "hi"}}}}
}

// recvUntil reads events until one of type typ, returning it and the types
// seen before it. A done or error frame first fails the test.
func recvUntil(t *testing.T, recv func() (*loomcyclepb.Event, error), typ string) (*loomcyclepb.Event, []string) {
	t.Helper()
	var seen []string
	for {
		ev, err := recv()
		if err != nil {
			t.Fatalf("Recv before %s (saw %v): %v", typ, seen, err)
		}
		if ev.GetType() == typ {
			return ev, seen
		}
		if ev.GetType() == "done" || ev.GetType() == "error" {
			t.Fatalf("run ended (%s %s) before %s", ev.GetType(), ev.GetError(), typ)
		}
		seen = append(seen, ev.GetType())
	}
}

// Q2 over gRPC: a run may not turn suggestions on for an agent without the
// block (InvalidArgument naming the field); turning them off is fine.
func TestGrpcRun_SuggestionsOnOnlyForAnAgentWithTheBlock(t *testing.T) {
	srv, _, _ := newSuggestionsServer(t)
	client := suggestionsGRPC(t, srv)
	on := true
	stream, err := client.Run(context.Background(), &loomcyclepb.RunRequest{
		Agent: "plain", Segments: suggestionsHi(), Suggestions: &loomcyclepb.Suggestions{Enabled: &on},
	})
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(status.Convert(err).Message(), "suggestions") {
		t.Errorf("on for an agent without the block: %v, want InvalidArgument naming suggestions", err)
	}

	off := false
	stream, err = client.Run(context.Background(), &loomcyclepb.RunRequest{
		Agent: "plain", Segments: suggestionsHi(), Suggestions: &loomcyclepb.Suggestions{Enabled: &off},
	})
	if err != nil {
		t.Fatal(err)
	}
	recvUntil(t, stream.Recv, "usage")
}

// The whole gRPC path: the live suggestion carries its payload right after
// awaiting_input, StreamRun re-sends it while the run waits, and a RunInput
// with skip_suggestion makes the next park make no call.
func TestGrpcInteractiveRun_SuggestionIsLiveAndReachesStreamRun(t *testing.T) {
	srv, prov, _ := newSuggestionsServer(t)
	client := suggestionsGRPC(t, srv)
	ctx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	stream, err := client.Run(ctx, &loomcyclepb.RunRequest{Agent: "suggesting", Segments: suggestionsHi(), Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	agent, _ := recvUntil(t, stream.Recv, "agent")
	var ids struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal([]byte(agent.GetError()), &ids); err != nil || ids.RunID == "" {
		t.Fatalf("agent frame %q: %v", agent.GetError(), err)
	}
	recvUntil(t, stream.Recv, "awaiting_input")
	sg, between := recvUntil(t, stream.Recv, "prompt_suggestion")
	if len(between) != 0 {
		t.Errorf("frames between awaiting_input and prompt_suggestion: %v", between)
	}
	if p := sg.GetPromptSuggestion(); p.GetText() != "Run the tests now" || p.GetSinceTurn() != 0 {
		t.Fatalf("prompt_suggestion payload = %+v", p)
	}

	reCtx, reCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer reCancel()
	re, err := client.StreamRun(reCtx, &loomcyclepb.StreamRunRequest{RunId: ids.RunID})
	if err != nil {
		t.Fatal(err)
	}
	reSg, before := recvUntil(t, re.Recv, "prompt_suggestion")
	if len(before) == 0 || before[len(before)-1] != "awaiting_input" || reSg.GetPromptSuggestion().GetText() != "Run the tests now" {
		t.Errorf("StreamRun: %v then %+v, want awaiting_input then the suggestion", before, reSg.GetPromptSuggestion())
	}
	reCancel()

	if _, err := client.RunInput(context.Background(), &loomcyclepb.RunInputRequest{
		RunId: ids.RunID, Text: "Run the tests now", SuggestionUsed: true, SkipSuggestion: true,
	}); err != nil {
		t.Fatal(err)
	}
	recvUntil(t, stream.Recv, "awaiting_input")
	if _, err := client.RunInput(context.Background(), &loomcyclepb.RunInputRequest{RunId: ids.RunID, Text: "and again"}); err != nil {
		t.Fatal(err)
	}
	recvUntil(t, stream.Recv, "awaiting_input")
	recvUntil(t, stream.Recv, "prompt_suggestion")
	if n := prov.calls(); n != 2 {
		t.Errorf("suggestion calls = %d, want 2: none at the park after skip_suggestion", n)
	}
}
