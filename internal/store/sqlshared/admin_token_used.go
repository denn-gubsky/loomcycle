package sqlshared

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// The admin_token_used mark: one row, written with the first admin operator
// token and never deleted. The token rows cannot stand in for it, because the
// expiry sweep deletes them.

// MarkAdminTokenUsed records, in the transaction that inserted a token holding
// scopes, that this deployment has had an admin operator token. Any other token
// leaves no mark: it never turned authentication on.
func MarkAdminTokenUsed(ctx context.Context, tx Querier, scopes []string) error {
	if !slices.Contains(scopes, auth.ScopeAdmin) {
		return nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO admin_token_used (singleton, first_used_at)
		VALUES (1, ?) ON CONFLICT (singleton) DO NOTHING`, tx.Dialect().TimeArg(time.Now().UTC())); err != nil {
		return fmt.Errorf("record that an admin operator token was stored: %w", err)
	}
	return nil
}

// OperatorTokenDefAdminEverStored is described on store.OperatorTokenStore. It
// also looks at the token rows: a replica still on a release without the mark
// can mint the first admin token after the migration ran.
func OperatorTokenDefAdminEverStored(ctx context.Context, q Querier) (bool, error) {
	var n int
	if err := q.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM admin_token_used)
		+ (SELECT COUNT(*) FROM operator_token_defs
		   WHERE `+q.Dialect().JSONText("allowed_scopes")+` LIKE '%"`+auth.ScopeAdmin+`"%')`).Scan(&n); err != nil {
		return false, fmt.Errorf("read whether an admin operator token was ever stored: %w", err)
	}
	return n > 0, nil
}
