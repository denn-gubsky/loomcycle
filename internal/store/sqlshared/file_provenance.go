package sqlshared

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// FileProvenance* implements store.FileProvenanceStore for both stores (RFC
// HE F4, RFC HS S1). uploaded_at is the one nullable time: a file that was
// not a person's upload has none.

const fileProvenanceCols = `tenant_id, volume, path, sha256, source, uploaded_by, uploaded_at, media_type, run_id,
	written_by, written_by_run, written_by_agent, created_at, generated, generated_input, generated_by`

func scanFileProvenance(d Dialect, sc Row) (store.FileProvenanceRow, error) {
	var (
		r     store.FileProvenanceRow
		pgAt  *time.Time
		litAt sql.NullInt64
		atDst any = &litAt

		facts, input, by string
	)
	if d == Postgres {
		atDst = &pgAt
	}
	if err := sc.Scan(&r.TenantID, &r.Volume, &r.Path, &r.SHA256, &r.Source, &r.UploadedBy, atDst, &r.MediaType,
		&r.RunID, &r.WrittenBy, &r.WrittenByRun, &r.WrittenByAgent, d.TimeDest(&r.CreatedAt), &facts, &input, &by); err != nil {
		return store.FileProvenanceRow{}, err
	}
	switch {
	case pgAt != nil:
		t := pgAt.UTC()
		r.UploadedAt = &t
	case litAt.Valid:
		t := time.Unix(0, litAt.Int64).UTC()
		r.UploadedAt = &t
	}
	r.CreatedAt = r.CreatedAt.UTC()
	var err error
	r.Generated, err = store.JoinGeneratedRecord(facts, input, by)
	return r, err
}

// FileProvenancePut writes the row, replacing the one at its key.
func FileProvenancePut(ctx context.Context, q Querier, row store.FileProvenanceRow) error {
	if row.Volume == "" || row.Path == "" || row.SHA256 == "" {
		return errors.New("file_provenance: volume, path and sha256 are required")
	}
	d := q.Dialect()
	var at any
	if row.UploadedAt != nil {
		at = d.TimeArg(*row.UploadedAt)
	}
	facts, input, err := row.Generated.Split()
	if err != nil {
		return fmt.Errorf("file_provenance put: %w", err)
	}
	by := ""
	if row.Generated != nil {
		by = row.Generated.By
	}
	_, err = q.Exec(ctx, `INSERT INTO file_provenance (`+fileProvenanceCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (tenant_id, volume, path) DO UPDATE SET
			sha256 = excluded.sha256, source = excluded.source, uploaded_by = excluded.uploaded_by,
			uploaded_at = excluded.uploaded_at, media_type = excluded.media_type, run_id = excluded.run_id,
			written_by = excluded.written_by, written_by_run = excluded.written_by_run,
			written_by_agent = excluded.written_by_agent, created_at = excluded.created_at,
			generated = excluded.generated, generated_input = excluded.generated_input,
			generated_by = excluded.generated_by`,
		row.TenantID, row.Volume, row.Path, row.SHA256, row.Source, row.UploadedBy, at, row.MediaType, row.RunID,
		row.WrittenBy, row.WrittenByRun, row.WrittenByAgent, d.TimeArg(time.Now().UTC()), facts, input, by)
	if err != nil {
		return fmt.Errorf("file_provenance put: %w", err)
	}
	return nil
}

// FileProvenanceGet returns *store.ErrNotFound on a miss.
func FileProvenanceGet(ctx context.Context, q Querier, tenantID, volume, path string) (store.FileProvenanceRow, error) {
	r, err := scanFileProvenance(q.Dialect(), q.QueryRow(ctx,
		`SELECT `+fileProvenanceCols+` FROM file_provenance WHERE tenant_id = ? AND volume = ? AND path = ?`,
		tenantID, volume, path))
	if err != nil {
		return store.FileProvenanceRow{}, NotFound(err, "file_provenance", volume+":"+path)
	}
	return r, nil
}

// FileProvenanceDelete removes the row at path and, with under, every row
// below it. The prefix is compared with substr, not LIKE: SQLite's LIKE folds
// ASCII case, which would reach "Docs/" from "docs".
func FileProvenanceDelete(ctx context.Context, q Querier, tenantID, volume, path string, under bool) (int, error) {
	var (
		n   int64
		err error
	)
	switch {
	case under && path == "":
		n, err = q.Exec(ctx, `DELETE FROM file_provenance WHERE tenant_id = ? AND volume = ?`, tenantID, volume)
	case under:
		prefix := path + "/"
		n, err = q.Exec(ctx, `DELETE FROM file_provenance WHERE tenant_id = ? AND volume = ?
			AND (path = ? OR substr(path, 1, length(CAST(? AS TEXT))) = ?)`, tenantID, volume, path, prefix, prefix)
	default:
		n, err = q.Exec(ctx, `DELETE FROM file_provenance WHERE tenant_id = ? AND volume = ? AND path = ?`, tenantID, volume, path)
	}
	if err != nil {
		return 0, fmt.Errorf("file_provenance delete: %w", err)
	}
	return int(n), nil
}

// FileProvenanceDeleteSessionInbox removes a chat inbox's rows in any tenant.
// The primary key leads with tenant_id, so this scans the table; it runs
// once per removed session inbox.
func FileProvenanceDeleteSessionInbox(ctx context.Context, q Querier, sessionID string) (int, error) {
	if sessionID == "" {
		return 0, nil // "inbox:session:" names no chat
	}
	n, err := q.Exec(ctx, `DELETE FROM file_provenance WHERE volume = ?`, store.FileProvenanceSessionInboxVolume(sessionID))
	if err != nil {
		return 0, fmt.Errorf("file_provenance delete session inbox: %w", err)
	}
	return int(n), nil
}

// FileProvenanceCountSubject counts the tenant's rows naming subject.
func FileProvenanceCountSubject(ctx context.Context, q Querier, tenantID, subject string) (int, error) {
	if subject == "" {
		return 0, nil // an empty column names nobody
	}
	var n int64
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM file_provenance WHERE tenant_id = ? AND (uploaded_by = ? OR written_by = ? OR generated_by = ?)`,
		tenantID, subject, subject, subject).Scan(&n); err != nil {
		return 0, fmt.Errorf("file_provenance count: %w", err)
	}
	return int(n), nil
}

// FileProvenanceClearSubject clears subject from the tenant's rows in one
// statement, so a row naming it in both columns is cleared and counted once.
// What was asked for a generated file goes only with the person who asked: a
// row that names another as the one who asked keeps it.
func FileProvenanceClearSubject(ctx context.Context, q Querier, tenantID, subject string) (int, error) {
	if subject == "" {
		return 0, nil
	}
	n, err := q.Exec(ctx, `UPDATE file_provenance SET
			uploaded_by = CASE WHEN uploaded_by = ? THEN '' ELSE uploaded_by END,
			written_by  = CASE WHEN written_by  = ? THEN '' ELSE written_by END,
			generated_input = CASE WHEN generated_by = ? THEN '' ELSE generated_input END,
			generated_by    = CASE WHEN generated_by = ? THEN '' ELSE generated_by END
		WHERE tenant_id = ? AND (uploaded_by = ? OR written_by = ? OR generated_by = ?)`,
		subject, subject, subject, subject, tenantID, subject, subject, subject)
	if err != nil {
		return 0, fmt.Errorf("file_provenance clear subject: %w", err)
	}
	return int(n), nil
}
