package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

func usageMonth(ts time.Time) time.Time {
	y, m, _ := ts.UTC().Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
}

// UsageCounterTotals is the month's tokens per (tenant, user), added up over
// the replicas' counters. A tenant "" among tenants reads every tenant's.
func (s *Store) UsageCounterTotals(ctx context.Context, month time.Time, tenants []string) ([]store.UsageCounterTotal, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT tenant_id, user_id, SUM(tokens)::bigint FROM usage_counters
		 WHERE month = $1 AND ('' = ANY($2::text[]) OR tenant_id = ANY($2::text[]))
		 GROUP BY tenant_id, user_id`, usageMonth(month), tenants)
	if err != nil {
		return nil, fmt.Errorf("usage counter totals: %w", err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByPos[store.UsageCounterTotal])
	if err != nil {
		return nil, fmt.Errorf("usage counter totals: %w", err)
	}
	return out, nil
}

// raiseUsageCountersSQL adds to the ” replica's rows what the ledger holds
// beyond the counters. Both are read by one statement, and a call's ledger row
// and its counter are written by one, so no call is seen in only one of them.
const raiseUsageCountersSQL = `
	WITH ledger AS (
		SELECT tenant_id, user_id, SUM(tokens) AS tokens FROM (
			SELECT tenant_id, COALESCE(user_id,'') AS user_id,
				input_tokens + output_tokens + cache_creation_tokens + cache_read_tokens AS tokens
			FROM token_usage WHERE ts >= $1 AND ts < $2
			UNION ALL
			SELECT tenant_id, user_id,
				input_tokens + output_tokens + cache_creation_tokens + cache_read_tokens
			FROM usage_archive WHERE period_start >= $1 AND period_start < $2
		) u GROUP BY tenant_id, user_id
	), counted AS (
		SELECT tenant_id, user_id, SUM(tokens) AS tokens FROM usage_counters
		WHERE month = $1 GROUP BY tenant_id, user_id
	)
	INSERT INTO usage_counters (month, tenant_id, user_id, replica_id, tokens)
	SELECT $1, l.tenant_id, l.user_id, '', l.tokens - COALESCE(c.tokens, 0)
	FROM ledger l LEFT JOIN counted c USING (tenant_id, user_id)
	WHERE l.tokens > COALESCE(c.tokens, 0)
	ON CONFLICT (month, tenant_id, user_id, replica_id)
	DO UPDATE SET tokens = usage_counters.tokens + EXCLUDED.tokens`

// RaiseUsageCounters compares the month's counters with the ledger and raises
// those that are behind, unless a replica did so less than every ago. It
// returns whether it compared. One replica does it at a time; the others skip.
func (s *Store) RaiseUsageCounters(ctx context.Context, month time.Time, every time.Duration) (bool, error) {
	month = usageMonth(month)
	done := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var mine bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('usage_counters', 0))`).Scan(&mine); err != nil || !mine {
			return err
		}
		var recent bool
		err := tx.QueryRow(ctx,
			`SELECT updated_at > now() - make_interval(secs => $2) FROM usage_counters
			 WHERE month = $1 AND tenant_id = '' AND user_id = '' AND replica_id = ''`,
			month, every.Seconds()).Scan(&recent)
		if recent || (err != nil && !errors.Is(err, pgx.ErrNoRows)) {
			return err
		}
		if _, err := tx.Exec(ctx, raiseUsageCountersSQL, month, month.AddDate(0, 1, 0)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO usage_counters (month, tenant_id, user_id, replica_id) VALUES ($1, '', '', '')
			 ON CONFLICT (month, tenant_id, user_id, replica_id) DO UPDATE SET updated_at = now()`, month); err != nil {
			return err
		}
		// Last month's stay for a replica whose clock is a little behind.
		_, err = tx.Exec(ctx, `DELETE FROM usage_counters WHERE month < $1`, month.AddDate(0, -1, 0))
		done = err == nil
		return err
	})
	if err != nil {
		return false, fmt.Errorf("raise usage counters: %w", err)
	}
	return done, nil
}
