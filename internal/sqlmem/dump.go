package sqlmem

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// dump.go — RFC AA Phase 3e: logical export/import of a scope's schema + data,
// the seam the snapshot/backup subsystem rides on. A dump is DDL (CREATE
// statements) plus per-table data; restoring it replays the DDL + INSERTs
// through the SAME validated/provisioned scope path a live agent uses, so a
// restored scope is byte-for-byte a scope the runtime created itself. We dump
// LOGICALLY (not raw .db bytes / a pg basebackup) so a snapshot is portable
// across tiers' storage layouts and survives the cross-version migration
// registry the snapshot envelope already provides.
//
// Only DURABLE scopes (agent/user) are dumpable: the ephemeral run scope is
// dropped at run-end and has no place in a portable archive. ListScopes never
// returns a run scope.

// ScopeDump is the logical export of one scope database: its schema DDL plus
// every user table's data. DDL is the pre-data schema (sequences → tables →
// non-FK constraints → indexes), applied before the rows. PostDDL holds the
// foreign-key constraints, applied AFTER data so cross-table insert order is
// irrelevant (postgres tier; sqlite defers FK checks inside the load txn and
// leaves PostDDL empty). Tables is the data, in table dependency-free order.
type ScopeDump struct {
	DDL     []string
	PostDDL []string
	Tables  []TableDump
	// DocTail marks how much of the end of DDL, PostDDL and Tables is the
	// scope's document plane (see scopePlane): the doc schema on postgres, the
	// <scope>.doc.db file on sqlite. The tail is written as if for the agent plane
	// (the agent schema on postgres; sqlite DDL is unqualified), so a runtime that
	// does not know this field restores the whole dump into the agent plane, as it
	// always did. A runtime that does restores the tail straight into the document
	// plane: the document tables never pass through the agent's reach.
	DocTail *DocTail `json:"DocTail,omitempty"`
	// LeftOut says, in words, what the scope holds that the dump does not carry
	// (postgres views, triggers, functions; the index of a contentless FTS5
	// table). Whoever writes the dump down must pass it on.
	LeftOut []string `json:"LeftOut,omitempty"`
}

// DocTail counts the trailing entries of a ScopeDump that belong to the
// document plane.
type DocTail struct {
	DDL     int
	PostDDL int
	Tables  int
}

// TableDump is one table's data. ColumnTypes is populated only by the postgres
// tier (the per-column type used to cast text values back on restore); the
// sqlite tier leaves it nil and binds native Go values directly.
//
// Rows hold JSON-round-trippable values: the postgres tier reads every column
// as ::text so each value is a string or nil; the sqlite tier keeps native
// values (string / float64 / nil) and wraps a non-UTF-8 BLOB as the tagged
// form map[string]any{"$b64": <base64>} so it survives JSON (see the keys below).
type TableDump struct {
	Name        string
	Columns     []string
	ColumnTypes []string
	Rows        [][]any
}

// b64Key tags a binary (non-UTF-8) value inside Rows; intKey tags a sqlite
// INTEGER as a decimal string. Both are needed because JSON has no byte type and
// no int64 type — a bare JSON number decodes to float64, which silently loses
// precision above 2^53 and re-binds an integer as REAL (changing typeof). A
// {"$int": "<decimal>"} / {"$b64": "<base64>"} object round-trips exactly and
// preserves the storage class. Used only by the sqlite tier (postgres reads
// every column as ::text, so its values are already plain strings).
//
// textKey tags TEXT that is not valid UTF-8 (JSON would turn every bad byte into
// U+FFFD, and two different values into one) and realKey an infinite REAL, which
// JSON cannot hold at all. A runtime from before these two refuses such a value,
// and with it the scope, where it used to write a changed one.
const (
	b64Key  = "$b64"
	intKey  = "$int"
	textKey = "$text64"
	realKey = "$real"
)

