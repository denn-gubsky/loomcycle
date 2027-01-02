package builtin

// memory_restore.go — the one previous value a Memory key keeps (RFC HW §3.5):
// set and delete keep the value they replace, get previous:true reads it, and
// op=restore swaps it back.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// keepsPrevious reports whether a write of key keeps the value it replaces.
// Document bodies and derived units do not: they follow their chunk (§3.1).
func keepsPrevious(key string) bool { return !inDocumentNamespace(key) }

// MemoryKeepsPrevious is keepsPrevious for the Memory routes, which apply the
// tool's rules to a key outside a run.
func MemoryKeepsPrevious(key string) bool { return keepsPrevious(key) }

// KeepPreviousFor marks a set or delete of key by the Memory tool or the
// Memory routes, so the store keeps the value it replaces. A remote backend
// never reaches the store and ignores the mark.
func KeepPreviousFor(ctx context.Context, key string) context.Context {
	if !keepsPrevious(key) {
		return ctx
	}
	return store.WithKeepPrevious(ctx)
}

// localBackend reports whether this run's memory lives in the main store, the
// only place a previous value is kept. Only the in-process backend sums usage
// there (scopeUsageCounter).
func (m *Memory) localBackend(ctx context.Context) bool {
	_, ok := m.backend(ctx).(scopeUsageCounter)
	return ok
}

// checkSetQuota is checkQuota for a set (RFC HW Q8): the value the set replaces
// stays charged as the key's previous value, in place of the one there, so the
// write is measured as the new value plus the old one moved aside. A set that
// writes the stored value again moves nothing and is measured as before.
func (m *Memory) checkSetQuota(ctx context.Context, scope store.MemoryScope, scopeID, key string, value json.RawMessage) error {
	if !keepsPrevious(key) || !m.localBackend(ctx) {
		return m.checkQuota(ctx, "set", scope, scopeID, key, len(value))
	}
	quota, used, err := m.scopeUsageExcluding(ctx, scope, scopeID, key)
	if err != nil || quota <= 0 {
		return err
	}
	tenant := tools.RunIdentity(ctx).TenantID
	if existing, gerr := m.Store.MemoryGet(ctx, tenant, scope, scopeID, key); gerr == nil && !m.sameStoredValue(ctx, existing.Value, value) {
		used += len(key) + len(existing.Value)
		if prev, perr := m.Store.MemoryPreviousGet(ctx, tenant, scope, scopeID, key); perr == nil {
			used -= len(key) + len(prev.Value)
		}
	}
	return quotaCheck("set", scope, quota, used, key, len(value))
}

// sameStoredValue reports whether the store takes value for the one it holds,
// and so keeps no previous value when it is set. A comparison that fails counts
// as a different value: the write is charged, and reports the fault itself.
func (m *Memory) sameStoredValue(ctx context.Context, stored, value json.RawMessage) bool {
	if bytes.Equal(stored, value) {
		return true
	}
	same, err := m.Store.MemorySameValue(ctx, stored, value)
	return err == nil && same
}

// execGetPrevious answers get with previous:true: a read, needing no grant.
func (m *Memory) execGetPrevious(ctx context.Context, scope store.MemoryScope, scopeID, key string) (tools.Result, error) {
	if !keepsPrevious(key) {
		return errValidation("get: previous: a document body keeps no previous value; it follows its chunk",
			"Use the Document tool's history for a chunk's earlier text."), nil
	}
	if !m.localBackend(ctx) {
		return okJSON(map[string]any{"value": nil, "expires_at": nil})
	}
	prev, err := m.Store.MemoryPreviousGet(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID, key)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return okJSON(map[string]any{"value": nil, "expires_at": nil})
	}
	if err != nil {
		return errFrom("get: previous: "+err.Error(), err), nil
	}
	return okJSON(map[string]any{
		"value":       prev.Value,
		"expires_at":  expiresAtRFC3339(prev.ExpiresAt),
		"replaced_at": prev.ReplacedAt.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		"deleted":     prev.Deleted,
	})
}

// restoreMemoryRefusal is the authority check for op=restore, or nil. Off-run
// the scope's owner or an operator restores; a run needs restore_scopes for
// the scope (RFC HW §3.3, one grant for documents and Memory).
func restoreMemoryRefusal(ctx context.Context, scope store.MemoryScope, scopeID string) *tools.Result {
	if tools.IsOffRunPlane(ctx) {
		if tools.IsOperatorPlane(ctx) || callerOwnsMemoryScope(ctx, scope, scopeID) {
			return nil
		}
		r := errPermission("restore: off-run, only the scope's owner, the tenant's operator or the admin restores a previous value",
			"Ask the owner of this scope, or an operator, to restore it.")
		return &r
	}
	if tools.PolicyOf(ctx).Restore.Allows(string(scope)) {
		return nil
	}
	r := errPermission(fmt.Sprintf("restore: this run's agent holds no restore grant for the %s scope", scope),
		"An operator grants it with the agent's restore_scopes, or restores the value off-run.")
	return &r
}

// callerOwnsMemoryScope reports whether (scope, scopeID) is the user scope of
// the principal calling, in its own tenant.
func callerOwnsMemoryScope(ctx context.Context, scope store.MemoryScope, scopeID string) bool {
	p, ok := auth.PrincipalFromContext(ctx)
	return ok && p.Subject != "" && scope == store.MemoryScopeUser && scopeID == p.Subject &&
		p.TenantID == tools.RunIdentity(ctx).TenantID
}

// execRestore swaps a key's previous value back in and answers without it. The value it replaces
// becomes the previous one, so a restore can be undone. It holds no more data
// than before (the previous value was already charged, Q8), so it runs no
// quota check; the key's namespace and core-block rules apply as to a set.
func (m *Memory) execRestore(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if in.Key == "" {
		return errValidation("restore: missing required field: key", "Pass the key whose previous value to restore."), nil
	}
	if !keepsPrevious(in.Key) {
		return errValidation("restore: a document body keeps no previous value; it follows its chunk",
			"Restore the document with the Document tool's restore_document."), nil
	}
	if r := restoreMemoryRefusal(ctx, scope, scopeID); r != nil {
		return *r, nil
	}
	if !m.localBackend(ctx) {
		return errBusiness("restore: this agent's memory backend keeps no previous values",
			"Restore is available on the default in-process memory backend only."), nil
	}
	tenant := tools.RunIdentity(ctx).TenantID
	prev, err := m.Store.MemoryPreviousGet(ctx, tenant, scope, scopeID, in.Key)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return errNotFound(fmt.Sprintf("restore: key %q has no previous value", in.Key),
			"A key keeps one previous value after a set or delete, until the operator's window for deleted data ends; read it with get previous=true."), nil
	}
	if err != nil {
		return errFrom("restore: "+err.Error(), err), nil
	}
	if res, refused := MemorySetRefusal(ctx, "restore", scope, in.Key, len(prev.Value)); refused {
		return res, nil
	}
	got, err := m.Store.MemoryRestorePrevious(ctx, tenant, scope, scopeID, in.Key)
	if errors.As(err, &nf) {
		return errNotFound(fmt.Sprintf("restore: key %q has no previous value", in.Key), ""), nil
	}
	if err != nil {
		return errFrom("restore: "+err.Error(), err), nil
	}
	// An acknowledgement, never the value, as set answers: a restore is a
	// write, and off-run a caller may hold write without read (the surfaces ask
	// write for this op). Read the value with get.
	return okJSON(map[string]any{
		"restored":   true,
		"key":        in.Key,
		"expires_at": expiresAtRFC3339(got.ExpiresAt),
	})
}
