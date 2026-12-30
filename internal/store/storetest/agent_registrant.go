package storetest

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RunAgentRegistrant runs the contract of who registered an agent against a
// store. Its own runner, not a row of Run, as RunVolumeCreator is.
func RunAgentRegistrant(t *testing.T, factory Factory) {
	t.Helper()
	for name, test := range map[string]func(*testing.T, store.Store){
		"DynamicAgentCreatorIsKept":     testDynamicAgentCreatorIsKept,
		"DynamicAgentWriteNamesTheRow":  testDynamicAgentWriteNamesTheRow,
		"DynamicAgentOneFirstPutWins":   testDynamicAgentOneFirstPutWins,
		"DynamicAgentPutTakesAnExpired": testDynamicAgentPutTakesAnExpired,
		"DynamicAgentListIsATenants":    testDynamicAgentListIsATenants,
	} {
		t.Run(name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			test(t, s)
		})
	}
}

// PutRegistration stores a, an agent registered under a name nobody holds, for
// a test that needs one to be there.
func PutRegistration(t *testing.T, s store.Store, a store.DynamicAgent) {
	t.Helper()
	if ok, err := s.DynamicAgentPut(context.Background(), a, time.Time{}); err != nil || !ok {
		t.Fatalf("register %s/%s: written %v, %v", a.TenantID, a.Name, ok, err)
	}
}

func registration(name, subject string) store.DynamicAgent {
	a := store.DynamicAgent{TenantID: "acme", Name: name, Definition: []byte(`{}`), Description: subject, CreatedAt: time.Now()}
	if subject != "" {
		a.Creator = store.DefPromoter{Class: store.DefPromoterMember, Subject: &authz.SubjectRef{TenantID: "acme", Subject: subject, Class: "member"}}
	}
	return a
}

// testDynamicAgentCreatorIsKept: every read gives who registered the agent, a
// replacement records its own, and one never recorded reads as unrecorded, not
// as nobody's.
func testDynamicAgentCreatorIsKept(t *testing.T, s store.Store) {
	ctx := context.Background()
	nobody := registration("open", "")
	nobody.Creator.Class = store.DefPromoterNobody
	replaced := registration("desk", "eve")
	want := map[string]store.DefPromoter{"desk": replaced.Creator, "old": {}, "open": nobody.Creator}
	for _, a := range []store.DynamicAgent{registration("desk", "bob"), registration("old", ""), nobody} {
		PutRegistration(t, s, a)
	}
	first, err := s.DynamicAgentGet(ctx, "acme", "desk")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := s.DynamicAgentPut(ctx, replaced, first.CreatedAt); err != nil || !ok {
		t.Fatalf("replace = %v %v", ok, err)
	}
	list, err := s.DynamicAgentList(ctx, "acme", false)
	if err != nil || len(list) != len(want) {
		t.Fatalf("list: %d rows (%v), want %d", len(list), err, len(want))
	}
	for name := range want {
		a, err := s.DynamicAgentGet(ctx, "acme", name)
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, a)
	}
	for _, a := range list {
		if !reflect.DeepEqual(a.Creator, want[a.Name]) {
			t.Errorf("%s: registered by %+v, want %+v", a.Name, a.Creator, want[a.Name])
		}
	}
}

// testDynamicAgentWriteNamesTheRow: a put or a delete that names the
// registration it judged does nothing to another one.
func testDynamicAgentWriteNamesTheRow(t *testing.T, s store.Store) {
	ctx := context.Background()
	holds := func(want string) store.DynamicAgent {
		t.Helper()
		a, err := s.DynamicAgentGet(ctx, "acme", "desk")
		if err != nil || a.Description != want {
			t.Fatalf("the name holds %q (%v), want %q", a.Description, err, want)
		}
		return a
	}
	put := func(subject string, seen time.Time, want bool) {
		t.Helper()
		if ok, err := s.DynamicAgentPut(ctx, registration("desk", subject), seen); err != nil || ok != want {
			t.Fatalf("%s's put = %v %v, want %v", subject, ok, err, want)
		}
	}
	remove := func(seen time.Time, want bool) {
		t.Helper()
		if ok, err := s.DynamicAgentDelete(ctx, "acme", "desk", seen); err != nil || ok != want {
			t.Fatalf("delete = %v %v, want %v", ok, err, want)
		}
	}
	put("bob", time.Time{}, true)
	first := holds("bob")
	put("eve", time.Time{}, false)
	holds("bob")
	put("bob again", first.CreatedAt, true)
	second := holds("bob again")
	put("eve", first.CreatedAt, false)
	remove(first.CreatedAt, false)
	if ok, err := s.DynamicAgentDelete(ctx, "globex", "desk", second.CreatedAt); err != nil || ok {
		t.Fatalf("another tenant's delete = %v %v", ok, err)
	}
	holds("bob again")
	remove(second.CreatedAt, true)
	put("eve", second.CreatedAt, true) // nothing there to be another's
	holds("eve")
}

