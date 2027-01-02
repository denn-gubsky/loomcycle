package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
)

// RFC IH P2, the independent review of #3579: a tree's first or last
// visible_to, a render error's answer, and a claim's release.

// plainTree has no visible_to at all; withHidden is it one revision up with
// a node only the owner sees, so for anyone else the change is hidden.
const plainTree = `{"rev":3,"node_rev":{"ok":3},"root":{"id":"s","type":"screen","children":[
  {"id":"all","type":"text","text":"For everyone"},
  {"id":"ok","type":"button","label":"OK","on":{"press":{"event":"ok","exclusive":true,"then":[{"op":"update","id":"ok","props":{"label":"Done"}}]}}}]}}`

func withHidden(tree string, rev string) string {
	out := strings.Replace(tree, `"rev":3,`, `"rev":`+rev+`,`, 1)
	return strings.Replace(out, `{"id":"all",`, `{"id":"own","type":"text","text":"Owner only","visible_to":["owner"]},{"id":"all",`, 1)
}

// Adding a tree's first visible_to, or removing its last, is a change only
// of what is hidden from the person: it neither refuses their exclusive
// gesture nor skips a reaction. A change they can see still does both.
func TestFluidCommit_FirstOrLastVisibleToIsAHiddenOnlyChange(t *testing.T) {
	hidden := withHidden(plainTree, "4")
	unhidden := strings.Replace(plainTree, `"rev":3,`, `"rev":5,`, 1)
	visible := strings.Replace(strings.Replace(plainTree, `"rev":3,`, `"rev":4,`, 1), "For everyone", "Everyone, moved", 1)
	for _, c := range []struct {
		name, from, cur string
		exclusive       bool
		wantRefused     bool
		wantReacted     bool
	}{
		{"first visible_to added, exclusive", plainTree, hidden, true, false, true},
		{"last visible_to removed, exclusive", hidden, unhidden, true, false, true},
		{"first visible_to added, a reaction alone", plainTree, hidden, false, false, true},
		{"last visible_to removed, a reaction alone", hidden, unhidden, false, false, true},
		{"a visible change, exclusive", plainTree, visible, true, true, false},
		{"a visible change, a reaction alone", plainTree, visible, false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			from, cur := c.from, c.cur
			if !c.exclusive {
				// The entry's guards are read from the stored tree.
				from = strings.Replace(from, `"exclusive":true,`, "", 1)
				cur = strings.Replace(cur, `"exclusive":true,`, "", 1)
			}
			e := store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice", FluidTree: &cur}
			seen := 3
			w := &treeWriteCounter{}
			commit := &fluidCommit{trees: w, rows: fixedRows{e: e}, e: e, viewer: fluid.Viewer{Subject: "bob", Role: fluid.RoleParticipant},
				msg: fluid.Message{Node: "ok", Name: "ok", SeenRev: &seen}, guards: fluid.Guards{Exclusive: c.exclusive}, by: "bob", now: time.Now,
				from: from, react: true}
			a, refused := commit.apply(context.Background())
			if refused != c.wantRefused {
				t.Fatalf("refused %v (%d %s); want %v", refused, a.Status, a.Body, c.wantRefused)
			}
			if !refused && commit.reacted != c.wantReacted {
				t.Fatalf("reacted %v; want %v", commit.reacted, c.wantReacted)
			}
		})
	}
}

