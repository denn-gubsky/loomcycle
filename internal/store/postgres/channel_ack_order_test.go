package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// An ack that read the committed cursor before a later ack committed, and
// writes after it, leaves the later cursor in place. The test holds the later
// ack's transaction open until the older one waits on its row, so the order is
// fixed: read old, commit newer, write.
func TestChannelAck_OlderAckCommittingLastKeepsTheNewerCursor(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	at := func(n int) string {
		return store.EncodeChannelCursor(time.Unix(0, int64(n)), fmt.Sprintf("msg_%024x", n))
	}
	ack := func(n int) error { return s.ChannelAck(ctx, "", "ch", store.MemoryScopeAgent, "x", at(n)) }
	if err := ack(1); err != nil {
		t.Fatalf("first ack: %v", err)
	}

	newer, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("newer ack begin: %v", err)
	}
	defer func() { _ = newer.Rollback(context.Background()) }()
	var newerPID int
	if err := newer.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&newerPID); err != nil {
		t.Fatalf("newer ack pid: %v", err)
	}
	if tag, err := newer.Exec(ctx, `UPDATE channel_cursors SET cursor = $1 WHERE channel = 'ch' AND scope_id = 'x'`, at(3)); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("newer ack: %v (%d rows)", err, tag.RowsAffected())
	}

	older := make(chan error, 1)
	go func() { older <- ack(2) }()
	waitBlockedBy(t, s, newerPID)
	if err := newer.Commit(ctx); err != nil {
		t.Fatalf("newer ack commit: %v", err)
	}
	if err := <-older; err != nil {
		t.Errorf("older ack = %v, want nil: it was in flight with the newer one", err)
	}
	got, err := s.ChannelCommittedCursor(ctx, "", "ch", store.MemoryScopeAgent, "x")
	if err != nil || got != at(3) {
		t.Fatalf("committed cursor = %q, %v; want the newer %q", got, err, at(3))
	}
}
