package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A queued run's caller is given its id before the run can be steered by it.
// The tests here call from inside what tells the caller about the run, so each
// call lands at a known point of the run's start.

// steerOp is one of the operations that reach a live run by its run id.
type steerOp struct {
	name, body string
	handle     func(http.ResponseWriter, *http.Request)
}

func steerOps(s *Server) []steerOp {
	return []steerOp{
		{"input", `{"text":"and be brief"}`, s.handleRunInput},
		{"input with overrides", `{"text":"and be brief","overrides":{"max_iterations":5}}`, s.handleRunInput},
		{"retune", `{"max_iterations":5}`, s.handleRetuneRun},
		{"turn cancel", `{}`, s.handleCancelTurn},
		{"compact", `{}`, s.handleCompactRun},
	}
}

func (o steerOp) call(ctx context.Context, runID string) (int, string) {
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(o.body)).WithContext(ctx)
	req.SetPathValue("run_id", runID)
	rec := httptest.NewRecorder()
	o.handle(rec, req)
	return rec.Code, rec.Body.String()
}

func callerCtx(tenant, subject string, scopes ...string) context.Context {
	return authz.WithMode(tenantPrincipalCtx(tenant, subject, scopes...), authz.ModeCompat)
}

// wantNotStarted checks what each operation answers about a run that was
// accepted and has not started: its owner is told so, and a caller who may not
// reach the run is told what it is told about a run that does not exist.
func wantNotStarted(t *testing.T, s *Server, when, runID string) {
	t.Helper()
	for _, op := range steerOps(s) {
		code, body := op.call(callerCtx("acme", "alice", auth.ScopeRunsCreate), runID)
		var got struct{ Code, Error string }
		_ = json.Unmarshal([]byte(body), &got)
		if code != http.StatusConflict || got.Code != "run_queued" || got.Error == "" {
			t.Errorf("%s: %s = %d %s, want 409 run_queued", when, op.name, code, body)
		}
		for who, ctx := range map[string]context.Context{
			"another tenant":        callerCtx("evil", "mallory", auth.ScopeRunsCreate),
			"an isolated colleague": callerCtx("acme", "bob", auth.ScopeRunsCreate, auth.ScopeUser),
		} {
			code, body := op.call(ctx, runID)
			unknownCode, unknownBody := op.call(ctx, "r_does_not_exist")
			if code != http.StatusNotFound || code != unknownCode || body != unknownBody {
				t.Errorf("%s: %s by %s = %d %q, want what an unknown run answers (%d %q)", when, op.name, who, code, body, unknownCode, unknownBody)
			}
		}
	}
}

// onQueuedStart calls do once a queued run's row has become running, which is
// before the run can be steered.
type onQueuedStart struct {
	store.Store
	do func(runID string)
}

func (o *onQueuedStart) StartQueuedRun(ctx context.Context, runID string, id store.RunIdentity) (store.Run, error) {
	run, err := o.Store.StartQueuedRun(ctx, runID, id)
	if err == nil {
		o.do(runID)
	}
	return run, err
}

// queuedSteeringServer has one run slot, which holder holds until a token is
// sent to gate. rowRunning is called as onQueuedStart calls do.
func queuedSteeringServer(t *testing.T, rowRunning func(s *Server, runID string)) (s *Server, gate chan struct{}, holder *startedRun) {
	t.Helper()
	s, gate = newGatedBatchServer(t, 1)
	f := s.store.(*traceFilterStore)
	f.Store = &onQueuedStart{Store: f.Store, do: func(runID string) { rowRunning(s, runID) }}
	s.sem = concurrency.New(1, 8, 0)
	s.SetSteerRegistry(steer.NewRegistry(0))
	holder = startRunOnce(s, callerCtx("acme", "holder", auth.ScopeRunsCreate), runner.RunInput{Agent: "r", Segments: oneUserSeg("holds the slot")})
	holder.ids(t)
	return s, gate, holder
}

