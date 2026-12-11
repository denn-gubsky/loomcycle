package connector

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestParentContextMaxFieldLen_MatchesTheUsageFunctionKeyFilterCap — the usage
// report refuses a function_key filter longer than the field may be (RFC HZ);
// the two caps are one number, so a key a run may carry is always a key the
// report may be asked for.
func TestParentContextMaxFieldLen_MatchesTheUsageFunctionKeyFilterCap(t *testing.T) {
	if parentContextMaxFieldLen != store.UsageFunctionKeyMaxLen {
		t.Fatalf("parentContextMaxFieldLen = %d, store.UsageFunctionKeyMaxLen = %d; want them equal",
			parentContextMaxFieldLen, store.UsageFunctionKeyMaxLen)
	}
}
