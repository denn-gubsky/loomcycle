package a2a

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	lcgrpc "github.com/denn-gubsky/loomcycle/internal/api/grpc"
	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// wrongBearersToBlock is lchttp's bearerFailureLimit (R10).
const wrongBearersToBlock = 20

type a2aTokens = map[string]struct {
	scopes       []string
	restrictions string
}

func memberToken() a2aTokens {
	return a2aTokens{"member": {[]string{auth.ScopeRunsCreate}, ""}}
}

// Wrong bearers over A2A count in the API's one count: they block the address
// on A2A, a right bearer included, and on the other surfaces.
func TestA2A_WrongBearersBlockTheAddressEverywhere(t *testing.T) {
	ts, prov, _, srv := realA2AServer(t, auth.RateLimit{}, memberToken())
	var wrong string
	for i := 0; i < wrongBearersToBlock; i++ {
		if srv.BearerThrottled("127.0.0.1") {
			t.Fatalf("blocked after %d wrong bearers", i)
		}
		wrong = sendA2A(t, ts, "wrong-guess")
	}
	if !srv.BearerThrottled("127.0.0.1") {
		t.Error("the API's other surfaces do not see the block")
	}
	if out := sendA2A(t, ts, "member"); out != wrong || prov.calls.Load() != 0 {
		t.Errorf("a right bearer from the blocked address: %d model call(s), answer %s, want a wrong bearer's %s", prov.calls.Load(), out, wrong)
	}
}

// An address blocked on another surface is blocked on A2A, and an address that
// sent no wrong bearer is not.
func TestA2A_AnAddressBlockedElsewhereIsBlockedHere(t *testing.T) {
	ts, prov, _, srv := realA2AServer(t, auth.RateLimit{}, memberToken())
	for i := 0; i < wrongBearersToBlock; i++ {
		srv.RecordBearerFailure(context.Background(), "203.0.113.7")
	}
	if out := sendA2A(t, ts, "member"); strings.Contains(out, `"error"`) || prov.calls.Load() != 1 {
		t.Fatalf("another address was blocked: %s", out)
	}
	for i := 0; i < wrongBearersToBlock; i++ {
		srv.RecordBearerFailure(context.Background(), "127.0.0.1")
	}
	if out := sendA2A(t, ts, "member"); !strings.Contains(out, `"error"`) || prov.calls.Load() != 1 {
		t.Errorf("a blocked address reached the model: %s", out)
	}
}

// A2A over gRPC runs behind the shared server's interceptor, which throttles
// it: each wrong bearer counts once, not once there and once here.
func TestA2A_OverGRPCAWrongBearerCountsOnce(t *testing.T) {
	_, _, a2aSrv, srv := realA2AServer(t, auth.RateLimit{}, memberToken())
	adapter := lcgrpc.New(lcgrpc.Config{
		Connector: srv, Runner: srv, PrincipalResolver: srv.ResolvePrincipal, AuthConfigured: srv.AuthConfigured,
		ClientIP: srv.GRPCClientIP, BearerThrottled: srv.BearerThrottled, RecordBearerFailure: srv.RecordBearerFailure,
	})
	gs := grpc.NewServer(grpc.UnaryInterceptor(adapter.UnaryAuthInterceptor()), grpc.StreamInterceptor(adapter.StreamAuthInterceptor()))
	a2aSrv.RegisterGRPC(gs)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	call := func(bearer string) error {
		ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+bearer)
		_, err := a2apb.NewA2AServiceClient(conn).GetTask(ctx, &a2apb.GetTaskRequest{Id: "none"})
		return err
	}
	for i := 0; i < wrongBearersToBlock; i++ {
		if srv.BearerThrottled("127.0.0.1") {
			t.Fatalf("blocked after %d wrong bearers: they count twice", i)
		}
		if err := call("wrong-guess"); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("guess %d: %v, want Unauthenticated", i+1, err)
		}
	}
	if err := call("member"); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("a right bearer from the blocked address: %v, want ResourceExhausted", err)
	}
}

// The public card's ?extended=true form judges a bearer too, so guesses there
// count, and a right bearer from a blocked address reads only the base card.
func TestA2A_TheExtendedCardQueryIsPaced(t *testing.T) {
	ts, _, _, srv := realA2AServer(t, auth.RateLimit{}, memberToken())
	for i := 0; i < wrongBearersToBlock; i++ {
		req, err := http.NewRequest(http.MethodGet, ts.URL+pathWellKnown+"?extended=true", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer wrong-guess")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if !srv.BearerThrottled("127.0.0.1") {
		t.Error("wrong bearers on the card route are not counted")
	}
}
