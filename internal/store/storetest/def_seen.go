package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// defSeenTests are Run's entries for this file.
func defSeenTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"DefSeen_AWriteAppliesOnlyWhileWhatWasSeenHolds", testDefSeenWrites},
		{"DefSeen_FollowsTheTierARunResolves", testDefSeenTiers},
		{"DefSeen_AnAgentsRegistrationIsPartOfIt", testDefSeenRegistration},
		{"DefSeen_ConcurrentConditionalPromotesHaveOneWinner", testDefSeenConcurrent},
	}
}

// seenKind is one definition kind's conditional writes.
type seenKind struct {
	kind    store.DefKind
	create  func(id, tenant string) error
	promote func(id, tenant string, seen ...store.DefSeen) error
	retire  func(id string, retired bool, seen ...store.DefSeen) error
	// state is the active def id ("" = none) and which of ids are retired.
	active  func(tenant string) (string, error)
	retired func(id string) (bool, error)
	// more are the kind's other conditional writes, each of which changes
	// something when "a" is active and "b" is a live version.
	more map[string]func(tenant string, seen ...store.DefSeen) error
}

func seenKinds(s store.Store, name string) []seenKind {
	ctx := context.Background()
	body := func(id string) json.RawMessage { return json.RawMessage(`{"v":"` + id + `"}`) }
	return []seenKind{
		{kind: store.DefKindAgent,
			create: func(id, tenant string) error {
				_, err := s.AgentDefCreate(ctx, store.AgentDefRow{DefID: id, Name: name, TenantID: tenant, Definition: body(id)})
				return err
			},
			promote: func(id, tenant string, seen ...store.DefSeen) error {
				return s.AgentDefSetActive(ctx, tenant, name, id, "", store.DefPromoter{}, seen...)
			},
			retire: func(id string, retired bool, seen ...store.DefSeen) error {
				return s.AgentDefSetRetired(ctx, id, retired, seen...)
			},
			active: func(tenant string) (string, error) {
				r, err := s.AgentDefGetActive(ctx, tenant, name)
				return r.DefID, err
			},
			retired: func(id string) (bool, error) { r, err := s.AgentDefGet(ctx, id); return r.Retired, err },
			more: map[string]func(string, ...store.DefSeen) error{
				"promote and retire the others": func(tenant string, seen ...store.DefSeen) error {
					_, err := s.AgentDefSetActiveRetireOthers(ctx, tenant, name, "agent-b", "", store.DefPromoter{}, false, seen...)
					return err
				},
				"retire by name": func(tenant string, seen ...store.DefSeen) error {
					_, err := s.AgentDefRetireAllByName(ctx, tenant, name, false, seen...)
					return err
				},
			}},
		{kind: store.DefKindTeam,
			create: func(id, tenant string) error {
				_, err := s.TeamDefCreate(ctx, store.TeamDefRow{DefID: id, Name: name, TenantID: tenant, Definition: body(id)})
				return err
			},
			promote: func(id, tenant string, seen ...store.DefSeen) error {
				return s.TeamDefSetActive(ctx, tenant, name, id, "", store.TeamDefPromoter{}, seen...)
			},
			retire: func(id string, retired bool, seen ...store.DefSeen) error {
				return s.TeamDefSetRetired(ctx, id, retired, seen...)
			},
			active: func(tenant string) (string, error) {
				r, err := s.TeamDefGetActive(ctx, tenant, name)
				return r.DefID, err
			},
			retired: func(id string) (bool, error) { r, err := s.TeamDefGet(ctx, id); return r.Retired, err },
			more: map[string]func(string, ...store.DefSeen) error{
				"delete": func(tenant string, seen ...store.DefSeen) error {
					_, err := s.TeamDefDelete(ctx, tenant, name, seen...)
					return err
				},
			}},
		{kind: store.DefKindHook,
			create: func(id, tenant string) error {
				_, err := s.HookDefCreate(ctx, store.HookDefRow{DefID: id, Name: name, TenantID: tenant, Definition: body(id)})
				return err
			},
			promote: func(id, tenant string, seen ...store.DefSeen) error {
				return s.HookDefSetActive(ctx, tenant, name, id, "", store.DefPromoter{}, seen...)
			},
			retire: func(id string, retired bool, seen ...store.DefSeen) error {
				return s.HookDefSetRetired(ctx, id, retired, seen...)
			},
			active: func(tenant string) (string, error) {
				r, err := s.HookDefGetActive(ctx, tenant, name)
				return r.DefID, err
			},
			retired: func(id string) (bool, error) { r, err := s.HookDefGet(ctx, id); return r.Retired, err },
			more: map[string]func(string, ...store.DefSeen) error{
				"delete": func(tenant string, seen ...store.DefSeen) error {
					_, err := s.HookDefDelete(ctx, tenant, name, seen...)
					return err
				},
			}},
	}
}