// Tier reports the storage tier backing this Manager — "sqlite" or "postgres".
// The snapshot stamps it on the section so Restore can skip a cross-tier
// archive (the logical shapes differ: postgres carries per-column cast types).
func (m *Manager) Tier() string {
	if m.dialect == dialectPostgres {
		return "postgres"
	}
	return "sqlite"
}

// ListScopes enumerates every DURABLE (agent/user) scope the tier currently
// holds, for snapshot capture. The run scope is never included.
func (m *Manager) ListScopes(ctx context.Context) ([]ScopeKey, error) {
	return m.backend.listScopes(ctx, "")
}

// ListTenantScopes is ListScopes for one tenant: its cost is that tenant's
// scopes, not every tenant's (sqlite walks only the tenant's directory). Every
// key returned carries the tenant.
func (m *Manager) ListTenantScopes(ctx context.Context, tenant string) ([]ScopeKey, error) {
	if strings.TrimSpace(tenant) == "" {
		return nil, fmt.Errorf("sqlmem: ListTenantScopes requires a tenant")
	}
	return m.backend.listScopes(ctx, tenant)
}

// ExportScope produces the logical dump (DDL + data) for one durable scope.
// It pins the scope for the read (an in-flight op / open transaction is
// respected), so a concurrent eviction or GC drop cannot tear it out mid-dump.
func (m *Manager) ExportScope(ctx context.Context, key ScopeKey) (*ScopeDump, error) {
	if key.Scope == runScope {
		return nil, fmt.Errorf("sqlmem: the run scope is not exportable")
	}
	// A colliding key would dump ANOTHER scope's rows into this scope's archive,
	// which is worse than a failed export: the wrong data ends up in a backup and
	// is replayed on restore.
	if err := key.validate(); err != nil {
		return nil, err
	}
	bounded, cancel := context.WithTimeout(ctx, exportScopeTimeout)
	defer cancel()
	dump, err := m.exportScope(bounded, key)
	if err != nil && bounded.Err() != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("%w after %s: %w", ErrExportStopped, exportScopeTimeout, err)
	}
	return dump, err
}

func (m *Manager) exportScope(ctx context.Context, key ScopeKey) (*ScopeDump, error) {
	dump, err := m.backend.exportScope(ctx, key.wholeScope())
	if err != nil {
		return nil, err
	}
	// The Document tool's tables live on their own plane. They go into the same
	// dump, so an archive restores on a runtime of any version: restored into the
	// agent plane, they are moved over by the Document tool's first use of the
	// scope, exactly like a scope from before the split. On sqlite a document file
	// counts only once the scope's tables have moved into it; until then the agent
	// file holds them and its dump carries them.
	docKey := key
	docKey.plane = planeDoc
	held, err := m.backend.scopeExists(ctx, docKey)
	if err != nil || !held {
		return dump, err
	}
	doc, err := m.backend.exportScope(ctx, docKey)
	if err != nil {
		return nil, err
	}
	dump.LeftOut = append(dump.LeftOut, doc.LeftOut...)
	if m.dialect != dialectPostgres {
		dump.DDL = append(dump.DDL, doc.DDL...)
		dump.Tables = append(dump.Tables, doc.Tables...)
		dump.PostDDL = append(dump.PostDDL, doc.PostDDL...)
		dump.DocTail = &DocTail{DDL: len(doc.DDL), PostDDL: len(doc.PostDDL), Tables: len(doc.Tables)}
		return dump, nil
	}
	// The export qualifies every statement with its schema. The doc plane's DDL
	// is replayed into the agent plane, so it names that schema instead: the two
	// names differ only in their prefix around one 128-bit hash, so the rename
	// cannot touch anything else.
	agentSchema, _, err := m.pgNames(key.wholeScope())
	if err != nil {
		return nil, err
	}
	docSchema, _, err := m.pgNames(docKey)
	if err != nil {
		return nil, err
	}
	for _, stmts := range [][]string{doc.DDL, doc.PostDDL} {
		for i, stmt := range stmts {
			stmts[i] = strings.ReplaceAll(stmt, docSchema, agentSchema)
		}
	}
	dump.DDL = append(dump.DDL, doc.DDL...)
	dump.Tables = append(dump.Tables, doc.Tables...)
	dump.PostDDL = append(dump.PostDDL, doc.PostDDL...)
	dump.DocTail = &DocTail{DDL: len(doc.DDL), PostDDL: len(doc.PostDDL), Tables: len(doc.Tables)}
	return dump, nil
}

