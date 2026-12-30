package http

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
)

// TestListAgents_ATenantSeesItsOwnAndSharedRegistrationsOnly: list_agents is
// offered to every tenant's session, and a registration's description, tools
// and model are its tenant's own. An admin, the legacy token and a server with
// no sign-in see all, as in the Library lists.
func TestListAgents_ATenantSeesItsOwnAndSharedRegistrationsOnly(t *testing.T) {
	h := newReviewHarness(t)
	member, err := auth.GrantableUserScopes("tenant")
	if err != nil {
		t.Fatal(err)
	}
	as := func(tenant, subject string, scopes ...string) context.Context {
		return auth.WithPrincipal(context.Background(), auth.Principal{TenantID: tenant, Subject: subject, Scopes: scopes})
	}
	admin := as("", "root", auth.ScopeAdmin)
	for name, ctx := range map[string]context.Context{
		"acmes":   as("acme", "ops", auth.ScopeTenant),
		"globexs": as("globex", "ops", auth.ScopeTenant),
		"shared":  admin,
	} {
		if _, err := h.srv.RegisterAgent(ctx, connector.RegisterAgentRequest{Name: name, SystemPrompt: "p", Description: "about " + name, Tools: []string{"Read"}}); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	legacy := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "default", Subject: "default", Scopes: []string{auth.ScopeAdmin}, Legacy: true})
	all := []string{"acmes", "globexs", "shared"}
	for who, c := range map[string]struct {
		ctx  context.Context
		want []string
	}{
		"acme member":         {as("acme", "bob", member...), []string{"acmes", "shared"}},
		"acme operator":       {as("acme", "ops", auth.ScopeTenant), []string{"acmes", "shared"}},
		"globex member":       {as("globex", "eve", member...), []string{"globexs", "shared"}},
		"tenant of no agent":  {as("initech", "eve", member...), []string{"shared"}},
		"member of no tenant": {as("", "eve", member...), []string{"shared"}},
		"admin":               {admin, all},
		"acme admin":          {as("acme", "root", auth.ScopeAdmin), all},
		"legacy":              {legacy, all},
		"no sign-in":          {context.Background(), all},
	} {
		list, err := h.srv.ListAgents(c.ctx, true)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		static := false
		for _, a := range list {
			if a.Source == "dynamic" {
				got = append(got, a.Name)
			}
			static = static || a.Name == "writer"
		}
		slices.Sort(got)
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: registered agents %v, want %v", who, got, c.want)
		}
		if !static {
			t.Errorf("%s: the operator's own agent is not listed", who)
		}
	}
}

// TestListAgents_AnotherTenantsRegistrationsDoNotHideATenantsOwn: the list
// stops at 200 registrations, and only those the caller is shown count.
func TestListAgents_AnotherTenantsRegistrationsDoNotHideATenantsOwn(t *testing.T) {
	h := newReviewHarness(t)
	put := func(tenant, name string, age time.Duration) {
		storetest.PutRegistration(t, h.st, store.DynamicAgent{TenantID: tenant, Name: name, Definition: []byte(`{}`), CreatedAt: time.Now().Add(-age)})
	}
	put("acme", "acmes", time.Hour)
	put("", "shared", time.Hour)
	for i := range 200 {
		put("globex", fmt.Sprintf("globexs-%d", i), time.Minute)
	}
	list, err := h.srv.ListAgents(auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "acme", Subject: "ops", Scopes: []string{auth.ScopeTenant}}), true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range list {
		if a.Source == "dynamic" {
			got = append(got, a.Name)
		}
	}
	slices.Sort(got)
	if want := []string{"acmes", "shared"}; !slices.Equal(got, want) {
		t.Errorf("registered agents %v, want %v", got, want)
	}
}