// The stream sends a person nothing when a tree gains its first node hidden
// from them, or loses its last; the next change they can see is sent.
func TestFluidStream_FirstOrLastVisibleToSendsNothing(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		base := `{"rev":3,"root":{"id":"s1","type":"screen","children":[{"id":"all","type":"text","text":"For everyone"}]}}`
		f := newSharedFixture(t, base, lifecycle.SharingLimits{})
		w := f.streamAs(t, carol, sharedBase)
		w.waitFor(t, `"rev":3`)
		setData := func(n int) {
			t.Helper()
			data := `{"rev":` + string(rune('0'+n)) + `,"values":{"n":` + string(rune('0'+n)) + `}}`
			e, err := f.st.WorkspaceExposureGet(context.Background(), "acme", sharedID)
			if err != nil {
				t.Fatal(err)
			}
			if ok, err := f.st.WorkspaceExposureSetData(context.Background(), "acme", sharedID, e.FluidData, &data); err != nil || !ok {
				t.Fatalf("set data: %v, %v", ok, err)
			}
			// The poll that sends carol this data frame has read the tree too.
			w.waitFor(t, `"values":{"n":`+string(rune('0'+n))+`}`)
		}
		f.setSharedTree(t, withHidden(base, "4"))
		setData(1)
		f.setSharedTree(t, strings.Replace(base, `"rev":3`, `"rev":5`, 1))
		setData(2)
		f.setSharedTree(t, strings.Replace(strings.Replace(base, `"rev":3`, `"rev":6`, 1), "For everyone", "Everyone, moved", 1))
		w.waitFor(t, "Everyone, moved")
		for _, rev := range []string{`"rev":4`, `"rev":5`} {
			if strings.Contains(w.body(), rev) {
				t.Fatalf("carol was sent %s, a change only of what is hidden from her:\n%s", rev, w.body())
			}
		}
		// The agent sending the same tree again changes no node: it is
		// everyone's, so carol's page catches up with the revision.
		f.setSharedTree(t, strings.Replace(strings.Replace(base, `"rev":3`, `"rev":7`, 1), "For everyone", "Everyone, moved", 1))
		w.waitFor(t, `"rev":7`)
	})
}

// A render error's answer does not depend on whether it was a repeat, so a
// rev above the stored one cannot tell a page when a change hidden from the
// person lands.
func TestFluidIntake_ATooHighErrorRevAnswersAlikeBeforeAndAfterAHiddenChange(t *testing.T) {
	f := newSharedFixture(t, rolesTree, lifecycle.SharingLimits{})
	post := func() (int, string) {
		w := f.postAs(alice, sharedBase+fluidErrorPath, "application/json", `{"rev":999999,"message":"boom"}`)
		return w.Code, w.Body.String()
	}
	post()
	beforeCode, beforeBody := post()
	// "team" is group proj's, which the owner is not in: hidden from her.
	f.setSharedTree(t, strings.Replace(strings.Replace(rolesTree, `"rev":3`, `"rev":4`, 1), "Team note", "Team note, moved", 1))
	afterCode, afterBody := post()
	if beforeCode != afterCode || beforeBody != afterBody {
		t.Fatalf("a too-high rev answered %d %s before a hidden change, %d %s after", beforeCode, beforeBody, afterCode, afterBody)
	}
}

// A render error of a revision the page never drew (above the stored one)
// is not recorded as a reported revision: a real error of an earlier
// revision the person's page did draw is still published.
func TestFluidIntake_ATooHighErrorRevDoesNotSwallowARealOne(t *testing.T) {
	f := newSharedFixture(t, rolesTree, lifecycle.SharingLimits{})
	// A change hidden from the owner: her page still draws revision 3.
	f.setSharedTree(t, strings.Replace(strings.Replace(rolesTree, `"rev":3`, `"rev":4`, 1), "Team note", "Team note, moved", 1))
	f.postAs(alice, sharedBase+fluidErrorPath, "application/json", `{"rev":999999,"message":"forged"}`)
	f.postAs(alice, sharedBase+fluidErrorPath, "application/json", `{"rev":3,"message":"boom"}`)
	found := false
	for _, m := range f.messages(t, "input") {
		if strings.Contains(string(m.Payload), `"kind":"error","rev":3`) {
			found = true
		}
	}
	if !found {
		t.Fatalf("the real error of revision 3 was not published: %+v", f.messages(t, "input"))
	}
}

