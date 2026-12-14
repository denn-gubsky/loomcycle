package runner

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// DocumentSyncer is the seam a TRIGGER syncs a bound document through (RFC IC
// P4, a schedule's or a webhook's `delivery: sync`). It sits beside Runner for
// the same reason: the scheduler and the webhook receiver must not import the
// Document tool, which owns the sync, and the Document tool must not import
// this package either: main's wiring adapts the Document tool's
// SyncFromTrigger to it and hands the one instance to each trigger.
type DocumentSyncer interface {
	// SyncDocument runs Document op=sync on in's target through every check a
	// caller's op=sync passes, acting as in.ACLOwner (the trigger's author) or,
	// with none, as the binding's own subject. It returns once the sync ended.
	//
	// The identity is IN the input, never on ctx: a trigger fires with nobody
	// on the request.
	SyncDocument(ctx context.Context, in DocumentSyncInput) (DocumentSyncOutcome, error)
}

// DocumentSyncInput is one trigger's request to sync a bound document or a
// bound folder.
type DocumentSyncInput struct {
	// TenantID is the trigger definition's execution tenant.
	TenantID string
	// Scope is "tenant" or "user". A user-scope sync reaches ACLOwner's own
	// user scope, or with no owner, UserID's.
	Scope  string
	UserID string
	// DocumentID or UnderPath (a folder binding), exactly one.
	DocumentID string
	UnderPath  string
	// Direction is pull, push or both; "" runs the binding's.
	Direction string
	// ACLOwner is the trigger definition's recorded author. nil — a yaml
	// trigger — acts as the binding's subject.
	ACLOwner *authz.SubjectRef
	// AllowedDirections is the document_sync grant the definition's writer
	// held when it was written in a run (RFC IC Q8), recorded on the def. A
	// sync whose direction, or whose binding's (a folder's own) direction, is
	// outside it is refused. nil: written off any run, no grant to hold to.
	AllowedDirections []string
}

// DocumentSyncOutcome is how a trigger's sync ended.
type DocumentSyncOutcome struct {
	// OK is false when op=sync answered with a refusal or a failure; Message
	// is that answer (names and states, never a credential or a text).
	OK      bool
	Message string
}
