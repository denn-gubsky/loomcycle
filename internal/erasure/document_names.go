package erasure

import (
	"context"
	"encoding/json"
)

// A shared document's history says who wrote, deleted, ruled on, annotated or
// released what. The document is the tenant's and stays; the subject's name is
// cleared from it. A user's own scope goes whole with the user, so what is left
// is their name in the tenant's, agents' and other users' scopes.

// documentNamesPlane is the plane key in the report and the result. It counts
// names: a row naming the subject in two columns counts twice.
const documentNamesPlane = "document_actor_names"

// ErasedName stands for the subject in a revision log. The other columns go
// empty, but a document linked to another copy before links were rows of their
// own acts as the first writer on record: an empty name there would hand the
// link to the next writer, who never made it.
const ErasedName = "[erased]"

// rulerNone is how a ruling with nobody to name is recorded.
const rulerNone = "operator"

// documentNameStmts are the statements that clear subject, one per column.
func documentNameStmts(subject string) ([]docPlaneStmt, error) {
	clearTo := func(table, column, stored string, to any) docPlaneStmt {
		return docPlaneStmt{table: table,
			count:     `SELECT COUNT(*) FROM ` + table + ` WHERE ` + column + ` = ?`,
			countArgs: []any{stored},
			clear:     `UPDATE ` + table + ` SET ` + column + ` = ? WHERE ` + column + ` = ?`,
			clearArgs: []any{to, stored}}
	}
	toNull := func(table, column string) docPlaneStmt {
		return docPlaneStmt{table: table,
			count:     `SELECT COUNT(*) FROM ` + table + ` WHERE ` + column + ` = ?`,
			countArgs: []any{subject},
			clear:     `UPDATE ` + table + ` SET ` + column + ` = NULL WHERE ` + column + ` = ?`,
			clearArgs: []any{subject}}
	}
	// What a bulk ruling replaced is kept as JSON for its revert, which would
	// otherwise write the name back.
	was, err := json.Marshal("operator:" + subject)
	if err != nil {
		return nil, err
	}
	prior := `"ruled_by":` + string(was)
	return []docPlaneStmt{
		clearTo("chunk_revisions", "actor", subject, ErasedName),
		toNull("documents", "deleted_by"),
		toNull("chunks", "deleted_by"),
		toNull("chunk_edges", "actor"),
		clearTo("chunk_edges", "ruled_by", "operator:"+subject, rulerNone),
		clearTo("chunk_annotations", "written_by", "principal:"+subject, rulerNone),
		toNull("statement_rulings", "actor"),
		clearTo("statement_rulings", "ruled_by", "operator:"+subject, rulerNone),
		{table: "statement_ruling_items",
			count:     `SELECT COUNT(*) FROM statement_ruling_items WHERE replace(prior, ?, '') <> prior`,
			countArgs: []any{prior},
			clear:     `UPDATE statement_ruling_items SET prior = replace(prior, ?, ?) WHERE replace(prior, ?, '') <> prior`,
			clearArgs: []any{prior, `"ruled_by":"` + rulerNone + `"`, prior}},
		toNull("document_releases", "actor"),
		toNull("ontology_releases", "actor"),
		// A lease of the subject's ends as a release of it does.
		{table: "document_leases",
			count:     `SELECT COUNT(*) FROM document_leases WHERE owner = ?`,
			countArgs: []any{"principal:" + subject},
			clear:     `UPDATE document_leases SET owner = '', expires_at = 0 WHERE owner = ?`,
			clearArgs: []any{"principal:" + subject}},
	}, nil
}

// documentNameRows counts (clear false) or clears (clear true) the names.
func (s *Service) documentNameRows(ctx context.Context, tenant, subject string, clear bool) (int, error) {
	stmts, err := documentNameStmts(subject)
	if err != nil {
		return 0, err
	}
	return s.docPlaneSweep(ctx, tenant, clear, stmts)
}

// releaseRowNamesPlane is the Retained key for names inside release copies.
const releaseRowNamesPlane = "document_release_actor_names"

const retainedReleaseRowNames = "%d recorded row(s) of document releases name this subject as who wrote or deleted the row. " +
	"A release is a record of the content as it was and is not edited for a name; the operator's purge of the document, " +
	"with its releases, removes them."

// releaseRowNames counts the release rows whose copy names subject as its actor.
func (s *Service) releaseRowNames(ctx context.Context, tenant, subject string) (int, error) {
	var where string
	var args []any
	for _, f := range []struct{ column, value string }{
		{"actor", subject}, {"deleted_by", subject}, {"ruled_by", "operator:" + subject},
	} {
		v, err := json.Marshal(f.value)
		if err != nil {
			return 0, err
		}
		if where != "" {
			where += " OR "
		}
		where += "replace(row_json, ?, '') <> row_json"
		args = append(args, `"`+f.column+`":`+string(v))
	}
	var stmts []docPlaneStmt
	for _, table := range []string{"document_release_rows", "document_release_edges"} {
		stmts = append(stmts, docPlaneStmt{table: table, count: `SELECT COUNT(*) FROM ` + table + ` WHERE ` + where, countArgs: args})
	}
	return s.docPlaneSweep(ctx, tenant, false, stmts)
}
