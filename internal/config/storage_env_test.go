package config

import (
	"strings"
	"testing"
	"time"
)

// The backend follows the DSN when the yaml does not name one, and the config
// records which of the two it was, so the boot can refuse an inference that
// would leave an existing store behind. A DSN is one that is there: blank, or a
// yaml ${...} that did not expand, is none.
func TestStorage_BackendIsInferredFromTheDSN(t *testing.T) {
	const dsn = "postgres://u@h/db"
	for _, c := range []struct {
		name, yaml, envDSN string
		want               string
		inferred           bool
		wantDSN            string
	}{
		{"no DSN", "", "", "sqlite", true, ""},
		{"an env DSN", "", dsn, "postgres", true, dsn},
		{"a yaml DSN", "pg_dsn: " + dsn, "", "postgres", true, dsn},
		{"yaml sqlite wins over an env DSN", "backend: sqlite", dsn, "sqlite", false, dsn},
		{"yaml sqlite wins over a yaml DSN", "backend: sqlite, pg_dsn: " + dsn, "", "sqlite", false, dsn},
		{"yaml postgres without a DSN", "backend: postgres", "", "postgres", false, ""},
		{"an unexpanded reference", `pg_dsn: "${LOOMCYCLE_PG_DSN}"`, "", "sqlite", true, "${LOOMCYCLE_PG_DSN}"},
		{"an unexpanded reference beside the env DSN", `pg_dsn: "${LOOMCYCLE_PG_DSN}"`, dsn, "postgres", true, dsn},
		{"a blank env DSN", "", "  \t", "sqlite", true, ""},
		{"a blank yaml DSN", `pg_dsn: "   "`, "", "sqlite", true, "   "},
		{"a blank env DSN leaves the yaml's", "pg_dsn: " + dsn, "   ", "postgres", true, dsn},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_PG_DSN", c.envDSN)
			got := mustLoadYAML(t, yamlDefaults+"storage: { "+c.yaml+" }\n").Storage
			if got.Backend != c.want || got.BackendInferred != c.inferred || got.PgDSN != c.wantDSN {
				t.Errorf("backend %q (inferred %v) with DSN %q, want %q (%v) with %q", got.Backend, got.BackendInferred, got.PgDSN, c.want, c.inferred, c.wantDSN)
			}
		})
	}
}

// SQL Memory follows the store when the yaml does not say: on with SQLite, on
// with Postgres only when its own DSN is set. Off for the lack of that DSN is
// reported, because Documents need SQL Memory; off by the yaml is not.
func TestStorage_SQLMemoryFollowsTheStore(t *testing.T) {
	const pg, aux = "postgres://u@h/db", "postgres://u@h/aux"
	for _, c := range []struct {
		name, yaml    string
		pgDSN, auxDSN string
		on, missing   bool
	}{
		{name: "sqlite", on: true},
		{name: "sqlite by the yaml, beside a Postgres DSN", yaml: "backend: sqlite", pgDSN: pg, on: true},
		{name: "postgres", pgDSN: pg, missing: true},
		{name: "postgres by the yaml", yaml: "backend: postgres", pgDSN: pg, missing: true},
		{name: "postgres with a blank aux DSN", pgDSN: pg, auxDSN: "   ", missing: true},
		{name: "postgres with the aux DSN", pgDSN: pg, auxDSN: aux, on: true},
		{name: "postgres with the aux DSN in the yaml", yaml: "sqlmem_pg_dsn: " + aux, pgDSN: pg, on: true},
		{name: "postgres with an unexpanded aux reference", yaml: `sqlmem_pg_dsn: "${LOOMCYCLE_SQLMEM_PG_DSN}"`, pgDSN: pg, missing: true},
		{name: "turned off on sqlite", yaml: "sqlmem_enabled: false"},
		{name: "turned off on postgres", yaml: "sqlmem_enabled: false", pgDSN: pg},
		{name: "turned off beside the aux DSN", yaml: "sqlmem_enabled: false", pgDSN: pg, auxDSN: aux},
		{name: "turned on without the aux DSN", yaml: "sqlmem_enabled: true", pgDSN: pg, on: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_PG_DSN", c.pgDSN)
			t.Setenv("LOOMCYCLE_SQLMEM_PG_DSN", c.auxDSN)
			s := mustLoadYAML(t, yamlDefaults+"storage: { "+c.yaml+" }\n").Storage
			if on, missing := s.SQLMemOn(), s.SQLMemOffForMissingDSN(); on != c.on || missing != c.missing {
				t.Errorf("on %v, off for the missing DSN %v; want %v, %v", on, missing, c.on, c.missing)
			}
		})
	}
}