func (k seenKind) id(v string) string { return string(k.kind) + "-" + v }

// is fails the test unless id is active in tenant ("" = no pointer).
func (k seenKind) is(t *testing.T, what, tenant, id string) {
	t.Helper()
	got, err := k.active(tenant)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		got, err = "", nil
	}
	if err != nil || got != id {
		t.Errorf("%s: active in %q = %q (%v), want %q", what, tenant, got, err, id)
	}
}

func ok(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

func refusedAsChanged(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrDefChanged) {
		t.Errorf("%s: err = %v, want store.ErrDefChanged", what, err)
	}
}

func seenNow(t *testing.T, s store.Store, k seenKind, tenant, name string) store.DefSeen {
	t.Helper()
	seen, err := s.DefSeenNow(context.Background(), k.kind, tenant, name)
	ok(t, "read what is there", err)
	if seen == "" {
		t.Fatal("DefSeenNow answered the state that sets no condition")
	}
	return seen
}

// A conditional write applies while the name is as it was seen, and else
// answers ErrDefChanged and writes nothing: when a version appeared where none
// was seen, when another one is active, when the same one was made active
// again, and when the active one was retired. "" sets no condition.
func testDefSeenWrites(t *testing.T, s store.Store) {
	const tenant, name = "acme", "seen"
	for _, k := range seenKinds(s, name) {
		a, b := k.id("a"), k.id("b")
		ok(t, "create a", k.create(a, tenant))
		ok(t, "create b", k.create(b, tenant))

		none := seenNow(t, s, k, tenant, name)
		ok(t, "promote over nothing, as seen", k.promote(a, tenant, none))
		k.is(t, "promote over nothing, as seen", tenant, a)
		refusedAsChanged(t, "promote where a version appeared", k.promote(b, tenant, none))
		k.is(t, "promote where a version appeared", tenant, a)

		aActive := seenNow(t, s, k, tenant, name)
		ok(t, "promote over what was seen", k.promote(b, tenant, aActive))
		k.is(t, "promote over what was seen", tenant, b)
		refusedAsChanged(t, "promote where another version is active", k.promote(a, tenant, aActive))
		k.is(t, "promote where another version is active", tenant, b)

		// Back to a: the same version, made active by a later promote.
		time.Sleep(2 * time.Millisecond) // promoted_at is read back in microseconds
		ok(t, "promote with no condition", k.promote(a, tenant, ""))
		refusedAsChanged(t, "promote where the same version was promoted again", k.promote(b, tenant, aActive))
		k.is(t, "promote where the same version was promoted again", tenant, a)

		aActive = seenNow(t, s, k, tenant, name)
		ok(t, "retire the active version", k.retire(a, true))
		refusedAsChanged(t, "promote where the active version was retired", k.promote(b, tenant, aActive))
		refusedAsChanged(t, "un-retire where the active version was retired", k.retire(a, false, aActive))
		for write, do := range k.more {
			refusedAsChanged(t, write+" where the active version was retired", do(tenant, aActive))
		}
		for id, want := range map[string]bool{a: true, b: false} {
			if got, err := k.retired(id); err != nil || got != want {
				t.Errorf("after the refused writes %s retired = %v (%v), want %v", id, got, err, want)
			}
		}
		left := a
		if k.kind == store.DefKindAgent { // retiring an agent's active version clears its pointer
			left = ""
		}
		k.is(t, "after the refused writes", tenant, left)

		ok(t, "un-retire, as seen", k.retire(a, false, seenNow(t, s, k, tenant, name)))
		if got, err := k.retired(a); err != nil || got {
			t.Errorf("un-retire, as seen: retired = %v (%v)", got, err)
		}
		// Unchanged, each of the other writes applies.
		for write, do := range k.more {
			_ = k.create(a, tenant) // deleted by the one before, or still there
			_ = k.create(b, tenant)
			ok(t, "restore a", k.retire(a, false))
			ok(t, "restore b", k.retire(b, false))
			ok(t, "promote a", k.promote(a, tenant))
			ok(t, write+", as seen", do(tenant, seenNow(t, s, k, tenant, name)))
			if got, _ := k.active(tenant); got == a {
				t.Errorf("%s, as seen, changed nothing", write)
			}
		}
	}
}

