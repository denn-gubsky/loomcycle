//go:build !sqlite_vec

package sqlite

import (
	"context"
	"fmt"

	"modernc.org/sqlite"
)

// Clone opens a new store at path (":memory:" included) holding a copy of s:
// its schema and its rows. It runs no migration, so it is far cheaper than Open,
// which replays every one of them. Tests use it, through package teststore, to
// start from a store that was migrated once. Whatever database is at path is
// overwritten. The copy never waits for its writes to reach the disk, so it is
// not for data that must survive a power cut.
func (s *Store) Clone(ctx context.Context, path string) (*Store, error) {
	dst, dsn, err := openUnmigrated(path, "&_pragma=synchronous(OFF)")
	if err != nil {
		return nil, err
	}
	// An in-memory database lives while a connection to it is open: hold one of
	// dst's own until the copy is in.
	hold, err := dst.db.Conn(ctx)
	if err == nil {
		err = s.copyTo(ctx, dsn)
		if cerr := hold.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		_ = dst.Close()
		return nil, fmt.Errorf("clone sqlite: %w", err)
	}
	return dst, nil
}

func (s *Store) copyTo(ctx context.Context, dsn string) error {
	src, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	return src.Raw(func(c any) error {
		b, err := c.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(dsn)
		if err != nil {
			return err
		}
		if _, err := b.Step(-1); err != nil {
			_ = b.Finish()
			return err
		}
		return b.Finish()
	})
}

// SetMaxOpenConns changes how many connections the store may have open at once.
// It is for tests: a deployment has no use for another number than Open's.
func (s *Store) SetMaxOpenConns(n int) { s.db.SetMaxOpenConns(n) }
