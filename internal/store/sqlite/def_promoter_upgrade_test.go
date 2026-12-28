package sqlite

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
)

// TestMigrate_ExistingActivePointersReadWithAnUnrecordedPromoter is the
// upgrade case a fresh database cannot show (RFC HP §2, D1): a pointer of each
// guarded family promoted before the promoter columns existed reads back with
// its holder UNRECORDED — never a recorded "nobody", which the member guard
// would read as a name it may take. A promote after the upgrade records it.
func TestMigrate_ExistingActivePointersReadWithAnUnrecordedPromoter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy_def_promoter.db")
	ctx := context.Background()

	// The pointer tables as they were before the promoter columns, each
	// holding a promoted definition. The team pointer was promoted after
	// 0121, so its subject is recorded and only its class is missing.
	{
		s, err := Open(path)
		if err != nil {
			t.Fatalf("initial open: %v", err)
		}
		stmts := []string{
			`INSERT INTO agent_defs(def_id, name, version, definition, created_at, tenant_id) VALUES ('adf_old', 'old-agent', 1, '{"model":"x"}', 1, 'acme')`,
			`INSERT INTO skill_defs(def_id, name, version, definition, created_at, tenant_id) VALUES ('sdf_old', 'old-skill', 1, '{"body":"b"}', 1, 'acme')`,
			`INSERT INTO hook_defs(def_id, name, version, definition, created_at, tenant_id) VALUES ('hdf_old', 'old-hook', 1, '{"event":"PreToolUse"}', 1, 'acme')`,
			`INSERT INTO mcp_server_defs(def_id, name, version, definition, created_at, tenant_id) VALUES ('mdf_old', 'old-mcp', 1, '{"transport":"http","url":"https://x"}', 1, 'acme')`,
			`INSERT INTO teamdefs(def_id, name, version, definition, created_at, tenant_id) VALUES ('tdf_old', 'old-team', 1, '{"entry":"a"}', 1, 'acme')`,
		}
		for _, tbl := range []struct{ table, defs, name, id string }{
			{"agent_def_active", "agent_defs", "old-agent", "adf_old"},
			{"skill_def_active", "skill_defs", "old-skill", "sdf_old"},
			{"hook_def_active", "hook_defs", "old-hook", "hdf_old"},
			{"mcp_server_def_active", "mcp_server_defs", "old-mcp", "mdf_old"},
		} {
			stmts = append(stmts,
				`DROP TABLE `+tbl.table,
				`CREATE TABLE `+tbl.table+` (
					name                  TEXT    NOT NULL,
					def_id                TEXT    NOT NULL REFERENCES `+tbl.defs+`(def_id),
					promoted_at           INTEGER NOT NULL,
					promoted_by_agent_id  TEXT,
					tenant_id             TEXT    NOT NULL DEFAULT '',
					PRIMARY KEY(tenant_id, name)
				)`,
				`INSERT INTO `+tbl.table+`(name, def_id, promoted_at, tenant_id) VALUES ('`+tbl.name+`', '`+tbl.id+`', 1, 'acme')`,
			)
		}
		stmts = append(stmts,
			`DROP TABLE teamdef_active`,
			`CREATE TABLE teamdef_active (
				name                  TEXT    NOT NULL,
				def_id                TEXT    NOT NULL REFERENCES teamdefs(def_id),
				promoted_at           INTEGER NOT NULL,
				promoted_by_agent_id  TEXT,
				tenant_id             TEXT    NOT NULL DEFAULT '',
				promoter_operator_key_restricted INTEGER,
				promoter_isolated                INTEGER,
				promoter_acl_owner               TEXT,
				PRIMARY KEY(tenant_id, name)
			)`,
			`INSERT INTO teamdef_active(name, def_id, promoted_at, tenant_id, promoter_operator_key_restricted, promoter_isolated, promoter_acl_owner)
			 VALUES ('old-team', 'tdf_old', 1, 'acme', 0, 0, '')`,
		)
		for _, stmt := range stmts {
			if _, err := s.db.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("legacy schema %q: %v", stmt, err)
			}
		}
		if err := s.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("reopen (the migration): %v", err)
	}
	defer s.Close()

	read := func() map[string]*store.DefPromoter {
		t.Helper()
		out := map[string]*store.DefPromoter{}
		a, err := s.AgentDefGetActive(ctx, "acme", "old-agent")
		if err != nil {
			t.Fatal(err)
		}
		out["agent"] = a.ActivePromoter
		sk, err := s.SkillDefGetActive(ctx, "acme", "old-skill")
		if err != nil {
			t.Fatal(err)
		}
		out["skill"] = sk.ActivePromoter
		h, err := s.HookDefGetActive(ctx, "acme", "old-hook")
		if err != nil {
			t.Fatal(err)
		}
		out["hook"] = h.ActivePromoter
		mc, err := s.MCPServerDefGetActive(ctx, "acme", "old-mcp")
		if err != nil {
			t.Fatal(err)
		}
		out["mcp_server"] = mc.ActivePromoter
		tm, err := s.TeamDefGetActive(ctx, "acme", "old-team")
		if err != nil {
			t.Fatal(err)
		}
		holder := tm.ActivePromoter.Holder()
		out["team"] = &holder
		return out
	}
	for fam, p := range read() {
		if p == nil || p.Recorded() || p.Subject != nil {
			t.Errorf("after migrating: %s promoter %+v, want unrecorded", fam, p)
		}
	}

	member := store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: "dev", Class: "member"}, Class: store.DefPromoterMember}
	for _, err := range []error{
		s.AgentDefSetActive(ctx, "acme", "old-agent", "adf_old", "a_new", member),
		s.SkillDefSetActive(ctx, "acme", "old-skill", "sdf_old", "a_new", member),
		s.HookDefSetActive(ctx, "acme", "old-hook", "hdf_old", "a_new", member),
		s.MCPServerDefSetActive(ctx, "acme", "old-mcp", "mdf_old", "a_new", member),
		s.TeamDefSetActive(ctx, "acme", "old-team", "tdf_old", "a_new", store.TeamDefPromoter{ACLOwner: member.Subject, Class: member.Class}),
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
}