// RestoreScope materializes a scope from a dump: it provisions the scope (so
// the schema/role/file exist exactly as a live op would create them), replays
// the DDL (already-exists tolerated → idempotent schema), and loads the rows.
// The dump's statements run through the same per-scope isolation a live agent's
// SQL does.
//
// Into a scope that already holds rows it is all or nothing (restore_check.go):
// a table that holds rows but not every row of the dump makes it return a
// *RestoreSkippedError with nothing written. A second restore of the same dump
// finds every row there and succeeds. A write to the scope between the check and
// the load is caught by the load's own check, which rolls everything back.
//
// Any other error leaves the scope's rows and tables as they were too, but for one
// case: the two planes are two transactions, committed one after the other once
// both are loaded, and an error from there on is a *RestorePartialError. A second
// restore of the same dump goes on from what was written. (An absent scope may be
// left provisioned and empty, and a postgres sequence may have moved forward.)
//
// It takes at most restoreScopeTimeout.
func (m *Manager) RestoreScope(ctx context.Context, key ScopeKey, dump *ScopeDump) error {
	if dump == nil {
		return nil
	}
	// Restore provisions the scope before replaying DDL, so a key that arrived in a
	// snapshot is untrusted input to the same derivation Begin/Exec guard.
	if err := key.validate(); err != nil {
		return err
	}
	return m.restoreWithin(ctx, key, dump, restoreScopeTimeout)
}

func (m *Manager) restoreWithin(ctx context.Context, key ScopeKey, dump *ScopeDump, limit time.Duration) error {
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := m.restoreScope(bounded, key, dump)
	if err != nil && bounded.Err() != nil && ctx.Err() == nil {
		return fmt.Errorf("sqlmem: the scope's restore was stopped after %s, before it was done: %w", limit, err)
	}
	return err
}

func (m *Manager) restoreScope(ctx context.Context, key ScopeKey, dump *ScopeDump) error {
	if key.Scope == runScope {
		return fmt.Errorf("sqlmem: the run scope is not restorable")
	}
	if m.dialect == dialectSQLite {
		if err := checkSQLiteDumpDDL(dump); err != nil {
			return err
		}
	} else if err := checkPGDumpDDL(dump); err != nil {
		return err
	}
	agent, docPart, err := m.planRestore(ctx, key, dump)
	if err != nil {
		return err
	}
	// Whatever lands on the agent plane, the Document tool's next use of the
	// scope in this process provisions again and so moves it or drops it.
	defer m.ForgetEnsured(key)
	if docPart != nil && m.dialect != dialectPostgres && len(agent.DDL)+len(agent.PostDDL)+len(agent.Tables) == 0 {
		// A sqlite scope that only ever held documents has no agent file; restoring
		// its empty agent part would create one.
		agent = nil
	}
	// The document part's statements are written for the agent plane; the postgres
	// backend rewrites every schema name to the plane's own, and sqlite has none.
	return m.backend.restorePlanes(ctx, key, agent, docPart)
}

// pgNames derives a scope's schema and role on the postgres tier, with the
// backend's installation and names version.
func (m *Manager) pgNames(key ScopeKey) (schema, role string, err error) {
	b, ok := m.backend.(*postgresBackend)
	if !ok {
		return "", "", fmt.Errorf("sqlmem: postgres names asked of a %T backend", m.backend)
	}
	return b.names.names(key)
}
