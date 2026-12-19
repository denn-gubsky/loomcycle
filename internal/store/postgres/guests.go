package postgres

import (
	"context"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// RFC IP guest memberships — the shared-dialect implementation
// (sqlshared/guests.go).

func (s *Store) GuestAdmit(ctx context.Context, a store.GuestAdmission) (store.GuestRow, error) {
	return sqlshared.GuestAdmit(ctx, s.shared(), a)
}

func (s *Store) GuestUpdate(ctx context.Context, tenantID, subject string, p store.GuestPatch) (store.GuestRow, error) {
	return sqlshared.GuestUpdate(ctx, s.shared(), tenantID, subject, p)
}

func (s *Store) GuestEnd(ctx context.Context, tenantID, subject, reason string, at time.Time) (bool, error) {
	return sqlshared.GuestEnd(ctx, s.shared(), tenantID, subject, reason, at)
}

func (s *Store) GuestGet(ctx context.Context, tenantID, subject string) (store.GuestRow, error) {
	return sqlshared.GuestGet(ctx, s.shared(), tenantID, subject)
}

func (s *Store) GuestList(ctx context.Context, tenantID string) ([]store.GuestRow, error) {
	return sqlshared.GuestList(ctx, s.shared(), tenantID)
}

func (s *Store) GuestListByHome(ctx context.Context, homeTenant, homeSubject string) ([]store.GuestRow, error) {
	return sqlshared.GuestListByHome(ctx, s.shared(), homeTenant, homeSubject)
}

func (s *Store) GuestListDue(ctx context.Context, now time.Time, limit int) ([]store.GuestRow, error) {
	return sqlshared.GuestListDue(ctx, s.shared(), now, limit)
}
