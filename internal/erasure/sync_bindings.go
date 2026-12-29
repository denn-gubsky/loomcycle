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
const retainedSyncRemote = "document and folder sync bindings keep their rows with the subject's name cleared, so each refuses " +
	"to sync until the document or folder is bound again. What earlier syncs pushed to an outside copy (a peer loomcycle, a " +
	"repository) is outside this deployment and is not touched."

// syncBindingRows counts (clear false) or clears (clear true) the sync
// bindings of the tenant's scopes that act as subject: a document's and a
// folder's, which records the same identity.
func (s *Service) syncBindingRows(ctx context.Context, tenant, subject string, clear bool) (int, error) {
	return s.docPlaneSweep(ctx, tenant, clear, syncBindingStmts(tenant, subject))
}

func syncBindingStmts(tenant, subject string) []docPlaneStmt {
	var stmts []docPlaneStmt
	for _, table := range []string{"document_sync_bindings", "document_sync_folders"} {
		args := []any{tenant, subject}
		stmts = append(stmts, docPlaneStmt{table: table,
			count: `SELECT COUNT(*) FROM ` + table + ` WHERE tenant_id = ? AND subject = ?`,
			clear: `UPDATE ` + table + ` SET subject = '', subject_class = NULL, subject_token = NULL
				WHERE tenant_id = ? AND subject = ?`,
			countArgs: args, clearArgs: args})
	}
	return stmts
}
