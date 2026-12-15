package workspacelink

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC IH P1: the link's half of a shared surface's people.

func lastSurfaceError(t *testing.T, h *Handler, row store.WorkspaceRow, person SurfacePerson) SurfaceError {
	t.Helper()
	p := h.Store.(interface {
		ChannelPeek(ctx context.Context, tenantID, channel string, scope store.MemoryScope, scopeID, fromCursor string, limit int) ([]store.ChannelMessage, error)
	})
	msgs, err := p.ChannelPeek(context.Background(), "acme", wsspec.StoredName(row.ID, SurfaceErrorRecordChannel("ex1", person)), store.MemoryScopeTenant, "", "", 1)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("no surface error recorded: %v", err)
	}
	var rec SurfaceError
	if err := json.Unmarshal(msgs[len(msgs)-1].Payload, &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// A viewer's stored state never carries bound input, however the key is
// spelled: the link refuses it even if the intake let it through.
func TestPublishMemberState_RefusesAViewersLocal(t *testing.T) {
	h, st, row := surfaceHarness(t, `{"rev":1,"root":{"id":"s","type":"screen"}}`)
	viewer := SurfacePerson{Subject: "carol", Role: store.WorkspaceRoleViewer, EventsPerMinute: 30, WakesPerMinute: 6}
	for _, body := range []string{`{"fluid":1,"rev":1,"local":{"note":"x"}}`, `{"fluid":1,"rev":1,"LOCAL":{"note":"x"}}`, `{"fluid":1,"rev":1,"Local":{"note":"x"}}`} {
		if a := h.PublishMemberState(context.Background(), row, "ex1", []byte(body), viewer); a.Status != http.StatusForbidden {
			t.Errorf("%s: %d %s; want 403", body, a.Status, a.Body)
		}
	}
	if n := stored(t, st, wsspec.MemberStateChannel("ex1", "carol")); n != 0 {
		t.Fatalf("a viewer's bound input was kept (%d)", n)
	}
	if a := h.PublishMemberState(context.Background(), row, "ex1", []byte(`{"fluid":1,"rev":1,"host":{"color_scheme":"dark"}}`), viewer); a.Status != http.StatusAccepted {
		t.Fatalf("a viewer's host context: %d %s", a.Status, a.Body)
	}
}

// A member's state posts are held to the state channel's declared rate,
// counted per member, so one member's posts never spend another's or the
// owner's allowance.
func TestPublishMemberState_HeldToTheChannelsRatePerMember(t *testing.T) {
	h, _, row := surfaceHarness(t, `{"rev":1,"root":{"id":"s","type":"screen"}}`)
	ch := (*row.Channels)["state"]
	ch.MaxPerMinute = 2
	(*row.Channels)["state"] = ch
	body := []byte(`{"fluid":1,"rev":1,"host":{"color_scheme":"dark"}}`)
	bob := SurfacePerson{Subject: "bob", Role: store.WorkspaceRoleParticipant, EventsPerMinute: 30, WakesPerMinute: 6}
	carol := bob
	carol.Subject = "carol"
	for i := 0; i < 2; i++ {
		if a := h.PublishMemberState(context.Background(), row, "ex1", body, bob); a.Status != http.StatusAccepted {
			t.Fatalf("bob's state %d: %d", i, a.Status)
		}
	}
	if a := h.PublishMemberState(context.Background(), row, "ex1", body, bob); a.Status != http.StatusTooManyRequests {
		t.Fatalf("bob past the channel's rate: %d %s; want 429", a.Status, a.Body)
	}
	if a := h.PublishMemberState(context.Background(), row, "ex1", body, carol); a.Status != http.StatusAccepted {
		t.Fatalf("carol after bob's rate: %d %s", a.Status, a.Body)
	}
}

// A render error a member's page reports is held to that member's own
// bound before the surface's, published as the runtime's, and records who
// reported it.
func TestPublishSurfaceError_HeldToThePersonsBoundAndRecordsThem(t *testing.T) {
	h, _, row := surfaceHarness(t, `{"rev":1,"root":{"id":"s","type":"screen"}}`)
	bob := SurfacePerson{Subject: "bob", Role: store.WorkspaceRoleParticipant, EventsPerMinute: 1, WakesPerMinute: 1}
	notice := []byte(`{"fluid":1,"kind":"error","rev":1,"message":"the page could not draw revision 1"}`)
	if a := h.PublishSurfaceError(context.Background(), row, "ex1", "input", notice, 1, "boom", bob); a.Status != http.StatusAccepted {
		t.Fatalf("bob's error: %d %s", a.Status, a.Body)
	}
	if rec := lastSurfaceError(t, h, row, bob); rec.Subject != "bob" || rec.Role != store.WorkspaceRoleParticipant {
		t.Fatalf("recorded %+v; want bob, participant", rec)
	}
	if a := h.PublishSurfaceError(context.Background(), row, "ex1", "input", notice, 2, "boom", bob); a.Status != http.StatusTooManyRequests {
		t.Fatalf("bob past his own bound: %d %s; want 429", a.Status, a.Body)
	}
	alice := SurfacePerson{Subject: "alice"}
	if a := h.PublishSurfaceError(context.Background(), row, "ex1", "input", notice, 3, "boom", alice); a.Status != http.StatusAccepted {
		t.Fatalf("the owner after bob's bound: %d %s", a.Status, a.Body)
	}
}
