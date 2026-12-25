package sqlite

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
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
