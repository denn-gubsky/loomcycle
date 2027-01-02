package workspacelink

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// surfaceTree is "Who am I?"'s first screen, as the Surface tool stores it.
const surfaceTree = `{"rev":1,"root":{"id":"s1","type":"screen","children":[
  {"id":"yes","type":"choice","value":true,"on":{"press":{"event":"choose","wake":true}}},
  {"id":"note","type":"text_input","bind":"note","max_length":10,"on":{"change":{"event":"note"}}}
]}}`

// surfaceHarness is a workspace whose declaration holds a surface's four
// channels and one of the agent's own, with the surface check on.
func surfaceHarness(t *testing.T, tree string) (*Handler, teststore.Store, store.WorkspaceRow) {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	decl, err := ParseDeclaration(json.RawMessage(`{
		"ui":     {"from": "agent"},
		"events": {"from": "app", "wake": true},
		"input":  {"from": "app"},
		"state":  {"from": "app", "max_messages": 1, "listen": false},
		"log":    {"from": "app"}
	}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := st.WorkspaceExposureCreate(ctx, store.WorkspaceExposure{ID: "ex1", TenantID: "acme", UserID: "alice",
		WorkspaceID: "ws1", Port: 8790, Kind: store.WorkspaceExposurePage}, 4); err != nil {
		t.Fatal(err)
	}
	if tree != "" {
		if ok, err := st.WorkspaceExposureSetTree(ctx, "acme", "ex1", nil, &tree); err != nil || !ok {
			t.Fatalf("set tree: %v, %v", ok, err)
		}
	}
	bus := channels.NewBus()
	h := NewHandler(st, &channels.StorePublisher{Store: st, Bus: bus}, bus, 60)
	h.Check = SurfaceCheck(st)
	return h, st, store.WorkspaceRow{ID: "ws1", TenantID: "acme", Name: "game", State: store.WorkspaceReady, Channels: &decl}
}

func stored(t *testing.T, st teststore.Store, channel string) int {
	t.Helper()
	msgs, err := st.ChannelPeek(context.Background(), "acme", wsspec.StoredName("ws1", channel), store.MemoryScopeTenant, "", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	return len(msgs)
}

// RFC HM Amendments 1, 2: on a workspace that shows a surface, no program
// publishes on its channels: the core publishes there for the person. A
// channel that is not the surface's is checked by its declaration alone.
func TestSurfaceCheck_NoProgramPublishesOnASurfacesChannels(t *testing.T) {
	h, st, row := surfaceHarness(t, surfaceTree)
	pub := func(ch, body string) Answer {
		return h.Serve(context.Background(), row, Call{Name: wsspec.LinkCallPublish, Channel: ch, Body: []byte(body)})
	}
	for _, c := range []struct{ ch, body string }{
		{"events", `{"fluid":1,"kind":"event","rev":1,"node":"yes","name":"choose","value":true}`},
		{"state", `{"fluid":1,"rev":1,"local":{"note":"a cat"}}`},
		{"input", `{"fluid":1,"kind":"event","rev":1,"node":"note","name":"note","value":"a cat"}`},
		{"input", `{"fluid":1,"kind":"error","rev":1,"message":"drawn badly"}`},
	} {
		if a := pub(c.ch, c.body); a.Status != http.StatusForbidden || errorClass(a) != "surface_owned" {
			t.Errorf("a program's %s %s: %d %s, want 403 surface_owned", c.ch, c.body, a.Status, a.Body)
		}
	}
	for _, ch := range []string{"events", "input", "state"} {
		if n := stored(t, st, ch); n != 0 {
			t.Errorf("%s holds %d messages a program published", ch, n)
		}
	}
	if a := pub("log", `{"anything":"at all"}`); a.Status != http.StatusAccepted {
		t.Errorf("a channel that is not the surface's: %d %s", a.Status, a.Body)
	}
}

// The core's intake publishes the person's checked event under their own
// id, within the channel's declaration and the link's bounds.
func TestHandlerPublishPerson_WritesUnderThePersonWithinTheBounds(t *testing.T) {
	h, st, row := surfaceHarness(t, surfaceTree)
	ctx := context.Background()
	ev := []byte(`{"fluid":1,"kind":"event","rev":1,"node":"yes","name":"choose","value":true}`)
	if a := h.PublishPerson(ctx, row, "events", ev, "alice"); a.Status != http.StatusAccepted {
		t.Fatalf("the person's event: %d %s", a.Status, a.Body)
	}
	msgs, err := st.ChannelPeek(ctx, "acme", wsspec.StoredName("ws1", "events"), store.MemoryScopeTenant, "", "", 10)
	if err != nil || len(msgs) != 1 || msgs[0].PublishedByUserID != wsspec.PersonPublisher("alice") {
		t.Fatalf("stored %+v, %v; want one message published for the person alice", msgs, err)
	}
	if a := h.PublishPerson(ctx, row, "ui", ev, "alice"); a.Status != http.StatusForbidden {
		t.Errorf("on a from: agent channel: %d %s", a.Status, a.Body)
	}
	if a := h.PublishPerson(ctx, row, "nope", ev, "alice"); errorClass(a) != "not_declared" {
		t.Errorf("on an undeclared channel: %d %s", a.Status, a.Body)
	}
	// The workspace's wake bound holds the person's waking events too.
	h.WakesPerMinute = 1
	h.Wakes = NewRateGate(nil)
	_ = h.PublishPerson(ctx, row, "events", ev, "alice")
	if a := h.PublishPerson(ctx, row, "events", ev, "alice"); a.Status != http.StatusTooManyRequests {
		t.Errorf("past the wake bound: %d %s", a.Status, a.Body)
	}
}

// A workspace that shows no surface checks events, input and state by
// their declaration only: an agent may name its own channels so.
func TestSurfaceCheck_AWorkspaceWithoutASurfaceIsNotHeldToATree(t *testing.T) {
	h, _, row := surfaceHarness(t, "")
	a := h.Serve(context.Background(), row, Call{Name: wsspec.LinkCallPublish, Channel: "events", Body: []byte(`{"done":true}`)})
	if a.Status != http.StatusAccepted {
		t.Fatalf("events on a workspace with no surface: %d %s", a.Status, a.Body)
	}
}

type failingLister struct{}

func (failingLister) WorkspaceExposureListByWorkspace(context.Context, string, string) ([]store.WorkspaceExposure, error) {
	return nil, errors.New("database is closed")
}

type treeLister string

func (t treeLister) WorkspaceExposureListByWorkspace(context.Context, string, string) ([]store.WorkspaceExposure, error) {
	s := string(t)
	return []store.WorkspaceExposure{{ID: "ex1"}, {ID: "ex2", FluidTree: &s}}, nil
}

// A check that cannot be made refuses (503), never lets the message
// through unchecked; an unreadable stored tree refuses as an invalid event.
func TestSurfaceCheck_FailsClosed(t *testing.T) {
	ctx := context.Background()
	row := store.WorkspaceRow{ID: "ws1", TenantID: "acme"}
	ev := []byte(`{"fluid":1,"kind":"event","rev":1,"node":"yes","name":"choose","value":true}`)
	if err := SurfaceCheck(failingLister{})(ctx, row, "events", ev); !errors.Is(err, ErrCheckUnavailable) {
		t.Errorf("a store error = %v, want ErrCheckUnavailable", err)
	}
	if err := SurfaceCheck(failingLister{})(ctx, row, "log", ev); err != nil {
		t.Errorf("another channel needs no read, got %v", err)
	}
	if err := SurfaceCheck(treeLister(surfaceTree))(ctx, row, "events", ev); !errors.Is(err, ErrSurfaceOwned) {
		t.Errorf("the surface among the workspace's pages is found: %v", err)
	}

	h, st, wsRow := surfaceHarness(t, surfaceTree)
	h.Check = SurfaceCheck(failingLister{})
	a := h.Serve(ctx, wsRow, Call{Name: wsspec.LinkCallPublish, Channel: "events", Body: ev})
	if a.Status != http.StatusServiceUnavailable || errorClass(a) != "unavailable" {
		t.Errorf("publish while the check cannot be made: %d %s, want 503 unavailable", a.Status, a.Body)
	}
	if n := stored(t, st, "events"); n != 0 {
		t.Errorf("an unchecked event was stored (%d)", n)
	}
}
