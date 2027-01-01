package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A run's write carries the epoch of its session's lease: it lands while that
// taking is the latest, and changes nothing once another replica has taken the
// session, or let it go again.
func TestLeaseFence_AStaleEpochWritesNothing(t *testing.T) {
	fix := freshSchema(t, pgDSNFromEnv(t))
	defer fix.cleanup()
	s := fix.store.(*Store)
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "t", "a", "u")
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	take := func() context.Context {
		var epoch int64
		if err := s.pool.QueryRow(ctx, `INSERT INTO cluster_leases (name, replica_id, nonce, expires_at) VALUES ($1, 'r', 'n', now())
			ON CONFLICT (name) DO UPDATE SET epoch = EXCLUDED.epoch RETURNING epoch`, sess.ID).Scan(&epoch); err != nil {
			t.Fatal(err)
		}
		return store.WithLeaseFence(ctx, store.LeaseFence{Name: sess.ID, Epoch: epoch})
	}
	first := take()
	// Expired, but nobody else's: the holder's writes still land.
	if err := s.AppendEvent(first, run.ID, "text", []byte(`{}`)); err != nil {
		t.Fatalf("the holder's event: %v", err)
	}
	second := take()
	refused := func(when string) {
		t.Helper()
		if err := s.AppendEvent(first, run.ID, "text", []byte(`{}`)); !errors.Is(err, store.ErrLeaseLost) {
			t.Errorf("%s: append = %v, want ErrLeaseLost", when, err)
		}
		if err := s.FinishRun(first, run.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); !errors.Is(err, store.ErrLeaseLost) {
			t.Errorf("%s: finish = %v, want ErrLeaseLost", when, err)
		}
	}
	refused("taken by another")
	var nf *store.ErrNotFound
	if err := s.AppendEvent(first, "r_nope", "text", []byte(`{}`)); !errors.As(err, &nf) {
		t.Errorf("a missing run = %v, want ErrNotFound", err)
	}
	if evs, err := s.GetTranscript(ctx, sess.ID); err != nil || len(evs) != 1 {
		t.Errorf("%d events stored (%v), want 1", len(evs), err)
	}
	if err := s.FinishRun(second, run.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatalf("the new holder's end: %v", err)
	}
	// An ended run stays as it is, for the stale holder as for anybody.
	if err := s.FinishRun(first, run.ID, store.RunFailed, "", store.Usage{}, "late"); err != nil {
		t.Errorf("a late end of an ended run = %v, want nil", err)
	}
	if got, err := s.GetRun(ctx, run.ID); err != nil || got.Status != store.RunCompleted {
		t.Errorf("run = %s (%v), want completed", got.Status, err)
	}

	run, err = s.CreateRun(ctx, sess.ID, store.RunIdentity{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM cluster_leases`); err != nil {
		t.Fatal(err)
	}
	refused("let go by the other")
}
