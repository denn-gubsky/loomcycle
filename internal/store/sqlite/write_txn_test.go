package sqlite

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestImmediateTx_APanicInFnReleasesTheWriteLockAndTheConnection: a panic inside
// immediateTx is recovered higher up (safego, the HTTP server) and the process keeps
// running, so the transaction must end on the way out: else BEGIN IMMEDIATE stays
// open on the pinned connection, the whole database stays write-locked and every
// later writer waits or fails until a restart.
func TestImmediateTx_APanicInFnReleasesTheWriteLockAndTheConnection(t *testing.T) {
	s := newTestStore(t)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("fn's panic did not reach the caller")
			}
		}()
		_ = s.immediateTx(context.Background(), func(conn *sql.Conn) error {
			if _, err := conn.ExecContext(context.Background(), `DELETE FROM channel_cursors WHERE channel = 'none'`); err != nil {
				t.Errorf("write inside the transaction: %v", err)
			}
			panic("fn failed")
		})
	}()

	if inUse := s.db.Stats().InUse; inUse != 0 {
		t.Errorf("%d connections still in use after the panic, want the pinned one back in the pool", inUse)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	cursor := store.EncodeChannelCursor(time.Unix(0, 1), "msg_000000000000000000000001")
	if err := s.ChannelAck(ctx, "", "after-panic", store.MemoryScopeUser, "u1", cursor); err != nil {
		t.Fatalf("a write after the panic: %v (after %v)", err, time.Since(start))
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM channel_cursors WHERE channel = 'none'`); err != nil {
		t.Fatalf("a single-statement write on another connection after the panic: %v", err)
	}
}
