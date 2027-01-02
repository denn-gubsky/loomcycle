package builtin

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// beginRunWait says that a tool call waits for a child run, a person or a
// Context wait: the run's time budget stops, and a capped sub-run lends its slot
// (concurrency.LendWhileWaiting). The returned func ends the wait, once. A
// channel read uses providers.BeginWait alone, and so keeps the slot.
func beginRunWait(ctx context.Context) (end func()) {
	lent, wait := concurrency.LendWhileWaiting(ctx), providers.BeginWait(ctx)
	return func() {
		wait()
		lent()
	}
}
