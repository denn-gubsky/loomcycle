package postgres

import (
	"context"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC HX P3 outbox queries live in internal/store/sqlshared, written once
// for both stores. Enqueue and Claim read before they write, so their
// transactions and locks are opened here.

// OutboundDeliveryEnqueue serialises the enqueues of one tenant on an advisory
// lock: under READ COMMITTED two enqueues could each count the queue below
// the cap and both insert, or each miss the other's idempotency key.
func (s *Store) OutboundDeliveryEnqueue(ctx context.Context, d store.OutboundDelivery, maxPending int) (store.OutboundDelivery, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return store.OutboundDelivery{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('loomcycle/outbound-delivery/' || $1::text, 0))`, d.TenantID); err != nil {
		return store.OutboundDelivery{}, false, err
	}
	row, created, err := sqlshared.OutboundDeliveryEnqueueTx(ctx, sqlshared.PostgresTx(tx), d, maxPending)
	if err != nil || !created {
		return row, created, err
	}
	if err := tx.Commit(ctx); err != nil {
		return store.OutboundDelivery{}, false, err
	}
	return row, true, nil
}

// OutboundDeliveryClaim locks its candidates FOR UPDATE SKIP LOCKED, so a
// concurrent claimer passes over them instead of waiting and then leasing
// them a second time.
func (s *Store) OutboundDeliveryClaim(ctx context.Context, now, leaseUntil time.Time, limit int, share store.OutboundDeliveryShare) ([]store.OutboundDelivery, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	out, err := sqlshared.OutboundDeliveryClaimTx(ctx, sqlshared.PostgresTx(tx), "FOR UPDATE SKIP LOCKED", now, leaseUntil, limit, share)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) OutboundDeliverySettle(ctx context.Context, deliveryID, leaseToken string, st store.OutboundDeliverySettlement) (bool, error) {
	return sqlshared.OutboundDeliverySettle(ctx, s.shared(), deliveryID, leaseToken, st)
}

func (s *Store) OutboundDeliveryGet(ctx context.Context, tenantID, deliveryID string) (store.OutboundDelivery, error) {
	return sqlshared.OutboundDeliveryGet(ctx, s.shared(), tenantID, deliveryID)
}

func (s *Store) OutboundDeliveryList(ctx context.Context, tenantID string, f store.OutboundDeliveryFilter, limit int) ([]store.OutboundDelivery, error) {
	return sqlshared.OutboundDeliveryList(ctx, s.shared(), tenantID, f, limit)
}

func (s *Store) OutboundDeliveryCountPending(ctx context.Context, tenantID string) (int, error) {
	return sqlshared.OutboundDeliveryCountPending(ctx, s.shared(), tenantID)
}

func (s *Store) OutboundDeliveryPurgeFinished(ctx context.Context, before time.Time, limit int) (int, error) {
	return sqlshared.OutboundDeliveryPurgeFinished(ctx, s.shared(), before, limit)
}

func (s *Store) OutboundDeliveryDeleteForUser(ctx context.Context, tenantID, userID string) (int, error) {
	return sqlshared.OutboundDeliveryDeleteForUser(ctx, s.shared(), tenantID, userID)
}

func (s *Store) OutboundDeliveryCountForUser(ctx context.Context, tenantID, userID string) (int, error) {
	return sqlshared.OutboundDeliveryCountForUser(ctx, s.shared(), tenantID, userID)
}
