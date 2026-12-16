package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// A member's page learns its role from the snapshot (RFC IH §8, P5), so a
// viewer's page can draw its controls disabled; the owner's snapshot
// carries no role, as before sharing.
func TestFluidTree_SnapshotCarriesMemberRoleNotOwners(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	for _, c := range []struct {
		p    *auth.Principal
		want string
	}{{alice, ""}, {bob, "participant"}, {carol, "viewer"}} {
		w := f.as(c.p, http.MethodGet, sharedBase+fluidTreePath, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s reads the tree: %d %s", c.p.Subject, w.Code, w.Body)
		}
		var snap map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &snap); err != nil {
			t.Fatal(err)
		}
		got, present := snap["role"]
		if c.want == "" {
			if present {
				t.Errorf("the owner's snapshot carries role %v; want none", got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("%s's snapshot role = %v; want %s", c.p.Subject, got, c.want)
		}
	}
}

// A member's read of one page names their role and the owner, as the
// shared listing does, so a host holding the page by id can label it.
func TestExposureState_MemberReadsOwnRoleAndOwner(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	read := func(p *auth.Principal) map[string]any {
		t.Helper()
		w := f.call(p, http.MethodGet, "/", "", f.srv.handleExposureState, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s reads the page: %d %s", p.Subject, w.Code, w.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if m := read(carol); m["role"] != "viewer" || m["owner"] != "alice" {
		t.Errorf("carol's state = %v; want role viewer, owner alice", m)
	}
	if m := read(bob); m["role"] != "participant" || m["owner"] != "alice" {
		t.Errorf("bob's state = %v; want role participant, owner alice", m)
	}
	if m := read(alice); m["role"] != nil || m["owner"] != nil {
		t.Errorf("the owner's state = %v; want no role and no owner", m)
	}
}

// A role changed while a member's stream is open is sent at their next
// recheck, though the tree did not move: a viewer made a participant gets
// their controls back without a reload.
func TestFluidStream_RoleChangeSentAtRecheck(t *testing.T) {
	f := newSharedFixture(t, intakeTree, lifecycle.SharingLimits{})
	bound := 10 * time.Second
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "1" {
		bound = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, sharedBase+fluidStreamPath, nil).WithContext(auth.WithPrincipal(ctx, *carol))
	r.Host = "board.example"
	r.Header.Set("Authorization", "Bearer lc_test")
	w := &syncRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() { defer close(done); f.mux.ServeHTTP(w, r) }()
	w.waitFor(t, `"role":"viewer"`)
	if _, err := f.m.ShareSurface(context.Background(), "acme", sharedID, lifecycle.MemberGrantor{Kind: "person", ID: "alice", Subject: "alice"},
		[]lifecycle.MemberEntry{{Kind: "user", ID: "carol", Role: "participant"}}, false, false); err != nil {
		t.Fatal(err)
	}
	w.waitFor(t, `"role":"participant"`)
	cancel()
	<-done
	if n := strings.Count(w.body(), "event: snapshot"); n < 2 {
		t.Errorf("snapshots sent = %d; want the first and the one for the new role", n)
	}
}
