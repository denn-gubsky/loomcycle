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

// activeCodeDefQueries reads each plane that can hold code. The LIKE only
// spares the caller the definitions that cannot: the key (or the kind) can
// also be text inside one.
func activeCodeDefQueries(d Dialect) []struct{ family, query string } {
	q := func(defs, active, byOperator, holds string) string {
		def := d.JSONText("d.definition")
		return `SELECT d.tenant_id, d.name, d.def_id, d.version, ` + def + `, d.code_author_class, (` + byOperator + `)
			FROM ` + active + ` a JOIN ` + defs + ` d ON d.def_id = a.def_id
			WHERE NOT ` + d.boolCol("d.retired") + ` AND ` + def + ` LIKE '` + holds + `'
			ORDER BY d.tenant_id, d.name`
	}
	authored := d.boolCol("d.operator_authored") + " OR " + d.boolCol("d.bootstrapped_from_static")
	return []struct{ family, query string }{
		{"agent", q("agent_defs", "agent_def_active", authored, `%"code_body"%`)},
		{"team", q("teamdefs", "teamdef_active", authored, `%"code_body"%`)},
		{"hook", q("hook_defs", "hook_def_active", "COALESCE(a.promoter_class, '') = '"+store.DefPromoterOperator+"'", `%"code-js"%`)},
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
			r          = store.ActiveCodeDef{Family: family}
			def, class string
			byOperator bool
		)
		if err := rows.Scan(&r.TenantID, &r.Name, &r.DefID, &r.Version, &def, &class, &byOperator); err != nil {
			return fmt.Errorf("read the active %s definitions with code: %w", family, err)
		}
		r.Definition = json.RawMessage(def)
		r.Author = store.EffectiveCodeAuthor(class, byOperator)
		if err := fn(r); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read the active %s definitions with code: %w", family, err)
	}
	return nil
}
