package credential

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
)

// betweenStore runs another replica's operation right after this one's first
// read, so that write lands between the read and the write that follows it.
// Two engines over one store stand in for two replicas: cryptoMu is per
// engine, so it does not order them.
type betweenStore struct {
	Store
	once    sync.Once
	between func()
}

func (s *betweenStore) CredentialDefGet(ctx context.Context, tenantID, scope, scopeID, name string) (credentialdef.Row, error) {
	row, err := s.Store.CredentialDefGet(ctx, tenantID, scope, scopeID, name)
	s.once.Do(s.between)
	return row, err
}

// twoReplicas returns replica A, whose first read is followed by op on
// replica B, and B. Rows are set up through B before A is used.
func twoReplicas(t *testing.T, op func(b *Engine)) (a, b *Engine) {
	t.Helper()
	b = newEngine(t, testKey(1))
	return NewEngine(&betweenStore{Store: b.store, between: func() { op(b) }}, b.sealer), b
}

func TestRotateCryptoKey_AnotherReplicasRotationIsKept(t *testing.T) {
	ctx, id := context.Background(), tenantKey("k")
	a, b := twoReplicas(t, func(b *Engine) { mustRotate(t, b, id, "from-b") })
	mustPutKey(t, b, id, "hmac-sha256", "first")
	m := mustRotate(t, a, id, "from-a")
	if m.CurrentVersion != 3 {
		t.Errorf("current version %d, want 3: both rotations add one", m.CurrentVersion)
	}
	k, found, err := b.ResolveCryptoKey(ctx, "t", "", "", "k", allScopes)
	if err != nil || !found {
		t.Fatalf("resolve: found %v err %v", found, err)
	}
	for v, want := range map[int]string{1: "first", 2: "from-b", 3: "from-a"} {
		if got := string(k.Versions[v]); got != want {
			t.Errorf("version %d opens to %q, want %q", v, got, want)
		}
	}
}

func TestRotateCryptoKey_ManyReplicasAtOnceLoseNoVersion(t *testing.T) {
	ctx, id := context.Background(), tenantKey("k")
	base := newEngine(t, testKey(1))
	mustPutKey(t, base, id, "hmac-sha256", "first")
	const n = 6
	var wg sync.WaitGroup
	for i := range n {
		e := NewEngine(base.store, base.sealer)
		wg.Go(func() {
			if _, err := e.RotateCryptoKey(ctx, id, fmt.Appendf(nil, "m%d", i)); err != nil {
				t.Errorf("rotate %d: %v", i, err)
			}
		})
	}
	wg.Wait()
	k, _, err := base.ResolveCryptoKey(ctx, "t", "", "", "k", allScopes)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, m := range k.Versions {
		seen[string(m)] = true
	}
	if len(seen) != n+1 || k.Current != n+1 {
		t.Errorf("%d different versions, current %d; want %d of each", len(seen), k.Current, n+1)
	}
}

func TestPutCryptoKey_ANameAnotherReplicaJustTookIsRefused(t *testing.T) {
	ctx, id := context.Background(), tenantKey("k")
	a, b := twoReplicas(t, func(b *Engine) { mustPutKey(t, b, id, "hmac-sha256", "from-b") })
	if _, err := a.PutCryptoKey(ctx, id, "hmac-sha256", []byte("from-a"), nil); !errors.Is(err, ErrKeyExists) {
		t.Fatalf("err = %v, want ErrKeyExists", err)
	}
	k, _, err := b.ResolveCryptoKey(ctx, "t", "", "", "k", allScopes)
	if err != nil || string(k.Versions[1]) != "from-b" {
		t.Errorf("the first key is gone: %q, %v", k.Versions[1], err)
	}
}

func TestPutInline_NeverReplacesAKeyAnotherReplicaJustCreated(t *testing.T) {
	ctx, id := context.Background(), tenantKey("k")
	a, b := twoReplicas(t, func(b *Engine) { mustPutKey(t, b, id, "hmac-sha256", "from-b") })
	if _, err := a.PutInline(ctx, id, "secret", nil, nil, nil); !errors.Is(err, ErrKeyExists) {
		t.Fatalf("err = %v, want ErrKeyExists", err)
	}
	if _, found, err := b.ResolveCryptoKey(ctx, "t", "", "", "k", allScopes); err != nil || !found {
		t.Errorf("the key is gone: found %v err %v", found, err)
	}
}

// A key retired for deletion on one replica while another rotates it: the
// new version is live, so the delete is refused.
func TestDelete_AKeyAnotherReplicaJustRotatedIsKept(t *testing.T) {
	ctx, id := context.Background(), tenantKey("k")
	a, b := twoReplicas(t, func(b *Engine) { mustRotate(t, b, id, "second") })
	mustPutKey(t, b, id, "hmac-sha256", "first")
	if _, err := b.SetCryptoMinVersion(ctx, id, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Delete(ctx, id); !errors.Is(err, ErrKeyInUse) {
		t.Fatalf("err = %v, want ErrKeyInUse", err)
	}
	k, _, err := b.ResolveCryptoKey(ctx, "t", "", "", "k", allScopes)
	if err != nil || string(k.Versions[2]) != "second" {
		t.Errorf("the rotated version is gone: %q, %v", k.Versions[2], err)
	}
}

func TestPlaceInline_TheOwnersWriteOnAnotherReplicaWins(t *testing.T) {
	ctx := context.Background()
	id := Identity{TenantID: "t", Scope: "user", ScopeID: "ana", Name: "forge"}
	urls := &[]string{"https://git.example.com/acme"}
	for name, op := range map[string]func(a *Engine) error{
		"place": func(a *Engine) error {
			_, err := a.PlaceInline(ctx, id, "placed-again", nil, urls, nil, "op")
			return err
		},
		"delete": func(a *Engine) error {
			_, _, err := a.DeletePlaced(ctx, id)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := twoReplicas(t, func(b *Engine) {
				if _, err := b.PutInline(ctx, id, "own", nil, urls, nil); err != nil {
					t.Error(err)
				}
			})
			if _, err := b.PlaceInline(ctx, id, "placed", nil, urls, nil, "op"); err != nil {
				t.Fatal(err)
			}
			if err := op(a); !errors.Is(err, ErrPlacementConflict) {
				t.Fatalf("err = %v, want ErrPlacementConflict", err)
			}
			r, found, err := b.ResolveFor(netguard.WithPinnable(ctx), "t", "", "ana", "forge", "https://git.example.com/acme/x")
			if err != nil || !found || r.Value != "own" {
				t.Errorf("the owner's value is gone: %q found %v err %v", r.Value, found, err)
			}
		})
	}
}

// losingStore reports every conditional update as beaten by another writer.
type losingStore struct {
	Store
	tries int
}

func (s *losingStore) CredentialDefPutIf(context.Context, credentialdef.Row, json.RawMessage) (bool, error) {
	s.tries++
	return false, nil
}

func TestRotateCryptoKey_GivesUpAfterABoundedNumberOfLostWrites(t *testing.T) {
	b := newEngine(t, testKey(1))
	mustPutKey(t, b, tenantKey("k"), "hmac-sha256", "first")
	st := &losingStore{Store: b.store}
	_, err := NewEngine(st, b.sealer).RotateCryptoKey(context.Background(), tenantKey("k"), []byte("x"))
	if !errors.Is(err, ErrRowChanged) || st.tries != maxWriteTries {
		t.Errorf("err = %v after %d tries, want ErrRowChanged after %d", err, st.tries, maxWriteTries)
	}
}
