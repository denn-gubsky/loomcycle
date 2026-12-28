package erasure

import (
	"context"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// The render log (RFC GR §4.8) records who rendered a document: a run, or a
// person who downloaded it (the off-run export). A user's own scope goes
// whole with the user; what is left are rows naming the subject in the
// tenant's other scopes — shared, agent, and other users' (an operator who
// downloads a user's document is recorded in that user's scope). Those rows
// are kept — they say a file was made, with hashes and sizes, never
// content — and the subject's name is cleared from them.
//
// Known limit: an admin principal with no tenant who downloads from another
// tenant is recorded in that tenant's scopes, which an erasure scoped to
// one tenant does not sweep.

// renderActorPlane is the plane key in the report and the result.
const renderActorPlane = "document_render_actors"

const renderActorClear = `UPDATE document_renders SET actor = '' WHERE actor = ?`

// renderActorRows counts (clear false) or clears (clear true) the render log
// rows of the tenant's tenant and agent scopes whose actor is subject.
func (s *Service) renderActorRows(ctx context.Context, tenant, subject string, clear bool) (int, error) {
	return s.docPlaneRows(ctx, tenant, "document_renders", clear,
		`SELECT COUNT(*) FROM document_renders WHERE actor = ?`,
		renderActorClear, subject)
}

// docPlaneStmt counts and clears one table of the document plane.
type docPlaneStmt struct {
	table                string
	count, clear         string
	countArgs, clearArgs []any
}

// docPlaneRows is docPlaneSweep of one table; args bind both statements.
func (s *Service) docPlaneRows(ctx context.Context, tenant, table string, clear bool, countSQL, clearSQL string, args ...any) (int, error) {
	return s.docPlaneSweep(ctx, tenant, clear, []docPlaneStmt{{table: table, count: countSQL, clear: clearSQL, countArgs: args, clearArgs: args}})
}

// docPlaneSweep counts (clear false) or changes (clear true) the rows of stmts
// in the tenant's tenant, agent and user scopes, visiting each scope once. A
// scope whose document plane was never provisioned, or that predates a table or
// a column, has none there; nothing here provisions one.
func (s *Service) docPlaneSweep(ctx context.Context, tenant string, clear bool, stmts []docPlaneStmt) (int, error) {
	if s.SqlMem == nil {
		return 0, nil
	}
	dp := s.SqlMem.DocPlane()
	scopes, err := s.SqlMem.ListScopes(ctx)
	if err != nil {
		return 0, err
	}
	want := sqlScopeTenant(tenant)
	total := 0
	for _, sk := range scopes {
		if sk.Tenant != want || (sk.Scope != "tenant" && sk.Scope != "agent" && sk.Scope != "user") {
			continue
		}
		key := sqlmem.ScopeKey{Tenant: sk.Tenant, Scope: sk.Scope, ScopeID: sk.ScopeID}
		if ok, err := documentsMayExist(ctx, s.SqlMem, key); err != nil {
			return total, err
		} else if !ok {
			continue
		}
		for _, st := range stmts {
			if clear {
				res, err := dp.Exec(ctx, key, dp.Rebind(st.clear), st.clearArgs, 0)
				if tableMissing(err, st.table) || columnMissing(err) {
					continue
				}
				if err != nil {
					return total, err
				}
				total += int(res.RowsAffected)
				continue
			}
			res, err := dp.Query(ctx, key, dp.Rebind(st.count), st.countArgs)
			if tableMissing(err, st.table) || columnMissing(err) {
				continue
			}
			if err != nil {
				return total, err
			}
			if len(res.Rows) == 1 && len(res.Rows[0]) == 1 {
				total += asCount(res.Rows[0][0])
			}
		}
	}
	return total, nil
}

// tableMissing is a scope whose table does not exist yet.
func tableMissing(err error, table string) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such table") || strings.Contains(msg, "42p01") ||
		(strings.Contains(msg, table) && strings.Contains(msg, "does not exist"))
}

// columnMissing is a scope whose table predates the column asked about, so none
// of its rows holds a value there.
func columnMissing(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such column") || strings.Contains(msg, "42703") ||
		(strings.Contains(msg, "column") && strings.Contains(msg, "does not exist"))
}

func asCount(v any) int {
	switch n := v.(type) {
	case int64:
		return int(n)
	case int:
		return n
	case int32:
		return int(n)
	case float64:
		return int(n)
	case string:
		c := 0
		for _, r := range n {
			if r < '0' || r > '9' {
				return 0
			}
			c = c*10 + int(r-'0')
		}
		return c
	}
	return 0
}

// documentsMayExist reports whether a scope can hold document tables without
// a read provisioning them: its document plane exists, or (sqlite) the scope
// exists and its documents have not moved to a file of their own yet, so
// they are read from the scope's file.
func documentsMayExist(ctx context.Context, m *sqlmem.Manager, key sqlmem.ScopeKey) (bool, error) {
	ok, err := m.DocPlane().PlaneExists(ctx, key)
	if err != nil || ok {
		return ok, err
	}
	if m.Tier() != "sqlite" {
		return false, nil
	}
	return m.ScopeExists(ctx, key)
}
