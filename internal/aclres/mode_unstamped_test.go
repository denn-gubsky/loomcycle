package aclres

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/authz/authztest"
)

// A request that reaches an evaluation with no stamped mode is decided under
// the deployment's mode the resolver compiled its set for, not as compat: on
// an enforce deployment a question no rule allows is refused even when the
// scope gate would have let it through (review 2026-11-29, B-5).
func TestEvaluate_AnUnstampedRequestTakesTheDeploymentsMode(t *testing.T) {
	authztest.AllowUnstamped(t)
	r := New(newStore(t), authz.ModeEnforce, 0)
	p, err := r.Resolve(context.Background(), member("alice"))
	if err != nil {
		t.Fatal(err)
	}
	// The member baseline holds no rule on minting a token.
	res := authz.Resource{Type: "principal", Name: "user:x"}
	got := authz.Evaluate(context.Background(), p.Effective, "mint", res, true)
	if got.Allowed {
		t.Fatalf("an unstamped evaluation on an enforce deployment allowed a question no rule allows: %+v", got)
	}
	if m := authz.ModeOf(context.Background(), p.Effective); m != authz.ModeEnforce {
		t.Fatalf("ModeOf = %q, want the deployment's enforce", m)
	}
	// A stamped mode still wins.
	if got := authz.Evaluate(authz.WithMode(context.Background(), authz.ModeCompat), p.Effective, "mint", res, true); !got.Allowed {
		t.Fatalf("a stamped compat request was refused: %+v", got)
	}
}