// casTrees is a stored tree held by compare-and-set, read and written as
// the store would; before runs once ahead of the first write, as another
// writer moving the tree in between would.
type casTrees struct {
	mu     sync.Mutex
	cur    string
	before func(cur string) string
	writes int
	fail   int // the first fail writes answer an error
}

func (c *casTrees) WorkspaceExposureSetTree(_ context.Context, _, _ string, from, to *string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	if c.fail > 0 {
		c.fail--
		return false, errors.New("the store is down")
	}
	if c.before != nil {
		c.cur, c.before = c.before(c.cur), nil
	}
	if from == nil || *from != c.cur {
		return false, nil
	}
	c.cur = *to
	return true, nil
}

func (c *casTrees) ExposureState(context.Context, string, string, string) (store.WorkspaceExposure, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur := c.cur
	return store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice", FluidTree: &cur}, nil
}

// claimedTask is claimTree with bob's claim of task, as a commit wrote it.
func claimedTask(t *testing.T) string {
	t.Helper()
	tr, err := fluid.Claim(mustParseTree(t, claimTree), "task", "bob", time.Unix(1_800_000_000, 0), fluid.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	return mustTreeText(t, tr)
}

// moveOther is tree with a node other than task added, one revision up: a
// write that leaves the claim as it is.
func moveOther(t *testing.T, tree string) string {
	t.Helper()
	tr := mustParseTree(t, tree)
	tr.Rev++
	tr.Root.Children = append(tr.Root.Children, &fluid.Node{ID: "extra", Type: "text", Props: map[string]json.RawMessage{"text": json.RawMessage(`"x"`)}})
	return mustTreeText(t, tr)
}

// A release whose compare-and-set loses to another write, or whose write
// fails, tries again from the tree as stored now: the claim of an event
// that was not published does not stay for good.
func TestFluidCommit_ReleaseRetriesAfterTheTreeMoved(t *testing.T) {
	for _, c := range []struct {
		name string
		fail int
	}{{"the tree moved", 0}, {"the write failed, then the tree moved", 1}} {
		t.Run(c.name, func(t *testing.T) {
			wrote := claimedTask(t)
			s := &casTrees{cur: wrote, fail: c.fail, before: func(cur string) string { return moveOther(t, cur) }}
			commit := &fluidCommit{trees: s, rows: s, e: store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice"},
				msg: fluid.Message{Node: "task", Name: "take"}, by: "bob", claimed: true, wrote: wrote}
			commit.release(context.Background())
			final := mustParseTree(t, s.cur)
			if by := fluid.ClaimedBy(final, "task"); by != "" || commit.claimed {
				t.Fatalf("after %d writes the node is still claimed by %q (claimed %v): %s", s.writes, by, commit.claimed, s.cur)
			}
			if fluid.FindNode(final, "extra") == nil {
				t.Fatalf("the release undid the other write: %s", s.cur)
			}
		})
	}
}

// A release stops when the claim it would take back is no longer this
// commit's: the agent changed the node, or someone claimed it since.
func TestFluidCommit_ReleaseLeavesAnotherClaimAlone(t *testing.T) {
	wrote := claimedTask(t)
	others := strings.Replace(wrote, `"claimed_at":"`, `"claimed_at":"2030-`, 1)
	others = strings.Replace(others, `"claimed_by":"bob"`, `"claimed_by":"dave"`, 1)
	reclaimed := strings.Replace(wrote, `"claimed_at":"`, `"claimed_at":"2031-`, 1)
	// The same person's claim again within the same second (released by
	// another path, claimed again): claimed_at must still tell it apart.
	sameSecond, err := fluid.Claim(mustParseTree(t, claimTree), "task", "bob", time.Unix(1_800_000_000, 0).Add(time.Millisecond), fluid.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	for name, now := range map[string]string{"dave's claim": others, "bob's later claim": reclaimed,
		"bob's claim again in the same second": mustTreeText(t, sameSecond), "the agent's change": moveOther(t, claimTree)} {
		t.Run(name, func(t *testing.T) {
			s := &casTrees{cur: wrote, before: func(string) string { return now }}
			commit := &fluidCommit{trees: s, rows: s, e: store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice"},
				msg: fluid.Message{Node: "task", Name: "take"}, by: "bob", claimed: true, wrote: wrote}
			commit.release(context.Background())
			if s.cur != now {
				t.Fatalf("the release changed a tree whose claim is not its own:\n%s\nwant\n%s", s.cur, now)
			}
		})
	}
}

// exclusive holds for an honest page: a seen_rev above the stored revision
// is taken as the stored one, so a page that claims to have drawn the
// future passes the node's check. It protects a person from acting on a
// stale view, not against a hostile page.
func TestFluidExclusive_ATooHighSeenRevIsTakenAsTheStoredOne(t *testing.T) {
	f := newSharedFixture(t, exclusiveTree, lifecycle.SharingLimits{})
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"approve","name":"approve","seen_rev":999999}`); w.Code != http.StatusAccepted {
		t.Fatalf("an exclusive gesture with a too-high seen_rev: %d %s", w.Code, w.Body)
	}
	ev := f.messages(t, "events")
	var m fluid.Message
	if len(ev) != 1 || json.Unmarshal(ev[0].Payload, &m) != nil || m.SeenRev == nil || *m.SeenRev != 5 {
		t.Fatalf("published = %+v; want seen_rev taken as 5", ev)
	}
}

// The claimer's own second tap is 409 claimed like anyone's, and its detail
// is true for them too: it never says someone else took the node.
func TestFluidClaim_TheClaimedAnswerIsTrueForTheClaimer(t *testing.T) {
	f := newSharedFixture(t, claimTree, lifecycle.SharingLimits{})
	if w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","seen_rev":2}`); w.Code != http.StatusAccepted {
		t.Fatalf("bob's claim: %d %s", w.Code, w.Body)
	}
	w := f.postAs(bob, sharedBase+fluidEventPath, "application/json", `{"node":"task","name":"take","seen_rev":3}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"claimed"`) {
		t.Fatalf("bob's second tap: %d %s; want 409 claimed", w.Code, w.Body)
	}
	if strings.Contains(strings.ToLower(w.Body.String()), "someone else") {
		t.Fatalf("the claimer is told someone else took their node: %s", w.Body)
	}
}

