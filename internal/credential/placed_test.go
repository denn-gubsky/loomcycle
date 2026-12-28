package credential

import (
	"context"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/netguard"
)

// RFC ID part B — a credential placed for a user. The engine holds the
// no-silent-overwrite rule, under the same lock as the write.

func placedURLs() *[]string { u := []string{"https://forge.example/acme"}; return &u }

func TestEngine_PlaceOverAUserWrittenCredentialIsAConflict(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := context.Background()
	id := Identity{TenantID: "t", Scope: "user", ScopeID: "ana", Name: "forge"}
	if _, err := e.PutInline(ctx, id, "own", nil, nil, nil); err != nil {
		t.Fatalf("user's own put: %v", err)
	}
	if _, err := e.PlaceInline(ctx, id, "placed", nil, placedURLs(), nil, "op"); !errors.Is(err, ErrPlacementConflict) {
		t.Fatalf("place over the user's own = %v, want ErrPlacementConflict", err)
	}
	res, _, err := e.Resolve(ctx, "t", "", "ana", "forge")
	if err != nil || res.Value != "own" {
		t.Errorf("after a refused placement the user resolves %q (err %v), want own", res.Value, err)
	}
}

func TestEngine_PlacerRotatesItsOwnPlacementAnotherPlacerConflicts(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := context.Background()
	id := Identity{TenantID: "t", Scope: "user", ScopeID: "ana", Name: "forge"}
	m, err := e.PlaceInline(ctx, id, "v1", nil, placedURLs(), nil, "op")
	if err != nil || m.PlacedBy != "op" {
		t.Fatalf("place: placed_by=%q err=%v", m.PlacedBy, err)
	}
	if _, err := e.PlaceInline(ctx, id, "v2", nil, placedURLs(), nil, "op"); err != nil {
		t.Fatalf("the placer's rotation: %v", err)
	}
	if res, _, _ := e.ResolveFor(netguard.WithPinnable(ctx), "t", "", "ana", "forge", "https://forge.example/acme/app.git"); res.Value != "v2" {
		t.Errorf("after rotation the user resolves %q, want v2", res.Value)
	}
	if _, err := e.PlaceInline(ctx, id, "v3", nil, placedURLs(), nil, "other-op"); !errors.Is(err, ErrPlacementConflict) {
		t.Errorf("another placer's rotation = %v, want ErrPlacementConflict", err)
	}
}

func TestEngine_PlaceRequiresAllowedURLs(t *testing.T) {
	e := newEngine(t, testKey(1))
	id := Identity{TenantID: "t", Scope: "user", ScopeID: "ana", Name: "forge"}
	if _, err := e.PlaceInline(context.Background(), id, "v", nil, nil, nil, "op"); !errors.Is(err, ErrPlacementNeedsURLs) {
		t.Errorf("place without allowed_urls = %v, want ErrPlacementNeedsURLs", err)
	}
}

func TestEngine_UsersOwnPutReplacesAPlacementAndReportsIt(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := context.Background()
	id := Identity{TenantID: "t", Scope: "user", ScopeID: "ana", Name: "forge"}
	if _, err := e.PlaceInline(ctx, id, "placed", nil, placedURLs(), nil, "op"); err != nil {
		t.Fatalf("place: %v", err)
	}
	m, err := e.PutInline(ctx, id, "own", nil, nil, nil)
	if err != nil {
		t.Fatalf("user's own put: %v", err)
	}
	if m.PlacedBy != "" || m.ReplacedPlacement != "op" {
		t.Errorf("own put meta: placed_by=%q replaced=%q, want cleared and op", m.PlacedBy, m.ReplacedPlacement)
	}
	// A second own put replaced nothing placed.
	if m, _ = e.PutInline(ctx, id, "own2", nil, nil, nil); m.ReplacedPlacement != "" {
		t.Errorf("second own put replaced=%q, want none", m.ReplacedPlacement)
	}
	// And the row is the user's now: a placement over it conflicts.
	if _, err := e.PlaceInline(ctx, id, "again", nil, placedURLs(), nil, "op"); !errors.Is(err, ErrPlacementConflict) {
		t.Errorf("place over the replaced row = %v, want ErrPlacementConflict", err)
	}
}