func TestStorage_SQLMemoryDefaultsAndResultCap(t *testing.T) {
	s := mustLoadYAML(t, yamlDefaults).Storage
	if s.SqlMemStatementTimeoutMS != 30000 || s.SqlMemMaxRows != 10000 || s.SqlMemMaxResultBytes != 8<<20 || s.SqlMemAuditMode != "full" {
		t.Errorf("defaults = %d ms, %d rows, %d bytes, audit %q; want 30000, 10000, 8 MiB, full",
			s.SqlMemStatementTimeoutMS, s.SqlMemMaxRows, s.SqlMemMaxResultBytes, s.SqlMemAuditMode)
	}
	// The cap has no "off": zero and below take the default.
	for value, want := range map[string]int{"1048576": 1 << 20, "0": 8 << 20, "-1": 8 << 20} {
		if got := mustLoadYAML(t, yamlDefaults+"storage: { sqlmem_max_result_bytes: "+value+" }\n").Storage.SqlMemMaxResultBytes; got != want {
			t.Errorf("sqlmem_max_result_bytes: %s = %d, want %d", value, got, want)
		}
	}
}

// The scope files' directory is a path of the host, so the environment sets it
// over the yaml. Ignoring it would open an empty directory, and a deployment's
// SQL Memory and Documents would look as if they were gone.
func TestStorage_SQLMemoryRootComesFromTheEnvironment(t *testing.T) {
	t.Setenv("LOOMCYCLE_SQLMEM_ROOT", "/srv/scopes")
	cfg := mustLoadYAML(t, yamlDefaults+"storage: { sqlmem_root: /from/yaml }\n")
	if cfg.Storage.SqlMemRoot != "/srv/scopes" {
		t.Errorf("SqlMemRoot = %q, want the environment's", cfg.Storage.SqlMemRoot)
	}
	if warned(cfg, "LOOMCYCLE_SQLMEM_ROOT") {
		t.Errorf("a variable that is read is reported as retired: %q", cfg.Warnings)
	}
}

// The pool sizes are int32. A value past that range is ignored like any other
// that does not parse, never wrapped into another number (2^32+5 was a pool of 5).
func TestStorage_PoolSizesFromTheEnvironment(t *testing.T) {
	for _, c := range []struct {
		name, open, idle   string
		wantOpen, wantIdle int
	}{
		{"in range", "64", "0", 64, 0},
		{"past int32", "4294967301", "4294967298", 7, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_PG_MAX_OPEN_CONNS", c.open)
			t.Setenv("LOOMCYCLE_PG_MIN_IDLE_CONNS", c.idle)
			s := mustLoadYAML(t, yamlDefaults+"storage: { pg_max_open_conns: 7, pg_min_idle_conns: 3 }\n").Storage
			if int(s.PgMaxOpenConns) != c.wantOpen || int(s.PgMinIdleConns) != c.wantIdle {
				t.Errorf("pool = %d/%d, want %d/%d", s.PgMaxOpenConns, s.PgMinIdleConns, c.wantOpen, c.wantIdle)
			}
		})
	}
}

