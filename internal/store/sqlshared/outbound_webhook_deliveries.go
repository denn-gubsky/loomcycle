package sqlshared

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// OutboundDelivery* implements store.OutboundDeliveryStore for both stores
// (RFC HX P3): the outbox of outbound webhook sends. Enqueue and Claim read
// before they write, so the backends open their transactions themselves (a
// Postgres advisory lock or FOR UPDATE SKIP LOCKED, SQLite BEGIN IMMEDIATE)
// and run the *Tx halves here inside them.
//
// lease_until and finished_at are NOT NULL, with the unix epoch standing for
// "none": TimeDest scans only NOT NULL columns, and an epoch lease compares
// as lapsed in the claim's lease_until <= now with no IS NULL branch. A zero
// time.Time is written as the epoch and read back as zero.

const outboundDeliveryCols = `delivery_id, tenant_id, user_id, run_id, root_run_id, name, scope, scope_id, def_id, mode,
	params, body, state, attempts, max_attempts, next_attempt_at, expires_at, lease_token, lease_until,
	last_status, last_error, created_at, finished_at, idempotency_key`

// outboundDeliveryListMax caps one page of OutboundDeliveryList, so a caller's
// limit cannot make one read return a tenant's whole history.
const outboundDeliveryListMax = 1000

var outboundEpoch = time.Unix(0, 0).UTC()

// outboundTimeArg binds t, the epoch for a zero time.
func outboundTimeArg(d Dialect, t time.Time) any {
	if t.IsZero() {
		return d.TimeArg(outboundEpoch)
	}
	return d.TimeArg(t)
}

// outboundUnzero reads the epoch back as a zero time.
func outboundUnzero(t *time.Time) {
	if t.Equal(outboundEpoch) {
		*t = time.Time{}
	}
}

func scanOutboundDelivery(d Dialect, r Row) (store.OutboundDelivery, error) {
	var (
		out          store.OutboundDelivery
		params, body string
	)
	err := r.Scan(&out.DeliveryID, &out.TenantID, &out.UserID, &out.RunID, &out.RootRunID, &out.Name, &out.Scope,
		&out.ScopeID, &out.DefID, &out.Mode, &params, &body, &out.State, &out.Attempts, &out.MaxAttempts,
		d.TimeDest(&out.NextAttemptAt), d.TimeDest(&out.ExpiresAt), &out.LeaseToken, d.TimeDest(&out.LeaseUntil),
		&out.LastStatus, &out.LastError, d.TimeDest(&out.CreatedAt), d.TimeDest(&out.FinishedAt), &out.IdempotencyKey)
	if err != nil {
		return store.OutboundDelivery{}, err
	}
	if params != "" {
		out.Params = []byte(params)
	}
	if body != "" {
		out.Body = []byte(body)
	}
	outboundUnzero(&out.LeaseUntil)
	outboundUnzero(&out.FinishedAt)
	return out, nil
}

