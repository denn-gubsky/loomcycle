package sqlshared

import (
	"context"
	"fmt"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// defTables are the tables of a definition kind a store.DefSeen covers.
func defTables(kind store.DefKind) (defs, active string, err error) {
	switch kind {
	case store.DefKindAgent:
		return "agent_defs", "agent_def_active", nil
	case store.DefKindTeam:
		return "teamdefs", "teamdef_active", nil
	case store.DefKindHook:
		return "hook_defs", "hook_def_active", nil
	}
	return "", "", fmt.Errorf("definition state: unknown kind %q", kind)
}

// DefSeenNow implements store.Store's DefSeenNow, and is what CheckDefSeen
// compares with. On q's connection, so a transaction reads its own state.
func DefSeenNow(ctx context.Context, q Querier, kind store.DefKind, tenantID, name string) (store.DefSeen, error) {
	defs, active, err := defTables(kind)
	if err != nil {
		return "", err
	}
	// The tiers a run of the name reads, and the guards with it: the tenant's
	// own, then, unless a live version of its own answers, the shared one.
	out := string(kind)
	tiers := []string{tenantID}
	if tenantID != "" {
		tiers = append(tiers, "")
	}
	for _, tenant := range tiers {
		if kind == store.DefKindAgent {
			reg, err := registrationSeen(ctx, q, tenant, name)
			if err != nil {
				return "", err
			}
			out += reg
		}
		var (
			defID    string
			promoted time.Time
			retired  int
		)
		d := q.Dialect()
		// #nosec G202 -- the table names are defTables' constants; values are bound
		err := q.QueryRow(ctx, `SELECT a.def_id, a.promoted_at, CASE WHEN `+d.boolCol("d.retired")+` THEN 1 ELSE 0 END
			FROM `+active+` a LEFT JOIN `+defs+` d ON d.def_id = a.def_id
			WHERE a.tenant_id = ? AND a.name = ?`, tenant, name).Scan(&defID, d.TimeDest(&promoted), &retired)
		switch {
		case IsNoRows(err):
			out += "|none"
			continue
		case err != nil:
			return "", fmt.Errorf("definition state of %s %q: %w", kind, name, err)
		}
		// The time of the promote too: the same version made active again may
		// have another holder.
		out += fmt.Sprintf("|%q@%d retired=%d", defID, promoted.UnixNano(), retired)
		if retired == 0 {
			break
		}
	}
	return store.DefSeen(out), nil
}

// registrationSeen is the live register_agent row of an agent name, which a run
// resolves before any version. On Postgres it stays locked until q's
// transaction ends, so it cannot go between the check and the commit.
func registrationSeen(ctx context.Context, q Querier, tenantID, name string) (string, error) {
	d := q.Dialect()
	lock := ""
	if d == Postgres {
		lock = " FOR SHARE"
	}
	var created time.Time
	err := q.QueryRow(ctx, `SELECT created_at FROM dynamic_agents
		WHERE tenant_id = ? AND name = ? AND (expires_at = ? OR expires_at > ?)`+lock,
		tenantID, name, d.TimeArg(time.Unix(0, 0).UTC()), d.TimeArg(time.Now())).Scan(d.TimeDest(&created))
	switch {
	case IsNoRows(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("whether agent %q is registered: %w", name, err)
	}
	return fmt.Sprintf("|registered@%d", created.UnixNano()), nil
}

// CheckDefSeen returns store.ErrDefChanged unless every state in seen is still
// the one of (kind, tenantID, name). An empty one sets no condition. tx must
// already hold what keeps other writers of the name out until it commits.
func CheckDefSeen(ctx context.Context, tx Querier, kind store.DefKind, tenantID, name string, seen []store.DefSeen) error {
	for _, want := range seen {
		if want == "" {
			continue
		}
		now, err := DefSeenNow(ctx, tx, kind, tenantID, name)
		if err != nil {
			return err
		}
		if now != want {
			return fmt.Errorf("%s %q: %w", kind, name, store.ErrDefChanged)
		}
	}
	return nil
}
