package http

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// A server that has seen authentication on never serves open mode again: when
// the last admin token goes (retired, or expired) a request with no credential
// is a 401, until a restart with one. Live non-admin tokens keep working.

// assertClosed asks the open-mode decision everywhere this package makes it.
func assertClosed(t *testing.T, s *Server, when string) {
	t.Helper()
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/v1/_me", nil),
		httptest.NewRequest(http.MethodPost, "/v1/runs", strings.NewReader(`{}`)),
		httptest.NewRequest(http.MethodPost, "/v1/_mcp", strings.NewReader(`{}`)),
	} {
		var reached bool
		rec := httptest.NewRecorder()
		s.authMiddleware(passthroughHandler(&reached)).ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized || reached {
			t.Errorf("%s: %s %s with no bearer = %d, reached = %v; want 401 and not reached",
				when, req.Method, req.URL.Path, rec.Code, reached)
		}
	}
	if on, err := s.AuthConfiguredErr(context.Background()); err != nil || !on {
		t.Errorf("%s: AuthConfiguredErr = (%v, %v), want on", when, on, err)
	}
}

func TestAuthMiddleware_LastAdminTokenRetiredFailsClosed(t *testing.T) {
	s, st := tokenAuthServer(t, "")
	seedToken(t, st, "lct_admin", "default", "root", []string{auth.ScopeAdmin}, time.Time{})
	seedToken(t, st, "lct_member", "default", "member", []string{auth.ScopeRunsRead}, time.Time{})
	assertClosed(t, s, "with the token live")

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	// As the end of a rotation's grace window leaves it.
	if err := st.OperatorTokenDefSetRetiredAt(context.Background(), "def_root", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	assertClosed(t, s, "after the last admin token retired")
	// A live non-admin token still signs in.
	var reached bool
	req := httptest.NewRequest(http.MethodGet, "/v1/_me", nil)
	req.Header.Set("Authorization", "Bearer lct_member")
	s.authMiddleware(passthroughHandler(&reached)).ServeHTTP(httptest.NewRecorder(), req)
	if !reached {
		t.Error("a live non-admin token was refused after the last admin token ended")
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "LOOMCYCLE_AUTH_TOKEN") {
		t.Errorf("losing the last credential should log an error naming the way back, got:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "LOOMCYCLE_ALLOW_OPEN_MODE") {
		t.Errorf("the error should warn that a restart without a credential may open the server, got:\n%s", logs.String())
	}
	if n := strings.Count(logs.String(), "level=ERROR"); n > 1 {
		t.Errorf("the error was logged %d times for a handful of requests, want it rate-limited", n)
	}
}

func TestAuthMiddleware_LastAdminTokenExpiredFailsClosed(t *testing.T) {
	s, st := tokenAuthServer(t, "")
	seedToken(t, st, "lct_admin", "default", "root", []string{auth.ScopeAdmin}, time.Time{})
	assertClosed(t, s, "with the token live")

	// The same table later: its one admin token has run out.
	later, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = later.Close() })
	if _, err := later.OperatorTokenDefCreate(context.Background(), store.OperatorTokenDefRow{
		DefID: "def_root", Name: "root", TenantID: "default", Subject: "root",
		TokenHash: auth.HashToken(testTokenPepper, "lct_admin"), AllowedScopes: []string{auth.ScopeAdmin},
		ExpiresAt: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	s.store = later
	assertClosed(t, s, "after the last admin token expired")
}

// A token change is an observation too: a token minted in open mode closes the
// server for good even when no request came while it was live.
func TestAuthConfigured_AMintWithNoRequestSinceIsRemembered(t *testing.T) {
	s, st := tokenAuthServer(t, "")
	seedToken(t, st, "lct_admin", "default", "root", []string{auth.ScopeAdmin}, time.Time{})
	s.invalidateTokenCache(context.Background()) // what every token change calls
	if err := st.OperatorTokenDefSetRetiredAt(context.Background(), "def_root", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	assertClosed(t, s, "after a mint and a retire with no request between")
}

// A server that never had a credential stays in open mode: a token without
// admin, or an admin token dead before this process started, is not one.
func TestAuthMiddleware_NeverAuthenticatedStaysOpen(t *testing.T) {
	s, st := tokenAuthServer(t, "")
	seedToken(t, st, "lct_old", "default", "old", []string{auth.ScopeAdmin}, time.Now().Add(-time.Hour))
	seedToken(t, st, "lct_narrow", "default", "narrow", []string{auth.ScopeRunsCreate}, time.Time{})
	s.invalidateTokenCache(context.Background())
	for range 2 {
		var reached bool
		rec := httptest.NewRecorder()
		s.authMiddleware(passthroughHandler(&reached)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/_me", nil))
		if !reached {
			t.Fatalf("open mode refused a request: %d", rec.Code)
		}
	}
}

// A server with no config cannot tell whether authentication is on: the decision
// is an error and reads as on, never a panic and never open mode. A token change
// on it (the erasure path makes one) goes through as well.
func TestAuthConfigured_NoConfigFailsClosed(t *testing.T) {
	_, st := tokenAuthServer(t, "")
	for name, s := range map[string]*Server{
		"no holder":    {store: st},
		"empty holder": {store: st, cfgHolder: config.NewHolder(nil)},
		"no store":     {},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s.invalidateTokenCache(ctx)
			if s.authSeen.Load() {
				t.Error("a server with no config remembered authentication as on")
			}
			if on, err := s.AuthConfiguredErr(ctx); err == nil || on {
				t.Errorf("AuthConfiguredErr = (%v, %v), want an error", on, err)
			}
			if !s.AuthConfigured(ctx) {
				t.Error("AuthConfigured = false with no config: that is open mode")
			}
		})
	}
}