// What the shared tier holds is part of it while the tenant has no live
// version of its own, and only then. Another tenant's is never.
func testDefSeenTiers(t *testing.T, s store.Store) {
	const tenant, name = "acme", "tiers"
	for _, k := range seenKinds(s, name) {
		own, shared, other := k.id("own"), k.id("shared"), k.id("other")
		ok(t, "create own", k.create(own, tenant))
		ok(t, "create shared", k.create(shared, ""))
		ok(t, "create other", k.create(other, "globex"))

		seen := seenNow(t, s, k, tenant, name)
		ok(t, "promote in another tenant", k.promote(other, "globex"))
		if now := seenNow(t, s, k, tenant, name); now != seen {
			t.Errorf("%s: another tenant's promote changed %q to %q", k.kind, seen, now)
		}
		ok(t, "promote in the shared tier", k.promote(shared, ""))
		refusedAsChanged(t, "promote where a shared version appeared", k.promote(own, tenant, seen))
		k.is(t, "promote where a shared version appeared", tenant, "")

		seen = seenNow(t, s, k, tenant, name)
		ok(t, "retire the shared version", k.retire(shared, true))
		refusedAsChanged(t, "promote where the shared version was retired", k.promote(own, tenant, seen))
		k.is(t, "promote where the shared version was retired", tenant, "")

		ok(t, "promote own", k.promote(own, tenant))
		seen = seenNow(t, s, k, tenant, name)
		ok(t, "restore the shared version", k.retire(shared, false))
		ok(t, "promote in the shared tier", k.promote(shared, ""))
		ok(t, "promote over the own version, as seen", k.promote(own, tenant, seen))
	}
}

// A run of an agent's name gets a registered agent before any version, so
// registering one or removing it changes what was seen.
func testDefSeenRegistration(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "registered"
	k := seenKinds(s, name)[0]
	ok(t, "create", k.create("agent-reg", "acme"))
	for _, tier := range []string{"acme", ""} {
		none := seenNow(t, s, k, "acme", name)
		made := time.Now().Truncate(time.Microsecond)
		if done, err := s.DynamicAgentPut(ctx, store.DynamicAgent{TenantID: tier, Name: name, Definition: []byte(`{}`), CreatedAt: made}, time.Time{}); err != nil || !done {
			t.Fatalf("register in %q: %v, %v", tier, done, err)
		}
		refusedAsChanged(t, "promote where an agent was registered", k.promote("agent-reg", "acme", none))
		there := seenNow(t, s, k, "acme", name)
		if done, err := s.DynamicAgentDelete(ctx, tier, name, made); err != nil || !done {
			t.Fatalf("unregister in %q: %v, %v", tier, done, err)
		}
		refusedAsChanged(t, "promote where a registered agent was removed", k.promote("agent-reg", "acme", there))
		k.is(t, "after the refused writes", "acme", "")

		// An expired one is not a registration, swept or not.
		if done, err := s.DynamicAgentPut(ctx, store.DynamicAgent{TenantID: tier, Name: name, Definition: []byte(`{}`), CreatedAt: made, ExpiresAt: made.Add(-time.Hour)}, time.Time{}); err != nil || !done {
			t.Fatalf("register an expired one in %q: %v, %v", tier, done, err)
		}
		if now := seenNow(t, s, k, "acme", name); now != none {
			t.Errorf("an expired registration in %q changed %q to %q", tier, none, now)
		}
	}
}

// Writers that saw the same state race: one applies, every other is refused.
func testDefSeenConcurrent(t *testing.T, s store.Store) {
	const tenant, name, writers = "acme", "contended", 8
	for _, k := range seenKinds(s, name) {
		ids := make([]string, writers)
		for i := range ids {
			ids[i] = k.id("w" + string(rune('0'+i)))
			ok(t, "create", k.create(ids[i], tenant))
		}
		seen := seenNow(t, s, k, tenant, name)
		errs := make([]error, writers)
		done := make(chan struct{})
		for i := range ids {
			errs[i] = errors.New("the promote panicked")
			safego.Go(context.Background(), "test: conditional promote", func() {
				defer func() { done <- struct{}{} }()
				errs[i] = k.promote(ids[i], tenant, seen)
			})
		}
		for range ids {
			<-done
		}
		won := ""
		for i, err := range errs {
			switch {
			case err == nil && won == "":
				won = ids[i]
			case err == nil:
				t.Errorf("%s: both %s and %s were made active over the same state", k.kind, won, ids[i])
			default:
				refusedAsChanged(t, "a promote that lost", err)
			}
		}
		k.is(t, "after the race", tenant, won)
	}
}
