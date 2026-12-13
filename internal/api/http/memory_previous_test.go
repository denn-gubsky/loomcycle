package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HW §3.5: an operator's overwrite or delete through the Memory routes
// keeps the value it replaced, so it can be restored.
func TestHandleMemory_OverwriteAndDeleteKeepThePreviousValue(t *testing.T) {
	s := memoryAdminFixture(t)
	as := func(r *http.Request) *http.Request {
		r.SetPathValue("scope", "user")
		r.SetPathValue("scope_id", "alice")
		r.SetPathValue("key", "voice")
		return r.WithContext(auth.WithPrincipal(authz.WithMode(r.Context(), authz.ModeCompat), auth.Principal{
			Subject: "op", Scopes: []string{auth.ScopeAdmin},
		}))
	}
	rec := httptest.NewRecorder()
	s.handlePutMemoryEntry(rec, as(newLocalRequest("PUT", "/v1/_memory/scopes/user/alice/keys/voice", strings.NewReader(`{"value":"new"}`))))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
	prev, err := s.store.MemoryPreviousGet(t.Context(), "", store.MemoryScopeUser, "alice", "voice")
	if err != nil || string(prev.Value) != `"voice-value"` {
		t.Fatalf("after PUT, previous = %s, %v; want the overwritten \"voice-value\"", prev.Value, err)
	}
	rec = httptest.NewRecorder()
	s.handleDeleteMemoryEntry(rec, as(newLocalRequest("DELETE", "/v1/_memory/scopes/user/alice/keys/voice", nil)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", rec.Code, rec.Body.String())
	}
	prev, err = s.store.MemoryPreviousGet(t.Context(), "", store.MemoryScopeUser, "alice", "voice")
	if err != nil || string(prev.Value) != `"new"` || !prev.Deleted {
		t.Fatalf("after DELETE, previous = %s deleted=%v, %v; want the deleted \"new\"", prev.Value, prev.Deleted, err)
	}
}
