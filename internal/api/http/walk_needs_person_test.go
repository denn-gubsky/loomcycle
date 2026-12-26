package http

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// needsOnEveryRead is walkID's needs_person, checked to be the same in the
// listing, the single read and their connector twins.
func (h *walkHarness) needsOnEveryRead(walkID string) *awaited.PersonNeeded {
	h.t.Helper()
	op := principalCtx("acme", "op", auth.ScopeTenant)
	code, page, body := listWalksAs(h.t, h.srv.Mux(), op, url.Values{})
	if code != http.StatusOK || len(page.Walks) != 1 || page.Walks[0].RunID != walkID {
		h.t.Fatalf("GET /v1/walks = %d %s", code, body)
	}
	_, one := getRun(h.t, h.srv.Mux(), op, walkID)
	list, err := h.srv.ListWalks(op, connector.WalkFilter{})
	if err != nil {
		h.t.Fatal(err)
	}
	conn, err := h.srv.GetRunByRunID(op, walkID)
	if err != nil {
		h.t.Fatal(err)
	}
	first := page.Walks[0].NeedsPerson
	for where, n := range map[string]*awaited.PersonNeeded{"GET /v1/runs/{id}": one.NeedsPerson, "connector ListWalks": list.Runs[0].NeedsPerson, "connector GetRunByRunID": conn.NeedsPerson} {
		if (n == nil) != (first == nil) || n != nil && (n.Count != first.Count || n.Waits[0] != first.Waits[0]) {
			h.t.Errorf("%s says %+v, the listing %+v", where, n, first)
		}
	}
	return first
}

func TestWalkRead_APausedWalkNeedsAPersonUntilItIsAnswered(t *testing.T) {
	h := newWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "wave", waveTeam)
	h.feed("acme")
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"wave","input":"go","mode":"detach","breakpoints":["wave:before_dispatch"]}`)
	row := waitPendingInterrupt(t, h.st, walkID)

	n := h.needsOnEveryRead(walkID)
	if n == nil || n.Count != 1 || n.Waits[0].Kind != "pause" || n.Waits[0].RunID != walkID || n.Waits[0].InterruptID != row.InterruptID ||
		n.Waits[0].State != "wave" || n.Waits[0].PauseType != store.WalkPauseBreakpoint {
		t.Fatalf("needs_person = %+v, want the walk's pause", n)
	}
	if code, body := h.postResolve(walkID, row.InterruptID, `{"action":"continue"}`); code != http.StatusOK {
		t.Fatalf("resolve: %d %s", code, body)
	}
	waitRunEnded(t, h.st, walkID)
	if n := h.needsOnEveryRead(walkID); n != nil {
		t.Errorf("after the walk ended needs_person = %+v, want none", n)
	}
}

func TestWalkRead_AHeldMemberShowsOnItsWalk(t *testing.T) {
	h := newWalkHarness(t)
	seedTenantTeam(t, h.st, "acme", "one", `{"entry":"a","states":[`+
		`{"state":"a","handler":{"kind":"agent","agent":"writer"}},{"state":"done","handler":{"kind":"terminal"}}],`+
		`"transitions":[{"from":"a","to":"done","on":"success"}]}`)
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"one","input":"go","mode":"detach","review":["a"],"review_ttl_seconds":600}`)

	// Wait on one read, then compare them all: the member may be held between
	// two of the four reads, which then rightly differ.
	op := principalCtx("acme", "op", auth.ScopeTenant)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, run := getRun(t, h.srv.Mux(), op, walkID); run.NeedsPerson != nil {
			break
		}
	}
	n := h.needsOnEveryRead(walkID)
	if n == nil || n.Count != 1 || n.Waits[0].Kind != "review" || n.Waits[0].State != "a" || n.Waits[0].Agent != "writer" || n.Waits[0].RunID == walkID || n.Waits[0].ExpiresAt == "" {
		t.Fatalf("needs_person = %+v, want the held member with its deadline", n)
	}
	if _, _, err := h.srv.CancelTurn(authz.WithMode(principalCtx("acme", "op", auth.ScopeTenant), authz.ModeCompat), walkID, "test over"); err != nil {
		t.Fatal(err)
	}
	waitRunEnded(t, h.st, walkID)
}
