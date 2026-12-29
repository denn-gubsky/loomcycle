package credential

import (
	"context"
	"errors"
	"testing"
)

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

// A rotation keeps the lend and the user name of the writer's own credential,
// and another writer's value starts without them: whom the member lent theirs
// to is not whom an operator lends one to.
func TestEngine_AMembersLendDoesNotPassToAnotherWritersValue(t *testing.T) {
	alice, bob := &Writer{TenantID: "t", Subject: "alice"}, &Writer{TenantID: "t", Subject: "bob"}
	for name, tc := range map[string]struct {
		next *Writer
		kept bool
	}{"the same member": {alice, true}, "another member": {bob, false}, "an operator": {nil, false}} {
		e := newEngine(t, testKey(1))
		ctx := context.Background()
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
