package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor/stored"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlshared"
)

// doctor_codeauthor.go — RFC JF: who may store new code for agents and hooks
// here, and the stored code no operator is known to have written.

// storedCodeReader reads the store's code definitions through q.
type storedCodeReader struct{ q sqlshared.Querier }

func (r storedCodeReader) EachActiveCodeDef(ctx context.Context, fn func(store.ActiveCodeDef) error) error {
	return sqlshared.EachActiveCodeDef(ctx, r.q, fn)
}

// CodeAuthoring answers as the running server would, reading the store and
// writing nothing. A store that does not exist yet holds no token and no code.
func (r *realConfig) CodeAuthoring(ctx context.Context) (codeauthor.Decision, stored.Report, error) {
	explicit := r.cfg.CodeAuthoring()
	var q sqlshared.Querier
	if r.cfg.Storage.Backend == "postgres" {
		if r.cfg.Storage.PgDSN != "" {
			conn, done, err := r.connectPostgres(ctx)
			if err != nil {
				return knownWithoutStore(explicit), stored.Report{}, err
			}
			defer done()
			q = sqlshared.PostgresTx(conn)
		}
	} else {
		db, err := r.openSQLite()
		if err != nil {
			return knownWithoutStore(explicit), stored.Report{}, errors.New("the SQLite store could not be opened")
		}
		if db != nil {
			defer db.Close()
			q = sqlshared.SQLiteDB(db)
		}
	}
	if q == nil {
		return codeauthor.Decide(explicit, r.cfg.CodeAuthorCount(0, 0)), stored.Report{}, nil
	}
	principals, admins, err := storedTokens(ctx, q)
	if err != nil {
		return knownWithoutStore(explicit), stored.Report{}, errors.New("the store's operator tokens could not be counted")
	}
	c := r.cfg.CodeAuthorCount(principals, admins)
	c.ClosedBefore, err = sqlshared.CodeAuthoringClosed(ctx, q)
	d := codeauthor.Decide(explicit, c)
	if err != nil && d.Value != codeauthor.Admin {
		// One principal now; whether there were more is what could not be read.
		return knownWithoutStore(explicit), stored.Report{}, errors.New("the store could not say whether it ever had several principals (one this release has not started on yet keeps no record of it)")
	}
	rep, err := stored.Read(ctx, storedCodeReader{q}, d.Value)
	if err != nil {
		// Most often a store this release has not opened yet: the column that
		// records the author is added when the server starts.
		return d, stored.Report{}, errors.New("the stored definitions could not be read (a store this release has not started on yet has no record of who wrote them)")
	}
	return d, rep, nil
}

// knownWithoutStore is the decision when the store cannot be asked: known only
// when the setting names it.
func knownWithoutStore(explicit codeauthor.Value) codeauthor.Decision {
	if explicit == "" {
		return codeauthor.Decision{}
	}
	return codeauthor.Decide(explicit, codeauthor.Count{})
}

// storedTokens counts the principals of live stored tokens and the live admin
// tokens among them, as the server's policy does.
func storedTokens(ctx context.Context, q sqlshared.Querier) (principals, admins int, err error) {
	if principals, err = sqlshared.OperatorTokenDefCountPrincipals(ctx, q); err != nil {
		return 0, 0, err
	}
	d := q.Dialect()
	now := d.TimeArg(time.Now())
	err = q.QueryRow(ctx, `SELECT COUNT(*) FROM operator_token_defs
		WHERE (retired_at IS NULL OR retired_at > ?) AND (expires_at IS NULL OR expires_at > ?)
		  AND `+d.JSONText("allowed_scopes")+` LIKE '%"`+auth.ScopeAdmin+`"%'`, now, now).Scan(&admins)
	return principals, admins, err
}

// checkCodeAuthoring prints the value in effect with its reason, and names
// every definition in force to check.
func checkCodeAuthoring(r *doctorRun, cfg configForDoctor) {
	const label = "Code authoring"
	ctx, cancel := timeoutContext(10 * time.Second)
	defer cancel()
	d, rep, err := cfg.CodeAuthoring(ctx)
	switch {
	case d.Value == "":
		r.warn(label, fmt.Sprintf("not checked: %v", err))
		return
	case d.OpenedForSeveral():
		r.warn(label, fmt.Sprintf("%s (%s) while %s: a code body can end the server process, which every tenant shares",
			d.Value, d.Reason(), severalPrincipals(d.Count)))
	default:
		r.pass(label, fmt.Sprintf("%s (%s)", d.Value, d.Reason()))
	}
	if err != nil {
		r.warn("Stored code", fmt.Sprintf("not checked: %v", err))
		return
	}
	if n := len(rep.Unvouched); n > 0 {
		r.warn("Stored code", fmt.Sprintf("%d of %d definitions in force hold code no operator is known to have stored", n, rep.Total))
	}
	for _, u := range rep.Unvouched {
		tenant := u.TenantID
		if tenant == "" {
			tenant = "(shared)"
		}
		r.warn("Stored code", fmt.Sprintf("%s %q version %d, tenant %s, author %s: it keeps running. Read it, then retire it or save it again as the operator",
			u.Family, u.Name, u.Version, tenant, u.Author))
	}
	if rep.Total > 0 && len(rep.Unvouched) == 0 {
		r.pass("Stored code", fmt.Sprintf("%d definition(s) in force hold code, all stored by an operator", rep.Total))
	}
}

func severalPrincipals(c codeauthor.Count) string {
	if c.Gate {
		return "a sign-in gate is configured"
	}
	return fmt.Sprintf("%d principals exist", c.Principals)
}
