// Package auth holds shared authentication helpers used by both
// the HTTP and gRPC wire surfaces.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
)

// CompareBearer reports whether got equals want, in time independent
// of either argument's length and content.
//
// Why hash before compare: subtle.ConstantTimeCompare alone is NOT
// length-independent. The Go stdlib documents that
// ConstantTimeCompare "returns 0 immediately" when the two slices
// have different lengths, which leaks the expected token's length
// to a network-adjacent attacker probing with varied-length inputs.
// Hashing both arguments to a fixed-length sha256 digest before the
// constant-time compare collapses that side channel: the compare
// always operates on 32-byte slices regardless of input size.
//
// Used by the HTTP authMiddleware and the gRPC checkBearer
// interceptor to validate `Authorization: Bearer <token>`.
func CompareBearer(got, want string) bool {
	g := sha256.Sum256([]byte(got))
	w := sha256.Sum256([]byte(want))
	return subtle.ConstantTimeCompare(g[:], w[:]) == 1
}

// BearerThrottle is the limit on wrong bearers per client address, for a
// surface that resolves bearers outside the HTTP server's middleware. The zero
// value limits nothing.
type BearerThrottle struct {
	// Blocked reports whether src sent too many wrong bearers. Asked before
	// the bearer is resolved, so a blocked source learns nothing from a right
	// guess.
	Blocked func(src string) bool
	// Failed counts one wrong bearer from src.
	Failed func(ctx context.Context, src string)
}

// IsBlocked is Blocked, false when the throttle or the address is missing.
func (t BearerThrottle) IsBlocked(src string) bool {
	return t.Blocked != nil && src != "" && t.Blocked(src)
}

// RecordFailure is Failed, a no-op when the throttle or the address is missing.
func (t BearerThrottle) RecordFailure(ctx context.Context, src string) {
	if t.Failed != nil && src != "" {
		t.Failed(ctx, src)
	}
}