// TestMigrate_ExistingTriggerPointersReadWithAnUnrecordedPromoter is the same
// upgrade case for the families that gained the record later (postgres 0193).
func TestMigrate_ExistingTriggerPointersReadWithAnUnrecordedPromoter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy_trigger_promoter.db")
	ctx := context.Background()
	{
		s, err := Open(path)
		if err != nil {
			t.Fatalf("initial open: %v", err)
		}
		for _, tbl := range []struct{ defs, active, name, id string }{
			{"schedule_defs", "schedule_def_active", "old-schedule", "chd_old"},
			{"webhook_defs", "webhook_def_active", "old-webhook", "whd_old"},
			{"a2a_agent_defs", "a2a_agent_def_active", "old-a2a_agent", "aad_old"},
			{"a2a_server_card_defs", "a2a_server_card_def_active", "old-a2a_server_card", "acd_old"},
			{"memory_backend_defs", "memory_backend_def_active", "old-memory_backend", "mbd_old"},
			{"document_source_defs", "document_source_def_active", "old-document_source", "dsd_old"},
		} {
			for _, stmt := range []string{
				`INSERT INTO ` + tbl.defs + `(def_id, name, version, definition, created_at, tenant_id) VALUES ('` + tbl.id + `', '` + tbl.name + `', 1, '{}', 1, 'acme')`,
				`ALTER TABLE ` + tbl.active + ` DROP COLUMN promoter_subject`,
				`ALTER TABLE ` + tbl.active + ` DROP COLUMN promoter_class`,
				`INSERT INTO ` + tbl.active + `(name, def_id, promoted_at, tenant_id) VALUES ('` + tbl.name + `', '` + tbl.id + `', 1, 'acme')`,
			} {
				if _, err := s.db.ExecContext(ctx, stmt); err != nil {
					t.Fatalf("legacy schema %q: %v", stmt, err)
				}
			}
		}
		if err := s.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("reopen (the migration): %v", err)
	}
	defer s.Close()

	read := func() map[string]*store.DefPromoter {
		t.Helper()
		out := map[string]*store.DefPromoter{}
		rScheduleDef, err := s.ScheduleDefGetActive(ctx, "acme", "old-schedule")
		if err != nil {
			t.Fatal(err)
		}
		out["schedule"] = rScheduleDef.ActivePromoter
		rWebhookDef, err := s.WebhookDefGetActive(ctx, "acme", "old-webhook")
		if err != nil {
			t.Fatal(err)
		}
		out["webhook"] = rWebhookDef.ActivePromoter
		rA2AAgentDef, err := s.A2AAgentDefGetActive(ctx, "acme", "old-a2a_agent")
		if err != nil {
			t.Fatal(err)
		}
		out["a2a_agent"] = rA2AAgentDef.ActivePromoter
		rA2AServerCardDef, err := s.A2AServerCardDefGetActive(ctx, "acme", "old-a2a_server_card")
		if err != nil {
			t.Fatal(err)
		}
		out["a2a_server_card"] = rA2AServerCardDef.ActivePromoter
		rMemoryBackendDef, err := s.MemoryBackendDefGetActive(ctx, "acme", "old-memory_backend")
		if err != nil {
			t.Fatal(err)
		}
		out["memory_backend"] = rMemoryBackendDef.ActivePromoter
		rDocumentSourceDef, err := s.DocumentSourceDefGetActive(ctx, "acme", "old-document_source")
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

	member := store.DefPromoter{Subject: &authz.SubjectRef{TenantID: "acme", Subject: "dev", Class: "member"}, Class: store.DefPromoterMember}
	for _, err := range []error{
		s.ScheduleDefSetActive(ctx, "acme", "old-schedule", "chd_old", "a_new", member),
		s.WebhookDefSetActive(ctx, "acme", "old-webhook", "whd_old", "a_new", member),
		s.A2AAgentDefSetActive(ctx, "acme", "old-a2a_agent", "aad_old", "a_new", member),
		s.A2AServerCardDefSetActive(ctx, "acme", "old-a2a_server_card", "acd_old", "a_new", member),
		s.MemoryBackendDefSetActive(ctx, "acme", "old-memory_backend", "mbd_old", "a_new", member),
		s.DocumentSourceDefSetActive(ctx, "acme", "old-document_source", "dsd_old", "a_new", member),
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
}

// TestMigrate_ExistingScheduleAndWebhookPointersTakeTheirAuthorAsHolder: a
// schedule and a webhook store their author, so the upgrade records it as the
// holder. It runs once: a pointer whose holder is unknown afterwards, as a
// restored older snapshot leaves it, is not filled by a later boot.
func TestMigrate_ExistingScheduleAndWebhookPointersTakeTheirAuthorAsHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy_author.db")
	ctx := context.Background()
	cases := storetest.PromoterBackfillCases()
	reopen := func(change func(exec func(string, ...any))) *Store {
		t.Helper()
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		change(func(q string, args ...any) {
			t.Helper()
			if _, err := s.db.ExecContext(ctx, q, args...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		})
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if s, err = Open(path); err != nil {
			t.Fatalf("reopen (the migration): %v", err)
		}
		return s
	}
	s := reopen(func(exec func(string, ...any)) {
		for _, fam := range []string{"schedule_def", "webhook_def"} {
			exec(`ALTER TABLE ` + fam + `_active DROP COLUMN promoter_subject`)
			exec(`ALTER TABLE ` + fam + `_active DROP COLUMN promoter_class`)
			for _, c := range append(cases, storetest.PromoterBackfillCase{Name: "not-json", Definition: `{`}) {
				exec(`INSERT INTO `+fam+`s(def_id, name, version, definition, created_at, tenant_id) VALUES (?, ?, 1, ?, 1, 'acme')`, fam+c.Name, c.Name, c.Definition)
				exec(`INSERT INTO `+fam+`_active(name, def_id, promoted_at, tenant_id) VALUES (?, ?, 1, 'acme')`, c.Name, fam+c.Name)
			}
		}
	})
	for _, c := range cases {
		sc, err := s.ScheduleDefGetActive(ctx, "acme", c.Name)
		if err != nil {
			t.Fatal(err)
		}
		storetest.CheckPromoterBackfill(t, "schedule", c, sc.ActivePromoter)
		wh, err := s.WebhookDefGetActive(ctx, "acme", c.Name)
		if err != nil {
			t.Fatal(err)
		}
		storetest.CheckPromoterBackfill(t, "webhook", c, wh.ActivePromoter)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = reopen(func(exec func(string, ...any)) {
		exec(`UPDATE schedule_def_active SET promoter_subject = NULL, promoter_class = NULL WHERE name = 'by-member'`)
	})
	defer s.Close()
	sc, err := s.ScheduleDefGetActive(ctx, "acme", "by-member")
	if err != nil {
		t.Fatal(err)
	}
	if sc.ActivePromoter.Recorded() {
		t.Errorf("a later boot filled an unknown holder: %+v", sc.ActivePromoter)
	}
}
