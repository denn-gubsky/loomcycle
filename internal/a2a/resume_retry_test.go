package a2a

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	a2asdk "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// faultyRuns fails the run lookup while err is set.
type faultyRuns struct {
	*fakeRuns
	err error
}

func (f *faultyRuns) GetRunByAgentID(ctx context.Context, agentID string) (store.Run, error) {
	if f.err != nil {
		return store.Run{}, f.err
	}
	return f.fakeRuns.GetRunByAgentID(ctx, agentID)
}

// TestHandler_BadFollowupLeavesTheParkedTaskAnswerable sends a follow-up that
// does not answer the run's question, then one that does, through the SDK's own
// request handler: it refuses every message to a task in a terminal state, so
// keeping the park is not enough if the bad follow-up fails the task.
func TestHandler_BadFollowupLeavesTheParkedTaskAnswerable(t *testing.T) {
	text := func(s string) *a2asdk.Part { return a2asdk.NewTextPart(s) }
	cases := []struct {
		name string
		bad  *a2asdk.Part
		// fault makes the first follow-up meet a store error.
		fault func(*faultyRuns, *fakeInterruptStore)
	}{
		{name: "empty text", bad: text("")},
		{name: "file part", bad: a2asdk.NewDataPart(map[string]any{"file": "x"})},
		{name: "answer outside the options", bad: text("Maybe")},
		{name: "run lookup fails", bad: text("Yes"), fault: func(r *faultyRuns, _ *fakeInterruptStore) { r.err = errors.New("store down") }},
		{name: "question lookup fails", bad: text("Yes"), fault: func(_ *faultyRuns, s *fakeInterruptStore) { s.listErr = errors.New("store down") }},
		{name: "recording the answer fails", bad: text("Yes"), fault: func(_ *faultyRuns, s *fakeInterruptStore) { s.resolveErr = errors.New("store down") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			pr := newParkingRunner("approve?", "intr-1", []providers.Event{{Type: providers.EventDone, StopReason: "end_turn"}})
			wake := sync.OnceFunc(func() { close(pr.resume) })
			defer wake()
			row := store.InterruptRow{InterruptID: "intr-1", Options: []byte(`["Yes","No"]`)}
			intrs := &fakeInterruptStore{row: row, pending: []store.InterruptRow{row}}
			runs := &faultyRuns{fakeRuns: &fakeRuns{byAgentID: map[string]store.Run{}}}
			ex := NewExecutor(pr, &fakeConnector{}, runs, "qa-agent").
				WithInterruptionBridge(NewInterruptResolver(intrs, func(string) { wake() }))
			h := a2asrv.NewHandler(ex, a2asrv.WithTaskStore(NewTaskStore(runs)))

			send := func(taskID a2asdk.TaskID, part *a2asdk.Part) *a2asdk.Task {
				t.Helper()
				msg := a2asdk.NewMessage(a2asdk.MessageRoleUser, part)
				msg.TaskID = taskID
				res, err := h.SendMessage(ctx, &a2asdk.SendMessageRequest{Message: msg})
				if err != nil {
					t.Fatalf("SendMessage: %v", err)
				}
				task, ok := res.(*a2asdk.Task)
				if !ok {
					t.Fatalf("SendMessage result = %T, want a task", res)
				}
				return task
			}

			task := send("", text("deploy please"))
			if task.Status.State != a2asdk.TaskStateInputRequired {
				t.Fatalf("first message: state %s, want INPUT_REQUIRED", task.Status.State)
			}
			id := task.ID
			runs.byAgentID[string(id)] = store.Run{ID: "run-i", AgentID: string(id), Status: store.RunCompleted, StopReason: "end_turn"}

			if tc.fault != nil {
				tc.fault(runs, intrs)
			}
			task = send(id, tc.bad)
			if task.Status.State != a2asdk.TaskStateInputRequired || task.Status.Message == nil {
				t.Errorf("bad follow-up: status %+v, want INPUT_REQUIRED with the reason", task.Status)
			}
			if intrs.resolvedID != "" {
				t.Fatalf("bad follow-up recorded the answer %q", intrs.resolvedAns)
			}

			runs.err, intrs.listErr, intrs.resolveErr = nil, nil, nil
			task = send(id, text("Yes"))
			if task.Status.State != a2asdk.TaskStateCompleted {
				t.Errorf("good follow-up: state %s, want COMPLETED", task.Status.State)
			}
			if intrs.resolvedAns != "Yes" {
				t.Errorf("recorded answer = %q, want Yes", intrs.resolvedAns)
			}
		})
	}
}

// TestExecutor_FollowupToADeletedRunFailsAndEndsIt: with the run's row gone no
// message can ever answer it, so the task fails and the waiting run is stopped.
func TestExecutor_FollowupToADeletedRunFailsAndEndsIt(t *testing.T) {
	ex := NewExecutor(&fakeRunner{}, &fakeConnector{}, &fakeRuns{}, "qa-agent").WithInterruptionBridge(&fakeResolver{})
	cancelled := false
	ex.parks.put("task-i", &parkedRun{agentID: "task-i", cancel: func() { cancelled = true }})
	events, _ := collect(ex.Execute(context.Background(), &a2asrv.ExecutorContext{
		TaskID:     "task-i",
		StoredTask: &a2asdk.Task{ID: "task-i"},
		Message:    a2asdk.NewMessage(a2asdk.MessageRoleUser, a2asdk.NewTextPart("yes")),
	}))
	last, ok := events[len(events)-1].(*a2asdk.TaskStatusUpdateEvent)
	if !ok || last.Status.State != a2asdk.TaskStateFailed {
		t.Fatalf("last event = %#v, want FAILED", events[len(events)-1])
	}
	if !cancelled {
		t.Error("the unreachable run was left waiting")
	}
	if _, ok := ex.parks.take("task-i"); ok {
		t.Error("the park of a deleted run was kept")
	}
}

// TestParkRegistry_RestoreKeepsTheParkTime: follow-ups that never answer must
// not hold an abandoned run past the TTL.
func TestParkRegistry_RestoreKeepsTheParkTime(t *testing.T) {
	r := newParkRegistry()
	r.put("task-1", &parkedRun{agentID: "task-1"})
	p, _ := r.take("task-1")
	at := p.parkedAt
	r.restore("task-1", p)
	got, ok := r.take("task-1")
	if !ok || !got.parkedAt.Equal(at) {
		t.Fatalf("restored park = (%v, %v), want the same park at %v", got, ok, at)
	}
}
