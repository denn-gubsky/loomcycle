package postgres

import (
	"context"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC HE F4 / RFC HS S1 file_provenance queries live in
// internal/store/sqlshared, written once for both stores.

func (s *Store) FileProvenancePut(ctx context.Context, row store.FileProvenanceRow) error {
	return sqlshared.FileProvenancePut(ctx, s.shared(), row)
}

func (s *Store) FileProvenanceGet(ctx context.Context, tenantID, volume, path string) (store.FileProvenanceRow, error) {
	return sqlshared.FileProvenanceGet(ctx, s.shared(), tenantID, volume, path)
}

func (s *Store) FileProvenanceDelete(ctx context.Context, tenantID, volume, path string, under bool) (int, error) {
	return sqlshared.FileProvenanceDelete(ctx, s.shared(), tenantID, volume, path, under)
}

func (s *Store) FileProvenanceDeleteSessionInbox(ctx context.Context, sessionID string) (int, error) {
	return sqlshared.FileProvenanceDeleteSessionInbox(ctx, s.shared(), sessionID)
}

func (s *Store) FileProvenanceCountSubject(ctx context.Context, tenantID, subject string) (int, error) {
	return sqlshared.FileProvenanceCountSubject(ctx, s.shared(), tenantID, subject)
}

func (s *Store) FileProvenanceClearSubject(ctx context.Context, tenantID, subject string) (int, error) {
	return sqlshared.FileProvenanceClearSubject(ctx, s.shared(), tenantID, subject)
}
