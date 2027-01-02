package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// sqlmem.go — RFC AA Phase 3e: the SQL Memory facet of the snapshot envelope.
// SQL Memory lives in its own per-scope databases (separate from the main
// store), so it is captured/restored through a small interface the *sqlmem.Manager
// satisfies, kept optional (nil ⇒ the section is absent) so a runtime without
// SQL Memory is byte-identical to the pre-3e envelope.

// SqlMemSnapshotter is the SQL Memory capability the snapshot needs.
// *sqlmem.Manager implements it; Capture/Restore take it via the options so a
// runtime without SQL Memory passes nil and the section never appears.
type SqlMemSnapshotter interface {
	// Tier reports the storage tier ("sqlite" | "postgres"); stamped on the
	// section and checked on restore (logical dumps are tier-specific).
	Tier() string
	// ListScopes enumerates the durable scopes to capture.
	ListScopes(ctx context.Context) ([]sqlmem.ScopeKey, error)
	// ExportScope produces one scope's logical dump (DDL + data).
	ExportScope(ctx context.Context, key sqlmem.ScopeKey) (*sqlmem.ScopeDump, error)
	// RestoreScope materializes a scope from a dump, whole or not at all: a
	// *sqlmem.RestoreSkippedError says the live scope's own rows are in the way,
	// and only a *sqlmem.RestorePartialError that part may have been written.
	// Idempotent.
	RestoreScope(ctx context.Context, key sqlmem.ScopeKey, dump *sqlmem.ScopeDump) error
}

// captureSqlMem dumps every durable scope into the section shape. A failure on
// any scope aborts the capture (loud, like captureMemory's embedding rule) so an
// operator never ships a silently-partial SQL Memory archive. maxScopeBytes > 0
// caps a single scope's serialized dump (Phase 3f.2): an oversized scope is
// EXCLUDED and recorded in SkippedScopes (not aborted, not silently dropped), so
// one runaway scope can't sink the whole snapshot or blow the envelope cap. A scope
// that takes too long to read, or holds a value JSON cannot, is excluded the same
// way: its agent wrote it so, and would otherwise stop every later capture.
func captureSqlMem(ctx context.Context, snap SqlMemSnapshotter, m *sizeMeter, maxScopeBytes int64) (*SqlMemSection, error) {
	keys, err := snap.ListScopes(ctx)
	if err != nil {
		return nil, fmt.Errorf("snapshot sqlmem: list scopes: %w", err)
	}
	sec := &SqlMemSection{
		Version: SectionVersion,
		Tier:    snap.Tier(),
		Scopes:  make([]SqlMemScope, 0, len(keys)),
	}
	for _, k := range keys {
		leave := func(reason string, size int64) {
			sec.SkippedScopes = append(sec.SkippedScopes, SqlMemSkippedScope{
				Tenant: k.Tenant, Scope: k.Scope, ScopeID: k.ScopeID, Bytes: size, Reason: reason,
			})
		}
		dump, err := snap.ExportScope(ctx, k)
		if errors.Is(err, sqlmem.ErrExportStopped) {
			leave(leftOutTimedOut, 0)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("snapshot sqlmem: export %s/%s/%s: %w", k.Tenant, k.Scope, k.ScopeID, err)
		}
		sc := SqlMemScope{
			Tenant:  k.Tenant,
			Scope:   k.Scope,
			ScopeID: k.ScopeID,
			DDL:     dump.DDL,
			PostDDL: dump.PostDDL,
			Tables:  make([]SqlMemTable, 0, len(dump.Tables)),
			LeftOut: dump.LeftOut,
		}
		if t := dump.DocTail; t != nil {
			sc.DocTail = &SqlMemDocTail{DDL: t.DDL, PostDDL: t.PostDDL, Tables: t.Tables}
		}
		for _, t := range dump.Tables {
			sc.Tables = append(sc.Tables, SqlMemTable{
				Name:        t.Name,
				Columns:     t.Columns,
				ColumnTypes: t.ColumnTypes,
				Rows:        t.Rows,
			})
		}
		b, err := json.Marshal(sc)
		if err != nil {
			leave(leftOutUnencodable, 0)
			continue
		}
		if maxScopeBytes > 0 && int64(len(b)) > maxScopeBytes {
			leave("", int64(len(b)))
			continue
		}
		if err := m.addBytes(int64(len(b))); err != nil {
			return nil, fmt.Errorf("snapshot sqlmem: %w", err)
		}
		sec.Scopes = append(sec.Scopes, sc)
	}
	return sec, nil
}

// Reasons a scope is left out of a snapshot; "" is the per-scope size cap.
const (
	leftOutTimedOut    = "timed_out"
	leftOutUnencodable = "unencodable"
)

// why says it in words, for the capture's warning and each restore's.
func (s SqlMemSkippedScope) why() string {
	switch s.Reason {
	case "":
		return fmt.Sprintf("%d bytes, over the per-scope cap", s.Bytes)
	case leftOutTimedOut:
		return "reading it took too long"
	case leftOutUnencodable:
		return "it holds a value a snapshot cannot hold"
	}
	return s.Reason
}

