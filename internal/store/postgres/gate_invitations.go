package postgres

import (
	"context"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// RFC IV gate invitations — the shared-dialect implementation
// (sqlshared/gate_invitations.go).

func (s *Store) GateInvitationCreate(ctx context.Context, n store.GateInvitationNew) error {
	return sqlshared.GateInvitationCreate(ctx, s.shared(), n)
}

func (s *Store) GateInvitationGet(ctx context.Context, tenantID, id string) (store.GateInvitationRow, error) {
	return sqlshared.GateInvitationGet(ctx, s.shared(), tenantID, id)
}

func (s *Store) GateInvitationOpen(ctx context.Context, gate, emailNorm string) (store.GateInvitationRow, error) {
	return sqlshared.GateInvitationOpen(ctx, s.shared(), gate, emailNorm)
}

func (s *Store) GateInvitationList(ctx context.Context, tenantID string, all bool) ([]store.GateInvitationRow, error) {
	return sqlshared.GateInvitationList(ctx, s.shared(), tenantID, all)
}

func (s *Store) GateInvitationCountLive(ctx context.Context, tenantID, subject string, now time.Time) (int, error) {
	return sqlshared.GateInvitationCountLive(ctx, s.shared(), tenantID, subject, now)
}

func (s *Store) GateInvitationListExpired(ctx context.Context, now time.Time, limit int) ([]store.GateInvitationRow, error) {
	return sqlshared.GateInvitationListExpired(ctx, s.shared(), now, limit)
}

func (s *Store) GateInvitationEnd(ctx context.Context, tenantID, id string, at time.Time) (bool, error) {
	return sqlshared.GateInvitationEnd(ctx, s.shared(), tenantID, id, at)
}

func (s *Store) GateInvitationDeleteSpent(ctx context.Context, before time.Time) (int, error) {
	return sqlshared.GateInvitationDeleteSpent(ctx, s.shared(), before)
}

func (s *Store) GateInvitationRedeem(ctx context.Context, id string, identity store.UserIdentityRow) ([]store.GateInvitationRow, bool, error) {
	return sqlshared.GateInvitationRedeem(ctx, s.shared(), id, identity)
}
