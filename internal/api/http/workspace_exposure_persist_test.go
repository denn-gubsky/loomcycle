package http

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC IH P4a at the route: a parked persistent surface, served with no run.

const (
	parkedID   = "abcdefabcdefabcdefabcdef"
	parkedBase = exposurePrefix + parkedID
	parkedWS   = "ws_p"
	parkedTree = `{"rev":3,"root":{"id":"s1","type":"screen","children":[
  {"id":"pic","type":"image","file":"pics/a.png","alt":"a"},
  {"id":"yes","type":"choice","label":"Yes","value":true,"on":{"press":{"event":"choose","wake":true}}}
]}}`
)

// newParkedFixture is alice's parked persistent surface on her durable
// workspace board (no run holds it), shared with bob (participant) and
// carol (viewer), its picture copied at the park.
func newParkedFixture(t *testing.T) *sharedFixture {
	t.Helper()
	f := newExposureFixture(t)
	ctx := context.Background()
	if _, err := f.st.WorkspaceCreate(ctx, store.WorkspaceRow{ID: parkedWS, TenantID: "acme", UserID: "alice", Name: "board",
		WorkerID: "wk1", Engine: "host", Lifetime: store.WorkspaceLifetimeDurable, OwnerKind: store.WorkspaceOwnerParked,
		OwnerRunID: store.WorkspaceParkedKey(parkedWS), State: store.WorkspaceReady}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.WorkspaceExposureCreate(ctx, store.WorkspaceExposure{ID: parkedID, TenantID: "acme", UserID: "alice",
		WorkspaceID: parkedWS, Port: 8790, Kind: store.WorkspaceExposurePage, RunID: "run_gone", WorkspaceName: "board"}, 2); err != nil {
		t.Fatal(err)
	}
	tree := parkedTree
	if ok, err := f.st.WorkspaceExposureSetTree(ctx, "acme", parkedID, nil, &tree); err != nil || !ok {
		t.Fatal(ok, err)
	}
	rec := `{"agent":"planner","on_event":"queue","persisted_at":"2026-12-16T10:00:00Z","persisted_by":"run run_gone"}`
	if ok, err := f.st.WorkspaceExposureSetPersist(ctx, "acme", parkedID, nil, &rec, 0); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := f.st.WorkspaceExposurePark(ctx, "acme", parkedID, "run_gone", rec, time.Now()); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := f.st.WorkspaceExposureAssetsPut(ctx, "acme", parkedID, []store.WorkspaceExposureAsset{
		{Path: "pics/a.png", SHA256: "aa", MediaType: "image/png", Bytes: []byte("PNGCOPY")}}); err != nil {
		t.Fatal(err)
	}
	all := lifecycle.MemberFacts{Exists: true, View: true, Act: true}
	f.m.SetSurfaceSharing(lifecycle.SharingLimits{Enabled: true, MaxMembers: 8, EventsPerMember: 30, WakesPerMember: 6},
		memberDirectory{"acme/bob": all, "acme/carol": all})
	f.m.SetSurfacePersist(lifecycle.PersistLimits{Enabled: true, MaxPerUser: 4})
	srv := &Server{}
	bus := channels.NewBus()
	srv.SetFluidIntake(workspacelink.NewHandler(f.st, &channels.StorePublisher{Store: f.st, Bus: bus}, bus, 600), f.st, fluid.Limits{})
	srv.exposures = newExposureHandler(testExposures{Manager: f.m, f: f}, f.lim)
	f.fluid = srv.fluidSurface
	f.recheck = 50 * time.Millisecond
	f.rebuild()
	if _, err := f.m.ShareSurface(ctx, "acme", parkedID, lifecycle.MemberGrantor{Kind: "person", ID: "alice"},
		[]lifecycle.MemberEntry{{Kind: "user", ID: "bob", Role: "participant"}, {Kind: "user", ID: "carol", Role: "viewer"}}, false, false); err != nil {
		t.Fatal(err)
	}
	return &sharedFixture{exposureFixture: f, srv: srv}
}

func (f *sharedFixture) parkedMessages(t *testing.T, channel string) []store.ChannelMessage {
	t.Helper()
	msgs, err := f.st.ChannelPeek(context.Background(), "acme", wsspec.StoredName(parkedWS, channel), store.MemoryScopeTenant, "", "", 300)
	if err != nil {
		t.Fatal(err)
	}
	return msgs
}

// A participant's event on a parked surface is checked and queued on its
// kept events channel, kept as long as the page lives unused (D27); a
// viewer's is refused and queues nothing.
func TestSurfaceParked_ParticipantEventQueuedViewerPostNeverQueued(t *testing.T) {
	f := newParkedFixture(t)
	event := `{"node":"yes","name":"choose","value":true}`
	if w := f.postAs(carol, parkedBase+fluidEventPath, "application/json", event); w.Code != http.StatusForbidden {
		t.Fatalf("a viewer's event on a parked surface: %d %s; want 403", w.Code, w.Body)
	}
	if n := len(f.parkedMessages(t, "events")); n != 0 {
		t.Fatalf("a viewer's refused event queued %d messages", n)
	}
	if w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", event); w.Code != http.StatusAccepted {
		t.Fatalf("a participant's event on a parked surface: %d %s", w.Code, w.Body)
	}
	msgs := f.parkedMessages(t, "events")
	if len(msgs) != 1 || msgs[0].PublishedByUserID != wsspec.PersonPublisher("bob") {
		t.Fatalf("queued = %+v; want bob's event", msgs)
	}
	if left := time.Until(msgs[0].ExpiresAt); left < 6*24*time.Hour {
		t.Errorf("a queued event expires in %v; want the page's idle bound (7 days)", left)
	}
	// A stale node is refused as on a live surface.
	if w := f.postAs(bob, parkedBase+fluidEventPath, "application/json", `{"node":"gone","name":"choose"}`); w.Code == http.StatusAccepted {
		t.Fatalf("an event on a node the tree lacks was queued: %d", w.Code)
	}
}

