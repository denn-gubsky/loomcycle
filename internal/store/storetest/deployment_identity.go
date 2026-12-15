package storetest

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IF Q3a contract: the deployment id is created once, kept, and shared
// by every caller, however many race to create it.

func testDeploymentIDGetOrCreateIsStableAndShaped(t *testing.T, s store.Store) {
	ctx := context.Background()
	var nf *store.ErrNotFound
	if _, err := s.DeploymentIDGet(ctx); !errors.As(err, &nf) {
		t.Fatalf("Get before any create: err = %v, want ErrNotFound", err)
	}
	first, err := s.DeploymentIDGetOrCreate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !store.ValidDeploymentID(first) {
		t.Fatalf("id %q is not 32 lower-case hex digits", first)
	}
	again, err := s.DeploymentIDGetOrCreate(ctx)
	if err != nil || again != first {
		t.Fatalf("second GetOrCreate = %q err=%v, want the first id %q", again, err, first)
	}
	if got, err := s.DeploymentIDGet(ctx); err != nil || got != first {
		t.Fatalf("Get = %q err=%v, want %q", got, err, first)
	}
}

func testDeploymentIDConcurrentCreatesAgreeOnOneID(t *testing.T, s store.Store) {
	ctx := context.Background()
	const n = 8
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[i], errs[i] = s.DeploymentIDGetOrCreate(ctx)
		}()
	}
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("caller %d got %q, caller 0 got %q: replicas would label the shared tenant differently", i, ids[i], ids[0])
		}
	}
}

func testDeploymentIDSetReplacesTheStoredID(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.DeploymentIDGetOrCreate(ctx); err != nil {
		t.Fatal(err)
	}
	const adopted = "0123456789abcdef0123456789abcdef"
	if err := s.DeploymentIDSet(ctx, adopted); err != nil {
		t.Fatal(err)
	}
	if got, err := s.DeploymentIDGetOrCreate(ctx); err != nil || got != adopted {
		t.Fatalf("GetOrCreate after Set = %q err=%v, want the adopted %q", got, err, adopted)
	}
	if err := s.DeploymentIDSet(ctx, "NOT-HEX"); err == nil {
		t.Fatal("Set accepted an id that is not 32 lower-case hex digits")
	}
	if got, _ := s.DeploymentIDGet(ctx); got != adopted {
		t.Fatalf("a refused Set changed the id to %q", got)
	}
}

func deploymentIdentityTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"DeploymentIDGetOrCreateIsStableAndShaped", testDeploymentIDGetOrCreateIsStableAndShaped},
		{"DeploymentIDConcurrentCreatesAgreeOnOneID", testDeploymentIDConcurrentCreatesAgreeOnOneID},
		{"DeploymentIDSetReplacesTheStoredID", testDeploymentIDSetReplacesTheStoredID},
	}
}
