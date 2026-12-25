package postgres

import (
	"context"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestMigrate0150_ExistingActivePointersReadWithAnUnrecordedPromoter: a
// pointer of each RFC HP family promoted at schema version 149 has no promoter
// record. After migrating up it reads back UNRECORDED — never a recorded
// "nobody", which the member guard would read as a name it may take (RFC HP
// D1) — and a promote after the upgrade records its promoter. The down
// migration undoes it cleanly, and up again reads unrecorded once more.
func TestMigrate0150_ExistingActivePointersReadWithAnUnrecordedPromoter(t *testing.T) {
	dsn := pgDSNFromEnv(t)
	ctx := context.Background()
	schema := uniqueSchemaName(t)

	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("dial postgres: %v", err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	defer func() { _, _ = admin.Exec(ctx, `DROP SCHEMA `+schema+` CASCADE`) }()
	storeDSN := appendOption(dsn, "search_path", schema+",public")

	m, err := newMigrator(storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Migrate(149); err != nil {
		closeMigrator(m)
		t.Fatalf("migrate to 149: %v", err)
	}
	closeMigrator(m)

	seed, err := pgxpool.New(ctx, storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO agent_defs(def_id, name, version, definition, created_at, tenant_id)
		 VALUES ('adf_old', 'old-agent', 1, '{"model":"x"}', now(), 'acme')`,
		`INSERT INTO agent_def_active(tenant_id, name, def_id, promoted_at) VALUES ('acme', 'old-agent', 'adf_old', now())`,
		`INSERT INTO skill_defs(def_id, name, version, definition, created_at, tenant_id)
		 VALUES ('sdf_old', 'old-skill', 1, '{"body":"b"}', now(), 'acme')`,
		`INSERT INTO skill_def_active(tenant_id, name, def_id, promoted_at) VALUES ('acme', 'old-skill', 'sdf_old', now())`,
		`INSERT INTO hook_defs(def_id, name, version, definition, created_at, tenant_id)
		 VALUES ('hdf_old', 'old-hook', 1, '{"event":"PreToolUse"}', now(), 'acme')`,
		`INSERT INTO hook_def_active(tenant_id, name, def_id, promoted_at) VALUES ('acme', 'old-hook', 'hdf_old', now())`,
		`INSERT INTO mcp_server_defs(def_id, name, version, definition, created_at, tenant_id)
		 VALUES ('mdf_old', 'old-mcp', 1, '{"transport":"http","url":"https://x"}', now(), 'acme')`,
		`INSERT INTO mcp_server_def_active(tenant_id, name, def_id, promoted_at) VALUES ('acme', 'old-mcp', 'mdf_old', now())`,
		`INSERT INTO teamdefs(def_id, name, version, definition, created_at, tenant_id)
		 VALUES ('tdf_old', 'old-team', 1, '{"entry":"a"}', now(), 'acme')`,
		// Promoted after 0121: the subject is recorded, the class is not.
		`INSERT INTO teamdef_active(tenant_id, name, def_id, promoted_at,
		                            promoter_operator_key_restricted, promoter_isolated, promoter_acl_owner)
		 VALUES ('acme', 'old-team', 'tdf_old', now(), FALSE, FALSE, '')`,
	} {
		if _, err := seed.Exec(ctx, q); err != nil {
			seed.Close()
			t.Fatalf("%s: %v", q, err)
		}
	}
	seed.Close()

	st, err := Open(ctx, Config{DSN: storeDSN, MaxOpenConns: 4, AutoMigrate: true})
	if err != nil {
		t.Fatalf("Open (migrating up from 149): %v", err)
	}
	defer st.Close()

	read := func() map[string]*store.DefPromoter {
		t.Helper()
		out := map[string]*store.DefPromoter{}
		a, err := st.AgentDefGetActive(ctx, "acme", "old-agent")
		if err != nil {
			t.Fatal(err)
		}
		out["agent"] = a.ActivePromoter
		sk, err := st.SkillDefGetActive(ctx, "acme", "old-skill")
		if err != nil {
			t.Fatal(err)
		}
		out["skill"] = sk.ActivePromoter
		h, err := st.HookDefGetActive(ctx, "acme", "old-hook")
		if err != nil {
			t.Fatal(err)
		}
		out["hook"] = h.ActivePromoter
		mc, err := st.MCPServerDefGetActive(ctx, "acme", "old-mcp")
		if err != nil {
			t.Fatal(err)
		}
		out["mcp_server"] = mc.ActivePromoter
		tm, err := st.TeamDefGetActive(ctx, "acme", "old-team")
		if err != nil {
			t.Fatal(err)
		}
		holder := tm.ActivePromoter.Holder()
		out["team"] = &holder
		return out
	}
	unrecorded := func(what string) {
		t.Helper()
		for fam, p := range read() {
			if p == nil || p.Recorded() || p.Subject != nil {
				t.Errorf("%s: %s promoter %+v, want unrecorded", what, fam, p)
			}
		}
	}
	unrecorded("after migrating")

	member := store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: "dev", Class: "member"}, Class: store.DefPromoterMember}
	for _, err := range []error{
		st.AgentDefSetActive(ctx, "acme", "old-agent", "adf_old", "a_new", member),
		st.SkillDefSetActive(ctx, "acme", "old-skill", "sdf_old", "a_new", member),
		st.HookDefSetActive(ctx, "acme", "old-hook", "hdf_old", "a_new", member),
		st.MCPServerDefSetActive(ctx, "acme", "old-mcp", "mdf_old", "a_new", member),
		st.TeamDefSetActive(ctx, "acme", "old-team", "tdf_old", "a_new", store.TeamDefPromoter{ACLOwner: member.Subject, Class: member.Class}),
	} {
		if err != nil {
			t.Fatalf("re-promote after migrating: %v", err)
		}
	}
	for fam, p := range read() {
		if p == nil || p.Class != store.DefPromoterMember || p.Subject == nil || !reflect.DeepEqual(*p.Subject, *member.Subject) {
			t.Errorf("after re-promoting: %s promoter %+v, want %+v", fam, p, member)
		}
	}

	down, err := newMigrator(storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer closeMigrator(down)
	if err := down.Migrate(149); err != nil {
		t.Fatalf("migrate down to 149: %v", err)
	}
	if err := down.Up(); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
	unrecorded("after down + up")
}
