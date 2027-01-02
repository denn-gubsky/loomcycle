package store

import (
	"context"
	"time"
)

// RunVerdict is how one hold of a run for review ended, and who ended it
// (RFC JT). The run's transcript has the same verdict without the person.
type RunVerdict struct {
	RunID string
	Round int
	// Verdict is one of the providers.Verdict constants.
	Verdict string
	// At is kept to the microsecond.
	At time.Time
	// RuledBy is the subject of the person, of the tenant RuledByTenant: an
	// admin may rule on another tenant's run. Empty when nobody did, or nobody
	// is known, or an erasure cleared it.
	RuledBy, RuledByTenant string
}

// RunVerdictStore holds the verdicts on runs held for review. They go when
// their run goes.
type RunVerdictStore interface {
	// RunVerdictPut stores a verdict. One already stored stays as it is.
	RunVerdictPut(ctx context.Context, v RunVerdict) error
	// RunVerdictsOf returns the verdicts on each of the runs, oldest first. A
	// run without any is absent. It does not check who asks.
	RunVerdictsOf(ctx context.Context, runIDs []string) (map[string][]RunVerdict, error)
}
