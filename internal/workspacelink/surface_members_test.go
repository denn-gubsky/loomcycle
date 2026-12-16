package workspacelink

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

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

// Each member's render errors spend a bucket of their own, smaller than the
// surface's, within one the members share; the owner's is apart, so no
// member can spend the owner's reports.
func TestPublishSurfaceError_EachMemberHasABucketOfTheirOwn(t *testing.T) {
	h, _, row := surfaceHarness(t, `{"rev":1,"root":{"id":"s","type":"screen"}}`)
	notice := []byte(`{"fluid":1,"kind":"error","rev":1,"message":"the page could not draw revision 1"}`)
	member := func(s string) SurfacePerson {
		return SurfacePerson{Subject: s, Role: store.WorkspaceRoleParticipant, EventsPerMinute: 100, WakesPerMinute: 100}
	}
	ctx := context.Background()
	for i := 0; i < MemberErrorsPerMinute; i++ {
		if a := h.PublishSurfaceError(ctx, row, "ex1", "input", notice, i+1, "boom", member("bob")); a.Status != http.StatusAccepted {
			t.Fatalf("bob's error %d: %d %s", i, a.Status, a.Body)
		}
	}
	if a := h.PublishSurfaceError(ctx, row, "ex1", "input", notice, 9, "boom", member("bob")); a.Status != http.StatusTooManyRequests {
		t.Fatalf("bob past his own bucket: %d; want 429", a.Status)
	}
	// The members' shared bucket: carol, dave and erin spend the rest.
	n := MemberErrorsPerMinute
	for _, s := range []string{"carol", "dave", "erin", "fay"} {
		for j := 0; j < MemberErrorsPerMinute && n < SurfaceErrorsPerMinute; j++ {
			if a := h.PublishSurfaceError(ctx, row, "ex1", "input", notice, 10+n, "boom", member(s)); a.Status != http.StatusAccepted {
				t.Fatalf("%s's error: %d %s", s, a.Status, a.Body)
			}
			n++
		}
	}
	if a := h.PublishSurfaceError(ctx, row, "ex1", "input", notice, 99, "boom", member("gus")); a.Status != http.StatusTooManyRequests {
		t.Fatalf("a member past the members' bucket: %d; want 429", a.Status)
	}
	for _, owner := range []SurfacePerson{{Subject: "alice"}, {Subject: "alice", Role: store.WorkspaceRoleOwner, EventsPerMinute: 100, WakesPerMinute: 100}} {
		if a := h.PublishSurfaceError(ctx, row, "ex1", "input", notice, 100, "boom", owner); a.Status != http.StatusAccepted {
			t.Fatalf("the owner (role %q) after the members spent theirs: %d %s", owner.Role, a.Status, a.Body)
		}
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

func participant(s string) SurfacePerson {
	return SurfacePerson{Subject: s, Role: store.WorkspaceRoleParticipant, EventsPerMinute: 100, WakesPerMinute: 100}
}

var surfaceOwner = SurfacePerson{Subject: "alice", Role: store.WorkspaceRoleOwner, EventsPerMinute: 100, WakesPerMinute: 100}

// Members' events take a share of the channel's declared rate, counted in
// the channel's own window (M2 of the review of #3561, and its re-review):
// members together cannot use up the owner's rate, and owner and members
// together never pass max_per_minute.
func TestPublishPersonAs_MembersCannotSpendTheOwnersChannelRate(t *testing.T) {
	h, _, row := surfaceHarness(t, surfaceTree)
	h.WakesPerMinute = 100
	ch := (*row.Channels)["events"]
	ch.MaxPerMinute = 4
	(*row.Channels)["events"] = ch
	ev := []byte(`{"fluid":1,"kind":"event","rev":1,"node":"yes","name":"choose","value":true}`)
	ctx := context.Background()
	accepted := 0
	for _, s := range []string{"bob", "carol", "dave", "erin"} {
		if a := h.PublishPersonAs(ctx, row, "events", ev, participant(s), nil); a.Status == http.StatusAccepted {
			accepted++
		}
	}
	if accepted != 3 {
		t.Fatalf("members published %d of the channel's 4 a minute; want 3, one kept for the owner", accepted)
	}
	if a := h.PublishPersonAs(ctx, row, "events", ev, surfaceOwner, nil); a.Status != http.StatusAccepted {
		t.Fatalf("the owner after the members spent theirs: %d %s", a.Status, a.Body)
	}
	if a := h.PublishPersonAs(ctx, row, "events", ev, surfaceOwner, nil); a.Status != http.StatusTooManyRequests {
		t.Fatalf("past the channel's max_per_minute: %d %s; want 429, the bound for everyone", a.Status, a.Body)
	}
}

// Members' waking events leave the owner a reserve of the run's wake
// bound, which stays the ceiling for everyone together (RFC IH D20).
func TestPublishPersonAs_MembersLeaveTheOwnerWakes(t *testing.T) {
	h, _, row := surfaceHarness(t, surfaceTree)
	h.WakesPerMinute = 4
	ch := (*row.Channels)["events"]
	ch.MaxPerMinute = 100
	(*row.Channels)["events"] = ch
	ev := []byte(`{"fluid":1,"kind":"event","rev":1,"node":"yes","name":"choose","value":true}`)
	ctx := context.Background()
	accepted := 0
	for _, s := range []string{"bob", "carol", "dave", "erin"} {
		if a := h.PublishPersonAs(ctx, row, "events", ev, participant(s), nil); a.Status == http.StatusAccepted {
			accepted++
		}
	}
	if accepted != 3 {
		t.Fatalf("members woke the run %d times of 4; want 3, one kept for the owner", accepted)
	}
	if a := h.PublishPersonAs(ctx, row, "events", ev, surfaceOwner, nil); a.Status != http.StatusAccepted {
		t.Fatalf("the owner's wake after the members': %d %s", a.Status, a.Body)
	}
	if a := h.PublishPersonAs(ctx, row, "events", ev, surfaceOwner, nil); a.Status != http.StatusTooManyRequests {
		t.Fatalf("past the run's wake bound: %d %s; want 429, the ceiling for all", a.Status, a.Body)
	}
}

// The members' share of the run's wakes is counted inside the run's own
// window, so a members' count whose window started at another time cannot
// reset in the middle of the run's and let the members take the owner's
// reserve (the security review of M2).
func TestPublishPersonAs_MembersShareCountedInTheRunsWindow(t *testing.T) {
	h, _, row := surfaceHarness(t, surfaceTree)
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return at }
	h.Rate, h.Wakes = NewRateGate(clock), NewRateGate(clock)
	h.WakesPerMinute = 4
	ch := (*row.Channels)["events"]
	ch.MaxPerMinute = 100
	(*row.Channels)["events"] = ch
	ev := []byte(`{"fluid":1,"kind":"event","rev":1,"node":"yes","name":"choose","value":true}`)
	ctx := context.Background()
	wake := func(after time.Duration, p SurfacePerson) int {
		at = time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC).Add(after)
		return h.PublishPersonAs(ctx, row, "events", ev, p, nil).Status
	}
	// The owner opens a run window at 0s; the members' first wakes come
	// at 10s, so a members' count kept apart would open there.
	if s := wake(0, surfaceOwner); s != http.StatusAccepted {
		t.Fatalf("the owner's first wake: %d", s)
	}
	for _, s := range []string{"bob", "carol"} {
		if st := wake(10*time.Second, participant(s)); st != http.StatusAccepted {
			t.Fatalf("%s's wake at 10s: %d", s, st)
		}
	}
	// The run's next window opens at 61s with a member's wake; at 71s a
	// members' window opened at 10s would have closed.
	if st := wake(61*time.Second, participant("dave")); st != http.StatusAccepted {
		t.Fatalf("dave's wake at 61s: %d", st)
	}
	accepted := 0
	for _, s := range []string{"erin", "fay", "gus"} {
		if wake(71*time.Second, participant(s)) == http.StatusAccepted {
			accepted++
		}
	}
	if accepted != 2 {
		t.Errorf("members woke the run %d more times at 71s; want 2, three of the window's four", accepted)
	}
	if st := wake(72*time.Second, surfaceOwner); st != http.StatusAccepted {
		t.Fatalf("the owner's wake at 72s, after the members': %d; want the owner's reserve", st)
	}
}

