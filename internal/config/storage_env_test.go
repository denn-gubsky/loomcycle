package config

import "testing"

// TestStorageEnv_PoolSizeOutOfInt32RangeIsIgnored: the pool sizes are int32.
// A value past that range is a typo, not a pool size; it is ignored like any
// other unparsable value, never wrapped into some other number (2^32+5 used
// to become a pool of 5).
func TestStorageEnv_PoolSizeOutOfInt32RangeIsIgnored(t *testing.T) {
	t.Setenv("LOOMCYCLE_PG_MAX_OPEN_CONNS", "4294967301") // 2^32 + 5
	t.Setenv("LOOMCYCLE_PG_MIN_IDLE_CONNS", "4294967298") // 2^32 + 2
	c, err := loadYAMLString(t, "storage:\n  pg_max_open_conns: 7\n  pg_min_idle_conns: 3\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.Storage.PgMaxOpenConns != 7 {
		t.Errorf("PgMaxOpenConns = %d, want the yaml value 7", c.Storage.PgMaxOpenConns)
	}
	if c.Storage.PgMinIdleConns != 3 {
		t.Errorf("PgMinIdleConns = %d, want the yaml value 3", c.Storage.PgMinIdleConns)
	}
}

// TestStorageEnv_PoolSizeInRangeOverridesYAML keeps the ordinary override.
func TestStorageEnv_PoolSizeInRangeOverridesYAML(t *testing.T) {
	t.Setenv("LOOMCYCLE_PG_MAX_OPEN_CONNS", "64")
	t.Setenv("LOOMCYCLE_PG_MIN_IDLE_CONNS", "0")
	c, err := loadYAMLString(t, "storage:\n  pg_max_open_conns: 7\n  pg_min_idle_conns: 3\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.Storage.PgMaxOpenConns != 64 || c.Storage.PgMinIdleConns != 0 {
		t.Errorf("pool = %d/%d, want 64/0 from the environment", c.Storage.PgMaxOpenConns, c.Storage.PgMinIdleConns)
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
