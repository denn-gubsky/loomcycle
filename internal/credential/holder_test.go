package credential

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
)

// A credential a member wrote as the agent's holder resolves while they hold
// it and is refused once they do not, on every path the agent's own run uses
// one, with nothing used in its place (a child it is lent to:
// TestLend_UnusableRecordedLendIsRefusedNotTakenFromTheTenant). One an operator
// wrote never asks.
func TestEngine_AFormerHoldersAgentCredentialIsRefused(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := context.Background()
	id := Identity{TenantID: "t", Scope: "agent", ScopeID: "helper", Name: "K"}
	if _, err := e.PutInline(ctx, Identity{TenantID: "t", Scope: "tenant", Name: "K"}, "tenant-value", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	secret := base64.StdEncoding.EncodeToString([]byte("member-value-0123456789abcdef0123"))
	if _, err := e.PutInlineUnplaced(ctx, id, secret, nil, nil, nil, nil, &Writer{TenantID: "t", Subject: "alice"}); err != nil {
		t.Fatal(err)
	}
	asked, holder := 0, "alice"
	var fault error
	check := func(_ context.Context, tenant, agent string, w Writer) (bool, error) {
		asked++
		return tenant == "t" && agent == "helper" && w == Writer{TenantID: "t", Subject: holder}, fault
	}

	agentOnly := Scopes{Agent: true}
	uses := map[string]func() error{
		"resolve":      func() error { _, _, err := e.Resolve(ctx, "t", "helper", "", "K"); return err },
		"has key":      func() error { _, err := e.HasKey(ctx, "t", "helper", "", "K"); return err },
		"key material": func() error { _, _, err := e.ResolveKeyMaterial(ctx, "t", "helper", "", "K", agentOnly); return err },
		"kms secret":   func() error { _, _, err := e.ResolveKMSSecret(ctx, id); return err },
	}
	refused := func(when string, want error, former bool) {
		t.Helper()
		for name, use := range uses {
			err := use()
			if !errors.Is(err, want) || HeldButUnusable(err) != (want != nil) || errors.Is(err, ErrFormerHolder) != former {
				t.Errorf("%s, %s: %v, want %v", when, name, err, want)
			}
			if fault != nil && !errors.Is(err, fault) {
				t.Errorf("%s, %s: %v does not carry its cause", when, name, err)
			}
		}
		m, err := e.Get(ctx, id)
		list, lerr := e.List(ctx, "t", "agent", "helper")
		if err != nil || lerr != nil || len(list) != 1 || m.FormerHolder != former || list[0].FormerHolder != former {
			t.Errorf("%s: former holder get=%v (%v) list=%+v (%v), want %v", when, m.FormerHolder, err, list, lerr, former)
		}
		if unknown := want != nil && !former; errors.Is(m.HolderErr, ErrHolderUnknown) != unknown || len(list) == 1 && errors.Is(list[0].HolderErr, ErrHolderUnknown) != unknown {
			t.Errorf("%s: get and list say the holder is unread = %v, want %v", when, m.HolderErr, unknown)
		}
	}
	refused("nothing can say who holds it", ErrHolderUnknown, false)
	e.SetHoldsAgent(check)
	refused("the writer holds the agent", nil, false)
	fault = errors.New("store down")
	refused("the holder cannot be read", ErrHolderUnknown, false)
	fault, holder = nil, "bob"
	refused("another holds it", ErrFormerHolder, true)

	// An operator's write replaces it, and asks nothing.
	if _, err := e.PutInline(ctx, id, secret, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	asked = 0
	refused("an operator wrote it", nil, false)
	if asked != 0 {
		t.Errorf("an operator's credential asked who holds the agent %d times", asked)
	}
}

// Delete answers with the row it deleted, or refused to, as read under its own
// lock: what the caller's audit record is made from.
func TestEngine_DeleteReturnsTheRowItJudged(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := context.Background()
	mustPutKey(t, e, tenantKey("key"), "hmac-sha256", "key-material")
	if m, found, err := e.Delete(ctx, tenantKey("key")); !errors.Is(err, ErrKeyInUse) || !found || m.Usage != UsageCrypto || m.KeyType != "hmac-sha256" {
		t.Errorf("a key in use: %+v found=%v err=%v", m, found, err)
	}
	placed := Identity{TenantID: "t", Scope: "user", ScopeID: "ana", Name: "forge"}
	if _, err := e.PlaceInline(ctx, placed, "v", nil, placedURLs(), nil, "op"); err != nil {
		t.Fatal(err)
	}
	if m, found, err := e.Delete(ctx, placed); err != nil || !found || m.PlacedBy != "op" || m.Definition != nil {
		t.Errorf("a placed one: %+v found=%v err=%v", m, found, err)
	}
	if m, found, err := e.Delete(ctx, placed); err != nil || found || m.Name != "" {
		t.Errorf("a missing one: %+v found=%v err=%v", m, found, err)
	}
}

// What a former holder wrote may be replaced by an operator's placement, where
// a current holder's is a conflict, and neither the lend nor the user name the
// former holder chose passes to the new value.
func TestEngine_AFormerHoldersCredentialGivesWayToAPlacement(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := context.Background()
	id := Identity{TenantID: "t", Scope: "agent", ScopeID: "helper", Name: "K"}
	holds := true
	var down error
	e.SetHoldsAgent(func(context.Context, string, string, Writer) (bool, error) { return holds, down })
	user := "alice"
	put := func() {
		t.Helper()
		if _, err := e.PutInlineUnplaced(ctx, id, "v", nil, nil, &user, &[]string{"child"}, &Writer{TenantID: "t", Subject: "alice"}); err != nil {
			t.Fatal(err)
		}
	}
	put()
	if _, err := e.PlaceInline(ctx, id, "op", nil, placedURLs(), nil, "op"); !errors.Is(err, ErrPlacementConflict) {
		t.Fatalf("placing over the holder's = %v, want a conflict", err)
	}
	down = errors.New("store down")
	if _, err := e.PlaceInline(ctx, id, "op", nil, placedURLs(), nil, "op"); !errors.Is(err, down) || !errors.Is(err, ErrHolderUnknown) || errors.Is(err, ErrPlacementConflict) {
		t.Errorf("placing with the holder unread = %v, want the fault", err)
	}
	down = nil
	if res, _, err := e.Resolve(ctx, "t", "helper", "", "K"); err != nil || res.Value != "v" {
		t.Errorf("after the refused placements the holder's value = %q (%v), want it kept", res.Value, err)
	}
	holds = false
	if m, err := e.PutInline(ctx, id, "op", nil, nil, nil); err != nil || len(m.LendTo) != 0 || m.Username != "" {
		t.Errorf("an operator's write over it: %+v err=%v, want no lend and no user name", m, err)
	}
	holds = true
	put()
	holds = false
	m, err := e.PlaceInline(ctx, id, "op", nil, placedURLs(), nil, "op")
	if !m.Replaced || m.ReplacedPlacement != "" {
		t.Errorf("placing over it reports replaced=%v by %q, want a value nobody placed", m.Replaced, m.ReplacedPlacement)
	}
	if m, err := e.PlaceInline(ctx, id, "op2", nil, placedURLs(), nil, "op"); err != nil || m.ReplacedPlacement != "op" {
		t.Errorf("rotating the placement reports %q (%v), want op", m.ReplacedPlacement, err)
	}
	if err != nil || m.PlacedBy != "op" || len(m.LendTo) != 0 || m.Username != "" {
		t.Errorf("placing over a former holder's: %+v err=%v", m, err)
	}
}

// A rotation keeps the lend and the user name of the writer's own credential,
// and another writer's value starts without them: whom the member lent theirs
// to is not whom an operator lends one to, even while the member holds the
// agent.
func TestEngine_AMembersLendDoesNotPassToAnotherWritersValue(t *testing.T) {
	alice, bob := &Writer{TenantID: "t", Subject: "alice"}, &Writer{TenantID: "t", Subject: "bob"}
	for name, tc := range map[string]struct {
		next *Writer
		kept bool
	}{"the same member": {alice, true}, "another member": {bob, false}, "an operator": {nil, false}} {
		e := newEngine(t, testKey(1))
		ctx := context.Background()
		e.SetHoldsAgent(func(context.Context, string, string, Writer) (bool, error) { return true, nil })
		id := Identity{TenantID: "t", Scope: "agent", ScopeID: "helper", Name: "K"}
		user := "alice"
		if _, err := e.PutInlineUnplaced(ctx, id, "v1", nil, nil, &user, &[]string{"child"}, alice); err != nil {
			t.Fatal(err)
		}
		m, err := e.PutInlineUnplaced(ctx, id, "v2", nil, nil, nil, nil, tc.next)
		if err != nil || (len(m.LendTo) == 1) != tc.kept || (m.Username == "alice") != tc.kept {
			t.Errorf("%s: lend_to %v, username %q, err %v, want kept %v", name, m.LendTo, m.Username, err, tc.kept)
		}
	}
}

// An operator outside a run clears what a former holder wrote, and not what a
// current one did, nor one whose holder cannot be read.
func TestEngine_DeletePlacedClearsAFormerHoldersCredentialOnly(t *testing.T) {
	e := newEngine(t, testKey(1))
	ctx := context.Background()
	id := Identity{TenantID: "t", Scope: "agent", ScopeID: "helper", Name: "K"}
	holds, down := true, error(nil)
	e.SetHoldsAgent(func(context.Context, string, string, Writer) (bool, error) { return holds, down })
	if _, err := e.PutInlineUnplaced(ctx, id, "v", nil, nil, nil, nil, &Writer{TenantID: "t", Subject: "alice"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.DeletePlaced(ctx, id); !errors.Is(err, ErrPlacementConflict) {
		t.Errorf("the holder's = %v, want a conflict", err)
	}
	down = errors.New("store down")
	if _, _, err := e.DeletePlaced(ctx, id); err == nil || errors.Is(err, ErrPlacementConflict) {
		t.Errorf("with the holder unread = %v, want the fault", err)
	}
	holds, down = false, nil
	if found, by, err := e.DeletePlaced(ctx, id); err != nil || !found || by != "" {
		t.Errorf("a former holder's = found %v, by %q, err %v, want it deleted", found, by, err)
	}
	if _, found, err := e.Resolve(ctx, "t", "helper", "", "K"); err != nil || found {
		t.Errorf("after the delete found=%v err=%v", found, err)
	}
}