// restoreSqlMemLimit bounds the SQL Memory section of one restore, all scopes
// together (one scope is bounded by sqlmem's own limit). A scope it leaves no time
// for is reported as failed.
var restoreSqlMemLimit = 2 * time.Hour

// restoreSqlMem replays each scope's dump through the manager. A tier mismatch
// skips the whole section (logical dumps don't move across tiers); a per-scope
// failure is not fatal, so one bad scope can't abort a restore. Every scope of the
// section ends in exactly one place: counted as restored, or listed in
// SqlMemSkipped with a reason, a count, a warning and a log line.
func restoreSqlMem(ctx context.Context, snap SqlMemSnapshotter, sec *SqlMemSection, result *RestoreResult) {
	target := snap.Tier()
	// The scopes the capture left out are NOT in this snapshot (3f.2).
	for _, sk := range sec.SkippedScopes {
		result.sqlMemNotRestored(ctx, SqlMemSkippedRestore{Tenant: sk.Tenant, Scope: sk.Scope, ScopeID: sk.ScopeID, Reason: NotRestoredNotInSnapshot},
			"was SKIPPED at capture ("+sk.why()+"), so the snapshot does not hold it", nil)
	}
	if sec.Tier != target {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("sqlmem section is tier %q but this host is tier %q; skipped (SQL Memory dumps are tier-specific)", sec.Tier, target))
		for _, sc := range sec.Scopes {
			result.sqlMemNotRestored(ctx, SqlMemSkippedRestore{Tenant: sc.Tenant, Scope: sc.Scope, ScopeID: sc.ScopeID, Reason: NotRestoredWrongTier}, "", nil)
		}
		return
	}
	bounded, cancel := context.WithTimeout(ctx, restoreSqlMemLimit)
	defer cancel()
	for _, sc := range sec.Scopes {
		dump := &sqlmem.ScopeDump{DDL: sc.DDL, PostDDL: sc.PostDDL}
		if t := sc.DocTail; t != nil {
			dump.DocTail = &sqlmem.DocTail{DDL: t.DDL, PostDDL: t.PostDDL, Tables: t.Tables}
		}
		for _, t := range sc.Tables {
			dump.Tables = append(dump.Tables, sqlmem.TableDump{
				Name:        t.Name,
				Columns:     t.Columns,
				ColumnTypes: t.ColumnTypes,
				Rows:        t.Rows,
			})
		}
		key := sqlmem.ScopeKey{Tenant: sc.Tenant, Scope: sc.Scope, ScopeID: sc.ScopeID}
		entry := SqlMemSkippedRestore{Tenant: sc.Tenant, Scope: sc.Scope, ScopeID: sc.ScopeID}
		err := bounded.Err()
		if err == nil {
			err = snap.RestoreScope(bounded, key, dump)
		}
		if err != nil && bounded.Err() != nil && ctx.Err() == nil {
			err = fmt.Errorf("the %s one restore may spend on SQL Memory are over: %w", restoreSqlMemLimit, err)
		}
		var skipped *sqlmem.RestoreSkippedError
		var partial *sqlmem.RestorePartialError
		switch {
		case err == nil:
			result.SqlMemScopesRestored++
			if len(sc.LeftOut) > 0 {
				result.Warnings = append(result.Warnings, sc.leftOutWarning("restored without"))
			}
		case errors.As(err, &skipped):
			entry.Reason = NotRestoredRowsInTheWay
			for _, t := range skipped.Tables {
				entry.Tables = append(entry.Tables, SqlMemSkippedTable{Name: t.Name, Reason: t.Reason})
			}
			result.sqlMemNotRestored(ctx, entry, "NOT restored, nothing in it was changed; "+entry.tablesInWords(), nil)
		case errors.As(err, &partial):
			entry.Reason = NotRestoredPartlyWritten
			result.sqlMemNotRestored(ctx, entry, "FAILED and may be partly written; restore the snapshot again to complete it: "+err.Error(), err)
		default:
			entry.Reason = NotRestoredFailed
			result.sqlMemNotRestored(ctx, entry, "FAILED, nothing in it was changed: "+err.Error(), err)
		}
	}
}

// leftOutWarning names what the scope's dump does not carry.
func (s SqlMemScope) leftOutWarning(verb string) string {
	return fmt.Sprintf("sqlmem scope %s/%s/%s: %s %s, which a snapshot does not carry", s.Tenant, s.Scope, s.ScopeID, verb, strings.Join(s.LeftOut, ", "))
}

// noteSqlMemSectionOff lists the scopes of a section this host cannot restore
// because SQL Memory is off. The section is not migrated or checked here, so one
// that does not decode lists nothing; the section's own warning stands.
func (r *RestoreResult) noteSqlMemSectionOff(ctx context.Context, raw json.RawMessage) {
	var sec struct {
		Scopes  []SqlMemSkippedScope `json:"scopes"`
		Skipped []SqlMemSkippedScope `json:"skipped_scopes"`
	}
	if json.Unmarshal(raw, &sec) != nil {
		return
	}
	for _, s := range append(sec.Scopes, sec.Skipped...) {
		r.sqlMemNotRestored(ctx, SqlMemSkippedRestore{Tenant: s.Tenant, Scope: s.Scope, ScopeID: s.ScopeID, Reason: NotRestoredSqlMemOff}, "", nil)
	}
}

