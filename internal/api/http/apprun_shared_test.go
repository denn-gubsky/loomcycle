package http

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IO PR5 (owner ruling Q8, §7): a program is not called while a surface
// on its workspace is shared with other people, unless the agent's app
// grant sets workspace.app.shared.

// appShare puts a live surface on ws_1 with one member entry of kind, as a
// share leaves it: the exposure marked Shared, the entry in force until
// expires (nil: while the surface lives).
func appShare(s *Server, kind, id string, expires *time.Time) {
	st := appStoreOf(s)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.exposures == nil {
		st.exposures, st.members = map[string][]store.WorkspaceExposure{}, map[string][]store.WorkspaceExposureMember{}
	}
	st.exposures["ws_1"] = []store.WorkspaceExposure{{ID: "ex_1", TenantID: "tnt", UserID: "u1", WorkspaceID: "ws_1", Kind: "page", Shared: true}}
	st.members["ex_1"] = []store.WorkspaceExposureMember{{TenantID: "tnt", ExposureID: "ex_1", Kind: kind, MemberID: id,
		Role: store.WorkspaceRoleParticipant, ExpiresAt: expires}}
}

// appUnshare takes every member out, as op=unshare all does: no entry left,
// the Shared mark cleared.
func appUnshare(s *Server) {
	st := appStoreOf(s)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.exposures["ws_1"][0].Shared = false
	delete(st.members, "ex_1")
}

// setAppShared sets workspace.app.shared on the run's grant and its definition's alike,
// so the binding is made with it.
func (h *appHarness) setAppShared(t *testing.T) {
	t.Helper()
	h.defMu.Lock()
	h.defApp.Shared = true
	h.defMu.Unlock()
	e, _ := h.r.live("run_p")
	e.live.Ctx = tools.UpdateRunPolicy(e.live.Ctx, func(p *tools.RunPolicy) { p.Workspace.App.Shared = true })
}

func TestApp_SurfaceSharedWithOthersRefusesWithoutAppShared(t *testing.T) {
	for _, kind := range []string{store.WorkspaceMemberUser, store.WorkspaceMemberGroup, store.WorkspaceMemberRun} {
		t.Run(kind, func(t *testing.T) {
			h := newAppHarness(t)
			s := appAddrServer(h)
			appShare(s, kind, "m1", nil)
			row := appRow("ws_1", "run_p")
			wantAddrCode(t, "a call on a shared surface", appAddrCall(s, row, appAddrLs), http.StatusForbidden, AppSurfaceShared)
			wantAddrCode(t, "self on a shared surface", appAddrSelf(s, row), http.StatusForbidden, AppSurfaceShared)
			if h.path.ran.Load() != 0 {
				t.Fatal("the tool ran while the surface was shared")
			}
		})
	}
}

func TestApp_SurfaceSharedWithAppSharedIsCalled(t *testing.T) {
	h := newAppHarness(t)
	h.setAppShared(t)
	h.allowShared.Store(true)
	s := appAddrServer(h)
	appShare(s, store.WorkspaceMemberUser, "u2", nil)
	row := appRow("ws_1", "run_p")
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK || h.path.ran.Load() != 1 {
		t.Fatalf("a call on a shared surface with workspace.app.shared = %d %s, ran %d", a.Status, a.Body, h.path.ran.Load())
	}
	self := appAddrSelf(s, row)
	var got appSelf
	if err := json.Unmarshal(self.Body, &got); err != nil || self.Status != http.StatusOK || !got.Shared {
		t.Fatalf("self = %d %s", self.Status, self.Body)
	}
}

