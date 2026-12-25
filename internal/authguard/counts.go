package authguard

import (
	"context"
	"log/slog"
	"time"
)

// The counts the sign-in gates keep under keys of their own. What a key names
// (an address, a login at an address, a link, a person) and how long its
// failures hold it are the gate's; reading and writing them is done here.

// Curve is how long a key is held after its n-th failure in the window.
type Curve func(failures int) time.Duration

// Standing is a key's failures and until when it is held.
func (g *Guard) Standing(ctx context.Context, key string) (failures int, until time.Time, err error) {
	return g.store.AuthThrottleGet(ctx, key, time.Now())
}

// Held reports whether key is held now. A count that cannot be read admits no
// guess.
func (g *Guard) Held(ctx context.Context, key string) bool {
	_, until, err := g.Standing(ctx, key)
	if err != nil {
		slog.WarnContext(ctx, "auth: reading a sign-in limit failed (refusing)", "err", err)
		return true
	}
	return until.After(time.Now())
}

// Count adds one to key and returns its count in the window. It is written
// under ctx's values but not its cancellation: a client that hangs up has
// still had its guess checked.
func (g *Guard) Count(ctx context.Context, key string, window time.Duration, curve Curve) (int, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	n, _, err := g.store.AuthThrottleRecordFailure(ctx, key, time.Now(), window, curve)
	if err != nil {
		slog.WarnContext(ctx, "auth: counting a sign-in attempt failed", "err", err)
	}
	return n, err
}

// Spend counts one request against a limit on all requests, failed or not, and
// reports whether it may go ahead. A count that cannot be kept refuses.
func (g *Guard) Spend(ctx context.Context, key string, window time.Duration, limit int) bool {
	if g.Held(ctx, key) {
		return false
	}
	n, err := g.Count(ctx, key, window, After(limit, window))
	return err == nil && n <= limit
}

// After holds a key for d from its limit-th count on.
func After(limit int, d time.Duration) Curve {
	return func(n int) time.Duration {
		if n >= limit {
			return d
		}
		return 0
	}
}

// Hold waits until MinRefusal after began, for a refusal the caller is about
// to send. It ends early when ctx does or when too many refusals wait.
func (g *Guard) Hold(ctx context.Context, began time.Time) { g.hold(ctx, began) }
