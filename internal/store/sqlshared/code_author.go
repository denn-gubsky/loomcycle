package sqlshared

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// OperatorTokenDefCountPrincipals is described on store.CodeAuthorStore. A
// machine scope is refused at mint beside any other (auth.ValidateScopeSet),
// so a set of one names the machine tokens; a set of both, or of none, is not
// one this rule excuses.
func OperatorTokenDefCountPrincipals(ctx context.Context, q Querier) (int, error) {
	d := q.Dialect()
	now := d.TimeArg(time.Now())
	var n int
	err := q.QueryRow(ctx, `
		SELECT COUNT(*) FROM (
			SELECT DISTINCT tenant_id, name FROM operator_token_defs
			WHERE (retired_at IS NULL OR retired_at > ?)
			  AND (expires_at IS NULL OR expires_at > ?)
			  AND `+d.JSONText("allowed_scopes")+` NOT IN (?, ?)
		) AS principals`,
		now, now, `["`+auth.ScopeWorkersAttach+`"]`, `["`+auth.ScopeMetricsRead+`"]`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count the principals of stored tokens: %w", err)
	}
	return n, nil
}

// LiveTokenCounts is OperatorTokenDefCountPrincipals and the number of live
// admin tokens among them, read through one Querier.
func LiveTokenCounts(ctx context.Context, q Querier) (principals, admins int, err error) {
	if principals, err = OperatorTokenDefCountPrincipals(ctx, q); err != nil {
		return 0, 0, err
	}
	d := q.Dialect()
	now := d.TimeArg(time.Now())
	if err = q.QueryRow(ctx, `SELECT COUNT(*) FROM operator_token_defs
		WHERE (retired_at IS NULL OR retired_at > ?) AND (expires_at IS NULL OR expires_at > ?)
		  AND `+d.JSONText("allowed_scopes")+` LIKE '%"`+auth.ScopeAdmin+`"%'`, now, now).Scan(&admins); err != nil {
		return 0, 0, fmt.Errorf("count the live admin tokens: %w", err)
	}
	return principals, admins, nil
}

// CloseCodeAuthoringAfterMint closes the default when the token just inserted in
// tx makes the deployment one of several principals. An error rolls the insert
// back. serialize makes concurrent mints count one after the other, so each sees
// the token of the one before.
func CloseCodeAuthoringAfterMint(ctx context.Context, tx Querier, several func(storedPrincipals, activeAdmins int) bool, serialize func() error) error {
	if several == nil {
		return nil
	}
	if closed, err := CodeAuthoringClosed(ctx, tx); err != nil || closed {
		return err
	}
	if err := serialize(); err != nil {
		return fmt.Errorf("serialize token mints: %w", err)
	}
	principals, admins, err := LiveTokenCounts(ctx, tx)
	if err != nil || !several(principals, admins) {
		return err
	}
	return CodeAuthoringClose(ctx, tx)
}

// CodeAuthoringClosed is described on store.CodeAuthorStore.
func CodeAuthoringClosed(ctx context.Context, q Querier) (bool, error) {
	var n int
	if err := q.QueryRow(ctx, `SELECT COUNT(*) FROM code_authoring_closed`).Scan(&n); err != nil {
		return false, fmt.Errorf("read whether the code authoring default was closed: %w", err)
	}
	return n > 0, nil
}

// CodeAuthoringClose is described on store.CodeAuthorStore.
func CodeAuthoringClose(ctx context.Context, q Querier) error {
	if _, err := q.Exec(ctx, `INSERT INTO code_authoring_closed (singleton, closed_at)
		VALUES (1, ?) ON CONFLICT (singleton) DO NOTHING`, q.Dialect().TimeArg(time.Now().UTC())); err != nil {
		return fmt.Errorf("record that the code authoring default is closed: %w", err)
	}
	return nil
}

// activeCodeDefQueries reads each plane that can hold code. The LIKE only
// spares the caller the definitions that cannot: the key (or the kind) can
// also be text inside one.
func activeCodeDefQueries(d Dialect) []struct{ family, query string } {
	q := func(defs, active, holds string) string {
		def := d.JSONText("d.definition")
		return `SELECT d.tenant_id, d.name, d.def_id, d.version, ` + def + `, d.code_author_class
			FROM ` + active + ` a JOIN ` + defs + ` d ON d.def_id = a.def_id
			WHERE NOT ` + d.boolCol("d.retired") + ` AND ` + def + ` LIKE '` + holds + `'
			ORDER BY d.tenant_id, d.name`
	}
	return []struct{ family, query string }{
		{"agent", q("agent_defs", "agent_def_active", `%"code_body"%`)},
		{"team", q("teamdefs", "teamdef_active", `%"code_body"%`)},
		{"hook", q("hook_defs", "hook_def_active", `%"code-js"%`)},
	}
}

// EachActiveCodeDef is described on store.CodeAuthorStore.
func EachActiveCodeDef(ctx context.Context, q Querier, fn func(store.ActiveCodeDef) error) error {
	for _, p := range activeCodeDefQueries(q.Dialect()) {
		if err := eachActiveCodeDef(ctx, q, p.family, p.query, fn); err != nil {
			return err
		}
	}
	return nil
}

func eachActiveCodeDef(ctx context.Context, q Querier, family, query string, fn func(store.ActiveCodeDef) error) error {
	rows, err := q.Query(ctx, query)
	if err != nil {
		return fmt.Errorf("read the active %s definitions with code: %w", family, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			r   = store.ActiveCodeDef{Family: family}
			def string
		)
		if err := rows.Scan(&r.TenantID, &r.Name, &r.DefID, &r.Version, &def, &r.Author); err != nil {
			return fmt.Errorf("read the active %s definitions with code: %w", family, err)
		}
		r.Definition = json.RawMessage(def)
		if err := fn(r); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the active %s definitions with code: %w", family, err)
	}
	return nil
}