// Past SurfaceQueueMax queued events the page is answered queue_full and
// nothing more is queued; the oldest is never dropped for it.
func TestSurfaceParked_QueueFullAnswers429(t *testing.T) {
	f := newParkedFixture(t)
	for range lifecycle.SurfaceQueueMax {
		if _, _, err := f.st.ChannelPublish(context.Background(), store.ChannelMessage{TenantID: "acme",
			Channel: wsspec.StoredName(parkedWS, "events"), Scope: store.MemoryScopeTenant, Payload: json.RawMessage(`{}`)}, 0); err != nil {
			t.Fatal(err)
		}
	}
	w := f.postAs(alice, parkedBase+fluidEventPath, "application/json", `{"node":"yes","name":"choose","value":true}`)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "queue_full") {
		t.Fatalf("an event past the queue's bound: %d %s; want 429 queue_full", w.Code, w.Body)
	}
	if n := len(f.parkedMessages(t, "events")); n != lifecycle.SurfaceQueueMax {
		t.Fatalf("queue holds %d; want %d", n, lifecycle.SurfaceQueueMax)
	}
}

// A parked page's picture is the copy its park made: the workspace is never
// read; the tree says the page is away.
func TestSurfaceParked_NeverReadsWorkspace(t *testing.T) {
	f := newParkedFixture(t)
	w := f.as(bob, http.MethodGet, parkedBase+fluidFilesPath+"pics/a.png", nil)
	if w.Code != http.StatusOK || w.Body.String() != "PNGCOPY" {
		t.Fatalf("a parked picture: %d %q; want the copy", w.Code, w.Body.String())
	}
	if len(f.fileReads) != 0 {
		t.Fatalf("a parked page read the workspace: %v", f.fileReads)
	}
	w = f.as(alice, http.MethodGet, parkedBase+fluidTreePath, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"away":true`) {
		t.Fatalf("a parked tree: %d %s; want away", w.Code, w.Body)
	}
}

// The owner lists their persistent surfaces; a member and another tenant
// close nothing; the owner closes, and a PATCH takes persistence back.
func TestSurfaceClose_OwnerHTTPRoutes(t *testing.T) {
	f := newParkedFixture(t)
	aliceRun := &auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{"runs:read", "runs:create"}}
	w := f.call(aliceRun, http.MethodGet, "/v1/workspaces/exposures?persistent=true", "", f.srv.handleExposureList, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"owner_state":"parked"`) || !strings.Contains(w.Body.String(), `"on_event":"queue"`) {
		t.Fatalf("persistent list: %d %s", w.Code, w.Body)
	}
	bobRun := &auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{"runs:read", "runs:create"}}
	stranger := &auth.Principal{TenantID: "other", Subject: "alice", Scopes: []string{"runs:read", "runs:create", "substrate:tenant"}}
	for _, p := range []*auth.Principal{bobRun, stranger} {
		w := f.call(p, http.MethodDelete, "/", "", func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("id", parkedID)
			f.srv.handleExposureClose(w, r)
		}, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s/%s's close: %d %s; want 404", p.TenantID, p.Subject, w.Code, w.Body)
		}
		w = f.call(p, http.MethodPatch, "/", `{"persist":false}`, func(w http.ResponseWriter, r *http.Request) {
			r.SetPathValue("id", parkedID)
			f.srv.handleExposurePatch(w, r)
		}, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s/%s's patch: %d %s; want 404", p.TenantID, p.Subject, w.Code, w.Body)
		}
	}
	w = f.call(aliceRun, http.MethodPatch, "/", `{"on_event":"wake"}`, func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", parkedID)
		f.srv.handleExposurePatch(w, r)
	}, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("on_event wake: %d %s; want 400", w.Code, w.Body)
	}
	w = f.call(aliceRun, http.MethodPatch, "/", `{"on_event":"start"}`, func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", parkedID)
		f.srv.handleExposurePatch(w, r)
	}, nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"on_event":"start"`) {
		t.Fatalf("on_event start: %d %s; want 200", w.Code, w.Body)
	}
	w = f.call(aliceRun, http.MethodDelete, "/", "", func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("id", parkedID)
		f.srv.handleExposureClose(w, r)
	}, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("the owner's close: %d %s", w.Code, w.Body)
	}
	e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", parkedID)
	if err != nil || e.Live() || e.ClosedReason != lifecycle.SurfaceClosedReason {
		t.Fatalf("after the owner's close = %+v, %v", e, err)
	}
}
