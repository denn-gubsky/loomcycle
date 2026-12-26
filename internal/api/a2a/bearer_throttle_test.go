package a2a

import (
	"context"
	"net"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2apb/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	bridge "github.com/denn-gubsky/loomcycle/internal/a2a"
	lcgrpc "github.com/denn-gubsky/loomcycle/internal/api/grpc"
	lchttp "github.com/denn-gubsky/loomcycle/internal/api/http"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authguard/authguardtest"
	"github.com/denn-gubsky/loomcycle/internal/authz"
)

const wrongBearersToBlock = authguard.FailureLimit

// answerTime is the clock second an A2A error carries.
var answerTime = regexp.MustCompile(`"timestamp":"[^"]*"`)

func paused(srv *lchttp.Server, ip string) bool {
	// Ending ctx gives the check's place back: nothing is reported After.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	return srv.AuthGuard().Before(ctx, &authguard.Attempt{Surface: authguard.SurfaceHTTP, Source: ip, Credential: "x"}) == authguard.Refuse
}

func fail(srv *lchttp.Server, ip string) {
	// Not asked Before, so the refusal is not held.
	srv.AuthGuard().After(context.Background(), &authguard.Attempt{Surface: authguard.SurfaceHTTP, Source: ip, Credential: "x"}, false)
}

type a2aTokens = map[string]struct {
	scopes       []string
	restrictions string
}

// memberToken is a bearer without a minted token's form, so it stands for a
// hand-set secret.
func memberToken() a2aTokens {
	return a2aTokens{"member": {[]string{auth.ScopeRunsCreate}, ""}}
}

// Wrong bearers over A2A count in the API's one count: they block the address
// on A2A, a right bearer included, and on the other surfaces.
func TestA2A_WrongBearersBlockTheAddressEverywhere(t *testing.T) {
	ts, prov, _, srv := realA2AServer(t, auth.RateLimit{}, memberToken())
	var wrong string
	for i := 0; i < wrongBearersToBlock; i++ {
		if paused(srv, "127.0.0.1") {
			t.Fatalf("blocked after %d wrong bearers", i)
		}
		wrong = sendA2A(t, ts, "wrong-guess")
	}
	if !paused(srv, "127.0.0.1") {
		t.Error("the API's other surfaces do not see the block")
	}
	if out := sendA2A(t, ts, "member"); answerTime.ReplaceAllString(out, "") != answerTime.ReplaceAllString(wrong, "") || prov.calls.Load() != 0 {
		t.Errorf("a right bearer from the blocked address: %d model call(s), answer %s, want a wrong bearer's %s", prov.calls.Load(), out, wrong)
	}
}

// An address blocked on another surface is blocked on A2A, and an address that
// sent no wrong bearer is not.
func TestA2A_AnAddressBlockedElsewhereIsBlockedHere(t *testing.T) {
	ts, prov, _, srv := realA2AServer(t, auth.RateLimit{}, memberToken())
	for i := 0; i < wrongBearersToBlock; i++ {
		fail(srv, "203.0.113.7")
	}
	if out := sendA2A(t, ts, "member"); strings.Contains(out, `"error"`) || prov.calls.Load() != 1 {
		t.Fatalf("another address was blocked: %s", out)
	}
	for i := 0; i < wrongBearersToBlock; i++ {
		fail(srv, "127.0.0.1")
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
		ClientIP: srv.GRPCClientIP, Guard: srv.AuthGuard(),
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
		if paused(srv, "127.0.0.1") {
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
	if !paused(srv, "127.0.0.1") {
		t.Error("wrong bearers on the card route are not counted")
	}
}

// A minted token cannot be guessed, so a paused address may still use one.
func TestA2A_AMintedTokenWorksFromAPausedAddress(t *testing.T) {
	minted, _, err := auth.MintToken()
	if err != nil {
		t.Fatal(err)
	}
	ts, prov, _, srv := realA2AServer(t, auth.RateLimit{}, a2aTokens{minted: {[]string{auth.ScopeRunsCreate}, ""}})
	for i := 0; i < wrongBearersToBlock; i++ {
		fail(srv, "127.0.0.1")
	}
	if out := sendA2A(t, ts, minted); strings.Contains(out, `"error"`) || prov.calls.Load() != 1 {
		t.Errorf("a minted token from a paused address: %s", out)
	}
}

// A real secret this plane refuses gets a wrong one's answer, so it must take
// as long and count as one too, or a guesser learns that it is real. A real
// minted token was no guess: its refusal counts against nobody.
func TestFrontier_ARefusedRealSecretLooksLikeAWrongOne(t *testing.T) {
	minted, _, err := auth.MintToken()
	if err != nil {
		t.Fatal(err)
	}
	runs := []string{auth.ScopeRunsCreate}
	principals := map[string]auth.Principal{
		"no-run-scope": {TenantID: "acme", Scopes: []string{auth.ScopeMetricsRead}},
		"other-tenant": {TenantID: "globex", Scopes: runs},
		"no-trace":     {TenantID: "acme", Scopes: runs, Restrictions: auth.Restrictions{Retention: "none"}},
		minted:         {TenantID: "globex", Scopes: runs},
	}
	resolve := func(_ context.Context, b string) (auth.Principal, bool) { p, ok := principals[b]; return p, ok }
	for secret, counted := range map[string]int{"wrong-guess": 1, "no-run-scope": 1, "other-tenant": 1, "no-trace": 1, minted: 0} {
		guard, failures := authguardtest.New()
		authn := FrontierAuthenticator(func(context.Context) bool { return true }, resolve, false, guard)
		ctx := bridge.WithRoutedTenant(authz.WithSourceIP(context.Background(), net.ParseIP("203.0.113.7")), "acme")
		began := time.Now()
		_, ok := authn(ctx, http.Header{"Authorization": {"Bearer " + secret}})
		took := time.Since(began)
		if ok {
			t.Errorf("%s was admitted", secret[:8])
		}
		if n := failures.Failures("203.0.113.7"); n != counted {
			t.Errorf("%s: %d failure(s) counted, want %d", secret[:8], n, counted)
		}
		if counted == 1 && took < authguard.MinRefusal {
			t.Errorf("%s: refused after %v, want at least %v", secret[:8], took, authguard.MinRefusal)
		}
	}
}
