package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// userChannelFixture builds a server with one declared USER-scoped channel and
// the channel publisher wired, so a peek on the declared channel returns 200
// (allow path) — distinguishable from the gate's opaque 404 (which is
// deliberately identical to an undeclared channel's 404).
func userChannelFixture(t *testing.T) *Server {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{
		Channels: map[string]config.Channel{
			"inbox": {Scope: "user", Semantic: "broadcast", MaxMessages: 100},
		},
	}
	hookReg := hooks.NewSet()
	bus := channels.NewBus()
	srv := &Server{
		cfgHolder:      config.NewHolder(cfg),
		store:          st,
		cancelReg:      cancel.NewRegistry(),
		sessionLocks:   runner.NewSessionLockMap(),
		hookDispatcher: hooks.NewDispatcher(hookReg, nil),
		sem:            concurrency.New(8, 16, 30000),
	}
	srv.SetSystemPublisher(&channels.StorePublisher{
		Store:     st,
		Bus:       bus,
		Scheduler: channels.NewScheduler(bus, 100),
	})
	return srv
}

// A channel-scoped tenant token must not read/write another subject's per-user
// channels by changing the {user_id} in the path (user_ids are not secret). A
// member may act only on its OWN subject; a tenant operator on any user of its
// tenant; admin / legacy / open mode are unrestricted. The
// cross-subject refusal is an opaque 404 — identical to an undeclared channel,
// so it's not an existence oracle. Fails on the pre-gate wrappers, which passed
// the path user_id straight through as scope_id.
func TestHandleUserChannelPeek_RejectsCrossSubject(t *testing.T) {
	s := userChannelFixture(t)

	peek := func(pathUser, tenant, subject string, scopes []string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/v1/users/"+pathUser+"/channels/inbox/peek", nil)
		r.SetPathValue("user_id", pathUser)
		r.SetPathValue("name", "inbox")
		r = r.WithContext(auth.WithPrincipal(authz.WithMode(r.Context(), authz.ModeCompat), auth.Principal{
			TenantID: tenant, Subject: subject, Scopes: scopes,
		}))
		rr := httptest.NewRecorder()
		s.handleUserChannelPeek(rr, r)
		return rr
	}

	// Cross-subject (alice's token peeking bob's inbox) → opaque 404.
	if rr := peek("bob", "acme", "alice", []string{auth.ScopeChannelRead}); rr.Code != http.StatusNotFound {
		t.Errorf("cross-subject peek status=%d, want 404 (own-subject gate not enforced)\nbody=%s", rr.Code, rr.Body.String())
	}
	// Own subject → gate passes; declared channel → 200 (not the gate's 404).
	if rr := peek("alice", "acme", "alice", []string{auth.ScopeChannelRead}); rr.Code != http.StatusOK {
		t.Errorf("own-subject peek status=%d, want 200 (gate rejected a legitimate caller)\nbody=%s", rr.Code, rr.Body.String())
	}
	// Super-admin may peek any subject's channel.
	if rr := peek("bob", "x", "ops", []string{auth.ScopeAdmin}); rr.Code != http.StatusOK {
		t.Errorf("admin peek status=%d, want 200 (super-admin must cross subjects)\nbody=%s", rr.Code, rr.Body.String())
	}
}

// TestRequirePrincipalOwnsPathUser_Matrix locks the ownership predicate of a
// team's own user-scoped channels directly.
func TestRequirePrincipalOwnsPathUser_Matrix(t *testing.T) {
	cases := []struct {
		name      string
		principal *auth.Principal // nil = open mode (no principal)
		pathUser  string
		want      bool
	}{
		{"open mode (no principal)", nil, "anyone", true},
		{"legacy exempt", &auth.Principal{Subject: "default", Legacy: true}, "anyone", true},
		{"admin crosses subjects", &auth.Principal{Subject: "ops", Scopes: []string{auth.ScopeAdmin}}, "anyone", true},
		{"own subject", &auth.Principal{Subject: "alice", Scopes: []string{auth.ScopeChannelRead}}, "alice", true},
		{"other subject blocked", &auth.Principal{Subject: "alice", Scopes: []string{auth.ScopeChannelRead}}, "bob", false},
		{"tenant operator blocked", &auth.Principal{Subject: "ops", Scopes: []string{auth.ScopeTenant}}, "bob", false},
	}
	for _, c := range cases {
		ctx := context.Background()
		if c.principal != nil {
			ctx = auth.WithPrincipal(ctx, *c.principal)
		}
		if got := requirePrincipalOwnsPathUser(ctx, c.pathUser); got != c.want {
			t.Errorf("%s: requirePrincipalOwnsPathUser = %v, want %v", c.name, got, c.want)
		}
	}
}

