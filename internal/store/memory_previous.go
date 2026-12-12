package store

import (
	"context"
	"time"
)

// memory_previous.go — the one previous value a Memory key keeps (RFC HW §3.5).

// MemoryPrevious is the value a key held before its last overwrite or delete.
// MemoryEntry's UpdatedAt is when that value was last written; ReplacedAt is
// when it was set aside.
type MemoryPrevious struct {
	MemoryEntry
	Provenance MemoryProvenance
	ReplacedAt time.Time
	// Deleted is true when a delete set it aside, false for an overwrite.
	Deleted bool
}

// MemoryPreviousSnapshotEntry is one memory_prev row for a snapshot.
type MemoryPreviousSnapshotEntry struct {
	TenantID string      `json:"tenant_id,omitempty"`
	Scope    MemoryScope `json:"scope"`
	ScopeID  string      `json:"scope_id"`
	MemoryPrevious
}

type keepPreviousKey struct{}

// WithKeepPrevious marks a Memory write or delete as one whose old value is
// kept as the key's previous value. Only the writes a person or an agent makes
// through the Memory tool and the Memory routes carry it; the runtime's own
// writes do not.
func WithKeepPrevious(ctx context.Context) context.Context {
	return context.WithValue(ctx, keepPreviousKey{}, true)
}

// KeepPrevious reports whether ctx carries WithKeepPrevious.
func KeepPrevious(ctx context.Context) bool {
	v, _ := ctx.Value(keepPreviousKey{}).(bool)
	return v
}
