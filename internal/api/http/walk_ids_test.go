package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// liveIdents collects the identity each run had while it ran, by run id: what
// an MCP server's header templates are filled from.
type liveIdents struct {
	mu   sync.Mutex
	seen map[string]tools.RunIdentityValue
}

func (l *liveIdents) record(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[string]tools.RunIdentityValue{}
	}
	l.seen[tools.RunID(ctx)] = tools.RunIdentity(ctx)
}

// Every run of a walk knows its walk while it runs, a member's sub-agents at
// any depth included, so ${run.walk_id} names it (RFC JC, L13).
func TestWalkRuns_KnowTheirWalkWhileTheyRun(t *testing.T) {
	var live liveIdents
	h := newStampHarnessWith(t, &delegatingProvider{onCall: live.record})
	seedTenantTeam(t, h.st, "acme", "chained", chainTeam)
	h.feed("acme")
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"chained","input":"go"}`)

	if len(live.seen) != 3 { // chain, relay, helper
		t.Fatalf("%d runs called the model, want 3", len(live.seen))
	}
	for id, ident := range live.seen {
		if got := ident.WalkID; got != walkID {
			t.Errorf("run %s: live walk id = %q, want %q", id, got, walkID)
		}
	}
}

// A single-run read names the run at the top of the tree, the run itself when
// it is top-level, on the HTTP read and on the one MCP and the connector share;
// a tree whose rows are gone is not guessed at, and a listing says nothing.
func TestSingleRunRead_NamesTheRootRun(t *testing.T) {
	srv, mux := runReadServer(t)
	top := addRun(t, srv.store, "acme", "alice", "lead", "")
	mid := addRun(t, srv.store, "acme", "alice", "mid", top.ID)
	leaf := addRun(t, srv.store, "acme", "alice", "leaf", mid.ID)
	orphan := addRun(t, srv.store, "acme", "alice", "orphan", "r_gone")
	op := principalCtx("acme", "op", "substrate:tenant")
	for _, c := range []struct {
		run  store.Run
		want string
	}{{top, top.ID}, {mid, top.ID}, {leaf, top.ID}, {orphan, ""}} {
		for _, path := range []string{"/v1/runs/" + c.run.ID, "/v1/agents/" + c.run.AgentID} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, newLocalRequest(http.MethodGet, path, nil).WithContext(op))
			var got struct {
				RunID     string `json:"run_id"`
				RootRunID string `json:"root_run_id"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.RunID != c.run.ID {
				t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
			}
			if got.RootRunID != c.want {
				t.Errorf("%s: root_run_id = %q, want %q", path, got.RootRunID, c.want)
			}
		}
		got, err := srv.GetRunByRunID(op, c.run.ID)
		if err != nil || got.RootRunID != c.want {
			t.Errorf("connector read of %s: root = %q, err = %v; want %q", c.run.AgentID, got.RootRunID, err, c.want)
		}
	}
}

// A member's sub-agent that is resumed on its own still knows the walk it
// descends from. (A member itself is resumed only while its walk is live.)
func TestWalkRuns_AResumedSubAgentOfAMemberKnowsItsWalk(t *testing.T) {
	var live liveIdents
	srv, _ := makeServer(t, &delegatingProvider{onCall: live.record}, resumeTreeConfig("scripted", "http://127.0.0.1:1", ""))
	walk := createTreeRun(t, srv, store.RunIdentity{AgentID: "team:triage"})
	lineage := &store.ParentContext{WalkID: walk.ID, State: "a", StateVisit: 1}
	member := createTreeRun(t, srv, store.RunIdentity{AgentID: "a_member", ParentRunID: walk.ID, ParentContext: lineage})
	child := createTreeRun(t, srv, store.RunIdentity{AgentID: "a_child", ParentAgentID: "a_member", ParentRunID: member.ID, ParentContext: lineage})
	pauseMidTurn(t, srv, child)
	resumeOne(t, srv)
	waitRunStatus(t, srv.store, child.ID, store.RunCompleted)
	live.mu.Lock()
	defer live.mu.Unlock()
	if got := live.seen[child.ID]; got.WalkID != walk.ID || got.RootRunID != walk.ID {
		t.Errorf("resumed sub-agent: walk = %q, root = %q; want both %q", got.WalkID, got.RootRunID, walk.ID)
	}
}