// operatorChannelFixture is the full route stack with one token per caller:
// two tenants' operators, and two members of acme.
func operatorChannelFixture(t *testing.T) func(token, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	s, st := tokenAuthServer(t, "legacy-secret")
	bus := channels.NewBus()
	s.SetSystemPublisher(&channels.StorePublisher{Store: st, Bus: bus, Scheduler: channels.NewScheduler(bus, 100)})
	never := time.Time{}
	seedToken(t, st, "tok-ops", "acme", "ops", []string{auth.ScopeTenant}, never)
	seedToken(t, st, "tok-globex", "globex", "gops", []string{auth.ScopeTenant}, never)
	seedToken(t, st, "tok-alice", "acme", "alice", []string{auth.ScopeChannelRead, auth.ScopeChannelPublish}, never)
	seedToken(t, st, "tok-bob", "acme", "bob", []string{auth.ScopeChannelRead, auth.ScopeChannelPublish}, never)
	mux := s.Mux()
	return func(token, method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, r)
		return rr
	}
}

// A tenant operator creates a user-scoped channel, publishes to one user's
// messages on it and reads them; the user reads the same ones, and a colleague
// still gets the opaque 404.
func TestUserChannels_TenantOperatorUsesAUsersChannelOfItsTenant(t *testing.T) {
	do := operatorChannelFixture(t)
	if rr := do("tok-ops", "POST", "/v1/_channels", `{"name":"journal","scope":"user","max_messages":50}`); rr.Code != http.StatusCreated {
		t.Fatalf("operator create = %d, want 201\n%s", rr.Code, rr.Body)
	}
	if rr := do("tok-ops", "POST", "/v1/users/bob/channels/journal/publish", `{"payload":{"did":"moved-a-card"}}`); rr.Code != http.StatusOK {
		t.Fatalf("operator publish to bob = %d, want 200\n%s", rr.Code, rr.Body)
	}
	for _, token := range []string{"tok-ops", "tok-bob"} {
		rr := do(token, "GET", "/v1/users/bob/channels/journal/peek", "")
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "moved-a-card") {
			t.Errorf("%s peek of bob's = %d %s, want 200 with the message", token, rr.Code, rr.Body)
		}
	}
	// One user's messages are not another's.
	if rr := do("tok-ops", "GET", "/v1/users/alice/channels/journal/peek", ""); rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "moved-a-card") {
		t.Errorf("operator peek of alice's = %d %s, want 200 without bob's message", rr.Code, rr.Body)
	}
	for _, c := range []struct{ method, op, body string }{
		{"GET", "peek", ""}, {"POST", "publish", `{"payload":1}`}, {"POST", "subscribe", `{}`}, {"POST", "ack", `{"cursor":"cur_0"}`},
	} {
		if rr := do("tok-alice", c.method, "/v1/users/bob/channels/journal/"+c.op, c.body); rr.Code != http.StatusNotFound {
			t.Errorf("a member's %s on a colleague's channel = %d, want 404\n%s", c.op, rr.Code, rr.Body)
		}
	}
	if rr := do("tok-ops", "POST", "/v1/users/bob/channels/journal/subscribe", `{}`); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "moved-a-card") {
		t.Errorf("operator subscribe to bob's = %d %s, want 200 with the message", rr.Code, rr.Body)
	}
}

// Another tenant's operator naming the same user and the same channel name
// reaches its own tenant's messages, never this one's — reading or writing.
func TestUserChannels_TenantOperatorNeverReachesAnotherTenant(t *testing.T) {
	do := operatorChannelFixture(t)
	const create = `{"name":"journal","scope":"user"}`
	if rr := do("tok-ops", "POST", "/v1/_channels", create); rr.Code != http.StatusCreated {
		t.Fatalf("create = %d\n%s", rr.Code, rr.Body)
	}
	if rr := do("tok-ops", "POST", "/v1/users/bob/channels/journal/publish", `{"payload":"acme-secret"}`); rr.Code != http.StatusOK {
		t.Fatalf("publish = %d\n%s", rr.Code, rr.Body)
	}
	// Not declared in globex yet: not found.
	if rr := do("tok-globex", "GET", "/v1/users/bob/channels/journal/peek", ""); rr.Code != http.StatusNotFound {
		t.Errorf("other tenant's peek = %d, want 404\n%s", rr.Code, rr.Body)
	}
	if rr := do("tok-globex", "POST", "/v1/_channels", create); rr.Code != http.StatusCreated {
		t.Fatalf("globex create = %d\n%s", rr.Code, rr.Body)
	}
	if rr := do("tok-globex", "POST", "/v1/users/bob/channels/journal/publish", `{"payload":"globex-forged"}`); rr.Code != http.StatusOK {
		t.Fatalf("globex publish = %d\n%s", rr.Code, rr.Body)
	}
	if rr := do("tok-globex", "GET", "/v1/users/bob/channels/journal/peek", ""); rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "acme-secret") {
		t.Errorf("other tenant's peek = %d %s, want 200 without acme's message", rr.Code, rr.Body)
	}
	if rr := do("tok-bob", "GET", "/v1/users/bob/channels/journal/peek", ""); rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "globex-forged") {
		t.Errorf("acme's bob = %d %s, want 200 without globex's message", rr.Code, rr.Body)
	}
}
