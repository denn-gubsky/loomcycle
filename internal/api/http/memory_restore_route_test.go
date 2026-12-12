package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HW P4b: a key's previous value over the Memory key routes —
// GET …/keys/{key}?previous=true reads it, POST …/restore/{key} swaps it back.

func memoryRouteMux(s *Server) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/_memory/scopes/{scope}/{scope_id}/keys/{key...}", s.handleGetMemoryEntry)
	mux.HandleFunc("PUT /v1/_memory/scopes/{scope}/{scope_id}/keys/{key...}", s.handlePutMemoryEntry)
	mux.HandleFunc("DELETE /v1/_memory/scopes/{scope}/{scope_id}/keys/{key...}", s.handleDeleteMemoryEntry)
	mux.HandleFunc("POST /v1/_memory/scopes/{scope}/{scope_id}/restore/{key...}", s.handleRestoreMemoryEntry)
	return mux
}

func memoryCall(t *testing.T, s *Server, p *auth.Principal, method, target, body string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := newLocalRequest(method, target, rd)
	ctx := authz.WithMode(req.Context(), authz.ModeCompat)
	if p != nil {
		ctx = auth.WithPrincipal(ctx, *p)
	}
	rec := httptest.NewRecorder()
	memoryRouteMux(s).ServeHTTP(rec, req.WithContext(ctx))
	return rec.Code, rec.Body.String()
}

var memAdmin = &auth.Principal{Subject: "op", Scopes: []string{auth.ScopeAdmin}}

func TestMemoryRestoreRoute_ReadsAndRestoresThePreviousValue(t *testing.T) {
	s := memoryAdminFixture(t)
	const key = "/v1/_memory/scopes/user/alice/keys/voice"
	if code, body := memoryCall(t, s, memAdmin, "PUT", key, `{"value":"second"}`); code != 200 {
		t.Fatalf("PUT = %d %s", code, body)
	}
	code, body := memoryCall(t, s, memAdmin, "GET", key+"?previous=true", "")
	if code != 200 || !strings.Contains(body, "voice-value") || !strings.Contains(body, `"replaced_at"`) {
		t.Fatalf("GET previous = %d %s; want the overwritten value with its replace time", code, body)
	}
	code, body = memoryCall(t, s, memAdmin, "POST", "/v1/_memory/scopes/user/alice/restore/voice", "")
	if code != 200 || !strings.Contains(body, `"restored":true`) {
		t.Fatalf("restore = %d %s", code, body)
	}
	if _, body := memoryCall(t, s, memAdmin, "GET", key, ""); !strings.Contains(body, "voice-value") {
		t.Fatalf("after restore the key reads %s", body)
	}
	// The restore can be undone: the replaced value is now the previous one.
	if _, body := memoryCall(t, s, memAdmin, "GET", key+"?previous=true", ""); !strings.Contains(body, "second") {
		t.Fatalf("after restore the previous value is %s; want \"second\"", body)
	}
	// A JSON body is accepted the way the family accepts one.
	if code, body := memoryCall(t, s, memAdmin, "POST", "/v1/_memory/scopes/user/alice/restore/voice", `{}`); code != 200 {
		t.Fatalf("restore with {} = %d %s", code, body)
	}
	if code, _ := memoryCall(t, s, memAdmin, "POST", "/v1/_memory/scopes/user/alice/restore/voice", `not json`); code != 400 {
		t.Fatalf("restore with a non-JSON body = %d; want 400", code)
	}
}

// ?previous=false and no parameter answer the same bytes; an unknown value is a
// 400 like the family's other query parsing.
func TestMemoryRestoreRoute_APlainGetIsUnchanged(t *testing.T) {
	s := memoryAdminFixture(t)
	const key = "/v1/_memory/scopes/user/alice/keys/tone"
	_, plain := memoryCall(t, s, memAdmin, "GET", key, "")
	_, off := memoryCall(t, s, memAdmin, "GET", key+"?previous=false", "")
	if plain != off || !strings.Contains(plain, "tone-value") {
		t.Fatalf("previous=false answered %s; plain answered %s", off, plain)
	}
	if code, _ := memoryCall(t, s, memAdmin, "GET", key+"?previous=maybe", ""); code != 400 {
		t.Fatalf("previous=maybe = %d; want 400", code)
	}
	// No previous value: a 404 naming it, not a 500.
	code, body := memoryCall(t, s, memAdmin, "GET", key+"?previous=true", "")
	if code != 404 || !strings.Contains(body, "no previous value") {
		t.Fatalf("GET previous with none = %d %s", code, body)
	}
	code, body = memoryCall(t, s, memAdmin, "POST", "/v1/_memory/scopes/user/alice/restore/tone", "")
	if code != 404 || !strings.Contains(body, "no previous value") {
		t.Fatalf("restore with none = %d %s", code, body)
	}
}