func TestSteering_ARunThatHasNotStartedAnswersRunQueuedUntilItCanBeSteered(t *testing.T) {
	stages := map[string]bool{}
	s, gate, holder := queuedSteeringServer(t, func(s *Server, runID string) {
		stages["row running"] = true
		wantNotStarted(t, s, "row running", runID)
	})

	var runID string
	queued, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- s.RunOnce(callerCtx("acme", "alice", auth.ScopeRunsCreate), runner.RunInput{Agent: "r", Segments: oneUserSeg("waits")}, runner.RunCallbacks{
			OnRegistered: func(_, id, _, _ string) {
				runID = id
				stages["queued"] = true
				wantNotStarted(t, s, "queued", runID)
				close(queued)
			},
			OnEvent: func(ev providers.Event) {
				if ev.Type == providers.EventAdmitted {
					stages["admitted"] = true
					wantNotStarted(t, s, "admitted", runID)
				}
			},
			// The run can be steered now, and has made no model call.
			Admit: func(id string) error {
				stages["started"] = true
				for _, op := range steerOps(s) {
					code, body := op.call(callerCtx("acme", "alice", auth.ScopeRunsCreate), id)
					want := http.StatusOK
					if op.name == "turn cancel" || op.name == "compact" {
						want = http.StatusConflict // no turn to stop, and not parked
					}
					if code != want || strings.Contains(body, "run_queued") {
						t.Errorf("started: %s = %d %s, want %d and not run_queued", op.name, code, body, want)
					}
				}
				return nil
			},
		})
	}()
	select {
	case <-queued:
	case err := <-done:
		t.Fatalf("the run ended before it queued: %v", err)
	}
	gate <- struct{}{} // the holder ends, and the queued run takes its slot
	if err := holder.wait(t); err != nil {
		t.Fatalf("holder: %v", err)
	}
	for range 4 {
		gate <- struct{}{} // more turns than the messages above can ask for
	}
	if err := <-done; err != nil {
		t.Fatalf("queued run: %v", err)
	}
	for _, stage := range []string{"queued", "admitted", "row running", "started"} {
		if !stages[stage] {
			t.Errorf("nothing was called at stage %q", stage)
		}
	}
	// It is an ended run now, as any other.
	if code, body := steerOps(s)[0].call(callerCtx("acme", "alice", auth.ScopeRunsCreate), runID); code != http.StatusNotFound {
		t.Errorf("input to the ended run = %d %s, want 404", code, body)
	}
}

// A refused operation leaves the queued run as it was: the cancel of the whole
// run still ends it, and after that it is gone, not queued.
func TestSteering_AQueuedRunIsStillCancelledWhole(t *testing.T) {
	s, gate, holder := queuedSteeringServer(t, func(*Server, string) {})
	ctx := callerCtx("acme", "alice", auth.ScopeRunsCreate)
	queued := startRunOnce(s, ctx, runner.RunInput{Agent: "r", Segments: oneUserSeg("waits")})
	agentID, runID := queued.ids(t)
	wantNotStarted(t, s, "queued", runID)

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`)).WithContext(ctx)
	req.SetPathValue("agent_id", agentID)
	rec := httptest.NewRecorder()
	s.handleCancelAgent(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel of the queued run = %d %s, want 200", rec.Code, rec.Body)
	}
	if err := queued.wait(t); err == nil {
		t.Error("a cancelled queued run returned nil")
	}
	waitRunStatus(t, s.store, runID, store.RunCancelled)
	if code, body := steerOps(s)[0].call(ctx, runID); code != http.StatusNotFound {
		t.Errorf("input to the cancelled run = %d %s, want 404", code, body)
	}
	gate <- struct{}{}
	_ = holder.wait(t)
}

// A replica that does not hold the queued run answers from its row, without
// asking the replica that does. So does one process after a restart, before
// the run is queued again.
func TestSteering_ARunQueuedElsewhereAnswersRunQueued(t *testing.T) {
	for name, cluster := range map[string]*fakeCluster{"clustered": {}, "single process": nil} {
		t.Run(name, func(t *testing.T) {
			s, _ := newGatedBatchServer(t, 1)
			s.SetSteerRegistry(steer.NewRegistry(0))
			if cluster != nil {
				s.steerReg.SetClusterSteerer(cluster)
			}
			ctx := context.Background()
			sess, err := s.store.CreateSession(ctx, "acme", "r", "alice")
			if err != nil {
				t.Fatal(err)
			}
			run, err := s.store.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_elsewhere", TenantID: "acme", UserID: "alice", ReplicaID: "other"})
			if err != nil {
				t.Fatal(err)
			}
			wantNotStarted(t, s, "queued elsewhere", run.ID)

			// A team walk waiting in its group takes no steering once it
			// starts either, so it is not told to try again.
			walk, err := s.store.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: teamWalkAgentPrefix + "triage", TenantID: "acme", UserID: "alice", ReplicaID: "other"})
			if err != nil {
				t.Fatal(err)
			}
			for _, op := range steerOps(s)[:3] {
				if code, body := op.call(callerCtx("acme", "alice", auth.ScopeRunsCreate), walk.ID); code != http.StatusNotFound {
					t.Errorf("%s to a queued walk = %d %s, want 404", op.name, code, body)
				}
			}
			if got, err := s.store.GetRun(ctx, run.ID); err != nil || got.Status != store.RunQueued {
				t.Errorf("the run is %q (%v), want still queued", got.Status, err)
			}
		})
	}
}
