package erasure

import "context"

// A document's sync binding (RFC IC 3.2) records who a sync acts as: the
// tenant, the subject that bound the document, and that subject's token class
// and token def, which let the access-control resolver compile the subject's
// rules again on every sync. The binding is the document's configuration, not
// the subject's data, so it stays; the subject's name and token handles are
// cleared from it. A binding with no subject on record refuses to sync while
// access control is on (it cannot ask whose rights it acts with) until someone
// binds the document again. A user's own scope goes whole with the user; what
// is left are bindings naming the subject in the tenant's other scopes —
// shared, agent and other users'. Only bindings recorded in the subject's own
// tenant name it: a binding an admin of another tenant made carries that
// tenant and is someone else's.

// syncBindingPlane is the plane key in the report and the result.
const syncBindingPlane = "document_sync_binding_subjects"

// retainedSyncRemote says what clearing the name cannot reach.
const retainedSyncRemote = "document sync bindings keep their rows with the subject's name cleared, so each refuses " +
	"to sync until the document is bound again. What earlier syncs pushed to an outside copy (a peer loomcycle, a " +
	"repository) is outside this deployment and is not touched."

// syncBindingRows counts (clear false) or clears (clear true) the sync
// bindings of the tenant's scopes that act as subject.
func (s *Service) syncBindingRows(ctx context.Context, tenant, subject string, clear bool) (int, error) {
	return s.docPlaneRows(ctx, tenant, "document_sync_bindings", clear,
		`SELECT COUNT(*) FROM document_sync_bindings WHERE tenant_id = ? AND subject = ?`,
		`UPDATE document_sync_bindings SET subject = '', subject_class = NULL, subject_token = NULL
			WHERE tenant_id = ? AND subject = ?`, tenant, subject)
}