// An agent member's claim (claimed_by _agent:<run>, RFC IH P3) is taken
// back the same way when its event was not published, a lost
// compare-and-set retried from the tree as stored now.
func TestFluidCommit_AnAgentsClaimIsReleasedAfterTheTreeMoved(t *testing.T) {
	const agent = "_agent:run_7"
	tr, err := fluid.Claim(mustParseTree(t, claimTree), "task", agent, time.Unix(1_800_000_000, 0), fluid.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	wrote := mustTreeText(t, tr)
	s := &casTrees{cur: wrote, before: func(cur string) string { return moveOther(t, cur) }}
	commit := &fluidCommit{trees: s, rows: s, e: store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice"},
		msg: fluid.Message{Node: "task", Name: "take"}, by: agent, claimed: true, wrote: wrote}
	commit.release(context.Background())
	if by := fluid.ClaimedBy(mustParseTree(t, s.cur), "task"); by != "" || commit.claimed {
		t.Fatalf("an agent's claim stays, by %q, after %d writes: %s", by, s.writes, s.cur)
	}
}

// committedThenFailing commits a write and then answers an error, as a
// store whose commit acknowledgement was lost would.
type committedThenFailing struct{ casTrees }

func (c *committedThenFailing) WorkspaceExposureSetTree(ctx context.Context, tenant, id string, from, to *string) (bool, error) {
	c.mu.Lock()
	first := c.writes == 0
	c.mu.Unlock()
	ok, err := c.casTrees.WorkspaceExposureSetTree(ctx, tenant, id, from, to)
	if first && ok && err == nil {
		return false, errors.New("the commit's answer was lost")
	}
	return ok, err
}

// A claim whose write answered an error although the store kept it is
// still taken back: the commit remembers what it tried to write, and the
// release reads the stored tree to decide.
func TestFluidCommit_AClaimWhoseWriteErredButCommittedIsReleased(t *testing.T) {
	s := &committedThenFailing{casTrees{cur: claimTree}}
	seen := 2
	c := &fluidCommit{trees: s, rows: s, e: store.WorkspaceExposure{ID: sharedID, TenantID: "acme", UserID: "alice"},
		viewer: fluid.Viewer{Subject: "bob", Role: fluid.RoleParticipant},
		msg:    fluid.Message{Node: "task", Name: "take", SeenRev: &seen}, guards: fluid.Guards{Claim: true}, by: "bob", now: time.Now, from: claimTree}
	if _, refused := c.apply(context.Background()); !refused {
		t.Fatal("a write that answered an error was not refused")
	}
	if fluid.ClaimedBy(mustParseTree(t, s.cur), "task") != "bob" {
		t.Fatalf("the fixture did not commit the claim: %s", s.cur)
	}
	c.release(context.Background())
	if by := fluid.ClaimedBy(mustParseTree(t, s.cur), "task"); by != "" {
		t.Fatalf("the claim of a write that erred but committed stays, by %q: %s", by, s.cur)
	}
}

// A render error the input channel's own rate refuses is still answered
// 202 reported: whether a report was published never changes the answer.
func TestFluidIntake_ARenderErrorTheChannelRateRefusesIsAnsweredAlike(t *testing.T) {
	f := newSharedFixture(t, rolesTree, lifecycle.SharingLimits{})
	row, err := f.st.WorkspaceGet(context.Background(), "acme", "ws_2")
	if err != nil {
		t.Fatal(err)
	}
	decl, err := workspacelink.ParseDeclaration(json.RawMessage(`{
		"events": {"from": "app", "wake": true}, "input": {"from": "app", "max_per_minute": 1},
		"state": {"from": "app", "max_messages": 1, "listen": false}}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := f.st.WorkspaceSetChannels(context.Background(), "acme", "ws_2", row.Channels, &decl); err != nil || !ok {
		t.Fatalf("declare: %v, %v", ok, err)
	}
	first := f.postAs(alice, sharedBase+fluidErrorPath, "application/json", `{"rev":2,"message":"boom"}`)
	second := f.postAs(alice, sharedBase+fluidErrorPath, "application/json", `{"rev":3,"message":"boom"}`)
	if first.Code != http.StatusAccepted || second.Code != first.Code || second.Body.String() != first.Body.String() {
		t.Fatalf("published: %d %s; refused by the channel's rate: %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	if n := len(f.messages(t, "input")); n != 1 {
		t.Fatalf("input holds %d notices; want the first only", n)
	}
}

// A person in a group sees the agent's first node for that group on the
// stream's next poll, not only at its next recheck: the stream's viewer
// is built with the person's groups once the tree names one.
func TestFluidStream_AGroupsFirstNodeReachesItsMemberAtOnce(t *testing.T) {
	base := `{"rev":3,"root":{"id":"s1","type":"screen","children":[{"id":"all","type":"text","text":"For everyone"}]}}`
	f := newSharedFixture(t, base, lifecycle.SharingLimits{})
	f.recheck = time.Hour
	f.rebuild()
	f.personGroups = func(subject string) []string {
		if subject == "alice" {
			return []string{"proj"}
		}
		return nil
	}
	w := f.streamAs(t, alice, sharedBase)
	w.waitFor(t, `"rev":3`)
	f.setSharedTree(t, strings.Replace(strings.Replace(rolesTree, `"rev":3`, `"rev":4`, 1), "Only participants", "x", 1))
	w.waitFor(t, "Team note")
}