// sqlMemNotRestored records one scope the restore did not write. what is the
// warning's text after the scope's name; "" when one warning covers the section. It
// may quote a row (cause's text), so the log gets cause's code and table instead.
func (r *RestoreResult) sqlMemNotRestored(ctx context.Context, e SqlMemSkippedRestore, what string, cause error) {
	if e.Tables == nil {
		e.Tables = []SqlMemSkippedTable{}
	}
	r.SqlMemSkipped = append(r.SqlMemSkipped, e)
	if e.Reason == NotRestoredFailed || e.Reason == NotRestoredPartlyWritten {
		r.SqlMemScopesFailed++
	} else {
		r.SqlMemScopesSkipped++
	}
	if what != "" {
		r.Warnings = append(r.Warnings, fmt.Sprintf("sqlmem scope %s/%s/%s: %s", e.Tenant, e.Scope, e.ScopeID, what))
	}
	attrs := []any{"tenant", e.Tenant, "scope", e.Scope, "scope_id", e.ScopeID, "reason", e.Reason}
	if len(e.Tables) > 0 {
		attrs = append(attrs, "tables", len(e.Tables), "first_table", e.Tables[0].Name)
	}
	if cause != nil {
		code, table := sqlmem.RestoreFailure(cause)
		attrs = append(attrs, "code", code, "table", table)
	}
	slog.WarnContext(ctx, "snapshot restore: a SQL Memory scope was not restored", attrs...)
}

// Reasons a SQL Memory scope of the snapshot was not restored.
const (
	// NotRestoredRowsInTheWay: the live scope's own rows stand; Tables names them.
	NotRestoredRowsInTheWay = "rows_in_the_way"
	// NotRestoredFailed: an error, and nothing of the scope was written.
	NotRestoredFailed = "failed"
	// NotRestoredPartlyWritten: an error after the scope's first commit.
	NotRestoredPartlyWritten = "partly_written"
	// NotRestoredWrongTier: the snapshot is from the other storage tier.
	NotRestoredWrongTier = "wrong_tier"
	// NotRestoredSqlMemOff: SQL Memory is off on this host.
	NotRestoredSqlMemOff = "sqlmem_off"
	// NotRestoredNotInSnapshot: the capture left the scope out.
	NotRestoredNotInSnapshot = "not_in_snapshot"
)

// SqlMemSkippedRestore is one SQL Memory scope the restore did not bring back,
// and why (the NotRestored constants). Tables is filled for rows_in_the_way
// only. The scope is as it was, except with partly_written.
type SqlMemSkippedRestore struct {
	Tenant  string               `json:"tenant"`
	Scope   string               `json:"scope"`
	ScopeID string               `json:"scope_id"`
	Reason  string               `json:"reason"`
	Tables  []SqlMemSkippedTable `json:"tables"`
}

// SqlMemSkippedTable names a live table that stopped its scope's restore.
// Reason is "has_rows" (it holds rows and lacks some of the snapshot's),
// "documents_moved" (the snapshot is from before documents had a store of their
// own, and this scope has one), "not_a_table" (a view, or a table with row
// security in force, has the name) or "columns_differ" (it lacks a column of the
// snapshot's).
type SqlMemSkippedTable struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// maxWarnedTables bounds the tables one warning names; the result lists all.
const maxWarnedTables = 8

// tablesInWords groups the tables by reason. The names are an agent's own text,
// so they are quoted.
func (e SqlMemSkippedRestore) tablesInWords() string {
	byReason := map[string][]string{}
	for _, t := range e.Tables {
		byReason[t.Reason] = append(byReason[t.Reason], strconv.Quote(t.Name))
	}
	list := func(names []string) string {
		if len(names) > maxWarnedTables {
			return fmt.Sprintf("%s and %d more", strings.Join(names[:maxWarnedTables], ", "), len(names)-maxWarnedTables)
		}
		return strings.Join(names, ", ")
	}
	var why []string
	if names := byReason[sqlmem.SkipHasRows]; len(names) > 0 {
		why = append(why, "these tables already hold rows and lack some of the snapshot's: "+list(names))
	}
	if names := byReason[sqlmem.SkipDocumentsMoved]; len(names) > 0 {
		why = append(why, "the snapshot is from before documents had a store of their own, which this scope already has: "+list(names))
	}
	if names := byReason[sqlmem.SkipNotATable]; len(names) > 0 {
		why = append(why, "a view, or a table with row security in force, has the name of: "+list(names))
	}
	if names := byReason[sqlmem.SkipColumnsDiffer]; len(names) > 0 {
		why = append(why, "these tables lack a column of the snapshot's: "+list(names))
	}
	return strings.Join(why, "; ")
}
