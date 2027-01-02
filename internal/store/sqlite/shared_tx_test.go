package sqlite

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestSharedInTx_AReadFirstTransactionWaitsForTheWriteLock: a shared-store
// transaction that reads before it writes waits for a write lock another
// connection holds. In a deferred transaction its first write failed at once
// with SQLITE_BUSY, which busy_timeout does not wait out.
func TestSharedInTx_AReadFirstTransactionWaitsForTheWriteLock(t *testing.T) {
	const tenant = "t1"
	ctx := context.Background()
	def := json.RawMessage(`{}`)
	font := store.FontDefRow{DefID: "d1", TenantID: tenant, Name: "n", Definition: def, ContentSHA256: "sha"}
	design := store.DesignSystemDefRow{DefID: "d1", TenantID: tenant, Name: "n", Definition: def, ContentSHA256: "sha"}
	hook := store.OutboundWebhookDefRow{DefID: "d1", TenantID: tenant, Scope: "tenant", Name: "n", Definition: def, ContentSHA256: "sha"}

	for name, tc := range map[string]struct {
		setup func(s *Store) error
		call  func(s *Store) error
	}{
		"FontDefSetActive": {
			setup: func(s *Store) error { _, err := s.FontDefCreate(ctx, font, nil, nil, 1000); return err },
			call:  func(s *Store) error { return s.FontDefSetActive(ctx, tenant, "n", "d1", "op") },
		},
		"DesignSystemDefCreate": {
			call: func(s *Store) error { _, err := s.DesignSystemDefCreate(ctx, design); return err },
		},
		"DesignSystemDefSetActive": {
			setup: func(s *Store) error { _, err := s.DesignSystemDefCreate(ctx, design); return err },
			call:  func(s *Store) error { return s.DesignSystemDefSetActive(ctx, tenant, "n", "d1", "op") },
		},
		"OutboundWebhookDefCreate": {
			call: func(s *Store) error { _, err := s.OutboundWebhookDefCreate(ctx, hook); return err },
		},
		"OutboundWebhookDefSetActive": {
			setup: func(s *Store) error { _, err := s.OutboundWebhookDefCreate(ctx, hook); return err },
			call:  func(s *Store) error { return s.OutboundWebhookDefSetActive(ctx, hook.Key(), "d1", "op") },
		},
		"ClientDefCreate": {
			call: func(s *Store) error {
				_, err := s.ClientDefCreate(ctx, store.ClientDefRow{DefID: "d1", TenantID: tenant, Name: "n", Definition: "{}", ContentSHA256: "sha"})
				return err
			},
		},
		// A user member would first revoke links in a transaction of its own.
		"GroupMemberAdd": {
			setup: func(s *Store) error {
				for _, g := range []string{"g", "sub"} {
					if _, err := s.GroupPut(ctx, store.GroupRow{TenantID: tenant, Name: g}); err != nil {
						return err
					}
				}
				return nil
			},
			call: func(s *Store) error {
				return s.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: tenant, GroupName: "g", MemberKind: store.GroupMemberGroup, MemberID: "sub"})
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newTestStore(t)
			if tc.setup != nil {
				if err := tc.setup(s); err != nil {
					t.Fatal(err)
				}
			}
			// Straight from the pool, past the write gate, as a single-statement
			// write or another process takes the lock.
			other, err := s.db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			if _, err := other.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
				t.Fatal(err)
			}
			var released atomic.Bool
			committed := make(chan error, 1)
			go func() {
				time.Sleep(300 * time.Millisecond)
				released.Store(true)
				_, err := other.ExecContext(ctx, "COMMIT")
				committed <- err
			}()
			err = tc.call(s)
			waited := released.Load()
			if cerr := <-committed; cerr != nil {
				t.Fatal(cerr)
			}
			if err != nil {
				t.Errorf("while another connection held the write lock: %v", err)
			} else if !waited {
				t.Error("returned before the write lock was released")
			}
		})
	}
}
