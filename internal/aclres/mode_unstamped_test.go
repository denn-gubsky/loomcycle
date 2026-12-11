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

// The floor for an unstamped evaluation is the subject's TENANT mode, not
// the deployment's: on a compat deployment whose acl_modes raises tenant
// acme to enforce, an unstamped question no rule allows is refused for acme
// (review B-5), as a stamped one would be. Another tenant stays compat.
func TestEvaluate_AnUnstampedRequestTakesItsTenantsRaisedMode(t *testing.T) {
	authztest.AllowUnstamped(t)
	r := New(newStore(t), authz.ModeCompat, 0)
	r.SetTenantModes(func() map[string]authz.Mode { return map[string]authz.Mode{"acme": authz.ModeEnforce} })
	res := authz.Resource{Type: "principal", Name: "user:x"}

	p, err := r.Resolve(context.Background(), member("alice")) // tenant acme
	if err != nil {
		t.Fatal(err)
	}
	if m := authz.ModeOf(context.Background(), p.Effective); m != authz.ModeEnforce {
		t.Fatalf("ModeOf for acme = %q, want acme's enforce", m)
	}
	if got := authz.Evaluate(context.Background(), p.Effective, "mint", res, true); got.Allowed {
		t.Fatalf("an unstamped evaluation for an enforce tenant allowed a question no rule allows: %+v", got)
	}

	other := member("bob")
	other.TenantID = "globex"
	q, err := r.Resolve(context.Background(), other)
	if err != nil {
		t.Fatal(err)
	}
	if m := authz.ModeOf(context.Background(), q.Effective); m != authz.ModeCompat {
		t.Fatalf("ModeOf for globex = %q, want the deployment's compat", m)
	}
}
