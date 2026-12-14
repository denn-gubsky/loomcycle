package useraddr

import (
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

func TestVerified_PicksTheNewestVerifiedAddressOfATrustedGate(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	ids := []store.UserIdentityRow{
		{Gate: "github", Email: "new@example.com", EmailVerified: true, LastLoginAt: t0.Add(3 * time.Hour)},
		{Gate: "entra", Email: "unverified@example.com", EmailVerified: false, LastLoginAt: t0.Add(4 * time.Hour)},
		{Gate: "entra", Email: "old@example.com", EmailVerified: true, LastLoginAt: t0.Add(time.Hour)},
		{Gate: "people", Email: "not an address", EmailVerified: true, LastLoginAt: t0.Add(5 * time.Hour)},
	}
	if got, ok := Verified(ids, nil); !ok || got != "new@example.com" {
		t.Fatalf("every gate trusted: got %q %v, want new@example.com", got, ok)
	}
	if got, ok := Verified(ids, []string{"entra"}); !ok || got != "old@example.com" {
		t.Fatalf("entra trusted: got %q %v, want old@example.com", got, ok)
	}
	if got, ok := Verified(ids, []string{"people"}); ok {
		t.Fatalf("only an unusable address trusted: got %q, want none", got)
	}
}