func TestEngine_DeletePlacedRefusesAUserWrittenCredential(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := context.Background()
	own := Identity{TenantID: "t", Scope: "user", ScopeID: "ana", Name: "mine"}
	placed := Identity{TenantID: "t", Scope: "user", ScopeID: "ana", Name: "forge"}
	if _, err := e.PutInline(ctx, own, "own", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PlaceInline(ctx, placed, "p", nil, placedURLs(), nil, "op"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.DeletePlaced(ctx, own); !errors.Is(err, ErrPlacementConflict) {
		t.Errorf("placer deleting the user's own = %v, want ErrPlacementConflict", err)
	}
	if _, err := e.Get(ctx, own); err != nil {
		t.Errorf("the user's own credential is gone after a refused delete: %v", err)
	}
	found, by, err := e.DeletePlaced(ctx, placed)
	if err != nil || !found || by != "op" {
		t.Errorf("placer deleting the placed one: found=%v by=%q err=%v", found, by, err)
	}
	if found, _, err := e.DeletePlaced(ctx, placed); err != nil || found {
		t.Errorf("deleting it again: found=%v err=%v, want not found", found, err)
	}
}

// A writer that may not take a placed credential over is refused under the
// write's own lock, whatever it read before, and changes nothing. It writes
// and deletes every other credential as PutInlineLendTo and Delete do.
func TestEngine_UnplacedWritesKeepAPlacedCredential(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := context.Background()
	id := Identity{TenantID: "t", Scope: "agent", ScopeID: "keeper", Name: "forge"}
	if _, err := e.PlaceInline(ctx, id, "placed", nil, placedURLs(), nil, "op"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutInlineUnplaced(ctx, id, "own", nil, nil, nil, nil, nil); !errors.Is(err, ErrPlacementConflict) {
		t.Errorf("put over a placed credential = %v, want ErrPlacementConflict", err)
	}
	if _, _, err := e.DeleteUnplaced(ctx, id); !errors.Is(err, ErrPlacementConflict) {
		t.Errorf("delete of a placed credential = %v, want ErrPlacementConflict", err)
	}
	res, found, err := e.ResolveFor(netguard.WithPinnable(ctx), "t", "keeper", "", "forge", "https://forge.example/acme/app.git")
	if err != nil || !found || res.Value != "placed" {
		t.Fatalf("after the refusals the agent resolves %q (found %v, err %v), want placed", res.Value, found, err)
	}

	id.Name = "own"
	for _, v := range []string{"v1", "v2"} {
		if _, err := e.PutInlineUnplaced(ctx, id, v, nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("put %s: %v", v, err)
		}
	}
	if res, _, _ := e.Resolve(ctx, "t", "keeper", "", "own"); res.Value != "v2" {
		t.Errorf("own resolves %q, want v2", res.Value)
	}
	if _, found, err := e.DeleteUnplaced(ctx, id); err != nil || !found {
		t.Errorf("delete own: found=%v err=%v", found, err)
	}
	if _, found, err := e.DeleteUnplaced(ctx, id); err != nil || found {
		t.Errorf("delete a missing one: found=%v err=%v", found, err)
	}
}

// PutInline says whether a credential of the name was there before.
func TestEngine_PutReportsWhetherItReplacedOne(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := context.Background()
	id := Identity{TenantID: "t", Scope: "tenant", Name: "k"}
	for i, want := range []bool{false, true} {
		m, err := e.PutInline(ctx, id, "v", nil, nil, nil)
		if err != nil || m.Replaced != want {
			t.Errorf("put %d: replaced=%v err=%v, want %v", i, m.Replaced, err, want)
		}
	}
	if _, _, err := e.Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if m, err := e.PutInline(ctx, id, "v", nil, nil, nil); err != nil || m.Replaced {
		t.Errorf("put after a delete: replaced=%v err=%v, want a new one", m.Replaced, err)
	}
}
