//go:build sqlite_vec

package sqlite

import "context"

// Clone opens path the ordinary way: this build's in-memory stores all share one
// database, so there is nothing to copy between. Package teststore only needs a
// migrated store, which Open gives.
func (s *Store) Clone(_ context.Context, path string) (*Store, error) { return Open(path) }
