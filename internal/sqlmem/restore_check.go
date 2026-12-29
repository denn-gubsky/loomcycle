package sqlmem

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
)

// restore_check.go decides whether a dump may be restored into a scope that
// already exists, before anything is written.
//
// THE RULE. A scope is restored whole or not at all. Each table of the dump must
// be missing or empty in the live scope (its rows are loaded), or already hold
// every row the dump has for it (there is nothing to load). One table that holds
// rows but lacks some of the dump's stops the whole scope: loading only the
// tables that happen to be empty would bring back tags and links whose documents
// are still missing, and merging rows into a table in use could join two states
// that never existed together.
//
// The second case is what keeps a restore repeatable: a restore that stopped
// between two parts of a scope finds the first part complete and goes on, and a
// second restore of the same snapshot has nothing to do.

// Reasons a table stops its scope's restore.
const (
	// SkipHasRows: the live table holds rows and lacks some of the snapshot's.
	SkipHasRows = "has_rows"
	// SkipDocumentsMoved: the snapshot is from before documents had a plane of
	// their own and the live scope already has one, so the table's rows would
	// land where nothing reads them.
	SkipDocumentsMoved = "documents_moved"
	// SkipNotATable: a view, or a table with row security in force, holds the
	// table's name. It is not read, because reading it runs what its author wrote.
	SkipNotATable = "not_a_table"
	// SkipColumnsDiffer: the live table lacks a column of the snapshot's, so the
	// snapshot's rows fit in it neither now nor after it is emptied.
	SkipColumnsDiffer = "columns_differ"
)

// restoreScopeTimeout bounds one scope's restore, the comparison included. The
// scope's agent wrote what is compared (a huge table, a lock held open), so no
// scope may hold up the others without end. A snapshot holds at most 512 MB, all
// scopes together.
const restoreScopeTimeout = 30 * time.Minute

// exportScopeTimeout bounds one scope's export for the same reason. It is
// shorter: an export only reads, once, and its caller is waiting for the answer.
const exportScopeTimeout = 2 * time.Minute

// ErrExportStopped is ExportScope's answer for a scope that took longer than
// exportScopeTimeout. The other scopes can still be exported.
var ErrExportStopped = errors.New("sqlmem: the scope's export was stopped")

// RestorePartialError is RestoreScope's answer when it failed after it had begun
// to commit: the scope may hold part of the dump.
type RestorePartialError struct{ Err error }

func (e *RestorePartialError) Error() string {
	return "sqlmem: the scope may be partly restored: " + e.Err.Error()
}

func (e *RestorePartialError) Unwrap() error { return e.Err }

// restoreRowError is a dumped row the engine refused.
type restoreRowError struct {
	table string
	err   error
}

func (e *restoreRowError) Error() string {
	return fmt.Sprintf("sqlmem: restore insert into %q: %s", e.table, e.err)
}

func (e *restoreRowError) Unwrap() error { return e.err }

// RestoreFailure is what may be logged of a failed restore: the engine's code (a
// SQLSTATE, or "sqlite N") and the table, each "" when not known. An engine's error
// text can quote a row's values, which belong to the scope's tenant.
func RestoreFailure(err error) (code, table string) {
	var pe *pgconn.PgError
	var se *sqlite.Error
	switch {
	case errors.As(err, &pe):
		code, table = pe.Code, pe.TableName
	case errors.As(err, &se):
		code = fmt.Sprintf("sqlite %d", se.Code())
	case errors.Is(err, context.DeadlineExceeded):
		code = "deadline"
	}
	var row *restoreRowError
	if errors.As(err, &row) {
		table = row.table
	}
	return code, table
}

// SkippedTable is one table that stopped its scope's restore, and why.
type SkippedTable struct {
	Name   string
	Reason string
}

// RestoreSkippedError is RestoreScope's answer when the live scope's own rows
// stand in the way: nothing of the scope was restored.
type RestoreSkippedError struct{ Tables []SkippedTable }

func (e *RestoreSkippedError) Error() string {
	names := make([]string, len(e.Tables))
	for i, t := range e.Tables {
		names[i] = t.Name + " (" + t.Reason + ")"
	}
	return "sqlmem: scope not restored, its own rows stand: " + strings.Join(names, ", ")
}

// tableState is what a live table holds compared with a dump's.
type tableState int

const (
	tableAbsent tableState = iota
	tableEmpty
	tableSame     // exactly the dump's rows
	tableSuperset // every row of the dump, and others
	tableDiffers  // rows, but not every row of the dump
	tableBlocked  // something that is not an ordinary table has the name
	tableMisfit   // it lacks a column of the dump's
)

// inTheWay is the reason the state stops the scope's restore, "" if it does not.
func (s tableState) inTheWay() string {
	switch s {
	case tableDiffers:
		return SkipHasRows
	case tableBlocked:
		return SkipNotATable
	case tableMisfit:
		return SkipColumnsDiffer
	}
	return ""
}

// loadable reports whether the dump's rows are to be inserted.
func (s tableState) loadable() bool { return s == tableAbsent || s == tableEmpty }