// A render error notice a member's page caused is the runtime's, but it
// counts in the members' share of the channel's rate: members' reports
// cannot spend the owner's reserve on a small max_per_minute.
func TestPublishSurfaceError_MemberNoticesLeaveTheOwnersReserve(t *testing.T) {
	h, _, row := surfaceHarness(t, `{"rev":1,"root":{"id":"s","type":"screen"}}`)
	ch := (*row.Channels)["input"]
	ch.MaxPerMinute = 2
	(*row.Channels)["input"] = ch
	notice := []byte(`{"fluid":1,"kind":"error","rev":1,"message":"the page could not draw revision 1"}`)
	ctx := context.Background()
	if a := h.PublishSurfaceError(ctx, row, "ex1", "input", notice, 1, "boom", participant("bob")); a.Status != http.StatusAccepted {
		t.Fatalf("bob's error: %d %s", a.Status, a.Body)
	}
	if a := h.PublishSurfaceError(ctx, row, "ex1", "input", notice, 2, "boom", participant("carol")); a.Status != http.StatusTooManyRequests {
		t.Fatalf("carol's error past the members' share: %d %s; want 429", a.Status, a.Body)
	}
	if a := h.PublishSurfaceError(ctx, row, "ex1", "input", notice, 3, "boom", surfaceOwner); a.Status != http.StatusAccepted {
		t.Fatalf("the owner's report after the members spent theirs: %d %s", a.Status, a.Body)
	}
}

// An agent's act needs a member's own role: a person marked only to count
// in the members' share (a runtime notice's) is refused, never published.
func TestPublishAgentAs_RefusesAMembersShareMarkWithNoRole(t *testing.T) {
	h, _, row := surfaceHarness(t, surfaceTree)
	ev := []byte(`{"fluid":1,"kind":"event","rev":1,"node":"yes","name":"choose","value":true}`)
	p := SurfacePerson{Subject: "bob", Agent: "run_helper", EventsPerMinute: 100, WakesPerMinute: 100, memberShare: true}
	if a := h.PublishAgentAs(context.Background(), row, "events", ev, p, nil); a.Status != http.StatusInternalServerError {
		t.Fatalf("an agent act with no role: %d %s; want refused", a.Status, a.Body)
	}
}
