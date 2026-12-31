package storetest

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// operatorTokenEndTests hold how an operator token gets its end: the
// last-admin guard, and an end that never moves later.
func operatorTokenEndTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"OperatorTokenDefRetireKeepingAdmin", testOperatorTokenDefRetireKeepingAdmin},
		{"OperatorTokenDefRetireKeepingAdminIsAtomic", testOperatorTokenDefRetireKeepingAdminIsAtomic},
		{"OperatorTokenDefEndOnlyMovesEarlier", testOperatorTokenDefEndOnlyMovesEarlier},
	}
}

// A guarded retire goes through only while another admin token with no
// scheduled end, in a hash form that authenticates, stands beside the target.
func testOperatorTokenDefRetireKeepingAdmin(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := func(id, hash string, scopes []string, retired, expires time.Time) {
		t.Helper()
		row := mkOperatorTokenDef(id, id, "acme", id, hash, scopes)
		row.RetiredAt, row.ExpiresAt = retired, expires
		if _, err := s.OperatorTokenDefCreate(ctx, row); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	admin := []string{"substrate:admin"}
	soon := time.Now().Add(time.Hour)
	mk("ot-ka-target", "p1:aaaa:1", admin, time.Time{}, time.Time{})
	mk("ot-ka-grace", "p1:aaaa:2", admin, soon, time.Time{})
	mk("ot-ka-ttl", "p1:aaaa:3", admin, time.Time{}, soon)
	mk("ot-ka-narrow", "p1:aaaa:4", []string{"runs:create"}, time.Time{}, time.Time{})
	mk("ot-ka-unusable", "p1:bbbb:5", admin, time.Time{}, time.Time{})
	usable := store.TokenHashMatch{Prefixes: []string{"p1:aaaa:"}}

	// The runtime count still takes the graced and the expiring token.
	if n, err := s.OperatorTokenDefCountActiveAdminMatching(ctx, usable); err != nil || n != 3 {
		t.Fatalf("active admin count = (%d, %v), want 3", n, err)
	}
	now := time.Now()
	if ok, err := s.OperatorTokenDefRetireKeepingAdmin(ctx, "ot-ka-target", now, usable); err != nil || ok {
		t.Fatalf("retire with only a graced, an expiring, a narrow and an unusable token beside it = (%v, %v), want refused", ok, err)
	}
	if row, err := s.OperatorTokenDefGet(ctx, "ot-ka-target"); err != nil || !row.RetiredAt.IsZero() {
		t.Fatalf("a refused retire changed the row: retired_at=%v err=%v", row.RetiredAt, err)
	}
	// The target itself stands for the others.
	if ok, err := s.OperatorTokenDefRetireKeepingAdmin(ctx, "ot-ka-grace", now, usable); err != nil || !ok {
		t.Fatalf("retire of the graced token beside a standing one = (%v, %v), want done", ok, err)
	}
	if row, err := s.OperatorTokenDefGet(ctx, "ot-ka-grace"); err != nil || row.RetiredAt.After(now.Add(time.Second)) {
		t.Fatalf("the retire did not move the end: retired_at=%v err=%v", row.RetiredAt, err)
	}
	mk("ot-ka-second", "p1:aaaa:6", admin, time.Time{}, time.Time{})
	if ok, err := s.OperatorTokenDefRetireKeepingAdmin(ctx, "ot-ka-target", now, usable); err != nil || !ok {
		t.Fatalf("retire beside a second standing admin token = (%v, %v), want done", ok, err)
	}
	var nf *store.ErrNotFound
	if _, err := s.OperatorTokenDefRetireKeepingAdmin(ctx, "ot-ka-none", now, usable); !errors.As(err, &nf) {
		t.Errorf("retire of an unknown id: err = %v, want ErrNotFound", err)
	}
}

// Retires of every admin token at once leave exactly one: the check and the
// write are one step.
func testOperatorTokenDefRetireKeepingAdminIsAtomic(t *testing.T, s store.Store) {
	ctx := context.Background()
	const tokens = 8
	id := func(i int) string { return fmt.Sprintf("ot-at-%d", i) }
	for i := range tokens {
		if _, err := s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef(id(i), id(i), "acme", id(i), "hash-"+id(i), []string{"substrate:admin"})); err != nil {
			t.Fatal(err)
		}
	}
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		done  [tokens]bool
		errs  [tokens]error
	)
	for i := range tokens {
		wg.Add(1)
		safego.Go(ctx, "test: guarded retire", func() {
			defer wg.Done()
			<-start
			done[i], errs[i] = s.OperatorTokenDefRetireKeepingAdmin(ctx, id(i), time.Now().Add(-time.Second), store.TokenHashMatch{})
		})
	}
	close(start)
	wg.Wait()
	retired := 0
	for i := range tokens {
		if errs[i] != nil {
			t.Errorf("retire %d: %v", i, errs[i])
		}
		if done[i] {
			retired++
		}
	}
	n, err := s.OperatorTokenDefCountActiveAdmin(ctx)
	if err != nil || n != 1 || retired != tokens-1 {
		t.Errorf("after %d concurrent retires: %d done, %d admin tokens left (err %v); want %d and 1", tokens, retired, n, err, tokens-1)
	}
}

// A token's end moves earlier, never later: a rotation that read the row
// before someone revoked the token must not give it its grace window back.
// Only the explicit zero time clears an end.
func testOperatorTokenDefEndOnlyMovesEarlier(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, id := range []string{"ot-end-a", "ot-end-b"} {
		if _, err := s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef(id, id, "acme", id, "hash-"+id, []string{"substrate:admin"})); err != nil {
			t.Fatal(err)
		}
	}
	guarded := func(at time.Time) error {
		ok, err := s.OperatorTokenDefRetireKeepingAdmin(ctx, "ot-end-a", at, store.TokenHashMatch{})
		if err == nil && !ok {
			err = errors.New("refused")
		}
		return err
	}
	plain := func(at time.Time) error { return s.OperatorTokenDefSetRetiredAt(ctx, "ot-end-a", at) }
	now := time.Now().UTC().Truncate(time.Microsecond) // Postgres keeps microseconds
	for name, end := range map[string]func(time.Time) error{"guarded": guarded, "plain": plain} {
		for _, step := range []struct{ set, want time.Time }{
			{time.Time{}, time.Time{}},
			{now.Add(2 * time.Hour), now.Add(2 * time.Hour)},
			{now.Add(time.Hour), now.Add(time.Hour)},
			{now.Add(-time.Minute), now.Add(-time.Minute)}, // revoked
			{now.Add(24 * time.Hour), now.Add(-time.Minute)},
		} {
			set := end
			if step.set.IsZero() {
				set = plain
			}
			if err := set(step.set); err != nil {
				t.Fatalf("%s: end at %v: %v", name, step.set, err)
			}
			row, err := s.OperatorTokenDefGet(ctx, "ot-end-a")
			if err != nil || !row.RetiredAt.Equal(step.want) {
				t.Errorf("%s: after setting the end to %v it is %v (err %v), want %v", name, step.set, row.RetiredAt, err, step.want)
			}
		}
	}
}
