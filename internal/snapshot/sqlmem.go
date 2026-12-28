package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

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
	// *sqlmem.RestoreSkippedError says the live scope's own rows are in the way
	// and nothing was written. Idempotent.
	RestoreScope(ctx context.Context, key sqlmem.ScopeKey, dump *sqlmem.ScopeDump) error
}

// captureSqlMem dumps every durable scope into the section shape. A failure on
// any scope aborts the capture (loud, like captureMemory's embedding rule) so an
// operator never ships a silently-partial SQL Memory archive. maxScopeBytes > 0
// caps a single scope's serialized dump (Phase 3f.2): an oversized scope is
// EXCLUDED and recorded in SkippedScopes (not aborted, not silently dropped), so
// one runaway scope can't sink the whole snapshot or blow the envelope cap.
func captureSqlMem(ctx context.Context, snap SqlMemSnapshotter, maxScopeBytes int64) (*SqlMemSection, error) {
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
		dump, err := snap.ExportScope(ctx, k)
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
		if maxScopeBytes > 0 {
			if b, mErr := json.Marshal(sc); mErr == nil && int64(len(b)) > maxScopeBytes {
				sec.SkippedScopes = append(sec.SkippedScopes, SqlMemSkippedScope{
					Tenant: k.Tenant, Scope: k.Scope, ScopeID: k.ScopeID, Bytes: int64(len(b)),
				})
				continue // exclude the oversized scope; recorded above
			}
		}
		sec.Scopes = append(sec.Scopes, sc)
	}
	return sec, nil
}

// restoreSqlMem replays each scope's dump through the manager. A tier mismatch
// skips the whole section (logical dumps don't move across tiers); a per-scope
// failure is a warning, not fatal, so one bad scope can't abort a restore. A
// scope the live rows stand in the way of is reported in SqlMemSkipped as well,
// and never counted as restored.
func restoreSqlMem(ctx context.Context, snap SqlMemSnapshotter, sec *SqlMemSection, result *RestoreResult) {
	target := snap.Tier()
	if sec.Tier != target {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("sqlmem section is tier %q but this host is tier %q; skipped (SQL Memory dumps are tier-specific)", sec.Tier, target))
		return
	}
	// Surface scopes the capture excluded for exceeding the per-scope cap — they
	// are NOT in this snapshot and so are not restored (3f.2).
	for _, sk := range sec.SkippedScopes {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("sqlmem scope %s/%s/%s was SKIPPED at capture (%d bytes exceeded the per-scope cap) — not restored", sk.Tenant, sk.Scope, sk.ScopeID, sk.Bytes))
	}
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
		err := snap.RestoreScope(ctx, key, dump)
		var skipped *sqlmem.RestoreSkippedError
		if errors.As(err, &skipped) {
			entry := SqlMemSkippedRestore{Tenant: sc.Tenant, Scope: sc.Scope, ScopeID: sc.ScopeID}
			for _, t := range skipped.Tables {
				entry.Tables = append(entry.Tables, SqlMemSkippedTable{Name: t.Name, Reason: t.Reason})
			}
			result.SqlMemSkipped = append(result.SqlMemSkipped, entry)
			result.SqlMemScopesSkipped++
			w := entry.warning()
			result.Warnings = append(result.Warnings, w)
			slog.WarnContext(ctx, "snapshot restore: a SQL Memory scope was not restored", "tenant", sc.Tenant, "scope", sc.Scope, "scope_id", sc.ScopeID, "tables", len(entry.Tables), "warning", w)
			continue
		}
		if err != nil {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("sqlmem scope %s/%s/%s: %v", sc.Tenant, sc.Scope, sc.ScopeID, err))
			continue
		}
		result.SqlMemScopesRestored++
	}
}

// SqlMemSkippedRestore is one SQL Memory scope a restore left as it was, with
// the live tables that stood in the way. Nothing of the scope was written.
type SqlMemSkippedRestore struct {
	Tenant  string               `json:"tenant"`
	Scope   string               `json:"scope"`
	ScopeID string               `json:"scope_id"`
	Tables  []SqlMemSkippedTable `json:"tables"`
}

// SqlMemSkippedTable names a live table that stopped its scope's restore.
// Reason is "has_rows" (it holds rows and lacks some of the snapshot's),
// "documents_moved" (the snapshot is from before documents had a store of their
// own, and this scope has one) or "not_a_table" (a view, or a table with row
// security in force, has the name).
type SqlMemSkippedTable struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// maxWarnedTables bounds the tables one warning names; the result lists all.
const maxWarnedTables = 8

func (e SqlMemSkippedRestore) warning() string {
	byReason := map[string][]string{}
	for _, t := range e.Tables {
		byReason[t.Reason] = append(byReason[t.Reason], t.Name)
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
	return fmt.Sprintf("sqlmem scope %s/%s/%s: NOT restored, nothing in it was changed; %s", e.Tenant, e.Scope, e.ScopeID, strings.Join(why, "; "))
}