// Another tenant's scope is the opaque not-found; a member reaches only its
// own scope, and a write its rules deny is refused; a document body is
// refused; a core block key is the operator's.
func TestMemoryRestoreRoute_KeepsTheFamilysRules(t *testing.T) {
	s := memoryAdminFixture(t)
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	for _, k := range []string{"note", "core/persona"} {
		_ = s.store.MemorySet(ctx, "acme", store.MemoryScopeUser, "bob", k, json.RawMessage(`"v1"`), 0)
		_ = s.store.MemorySet(keep, "acme", store.MemoryScopeUser, "bob", k, json.RawMessage(`"v2"`), 0)
	}
	for _, c := range []struct{ method, target string }{
		{"GET", "/v1/_memory/scopes/user/bob/keys/note?previous=true"},
		{"POST", "/v1/_memory/scopes/user/bob/restore/note"},
	} {
		other := &auth.Principal{TenantID: "other", Subject: "ops", Scopes: []string{auth.ScopeTenant}}
		if code, body := memoryCall(t, s, other, c.method, c.target, ""); code == 200 || strings.Contains(body, "v1") {
			t.Errorf("another tenant's operator %s %s = %d %s", c.method, c.target, code, body)
		}
	}
	if v, _ := s.store.MemoryGet(ctx, "acme", store.MemoryScopeUser, "bob", "note"); string(v.Value) != `"v2"` {
		t.Fatalf("another tenant's restore changed bob's value to %s", v.Value)
	}

	member := &auth.Principal{TenantID: "acme", Subject: "carol", Scopes: []string{auth.ScopeRunsCreate}}
	if code, _ := memoryCall(t, s, member, "POST", "/v1/_memory/scopes/user/bob/restore/note", ""); code != 404 {
		t.Errorf("a member restoring another member's key = %d; want the opaque 404", code)
	}
	bob := &auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate}}
	if code, body := memoryCall(t, s, bob, "POST", "/v1/_memory/scopes/user/bob/restore/core/persona", ""); code != 403 {
		t.Errorf("a member restoring a core block key = %d %s; want 403", code, body)
	}
	noWrite := *bob
	noWrite.Effective = memberBaselineSet(t, "acme", "bob",
		authz.Rule{Effect: authz.Deny, Actions: []string{"write"}, Resources: []string{"memory:*"}})
	if code, body := memoryCall(t, s, &noWrite, "POST", "/v1/_memory/scopes/user/bob/restore/note", ""); code != 403 {
		t.Errorf("a member whose rules deny writing its memory restored: %d %s", code, body)
	}
	if code, body := memoryCall(t, s, bob, "POST", "/v1/_memory/scopes/user/bob/restore/note", ""); code != 200 || !strings.Contains(body, `"restored":true`) {
		t.Fatalf("bob restoring his own key = %d %s", code, body)
	}
	if v, _ := s.store.MemoryGet(ctx, "acme", store.MemoryScopeUser, "bob", "note"); string(v.Value) != `"v1"` {
		t.Fatalf("bob's restore left %s", v.Value)
	}
	if code, body := memoryCall(t, s, memAdmin, "POST", "/v1/_memory/scopes/user/alice/restore/doc.chunk:abc", ""); code != 400 || !strings.Contains(body, "document") {
		t.Errorf("restore of a document body = %d %s; want refused", code, body)
	}
}

// The restore route is a write, and a write does not show a value: like PUT it
// answers an acknowledgement, so a caller that may write the scope but not read
// it restores without learning what it restored. GET …?previous=true is a read.
func TestMemoryRestoreRoute_AWriteOnlyCallerRestoresButReadsNothing(t *testing.T) {
	s := memoryAdminFixture(t)
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	_ = s.store.MemorySet(ctx, "acme", store.MemoryScopeUser, "bob", "secret", json.RawMessage(`"the old secret"`), 0)
	_ = s.store.MemorySet(keep, "acme", store.MemoryScopeUser, "bob", "secret", json.RawMessage(`"the new secret"`), 0)
	writeOnly := &auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate},
		Effective: memberBaselineSet(t, "acme", "bob", authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"memory:*"}})}

	if code, body := memoryCall(t, s, writeOnly, "GET", "/v1/_memory/scopes/user/bob/keys/secret?previous=true", ""); code != 403 || strings.Contains(body, "secret\"") || strings.Contains(body, "old secret") {
		t.Fatalf("a write-only caller read the previous value: %d %s", code, body)
	}
	code, body := memoryCall(t, s, writeOnly, "POST", "/v1/_memory/scopes/user/bob/restore/secret", "")
	if code != 200 || !strings.Contains(body, `"restored":true`) {
		t.Fatalf("a write-only caller's restore = %d %s; want it done", code, body)
	}
	if strings.Contains(body, "old secret") || strings.Contains(body, "new secret") || strings.Contains(body, `"value"`) {
		t.Fatalf("the restore answer carries a value: %s", body)
	}
	if v, _ := s.store.MemoryGet(ctx, "acme", store.MemoryScopeUser, "bob", "secret"); string(v.Value) != `"the old secret"` {
		t.Fatalf("the restore did not happen: %s", v.Value)
	}
}

// With the change feed on, a restore through the route lands in it as a write
// of the key, as the Memory tool's restore does (the store decorator emits it).
func TestMemoryRestoreRoute_TheChangeFeedRecordsTheRestore(t *testing.T) {
	f := newFeedFixture(t)
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	_ = f.store.MemorySet(ctx, "tnt", store.MemoryScopeUser, "alice", "note", json.RawMessage(`"v1"`), 0)
	_ = f.store.MemorySet(keep, "tnt", store.MemoryScopeUser, "alice", "note", json.RawMessage(`"v2"`), 0)
	before, err := f.store.GetMemoryChangesSince(ctx, "tnt", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	f.srv.cfgHolder = memoryAdminFixture(t).cfgHolder
	alice := &auth.Principal{TenantID: "tnt", Subject: "alice", Scopes: []string{auth.ScopeRunsCreate}}
	if code, body := memoryCall(t, f.srv, alice, "POST", "/v1/_memory/scopes/user/alice/restore/note", ""); code != 200 {
		t.Fatalf("restore = %d %s", code, body)
	}
	after, err := f.store.GetMemoryChangesSince(ctx, "tnt", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+1 || after[len(after)-1].Key != "note" {
		t.Fatalf("change rows %d -> %d (last %+v); want one more, for note", len(before), len(after), after[len(after)-1])
	}
}