func queryOutboundDeliveries(ctx context.Context, q Querier, query string, args ...any) ([]store.OutboundDelivery, error) {
	d := q.Dialect()
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.OutboundDelivery
	for rows.Next() {
		r, err := scanOutboundDelivery(d, rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// storableText reports whether b can be kept in a TEXT column on both
// engines: Postgres refuses invalid UTF-8 and the NUL byte, SQLite would keep
// them, and the two stores must accept the same bodies.
func storableText(b []byte) bool {
	return utf8.Valid(b) && !strings.ContainsRune(string(b), 0)
}

func validOutboundDelivery(d store.OutboundDelivery) error {
	if d.DeliveryID == "" || d.Name == "" || d.DefID == "" {
		return errors.New("outbound_delivery: delivery_id, name and def_id are required")
	}
	if err := store.ValidateOutboundWebhookScope(d.Scope, d.ScopeID); err != nil {
		return err
	}
	if d.Mode != store.OutboundDeliveryModeSend && d.Mode != store.OutboundDeliveryModeChannel {
		return fmt.Errorf("outbound_delivery: mode must be %q or %q, not %q",
			store.OutboundDeliveryModeSend, store.OutboundDeliveryModeChannel, d.Mode)
	}
	if d.MaxAttempts < 1 {
		return errors.New("outbound_delivery: max_attempts must be at least 1")
	}
	if d.ExpiresAt.IsZero() {
		return errors.New("outbound_delivery: expires_at is required")
	}
	// Bodies are TEXT on both engines: the caller sends JSON it has already
	// checked to be valid UTF-8, so this refuses only a caller's bug.
	if !storableText(d.Body) || !storableText(d.Params) {
		return errors.New("outbound_delivery: body and params must be UTF-8 text without NUL bytes")
	}
	return nil
}

// OutboundDeliveryEnqueueTx is OutboundDeliveryEnqueue inside a transaction
// the backend opened so that no other enqueue of the same tenant runs between
// its reads and its insert (the cap and the idempotency key both depend on
// that).
func OutboundDeliveryEnqueueTx(ctx context.Context, tx Querier, d store.OutboundDelivery, maxPending int) (store.OutboundDelivery, bool, error) {
	if err := validOutboundDelivery(d); err != nil {
		return store.OutboundDelivery{}, false, err
	}
	dl := tx.Dialect()
	existing, err := scanOutboundDelivery(dl, tx.QueryRow(ctx,
		`SELECT `+outboundDeliveryCols+` FROM outbound_webhook_deliveries WHERE delivery_id = ?`, d.DeliveryID))
	switch {
	case err == nil && existing.TenantID == d.TenantID:
		return existing, false, nil
	case err == nil:
		// The id is global; another tenant's row is neither returned nor
		// replaced.
		return store.OutboundDelivery{}, false, &store.ErrConflict{Kind: "outbound_delivery", ID: d.DeliveryID}
	case !IsNoRows(err):
		return store.OutboundDelivery{}, false, err
	}
	if d.IdempotencyKey != "" {
		existing, err := scanOutboundDelivery(dl, tx.QueryRow(ctx, `SELECT `+outboundDeliveryCols+`
			FROM outbound_webhook_deliveries
			WHERE tenant_id = ? AND root_run_id = ? AND name = ? AND idempotency_key = ?`,
			d.TenantID, d.RootRunID, d.Name, d.IdempotencyKey))
		if err == nil {
			return existing, false, nil
		}
		if !IsNoRows(err) {
			return store.OutboundDelivery{}, false, err
		}
	}
	if maxPending > 0 {
		n, err := OutboundDeliveryCountPending(ctx, tx, d.TenantID)
		if err != nil {
			return store.OutboundDelivery{}, false, err
		}
		if n >= maxPending {
			return store.OutboundDelivery{}, false, store.ErrOutboundQueueFull
		}
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now().UTC()
	}
	if d.NextAttemptAt.IsZero() {
		d.NextAttemptAt = d.CreatedAt
	}
	d.State = store.OutboundDeliveryQueued
	d.Attempts, d.LastStatus, d.LastError = 0, 0, ""
	d.LeaseToken, d.LeaseUntil, d.FinishedAt = "", time.Time{}, time.Time{}
	_, err = tx.Exec(ctx, `INSERT INTO outbound_webhook_deliveries (`+outboundDeliveryCols+`)
		VALUES (`+Placeholders(24)+`)`,
		d.DeliveryID, d.TenantID, d.UserID, d.RunID, d.RootRunID, d.Name, d.Scope, d.ScopeID, d.DefID, d.Mode,
		string(d.Params), string(d.Body), d.State, d.Attempts, d.MaxAttempts, dl.TimeArg(d.NextAttemptAt),
		dl.TimeArg(d.ExpiresAt), d.LeaseToken, outboundTimeArg(dl, d.LeaseUntil), d.LastStatus, d.LastError,
		dl.TimeArg(d.CreatedAt), outboundTimeArg(dl, d.FinishedAt), d.IdempotencyKey)
	if IsUniqueViolation(err) {
		return store.OutboundDelivery{}, false, &store.ErrConflict{Kind: "outbound_delivery", ID: d.DeliveryID}
	}
	if err != nil {
		return store.OutboundDelivery{}, false, fmt.Errorf("outbound_delivery insert: %w", err)
	}
	return d, true, nil
}

// newOutboundLeaseToken is a fresh token per claimed row. It names the claim,
// not the claimer (see store.NewChannelHookLease): a worker whose lease lapsed
// and whose row was claimed again must fail the settle the new holder passes.
func newOutboundLeaseToken() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "owl_" + hex.EncodeToString(buf[:]), nil
}

// OutboundDeliveryClaimTx is OutboundDeliveryClaim inside a transaction the
// backend opened. lockSuffix is appended to the candidate read: Postgres
// passes "FOR UPDATE SKIP LOCKED" so a concurrent claimer passes over the
// rows this one is leasing; SQLite passes "" and relies on BEGIN IMMEDIATE.
func OutboundDeliveryClaimTx(ctx context.Context, tx Querier, lockSuffix string, now, leaseUntil time.Time, limit int, share store.OutboundDeliveryShare) ([]store.OutboundDelivery, error) {
	if limit <= 0 {
		return nil, nil
	}
	if share.PerTenant <= 0 {
		cands, err := outboundClaimCandidates(ctx, tx, lockSuffix, now, limit, nil)
		if err != nil {
			return nil, err
		}
		out := make([]store.OutboundDelivery, 0, len(cands))
		for _, c := range cands {
			row, err := outboundLease(ctx, tx, c.id, leaseUntil)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
		return out, nil
	}
	// A later read must not return a row this claim has just leased.
	if !leaseUntil.After(now) {
		return nil, errors.New("outbound_delivery claim: with a per-tenant share, lease_until must be after now")
	}
	held := make(map[string]int, len(share.InFlight))
	for tenant, n := range share.InFlight {
		held[tenant] = n
	}
	var out []store.OutboundDelivery
	// First one row for each tenant that holds none, then up to the bound.
	// Without the first pass, tenants with old backlogs would take back every
	// slot they free, and a newcomer would wait for the backlogs to end.
	for _, bound := range []int{1, share.PerTenant} {
		for len(out) < limit {
			var full []string
			for tenant, n := range held {
				if n >= bound {
					full = append(full, tenant)
				}
			}
			want := limit - len(out)
			cands, err := outboundClaimCandidates(ctx, tx, lockSuffix, now, want, full)
			if err != nil {
				return nil, err
			}
			passedOver := false
			for _, c := range cands {
				if held[c.tenant] >= bound {
					passedOver = true
					continue
				}
				row, err := outboundLease(ctx, tx, c.id, leaseUntil)
				if err != nil {
					return nil, err
				}
				held[c.tenant]++
				out = append(out, row)
			}
			// Read again only when a tenant that reached its bound here may
			// have hidden another's rows. Each such read leaves out at least
			// one tenant more, and took a row of it, so there are at most
			// limit+1 a pass.
			if !passedOver || len(cands) < want {
				break
			}
		}
	}
	return out, nil
}

type outboundCandidate struct{ id, tenant string }

// outboundClaimCandidates reads up to limit due, unleased rows, oldest first,
// of every tenant but those in except.
func outboundClaimCandidates(ctx context.Context, tx Querier, lockSuffix string, now time.Time, limit int, except []string) ([]outboundCandidate, error) {
	dl := tx.Dialect()
	args := []any{store.OutboundDeliveryQueued, dl.TimeArg(now), dl.TimeArg(now)}
	not := ""
	if len(except) > 0 {
		not = ` AND tenant_id NOT IN (` + Placeholders(len(except)) + `)`
		for _, tenant := range except {
			args = append(args, tenant)
		}
	}
	rows, err := tx.Query(ctx, `SELECT delivery_id, tenant_id FROM outbound_webhook_deliveries
		WHERE state = ? AND next_attempt_at <= ? AND lease_until <= ?`+not+`
		ORDER BY next_attempt_at, delivery_id LIMIT ? `+lockSuffix, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("outbound_delivery claim select: %w", err)
	}
	// Read out before the updates: a pgx connection runs one statement at a
	// time.
	defer rows.Close()
	var out []outboundCandidate
	for rows.Next() {
		var c outboundCandidate
		if err := rows.Scan(&c.id, &c.tenant); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// outboundLease leases one candidate under a fresh token.
func outboundLease(ctx context.Context, tx Querier, id string, leaseUntil time.Time) (store.OutboundDelivery, error) {
	token, err := newOutboundLeaseToken()
	if err != nil {
		return store.OutboundDelivery{}, err
	}
	dl := tx.Dialect()
	row, err := scanOutboundDelivery(dl, tx.QueryRow(ctx, `UPDATE outbound_webhook_deliveries
		SET lease_token = ?, lease_until = ? WHERE delivery_id = ? RETURNING `+outboundDeliveryCols,
		token, dl.TimeArg(leaseUntil), id))
	if err != nil {
		return store.OutboundDelivery{}, fmt.Errorf("outbound_delivery claim %s: %w", id, err)
	}
	return row, nil
}

// settleText makes last_error storable whatever a remote answered: a settle
// refused for its bytes would leave the row leased, to be claimed and sent
// again.
func settleText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\x00", "")
}

// OutboundDeliverySettle records one attempt's outcome, as a compare-and-set
// on (delivery_id, lease_token, state queued).
func OutboundDeliverySettle(ctx context.Context, q Querier, deliveryID, leaseToken string, s store.OutboundDeliverySettlement) (bool, error) {
	terminal := store.OutboundDeliveryTerminal(s.State)
	if !terminal && s.State != store.OutboundDeliveryQueued {
		return false, fmt.Errorf("outbound_delivery settle: unknown state %q", s.State)
	}
	if s.Attempts < 0 {
		return false, errors.New("outbound_delivery settle: attempts must not be negative")
	}
	// An empty token would match a row that is not leased at all.
	if deliveryID == "" || leaseToken == "" {
		return false, nil
	}
	now := time.Now().UTC()
	next, finished := s.NextAttemptAt, time.Time{}
	if next.IsZero() {
		next = now
	}
	if terminal {
		finished = s.FinishedAt
		if finished.IsZero() {
			finished = now
		}
	}
	dl := q.Dialect()
	n, err := q.Exec(ctx, `UPDATE outbound_webhook_deliveries
		SET state = ?, attempts = ?, next_attempt_at = ?, last_status = ?, last_error = ?, finished_at = ?,
			lease_token = '', lease_until = ?
		WHERE delivery_id = ? AND lease_token = ? AND state = ?`,
		s.State, s.Attempts, dl.TimeArg(next), s.LastStatus, settleText(s.LastError), outboundTimeArg(dl, finished),
		outboundTimeArg(dl, time.Time{}), deliveryID, leaseToken, store.OutboundDeliveryQueued)
	if err != nil {
		return false, fmt.Errorf("outbound_delivery settle: %w", err)
	}
	return n > 0, nil
}

// OutboundDeliveryGet returns tenantID's delivery deliveryID.
func OutboundDeliveryGet(ctx context.Context, q Querier, tenantID, deliveryID string) (store.OutboundDelivery, error) {
	out, err := scanOutboundDelivery(q.Dialect(), q.QueryRow(ctx, `SELECT `+outboundDeliveryCols+`
		FROM outbound_webhook_deliveries WHERE tenant_id = ? AND delivery_id = ?`, tenantID, deliveryID))
	if err != nil {
		return store.OutboundDelivery{}, NotFound(err, "outbound_delivery", deliveryID)
	}
	return out, nil
}

// OutboundDeliveryList returns tenantID's deliveries newest first.
func OutboundDeliveryList(ctx context.Context, q Querier, tenantID string, f store.OutboundDeliveryFilter, limit int) ([]store.OutboundDelivery, error) {
	if limit <= 0 || limit > outboundDeliveryListMax {
		limit = outboundDeliveryListMax
	}
	dl := q.Dialect()
	where := []string{"tenant_id = ?"}
	args := []any{tenantID}
	if f.Scope != "" {
		where = append(where, "scope = ?", "scope_id = ?")
		args = append(args, f.Scope, f.ScopeID)
	}
	if f.Name != "" {
		where = append(where, "name = ?")
		args = append(args, f.Name)
	}
	if f.State != "" {
		where = append(where, "state = ?")
		args = append(args, f.State)
	}
	if f.RootRunID != "" {
		where = append(where, "root_run_id = ?")
		args = append(args, f.RootRunID)
	}
	if !f.BeforeCreatedAt.IsZero() {
		before := dl.TimeArg(f.BeforeCreatedAt)
		where = append(where, "(created_at < ? OR (created_at = ? AND delivery_id < ?))")
		args = append(args, before, before, f.BeforeID)
	}
	args = append(args, limit)
	return queryOutboundDeliveries(ctx, q, `SELECT `+outboundDeliveryCols+` FROM outbound_webhook_deliveries
		WHERE `+strings.Join(where, " AND ")+` ORDER BY created_at DESC, delivery_id DESC LIMIT ?`, args...)
}

// OutboundDeliveryCountPending is tenantID's queued rows.
func OutboundDeliveryCountPending(ctx context.Context, q Querier, tenantID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT COUNT(*) FROM outbound_webhook_deliveries WHERE tenant_id = ? AND state = ?`,
		tenantID, store.OutboundDeliveryQueued).Scan(&n)
	return n, err
}

// OutboundDeliveryPurgeFinished deletes up to limit terminal rows finished
// before `before`, oldest first.
func OutboundDeliveryPurgeFinished(ctx context.Context, q Querier, before time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	n, err := q.Exec(ctx, `DELETE FROM outbound_webhook_deliveries WHERE delivery_id IN (
		SELECT delivery_id FROM outbound_webhook_deliveries
		WHERE state IN (?, ?, ?) AND finished_at < ? ORDER BY finished_at LIMIT ?)`,
		store.OutboundDeliveryDelivered, store.OutboundDeliveryFailed, store.OutboundDeliveryDead,
		q.Dialect().TimeArg(before), limit)
	if err != nil {
		return 0, fmt.Errorf("outbound_delivery purge: %w", err)
	}
	return int(n), nil
}

// OutboundDeliveryCountForUser counts every delivery of (tenantID, userID),
// with DeleteForUser's predicate, so an erasure's preview is what it deletes.
func OutboundDeliveryCountForUser(ctx context.Context, q Querier, tenantID, userID string) (int, error) {
	if userID == "" {
		return 0, errors.New("outbound_delivery: count for user needs a user id")
	}
	var n int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM outbound_webhook_deliveries WHERE tenant_id = ? AND user_id = ?`,
		tenantID, userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("outbound_delivery count for user: %w", err)
	}
	return n, nil
}

// OutboundDeliveryDeleteForUser deletes every delivery of (tenantID, userID).
func OutboundDeliveryDeleteForUser(ctx context.Context, q Querier, tenantID, userID string) (int, error) {
	if userID == "" {
		return 0, errors.New("outbound_delivery: delete for user needs a user id")
	}
	n, err := q.Exec(ctx, `DELETE FROM outbound_webhook_deliveries WHERE tenant_id = ? AND user_id = ?`, tenantID, userID)
	if err != nil {
		return 0, fmt.Errorf("outbound_delivery delete for user: %w", err)
	}
	return int(n), nil
}
