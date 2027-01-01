package store

// DefaultPgMaxOpenConns is the Postgres pool size when
// storage.pg_max_open_conns is unset. It is here because store/postgres opens
// the pool with it and config warns about a pool too small for the run limit.
const DefaultPgMaxOpenConns int32 = 32