// The direct address comes from the environment before the yaml, a blank one is
// none, and alone it means nothing: the store would silently be SQLite.
func TestStorageEnv_DirectDSN(t *testing.T) {
	const pooled, direct = "postgres://u@pooler/db", "postgres://u@db/db"
	for _, tc := range []struct {
		name, dsn, env, yaml, want string
		separate, refused          bool
	}{
		{name: "none", dsn: pooled},
		{name: "yaml", dsn: pooled, yaml: direct, want: direct, separate: true},
		{name: "env wins", dsn: pooled, yaml: "postgres://u@old/db", env: direct, want: direct, separate: true},
		{name: "blank env", dsn: pooled, env: "  ", yaml: direct, want: direct, separate: true},
		{name: "the same address", dsn: direct, env: direct, want: direct},
		{name: "alone", env: direct, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOOMCYCLE_PG_DSN", tc.dsn)
			t.Setenv("LOOMCYCLE_PG_DIRECT_DSN", tc.env)
			cfg := &Config{Storage: StorageConfig{PgDirectDSN: tc.yaml}}
			err := applyEnvStorage(cfg, false)
			if (err != nil) != tc.refused {
				t.Fatalf("err = %v, refused want %v", err, tc.refused)
			}
			if err != nil {
				return
			}
			if got := cfg.Storage.PgDirectDSN; got != tc.want || cfg.Storage.SeparateDirectDSN() != tc.separate {
				t.Errorf("direct %q, separate %v; want %q, %v", got, cfg.Storage.SeparateDirectDSN(), tc.want, tc.separate)
			}
		})
	}
}

// LOOMCYCLE_PG_AUTOMIGRATE wins over the yaml in both directions; empty leaves
// the yaml's. Any other word stops the load: "false", read as no setting, left
// a yaml `true` in force and migrated the schema against the operator's wish.
func TestStorage_AutomigrateFromTheEnvironment(t *testing.T) {
	const name = "LOOMCYCLE_PG_AUTOMIGRATE"
	for _, c := range []struct {
		yaml, env string
		want      bool
	}{
		{"", "", false},
		{"", "1", true},
		{"", " 1", true},
		{"pg_automigrate: false", "1", true},
		{"pg_automigrate: true", "", true},
		{"pg_automigrate: true", "  ", true},
		{"pg_automigrate: true", "0", false},
		{"pg_automigrate: true", "0 ", false},
	} {
		t.Setenv(name, c.env)
		if got := mustLoadYAML(t, yamlDefaults+"storage: { "+c.yaml+" }\n").Storage.PgAutoMigrate; got != c.want {
			t.Errorf("yaml %q, env %q: PgAutoMigrate = %v, want %v", c.yaml, c.env, got, c.want)
		}
	}
	for _, env := range []string{"false", "true", "off", "no", "2", "0x", "zzqq"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(name, env)
			_, err := loadYAMLString(t, yamlDefaults+"storage: { pg_automigrate: true }\n")
			wantError(t, err, name, "0", "1")
			if strings.Contains(err.Error(), "zzqq") {
				t.Errorf("the refusal carries the value: %v", err)
			}
		})
	}
}

// RFC HW §3.4: how many days a deleted document or chunk stays restorable.
func TestStorage_DeletedRetentionDays(t *testing.T) {
	for _, c := range []struct {
		yaml string
		want int // days; 0 is refused
	}{
		{"", 30},
		{"deleted_retention_days: 1", 1},
		{"deleted_retention_days: 365", 365},
		{"deleted_retention_days: 0", 0},
		{"deleted_retention_days: -1", 0},
		{"deleted_retention_days: 366", 0},
	} {
		t.Run(c.yaml, func(t *testing.T) {
			src := yamlDefaults + "storage: { " + c.yaml + " }\n"
			if c.want == 0 {
				refuseYAML(t, src, "storage.deleted_retention_days")
				return
			}
			if got, want := mustLoadYAML(t, src).Storage.DeletedRetention(), time.Duration(c.want)*24*time.Hour; got != want {
				t.Errorf("DeletedRetention() = %v, want %v", got, want)
			}
		})
	}
}
