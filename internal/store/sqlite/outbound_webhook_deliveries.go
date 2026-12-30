package sqlite

import (
	"context"
	"database/sql"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// The RFC HX P3 outbox queries live in internal/store/sqlshared, written once
// for both stores. Enqueue and Claim read before they write, so they run in a
// write transaction (immediateTx): BEGIN IMMEDIATE holds the write lock from
// the first read, which is what makes the cap, the idempotency key and a claim
// exclusive.

func (s *Store) OutboundDeliveryEnqueue(ctx context.Context, d store.OutboundDelivery, maxPending int) (store.OutboundDelivery, bool, error) {
	var (
		row     store.OutboundDelivery
		created bool
	)
	err := s.immediateTx(ctx, func(conn *sql.Conn) error {
		var err error
		row, created, err = sqlshared.OutboundDeliveryEnqueueTx(ctx, sqlshared.SQLiteConn(conn), d, maxPending)
		return err
	})
	if err != nil {
		return store.OutboundDelivery{}, false, err
	}
	return row, created, nil
}

func (s *Store) OutboundDeliveryClaim(ctx context.Context, now, leaseUntil time.Time, limit int, share store.OutboundDeliveryShare) ([]store.OutboundDelivery, error) {
	var out []store.OutboundDelivery
	err := s.immediateTx(ctx, func(conn *sql.Conn) error {
		var err error
		out, err = sqlshared.OutboundDeliveryClaimTx(ctx, sqlshared.SQLiteConn(conn), "", now, leaseUntil, limit, share)
		return err
	})
	if err != nil {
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