func testDynamicAgentOneFirstPutWins(t *testing.T, s store.Store) {
	var wg sync.WaitGroup
	var won atomic.Int32
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := s.DynamicAgentPut(context.Background(), registration("desk", fmt.Sprintf("m%d", i)), time.Time{})
			if err != nil {
				t.Error(err)
			}
			if ok {
				won.Add(1)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Errorf("%d puts of a free name were written, want 1", won.Load())
	}
}

// testDynamicAgentPutTakesAnExpired: an expired registration no sweep has
// reached does not keep the name, as DynamicAgentGet does not serve it.
func testDynamicAgentPutTakesAnExpired(t *testing.T, s store.Store) {
	ctx := context.Background()
	gone := registration("desk", "ops")
	gone.CreatedAt, gone.ExpiresAt = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
	PutRegistration(t, s, gone)
	next := registration("desk", "bob")
	next.ExpiresAt = time.Now().Add(time.Hour)
	if ok, err := s.DynamicAgentPut(ctx, next, time.Time{}); err != nil || !ok {
		t.Fatalf("put over an expired registration = %v %v", ok, err)
	}
	if ok, err := s.DynamicAgentPut(ctx, registration("desk", "eve"), time.Time{}); err != nil || ok {
		t.Fatalf("put over a live registration = %v %v", ok, err)
	}
}

// testDynamicAgentListIsATenants: the limit counts only the registrations the
// tenant is shown, so another tenant's newer ones hide none of them.
func testDynamicAgentListIsATenants(t *testing.T, s store.Store) {
	ctx := context.Background()
	put := func(tenant, name string, age time.Duration, expires time.Time) {
		PutRegistration(t, s, store.DynamicAgent{TenantID: tenant, Name: name, Definition: []byte(`{}`), CreatedAt: time.Now().Add(-age), ExpiresAt: expires})
	}
	put("", "shared", 3*time.Hour, time.Time{})
	put("acme", "acmes", 2*time.Hour, time.Now().Add(time.Hour))
	put("acme", "ended", 2*time.Hour, time.Now().Add(-time.Hour))
	put("", "shared-ended", 2*time.Hour, time.Now().Add(-time.Hour))
	for i := range 200 {
		put("globex", fmt.Sprintf("globexs-%d", i), time.Hour, time.Time{})
	}
	for _, c := range []struct {
		tenant string
		want   []string
	}{{"acme", []string{"acmes", "shared"}}, {"initech", []string{"shared"}}, {"", []string{"shared"}}} {
		list, err := s.DynamicAgentList(ctx, c.tenant, false)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, a := range list {
			got = append(got, a.Name)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("tenant %q: %v, want %v", c.tenant, got, c.want)
		}
	}
	every, err := s.DynamicAgentList(ctx, "acme", true)
	if err != nil || len(every) != 200 || every[0].TenantID != "globex" {
		t.Errorf("all tenants: %d rows (%v), want the 200 newest, globex's", len(every), err)
	}
}

// RunAgentRegistrantOldReplace: a server from before the record replaces a
// registration and leaves the two columns as they were. The registrant on the
// row is then of the registration before it, so the row reads as unrecorded.
// oldReplace is that server's statement for (acme, desk).
func RunAgentRegistrantOldReplace(t *testing.T, s store.Store, oldReplace func(created time.Time) error) {
	t.Helper()
	ctx := context.Background()
	PutRegistration(t, s, registration("desk", "bob"))
	if a, err := s.DynamicAgentGet(ctx, "acme", "desk"); err != nil || a.Creator.Subject == nil {
		t.Fatalf("registered by %+v (%v), want bob", a.Creator, err)
	}
	if err := oldReplace(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	a, err := s.DynamicAgentGet(ctx, "acme", "desk")
	if err != nil || a.Description != "old" {
		t.Fatalf("the name holds %q (%v), want the old server's", a.Description, err)
	}
	if a.Creator.Recorded() || a.Creator.Subject != nil {
		t.Errorf("registered by %+v, want unrecorded", a.Creator)
	}
	// Judged and replaced by this version, it has a registrant again.
	if ok, err := s.DynamicAgentPut(ctx, registration("desk", "eve"), a.CreatedAt); err != nil || !ok {
		t.Fatalf("put = %v %v", ok, err)
	}
	if a, err := s.DynamicAgentGet(ctx, "acme", "desk"); err != nil || a.Creator.Subject == nil || a.Creator.Subject.Subject != "eve" {
		t.Errorf("registered by %+v (%v), want eve", a.Creator, err)
	}
}