// Sharing that starts while the binding lives refuses the next call, which
// is recorded in the transcript; the binding is not ended, so unsharing
// lets the call after it through.
func TestApp_SharingMidRunRefusesTheNextCallAndUnsharingRestoresIt(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	var mu sync.Mutex
	var codes []string
	e, _ := h.r.live("run_p")
	e.emitTo = func(ev providers.Event) {
		if ev.Type == providers.EventAppCall {
			mu.Lock()
			codes = append(codes, ev.AppCall.Code)
			mu.Unlock()
		}
	}
	row := appRow("ws_1", "run_p")
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("a call before the share = %d %s", a.Status, a.Body)
	}
	key := h.r.addrs["ws_1"].key
	appShare(s, store.WorkspaceMemberUser, "u2", nil)
	h.clock = h.clock.Add(time.Second)
	wantAddrCode(t, "the call after the share", appAddrCall(s, row, appAddrLs), http.StatusForbidden, AppSurfaceShared)
	if got := h.r.addrs["ws_1"].key; got != key || appBindingsOf(h, "run_p") != 1 {
		t.Fatalf("the refusal ended the binding: %+v, %d bindings", got, appBindingsOf(h, "run_p"))
	}
	appUnshare(s)
	h.clock = h.clock.Add(time.Second)
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK || h.path.ran.Load() != 2 {
		t.Fatalf("the call after unsharing = %d %s, ran %d", a.Status, a.Body, h.path.ran.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(codes) != 3 || codes[0] != "" || codes[1] != AppSurfaceShared || codes[2] != "" {
		t.Errorf("app_call records = %q, want ok, %s, ok", codes, AppSurfaceShared)
	}
}

// An entry past its expiry shares nothing, though the sweep has not removed
// it yet; one still in force does.
func TestApp_AnExpiredMemberEntryDoesNotShareTheSurface(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	past := time.Now().Add(-time.Minute)
	appShare(s, store.WorkspaceMemberUser, "u2", &past)
	if a := appAddrCall(s, appRow("ws_1", "run_p"), appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("a call with only an expired entry = %d %s", a.Status, a.Body)
	}
	future := time.Now().Add(time.Hour)
	appShare(s, store.WorkspaceMemberUser, "u2", &future)
	h.clock = h.clock.Add(time.Second)
	wantAddrCode(t, "a call with an entry in force", appAddrCall(s, appRow("ws_1", "run_p"), appAddrLs), http.StatusForbidden, AppSurfaceShared)
}

// What cannot be read is not allowed: a store fault refuses the call (try
// again), and a registry with no reader refuses it outright.
func TestApp_SharedSurfaceUnreadableRefusesTheCall(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	appStoreOf(s).exposureErr = errors.New("store down")
	wantAddrCode(t, "a call with the store down", appAddrCall(s, appRow("ws_1", "run_p"), appAddrLs), http.StatusServiceUnavailable, AppRunNotLive)

	h2 := newAppHarness(t)
	h2.r.surfaceShared = nil
	wantAppCode(t, "a call with no reader", h2.call(h2.bind(t), appLs), AppSurfaceShared)
	if h.path.ran.Load() != 0 || h2.path.ran.Load() != 0 {
		t.Fatal("the tool ran")
	}
}

// The check reads the tenant of the run, never another: a shared surface of
// the same workspace id in another tenant does not refuse the call.
func TestApp_SharedSurfaceIsReadInTheRunsTenant(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	appShare(s, store.WorkspaceMemberUser, "u2", nil)
	st := appStoreOf(s)
	st.mu.Lock()
	st.exposures["ws_1"][0].TenantID = "other"
	st.mu.Unlock()
	if a := appAddrCall(s, appRow("ws_1", "run_p"), appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("a call beside another tenant's shared surface = %d %s", a.Status, a.Body)
	}
}

// The gate reads the member entries admission reads, not the exposure's
// Shared mark: entries written without the mark still refuse the call.
func TestApp_MemberEntriesWithoutTheSharedMarkStillRefuse(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	appShare(s, store.WorkspaceMemberUser, "u2", nil)
	st := appStoreOf(s)
	st.mu.Lock()
	st.exposures["ws_1"][0].Shared = false
	st.mu.Unlock()
	wantAddrCode(t, "a call with entries but no mark", appAddrCall(s, appRow("ws_1", "run_p"), appAddrLs), http.StatusForbidden, AppSurfaceShared)
}

// workspace.app.shared is part of the grant a binding is made with (sameAppGrant): a
// change to it, in the definition or in the run's own grant, ends the binding
// for good, in either direction.
func TestApp_AppSharedChangedWhileBoundEndsTheBinding(t *testing.T) {
	for what, change := range map[string]func(h *appHarness){
		"the definition sets it": func(h *appHarness) {
			h.defMu.Lock()
			h.defApp.Shared = true
			h.defMu.Unlock()
		},
		"the run's grant sets it": func(h *appHarness) {
			e, _ := h.r.live("run_p")
			e.live.Ctx = tools.UpdateRunPolicy(e.live.Ctx, func(p *tools.RunPolicy) { p.Workspace.App.Shared = true })
		},
	} {
		t.Run(what, func(t *testing.T) {
			h := newAppHarness(t)
			k := h.bind(t)
			change(h)
			wantAppCode(t, "a call after the change", h.call(k, appLs), AppBindingEnded)
			if h.path.ran.Load() != 0 {
				t.Fatal("the tool ran")
			}
		})
	}
	// And the other way: a binding made with workspace.app.shared ends when it is
	// taken away, rather than quietly calling on a shared surface's terms.
	h := newAppHarness(t)
	h.setAppShared(t)
	k := h.bind(t)
	h.defMu.Lock()
	h.defApp.Shared = false
	h.defMu.Unlock()
	wantAppCode(t, "a call after the definition dropped workspace.app.shared", h.call(k, appLs), AppBindingEnded)
}

// The operator's workspace.app.allow_shared (off by default) bounds the
// grant's opt-in: off, a program is refused on a shared surface even with
// workspace.app.shared, with a detail that names the operator's switch, not
// the grant.
func TestApp_OperatorSwitchOffRefusesASharedGrant(t *testing.T) {
	h := newAppHarness(t)
	h.setAppShared(t)
	s := appAddrServer(h)
	appShare(s, store.WorkspaceMemberUser, "u2", nil)
	row := appRow("ws_1", "run_p")
	a := appAddrCall(s, row, appAddrLs)
	wantAddrCode(t, "a shared grant with the switch off", a, http.StatusForbidden, AppSurfaceShared)
	if !strings.Contains(string(a.Body), "allow_shared") {
		t.Errorf("the refusal does not name the operator's switch: %s", a.Body)
	}
	wantAddrCode(t, "self with the switch off", appAddrSelf(s, row), http.StatusForbidden, AppSurfaceShared)
	if h.path.ran.Load() != 0 {
		t.Fatal("the tool ran")
	}
	// The grant's own refusal names the grant instead.
	h2 := newAppHarness(t)
	h2.allowShared.Store(true)
	s2 := appAddrServer(h2)
	appShare(s2, store.WorkspaceMemberUser, "u2", nil)
	if b := appAddrCall(s2, appRow("ws_1", "run_p"), appAddrLs).Body; !strings.Contains(string(b), "app grant does not set workspace.app.shared") {
		t.Errorf("a grant without shared, switch on: %s", b)
	}
}

// The switch is read at every call: turned off while the binding lives, it
// refuses the next call on a shared surface; an unshared surface is called
// whatever it says.
func TestApp_OperatorSwitchTurnedOffMidRunRefusesTheNextCall(t *testing.T) {
	h := newAppHarness(t)
	h.setAppShared(t)
	h.allowShared.Store(true)
	s := appAddrServer(h)
	row := appRow("ws_1", "run_p")
	h.allowShared.Store(false)
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("a call on an unshared surface with the switch off = %d %s", a.Status, a.Body)
	}
	h.allowShared.Store(true)
	appShare(s, store.WorkspaceMemberUser, "u2", nil)
	h.clock = h.clock.Add(time.Second)
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("a call on a shared surface with the switch on = %d %s", a.Status, a.Body)
	}
	h.allowShared.Store(false)
	h.clock = h.clock.Add(time.Second)
	wantAddrCode(t, "the call after the switch went off", appAddrCall(s, row, appAddrLs), http.StatusForbidden, AppSurfaceShared)
	if h.path.ran.Load() != 2 {
		t.Errorf("ran %d, want 2", h.path.ran.Load())
	}
}
