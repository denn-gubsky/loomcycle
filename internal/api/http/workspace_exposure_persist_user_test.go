package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// fakeUserSurfaces stands in for the workspace bookkeeping: it records
// whose persistent surfaces the user delete closed, and fails when told to.
type fakeUserSurfaces struct {
	workspaceExposures
	closed []string
	fail   error
}

func (c *fakeUserSurfaces) CloseUserSurfaces(_ context.Context, tenantID, subject string) error {
	if c.fail != nil {
		return c.fail
	}
	c.closed = append(c.closed, tenantID+"/"+subject)
	return nil
}

// RFC IH §6.13.5 (review of P4a, finding 1): the user delete closes the
// user's persistent surfaces before the row goes, and a close that fails
// stops the delete, so no page outlives the account it belongs to.
func TestDeleteUser_ClosesPersistentSurfacesFirst(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	seedUser(t, st, "acme", "alice", "tenant", "active")
	c := &fakeUserSurfaces{fail: errors.New("store down")}
	s.SetWorkspaceExposures(c, config.WorkspaceExposeConfig{}, 0)
	acme := auth.Principal{TenantID: "acme", Subject: "ops", Scopes: []string{auth.ScopeTenant}}
	rec := httptest.NewRecorder()
	s.handleDeleteUser(rec, bodyReq("DELETE", "/v1/_users/alice", "", acme, "subject", "alice"))
	if rec.Code == http.StatusNoContent {
		t.Fatal("the delete went ahead while the user's surfaces could not be closed")
	}
	if _, err := st.UserGet(context.Background(), "acme", "alice"); err != nil {
		t.Fatalf("the user row went with a failed close: %v", err)
	}
	c.fail = nil
	rec = httptest.NewRecorder()
	s.handleDeleteUser(rec, bodyReq("DELETE", "/v1/_users/alice", "", acme, "subject", "alice"))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	// Before the row goes, and again after it, for a page opened between.
	if len(c.closed) != 2 || c.closed[0] != "acme/alice" || c.closed[1] != "acme/alice" {
		t.Fatalf("closed = %v; want acme/alice's pages before and after the delete", c.closed)
	}
}
