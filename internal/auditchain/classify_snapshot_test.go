package auditchain

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/audit"
)

// A snapshot holds every tenant's data, so its records belong to the
// operator chain whatever tenant the caller's token is bound to, not to
// that one tenant's chain.
func TestChainTenant_SnapshotOperationsGoToTheOperatorChain(t *testing.T) {
	for _, action := range []string{"snapshot_created", "snapshot_read", "snapshot_exported", "snapshot_deleted", "snapshot_restored"} {
		if got := ChainTenant(audit.Event{Action: action, ActorTenant: "acme", TargetName: "snap_1"}); got != "" {
			t.Errorf("%s by a caller of tenant acme goes to chain %q, want the operator chain", action, got)
		}
	}
	if got := ChainTenant(audit.Event{Action: "document_exported", ActorTenant: "acme"}); got != "acme" {
		t.Errorf("another action goes to chain %q, want the actor's", got)
	}
}
