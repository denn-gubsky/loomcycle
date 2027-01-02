package grpc

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// cryptoRateErr stands in for the HTTP package's unexported rate refusal: it
// is runner.ErrRateLimited to errors.Is and names the limiter's wait.
type cryptoRateErr struct{ wait time.Duration }

func (e cryptoRateErr) Error() string             { return runner.ErrRateLimited.Error() + ": retry in 3s" }
func (e cryptoRateErr) Is(target error) bool      { return target == runner.ErrRateLimited }
func (e cryptoRateErr) RetryDelay() time.Duration { return e.wait }

// A spent token rate is a refusal the caller should wait out, not a server
// fault: ResourceExhausted with the rate_limited reason and the limiter's own
// wait as RetryInfo — the same answer the Run RPC gives. Before the mapping it
// reached the caller as Internal.
func TestGrpcCrypto_RateLimitedIsResourceExhausted(t *testing.T) {
	mc := &substrateMock{err: cryptoRateErr{wait: 3 * time.Second}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	_, err := client.Crypto(context.Background(), &loomcyclepb.SubstrateRequest{InputJson: []byte(`{"op":"random","bytes":16}`)})
	v := viewOf(t, err)
	if v.code != codes.ResourceExhausted || v.reason != "rate_limited" {
		t.Fatalf("rate-limited Crypto = %v / %q (%v), want ResourceExhausted / rate_limited", v.code, v.reason, err)
	}
	if !v.hasRetry || v.retryIn != 3*time.Second {
		t.Errorf("RetryInfo present=%v delay=%v, want the limiter's 3s", v.hasRetry, v.retryIn)
	}

	// Any other connector failure is still Internal.
	mc.err = context.DeadlineExceeded
	if _, err := client.Crypto(context.Background(), &loomcyclepb.SubstrateRequest{InputJson: []byte(`{"op":"random"}`)}); status.Code(err) != codes.Internal {
		t.Errorf("other connector error: code = %v, want Internal", status.Code(err))
	}
}

// The crossing: the real connector (the HTTP server's Crypto, which takes one
// from the token's rate per call) behind the gRPC handler. The second call in
// a one-a-minute bucket is refused with the limiter's whole-second wait. The
// rate is the token's own: a tenant operator is exempt from the server default.
func TestGrpcCrypto_RealConnectorRateRefusalCarriesTheWait(t *testing.T) {
	_, adapter, _, _ := configuredServers(t, nil)
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{
		TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeTenant},
		Restrictions: auth.Restrictions{Rate: &auth.RateLimit{PerMinute: 1, Burst: 1}},
	})
	req := &loomcyclepb.SubstrateRequest{InputJson: []byte(`{"op":"random","bytes":16}`)}
	// The first call takes the bucket's only token, whatever the tool makes of it.
	_, _ = adapter.Crypto(ctx, req)

	_, err := adapter.Crypto(ctx, req)
	v := viewOf(t, err)
	if v.code != codes.ResourceExhausted || v.reason != "rate_limited" {
		t.Fatalf("second Crypto = %v / %q (%v), want ResourceExhausted / rate_limited", v.code, v.reason, err)
	}
	if !v.hasRetry || v.retryIn <= 0 || v.retryIn > time.Minute || v.retryIn%time.Second != 0 {
		t.Errorf("RetryInfo present=%v delay=%v, want a whole-second wait in (0, 1m]", v.hasRetry, v.retryIn)
	}
}