// planRestore checks the dump against the live scope and returns its agent-plane
// and document-plane parts (doc is nil for a dump without a document part). It
// writes and creates nothing. A *RestoreSkippedError names every table in the way.
func (m *Manager) planRestore(ctx context.Context, key ScopeKey, dump *ScopeDump) (agent, doc *ScopeDump, err error) {
	agentKey := key.wholeScope()
	docKey := key
	docKey.plane = planeDoc
	agent = dump
	if tail := dump.DocTail; tail != nil {
		if tail.DDL < 0 || tail.PostDDL < 0 || tail.Tables < 0 ||
			tail.DDL > len(dump.DDL) || tail.PostDDL > len(dump.PostDDL) || tail.Tables > len(dump.Tables) {
			return nil, nil, fmt.Errorf("sqlmem: the dump's document part does not fit the dump")
		}
		d, p, t := len(dump.DDL)-tail.DDL, len(dump.PostDDL)-tail.PostDDL, len(dump.Tables)-tail.Tables
		agent = &ScopeDump{DDL: dump.DDL[:d], PostDDL: dump.PostDDL[:p], Tables: dump.Tables[:t]}
		doc = &ScopeDump{DDL: dump.DDL[d:], PostDDL: dump.PostDDL[p:], Tables: dump.Tables[t:]}
	}
	split, err := m.backend.isSplit(ctx, docKey)
	if err != nil {
		return nil, nil, err
	}

	var skipped []SkippedTable
	states, err := m.backend.tableStates(ctx, agentKey, agent.Tables)
	if err != nil {
		return nil, nil, err
	}
	for i, t := range agent.Tables {
		if why := states[i].inTheWay(); why != "" {
			skipped = append(skipped, SkippedTable{t.Name, why})
		}
	}
	switch {
	case doc != nil:
		docStates, err := m.backend.tableStates(ctx, docKey, doc.Tables)
		if err != nil {
			return nil, nil, err
		}
		// Until the scope is split its live documents are on the agent plane, and
		// restoring the document plane records the split, after which they are
		// never read again. Only an exact copy may be left behind like that.
		left := make([]tableState, len(doc.Tables))
		if !split {
			if left, err = m.backend.tableStates(ctx, agentKey, doc.Tables); err != nil {
				return nil, nil, err
			}
		}
		for i, t := range doc.Tables {
			why := docStates[i].inTheWay()
			if why == "" {
				why = left[i].inTheWay()
			}
			if why == "" && left[i] == tableSuperset {
				why = SkipHasRows
			}
			if why != "" {
				skipped = append(skipped, SkippedTable{t.Name, why})
			}
		}
	case split:
		// A dump from before the split restores into the agent plane. In a scope
		// that already has its document plane, a document table put there is
		// dropped unread at the next use, so its rows must already be on the
		// document plane, and are then not written again.
		docStates, err := m.backend.tableStates(ctx, docKey, agent.Tables)
		if err != nil {
			return nil, nil, err
		}
		var tables []TableDump
		for i, t := range agent.Tables {
			switch st := docStates[i]; {
			case st == tableAbsent:
				tables = append(tables, t)
			case st.inTheWay() != "":
				skipped = append(skipped, SkippedTable{t.Name, st.inTheWay()})
			case st == tableEmpty && len(t.Rows) > 0:
				skipped = append(skipped, SkippedTable{t.Name, SkipDocumentsMoved})
			}
		}
		agent = &ScopeDump{DDL: agent.DDL, PostDDL: agent.PostDDL, Tables: tables}
	}
	if len(skipped) > 0 {
		return nil, nil, &RestoreSkippedError{Tables: skipped}
	}
	return agent, doc, nil
}

// rowSet is a dump table's rows as a multiset, to tick off against live rows.
type rowSet struct {
	want  map[[sha256.Size]byte]int
	total int // rows not yet ticked off
}

// rowKey identifies a row by its values as a snapshot writes them, so a dump
// that went through JSON and a row just read compare equal. false when a value
// has no JSON form, which no dump can hold.
func rowKey(row []any) ([sha256.Size]byte, bool) {
	b, err := json.Marshal(row)
	if err != nil {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256(b), true
}

func newRowSet(rows [][]any) (*rowSet, error) {
	s := &rowSet{want: make(map[[sha256.Size]byte]int, len(rows)), total: len(rows)}
	for _, r := range rows {
		k, ok := rowKey(r)
		if !ok {
			return nil, fmt.Errorf("sqlmem: a row of the dump holds a value with no JSON form")
		}
		s.want[k]++
	}
	return s, nil
}

// tick removes one row equal to row from the set, and reports whether it held one.
func (s *rowSet) tick(row []any) bool {
	k, ok := rowKey(row)
	if !ok || s.want[k] == 0 {
		return false
	}
	s.want[k]--
	s.total--
	return true
}

// stateFor is the state of a live table of liveRows rows once every live row
// has been ticked off a set of dumpRows rows with missing left over.
func stateFor(liveRows int64, dumpRows, missing int) tableState {
	switch {
	case missing > 0:
		return tableDiffers
	case liveRows == int64(dumpRows):
		return tableSame
	default:
		return tableSuperset
	}
}

// planeReader is satisfied by *sql.DB and *sql.Tx.
type planeReader interface {
	queryer
	rowQueryer
}
