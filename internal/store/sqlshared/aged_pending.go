package sqlshared

// Chat retention deletes a chat for its age, and with it every row an erasure
// could find only through the chat's runs or session: once those are gone the
// rows would hold a person's text that no erasure reaches. A queued memory row
// is the one that may stay, and only while it is both
//
//   - undrained: a fact the consolidation has not stored yet, and
//   - queued into the memory of the person whose chat it was. An erasure deletes
//     that scope by its own columns (MemoryDeleteScope), so it needs no run.
//
// An undrained row queued from the chat into an agent's, the tenant's or another
// person's memory names its author only through the chat, so it goes.
//
// The conditions follow a DELETE of memory_pending whose WHERE names the run or
// the session, and read that row, so the delete comes before the row's own.
// EXISTS, so an unknown user or tenant never counts as a match.
const (
	AgedPendingOfRun = ` AND NOT (drained_at IS NULL AND scope = 'user' AND EXISTS (
		SELECT 1 FROM runs r WHERE r.id = memory_pending.source_run_id
		  AND r.user_id = memory_pending.scope_id AND COALESCE(r.tenant_id, '') = memory_pending.tenant_id))`
	AgedPendingOfSession = ` AND NOT (drained_at IS NULL AND scope = 'user' AND EXISTS (
		SELECT 1 FROM sessions s WHERE s.id = memory_pending.source_session_id
		  AND s.user_id = memory_pending.scope_id AND COALESCE(s.tenant_id, '') = memory_pending.tenant_id))`
)

// AgedPendingWhere selects what retention deletes from memory_pending with one
// session, whose id it takes twice. It is built from the delete's own
// conditions, so the export and the delete name the same rows.
const AgedPendingWhere = `(source_run_id IN (SELECT id FROM runs WHERE session_id = ?)` + AgedPendingOfRun + `)
	OR (source_session_id = ?` + AgedPendingOfSession + `)`
