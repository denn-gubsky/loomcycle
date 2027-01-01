package store

import (
	"context"
	"errors"
)

// LeaseFence names one taking of a cluster lease (table cluster_leases). A
// write that carries it lands only while that taking is the latest one.
type LeaseFence struct {
	Name  string
	Epoch int64
}

// ErrLeaseLost refuses a run's write whose fence is no longer the lease's
// latest taking: another replica may have gone on with the session.
var ErrLeaseLost = errors.New("store: the session's lease was lost; the write was refused")

type leaseFenceKey struct{}

// WithLeaseFence makes AppendEvent and FinishRun on ctx conditional on f. A
// context value, not a parameter: only Postgres in lease mode has a fence, and
// only the server's store handle sets one.
func WithLeaseFence(ctx context.Context, f LeaseFence) context.Context {
	return context.WithValue(ctx, leaseFenceKey{}, f)
}

// LeaseFenceFrom is the fence on ctx, if any.
func LeaseFenceFrom(ctx context.Context) (LeaseFence, bool) {
	f, ok := ctx.Value(leaseFenceKey{}).(LeaseFence)
	return f, ok
}
