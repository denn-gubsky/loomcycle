package store

// DefaultPgMaxOpenConns is the Postgres pool size when
// storage.pg_max_open_conns is unset. It is here, not in store/postgres, so
// that the config check of the pool against the run limit reads the number the
// pool is opened with.
const DefaultPgMaxOpenConns int32 = 32
