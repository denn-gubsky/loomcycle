package postgres

import (
	"context"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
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

// TestMigrate0193_ExistingTriggerPointersReadWithAnUnrecordedPromoter is the
// 0150 case for the families that gained the record in 0193, a schedule and a
// webhook with no stored author included. One that stores its author takes it as
// its holder.
func TestMigrate0193_ExistingTriggerPointersReadWithAnUnrecordedPromoter(t *testing.T) {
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
	if err := m.Migrate(192); err != nil {
		closeMigrator(m)
		t.Fatalf("migrate to 192: %v", err)
	}
	closeMigrator(m)

	seed, err := pgxpool.New(ctx, storeDSN)
	if err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []struct{ defs, active, name, id string }{
		{"schedule_defs", "schedule_def_active", "old-schedule", "chd_old"},
		{"webhook_defs", "webhook_def_active", "old-webhook", "whd_old"},
		{"a2a_agent_defs", "a2a_agent_def_active", "old-a2a_agent", "aad_old"},
		{"a2a_server_card_defs", "a2a_server_card_def_active", "old-a2a_server_card", "acd_old"},
		{"memory_backend_defs", "memory_backend_def_active", "old-memory_backend", "mbd_old"},
		{"document_source_defs", "document_source_def_active", "old-document_source", "dsd_old"},
	} {
		for _, q := range []string{
			`INSERT INTO ` + tbl.defs + `(def_id, name, version, definition, created_at, tenant_id) VALUES ('` + tbl.id + `', '` + tbl.name + `', 1, '{}', now(), 'acme')`,
			`INSERT INTO ` + tbl.active + `(tenant_id, name, def_id, promoted_at) VALUES ('acme', '` + tbl.name + `', '` + tbl.id + `', now())`,
		} {
			if _, err := seed.Exec(ctx, q); err != nil {
				seed.Close()
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	// A schedule and a webhook store their author: the migration records it.
	cases := storetest.PromoterBackfillCases()
	for _, fam := range []string{"schedule_def", "webhook_def"} {
		for _, c := range cases {
			for _, q := range []struct {
				sql  string
				args []any
			}{
				{`INSERT INTO ` + fam + `s(def_id, name, version, definition, created_at, tenant_id) VALUES ($1, $2, 1, $3::jsonb, now(), 'acme')`, []any{fam + c.Name, c.Name, c.Definition}},
				{`INSERT INTO ` + fam + `_active(tenant_id, name, def_id, promoted_at) VALUES ('acme', $1, $2, now())`, []any{c.Name, fam + c.Name}},
			} {
				if _, err := seed.Exec(ctx, q.sql, q.args...); err != nil {
					seed.Close()
					t.Fatalf("%s: %v", q.sql, err)
				}
			}
		}
	}
	seed.Close()

	st, err := Open(ctx, Config{DSN: storeDSN, MaxOpenConns: 4, AutoMigrate: true})
	if err != nil {
		t.Fatalf("Open (migrating up from 192): %v", err)
	}
	defer st.Close()

	read := func() map[string]*store.DefPromoter {
		t.Helper()
		out := map[string]*store.DefPromoter{}
		rScheduleDef, err := st.ScheduleDefGetActive(ctx, "acme", "old-schedule")
		if err != nil {
			t.Fatal(err)
		}
		out["schedule"] = rScheduleDef.ActivePromoter
		rWebhookDef, err := st.WebhookDefGetActive(ctx, "acme", "old-webhook")
		if err != nil {
			t.Fatal(err)
		}
		out["webhook"] = rWebhookDef.ActivePromoter
		rA2AAgentDef, err := st.A2AAgentDefGetActive(ctx, "acme", "old-a2a_agent")
		if err != nil {
			t.Fatal(err)
		}
		out["a2a_agent"] = rA2AAgentDef.ActivePromoter
		rA2AServerCardDef, err := st.A2AServerCardDefGetActive(ctx, "acme", "old-a2a_server_card")
		if err != nil {
			t.Fatal(err)
		}
		out["a2a_server_card"] = rA2AServerCardDef.ActivePromoter
		rMemoryBackendDef, err := st.MemoryBackendDefGetActive(ctx, "acme", "old-memory_backend")
		if err != nil {
			t.Fatal(err)
		}
		out["memory_backend"] = rMemoryBackendDef.ActivePromoter
		rDocumentSourceDef, err := st.DocumentSourceDefGetActive(ctx, "acme", "old-document_source")
		if err != nil {
			t.Fatal(err)
		}
		out["document_source"] = rDocumentSourceDef.ActivePromoter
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
	for _, c := range cases {
		sc, err := st.ScheduleDefGetActive(ctx, "acme", c.Name)
		if err != nil {
			t.Fatal(err)
		}
		storetest.CheckPromoterBackfill(t, "schedule", c, sc.ActivePromoter)
		wh, err := st.WebhookDefGetActive(ctx, "acme", c.Name)
		if err != nil {
			t.Fatal(err)
		}
		storetest.CheckPromoterBackfill(t, "webhook", c, wh.ActivePromoter)
	}

	member := store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: "dev", Class: "member"}, Class: store.DefPromoterMember}
	for _, err := range []error{
		st.ScheduleDefSetActive(ctx, "acme", "old-schedule", "chd_old", "a_new", member),
		st.WebhookDefSetActive(ctx, "acme", "old-webhook", "whd_old", "a_new", member),
		st.A2AAgentDefSetActive(ctx, "acme", "old-a2a_agent", "aad_old", "a_new", member),
		st.A2AServerCardDefSetActive(ctx, "acme", "old-a2a_server_card", "acd_old", "a_new", member),
		st.MemoryBackendDefSetActive(ctx, "acme", "old-memory_backend", "mbd_old", "a_new", member),
		st.DocumentSourceDefSetActive(ctx, "acme", "old-document_source", "dsd_old", "a_new", member),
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
	if err := down.Migrate(192); err != nil {
		t.Fatalf("migrate down to 192: %v", err)
	}
	if err := down.Up(); err != nil {
		t.Fatalf("migrate up again: %v", err)
	}
	unrecorded("after down + up")
}
