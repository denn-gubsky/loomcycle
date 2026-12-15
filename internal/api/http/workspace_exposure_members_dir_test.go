package http

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
)

// pendingUsers reads every user with a status the store does not write
// today, as a later status (an invitation not yet taken) would read.
type pendingUsers struct{ store.Store }

func (p pendingUsers) UserGet(ctx context.Context, tenantID, subject string) (store.UserRow, error) {
	row, err := p.Store.UserGet(ctx, tenantID, subject)
	row.Status = "pending"
	return row, err
}

// The member directory reads people in the surface's tenant only, closes
// their groups and asks the access-control ceiling (RFC IH D4, D5): a
// tenant-mode member may view and act, an isolated user neither unless a
// rule allows it, and a user of another tenant or a disabled one is no one.
func TestSurfaceShare_IsolatedUserNeedsExplicitAllow(t *testing.T) {
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "dir.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := authz.WithMode(context.Background(), authz.ModeEnforce)
	for _, u := range []store.UserRow{
		{TenantID: "acme", Subject: "bob", AccessMode: "tenant", Status: "active"},
		{TenantID: "acme", Subject: "ivy", AccessMode: "isolated", Status: "active"},
		{TenantID: "acme", Subject: "gone", AccessMode: "tenant", Status: "disabled"},
		{TenantID: "other", Subject: "zed", AccessMode: "tenant", Status: "active"},
	} {
		if err := st.UserCreate(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: "proj"}); err != nil {
		t.Fatal(err)
	}
	if err := st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: "proj", MemberKind: store.GroupMemberUser, MemberID: "bob"}); err != nil {
		t.Fatal(err)
	}
	d := surfaceMemberDirectory{&Server{store: st, aclResolver: aclres.New(st, authz.ModeEnforce, 0)}}
	bob, err := d.Member(ctx, "acme", "bob", "planner")
	if err != nil || !bob.Exists || !bob.View || !bob.Act || !slices.Contains(bob.Groups, "proj") {
		t.Fatalf("bob = %+v, %v; want a member who may view and act, in proj", bob, err)
	}
	ivy, err := d.Member(ctx, "acme", "ivy", "planner")
	if err != nil || !ivy.Exists || ivy.View || ivy.Act {
		t.Fatalf("ivy (isolated) = %+v, %v; want no view and no act", ivy, err)
	}
	for _, c := range []struct{ tenant, subject string }{{"acme", "gone"}, {"acme", "zed"}, {"acme", "nobody"}} {
		if f, err := d.Member(ctx, c.tenant, c.subject, "planner"); err != nil || f.Exists {
			t.Errorf("%s/%s = %+v, %v; want no one", c.tenant, c.subject, f, err)
		}
	}
	// Only an active user is one: a status the directory does not know
	// (a pending invitation, say) admits no one.
	pd := surfaceMemberDirectory{&Server{store: pendingUsers{st}, aclResolver: aclres.New(st, authz.ModeEnforce, 0)}}
	if f, err := pd.Member(ctx, "acme", "bob", "planner"); err != nil || f.Exists {
		t.Errorf("a pending bob = %+v, %v; want no one", f, err)
	}
	if ok, _ := d.GroupExists(ctx, "acme", "proj"); !ok {
		t.Error("acme's group proj not found")
	}
	if ok, _ := d.GroupExists(ctx, "other", "proj"); ok {
		t.Error("another tenant finds acme's group")
	}
}

// The request's own credential narrows a member's view and act (L6 of the
// review of #3561): a rule bound to the member's token denies what the
// user's rules allow. Only a deny narrows, a credential that is not the
// member's narrows nothing, and a set that could not be read admits nothing.
func TestSurfaceMemberDirectory_CallerCredentialDenyNarrows(t *testing.T) {
	d := surfaceMemberDirectory{}
	deny := func(action string) authz.Rule {
		return authz.Rule{Effect: authz.Deny, Actions: []string{action}, Resources: []string{"surface:planner"}}
	}
	as := func(p auth.Principal) context.Context {
		return authz.WithMode(auth.WithPrincipal(context.Background(), p), authz.ModeCompat)
	}
	bob := func(rules ...authz.Rule) auth.Principal {
		return auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{"runs:read"}, Effective: memberBaselineSet(t, "acme", "bob", rules...)}
	}
	for _, c := range []struct {
		name      string
		ctx       context.Context
		view, act bool
	}{
		{"no credential", context.Background(), true, true},
		{"the member's, no rule", as(bob()), true, true},
		{"the member's, view denied", as(bob(deny("view"))), false, true},
		{"the member's, act denied", as(bob(deny("act"))), true, false},
		{"another person's, view denied", as(auth.Principal{TenantID: "acme", Subject: "carol", Effective: memberBaselineSet(t, "acme", "carol", deny("view"))}), true, true},
		{"the member's, unreadable set", as(auth.Principal{TenantID: "acme", Subject: "bob", ACLFault: true}), false, false},
		{"the member's, no set where enforced", authz.WithMode(auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "acme", Subject: "bob"}), authz.ModeEnforce), false, false},
	} {
		view, act := d.CallerCeiling(c.ctx, "acme", "bob", "planner")
		if view != c.view || act != c.act {
			t.Errorf("%s: view %v act %v; want %v %v", c.name, view, act, c.view, c.act)
		}
	}
}
