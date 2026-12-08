package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// A client's allowed_gates: which gates' sessions may become its codes.

// appRedirect parses a response that must be a redirect to the app.
func appRedirect(t *testing.T, rec *httptest.ResponseRecorder) url.Values {
	t.Helper()
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, appTestRedirect+"?") {
		t.Fatalf("not a redirect to the app: %d %q %s", rec.Code, loc, rec.Body.String())
	}
	u, _ := url.Parse(loc)
	return u.Query()
}

// A session from a gate the client does not list never becomes a code — at
// authorize, at the exchange and at a refresh.
func TestOAuthAllowedGates_RefusesASessionFromAnUnlistedGate(t *testing.T) {
	// The app fixture's session is from the identity gate "google".
	f := newAppFixture(t, "tenant")
	f.s.cfg().ResolvedAuth.Clients[0].AllowedGates = []string{"entra"}
	q := appRedirect(t, f.authorize(t, appAuthorizeParams(), true))
	if q.Get("error") != "access_denied" || q.Get("error_description") != "gate" || q.Get("code") != "" {
		t.Fatalf("authorize = %v", q)
	}
	if ev := lastEvent(t, f.sink, "oauth_refused"); ev.AuthReason != "gate" || ev.AuthGate != "google" {
		t.Fatalf("oauth_refused = %+v", ev)
	}
	// Listed, the same session signs in.
	f.s.cfg().ResolvedAuth.Clients[0].AllowedGates = []string{"entra", "google"}
	code := f.code(t)
	// Narrowed between authorize and the exchange.
	f.s.cfg().ResolvedAuth.Clients[0].AllowedGates = []string{"entra"}
	if rec, body := f.exchange(t, code); rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("exchange = %d %v", rec.Code, body)
	}
	if ev := lastEvent(t, f.sink, "oauth_token_refused"); ev.AuthReason != "gate" {
		t.Fatalf("oauth_token_refused = %+v", ev)
	}
	// Narrowed after the sign-in: the refresh is refused.
	f.s.cfg().ResolvedAuth.Clients[0].AllowedGates = nil
	_, rt := f.signIn(t)
	f.s.cfg().ResolvedAuth.Clients[0].AllowedGates = []string{"entra"}
	if rec, body := f.refresh(t, rt); rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Fatalf("refresh = %d %v", rec.Code, body)
	}
}

// A ClientDef keeps allowed_gates as written: absent stays absent (every
// gate), a list comes back as the list, and an empty list is refused. A
// config client reports it only when it lists gates.
func TestClientDef_AllowedGatesRoundTripsAbsentAndSet(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := clientAdminCtx()
	open := boardClient()
	mustClientDef(t, f.s, ctx, map[string]any{"op": "create", "name": "open-app", "client": open})
	narrow := boardClient()
	narrow["allowed_gates"] = []string{"entra", "people"}
	mustClientDef(t, f.s, ctx, map[string]any{"op": "create", "name": "narrow-app", "client": narrow})
	empty := boardClient()
	empty["allowed_gates"] = []string{}
	if ok, _, text := clientDefCall(t, f.s, ctx, map[string]any{"op": "create", "name": "empty-app", "client": empty}); ok ||
		!strings.Contains(text, "allowed_gates") {
		t.Fatalf("an empty allowed_gates was accepted: %s", text)
	}
	got := mustClientDef(t, f.s, ctx, map[string]any{"op": "get", "name": "open-app"})
	if _, has := got["client"].(map[string]any)["allowed_gates"]; has {
		t.Fatalf("absent allowed_gates came back: %v", got["client"])
	}
	if cl, ok, err := f.s.appClient(context.Background(), "open-app"); err != nil || !ok || cl.AllowedGates != nil {
		t.Fatalf("open-app = %+v %v %v", cl.AllowedGates, ok, err)
	}
	got = mustClientDef(t, f.s, ctx, map[string]any{"op": "get", "name": "narrow-app"})
	if g, _ := got["client"].(map[string]any)["allowed_gates"].([]any); len(g) != 2 || g[0] != "entra" || g[1] != "people" {
		t.Fatalf("listed allowed_gates came back as %v", got["client"])
	}
	cl, ok, err := f.s.appClient(context.Background(), "narrow-app")
	if err != nil || !ok || !cl.GateAllowed("people") || cl.GateAllowed("google") {
		t.Fatalf("narrow-app = %+v %v %v", cl.AllowedGates, ok, err)
	}
	// The config client "board": absent, then listed.
	if got := mustClientDef(t, f.s, ctx, map[string]any{"op": "get", "name": "board"}); got["allowed_gates"] != nil {
		t.Fatalf("config client without allowed_gates = %v", got)
	}
	f.s.cfg().ResolvedAuth.Clients[0].AllowedGates = []string{"entra"}
	if g, _ := mustClientDef(t, f.s, ctx, map[string]any{"op": "get", "name": "board"})["allowed_gates"].([]any); len(g) != 1 || g[0] != "entra" {
		t.Fatalf("config client allowed_gates = %v", g)
	}
}
