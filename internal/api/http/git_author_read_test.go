package http

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IF Q5: GET /v1/_users/{subject} and GET /v1/_me carry git_author
// {name, email, source} only under git.author mode user, computed as the
// commit computes it.
func TestGitAuthorRead_PresentOnlyInUserMode(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	if err := st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: "anna", DisplayName: "Anna K", AccessMode: "inherit", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	tenantOp := auth.Principal{TenantID: "acme", Subject: "ops", Scopes: []string{auth.ScopeTenant}}
	anna := auth.Principal{TenantID: "acme", Subject: "anna", Scopes: []string{auth.ScopeRunsRead}}

	read := func() (inspect, me map[string]any) {
		t.Helper()
		req := principalReq("GET", "/v1/_users/anna", tenantOp)
		req.SetPathValue("subject", "anna")
		rec := httptest.NewRecorder()
		s.handleInspectUser(rec, req)
		if rec.Code != 200 {
			t.Fatalf("inspect = %d %s", rec.Code, rec.Body.String())
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &inspect)
		rec = httptest.NewRecorder()
		s.handleWhoami(rec, principalReq("GET", "/v1/_me", anna))
		_ = json.Unmarshal(rec.Body.Bytes(), &me)
		return inspect, me
	}

	inspect, me := read()
	if inspect["git_author"] != nil || me["git_author"] != nil {
		t.Fatalf("git_author in mode operator: inspect %v, me %v", inspect["git_author"], me["git_author"])
	}
	if inspect["subject"] != "anna" {
		t.Fatalf("the inspection fields are gone: %v", inspect)
	}

	s.cfg().Git.Author = config.GitAuthorConfig{Mode: config.GitAuthorModeUser}
	want := map[string]any{"name": "Anna K", "email": "anna@acme.users.loomcycle.invalid", "source": "fallback"}
	inspect, me = read()
	for where, got := range map[string]any{"inspect": inspect["git_author"], "me": me["git_author"]} {
		m, _ := got.(map[string]any)
		if m["name"] != want["name"] || m["email"] != want["email"] || m["source"] != want["source"] {
			t.Errorf("%s git_author = %v, want %v", where, got, want)
		}
	}

	// A legacy token names no person.
	rec := httptest.NewRecorder()
	s.handleWhoami(rec, principalReq("GET", "/v1/_me", auth.Principal{Subject: "legacy", Legacy: true, Scopes: []string{auth.ScopeAdmin}}))
	var legacy map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &legacy)
	if legacy["git_author"] != nil {
		t.Errorf("a legacy token got git_author: %v", legacy["git_author"])
	}
}
