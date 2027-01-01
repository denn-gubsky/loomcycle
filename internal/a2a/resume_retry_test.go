package a2a

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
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

// resumeWith sends one follow-up to task-i, which must be parked, and returns
// the status it ends with.
func resumeWith(t *testing.T, ex *Executor, part *a2asdk.Part) a2asdk.TaskStatus {
	t.Helper()
	events, _ := collect(ex.Execute(context.Background(), &a2asrv.ExecutorContext{
		TaskID:     "task-i",
		StoredTask: &a2asdk.Task{ID: "task-i"},
		Message:    a2asdk.NewMessage(a2asdk.MessageRoleUser, part),
	}))
	last, ok := events[len(events)-1].(*a2asdk.TaskStatusUpdateEvent)
	if !ok {
		t.Fatalf("last event = %#v, want a status update", events[len(events)-1])
	}
	return last.Status
}

// parkedExecutor is an executor with task-i parked on a Yes/No question;
// stopped reports whether the waiting run was stopped.
func parkedExecutor(intrs *fakeInterruptStore) (ex *Executor, stopped *bool) {
	row := store.InterruptRow{InterruptID: "intr-1", Options: []byte(`["Yes","No"]`)}
	intrs.row, intrs.pending = row, []store.InterruptRow{row}
	runs := &fakeRuns{byAgentID: map[string]store.Run{
		"task-i": {ID: "run-i", AgentID: "task-i", Status: store.RunCompleted, StopReason: "end_turn"},
	}}
	ex = NewExecutor(&fakeRunner{}, &fakeConnector{}, runs, "qa-agent").
		WithInterruptionBridge(NewInterruptResolver(intrs, nil))
	// The run ends as soon as it is re-attached to.
	out, done := make(chan providers.Event), make(chan struct{})
	close(out)
	close(done)
	var runErr error
	stopped = new(bool)
	ex.parks.put("task-i", &parkedRun{out: out, done: done, runErrPtr: &runErr, agentID: "task-i", cancel: func() { *stopped = true }})
	return ex, stopped
}

// TestExecutor_TooManyRefusedFollowupsFailTheTask: the SDK keeps every message
// of a live task, so a peer cannot send refused ones without end.
func TestExecutor_TooManyRefusedFollowupsFailTheTask(t *testing.T) {
	ex, stopped := parkedExecutor(&fakeInterruptStore{})
	for i := range maxRefusedFollowups {
		if st := resumeWith(t, ex, a2asdk.NewTextPart("Maybe")); st.State != a2asdk.TaskStateInputRequired || *stopped {
			t.Fatalf("refusal %d: state %s, run stopped %v; want INPUT_REQUIRED and the run waiting", i+1, st.State, *stopped)
		}
	}
	if st := resumeWith(t, ex, a2asdk.NewTextPart("Maybe")); st.State != a2asdk.TaskStateFailed {
		t.Errorf("refusal %d: state %s, want FAILED", maxRefusedFollowups+1, st.State)
	}
	if !*stopped {
		t.Error("the run of the failed task was left waiting")
	}
	if _, ok := ex.parks.take("task-i"); ok {
		t.Error("the park of the failed task was kept")
	}
}

// TestExecutor_FollowupsLostToServerFaultsAreNotBlamedOnThePeer: a peer that
// resends a right answer through a store outage also reaches the limit, and is
// not told that its messages did not answer the question.
func TestExecutor_FollowupsLostToServerFaultsAreNotBlamedOnThePeer(t *testing.T) {
	for name, fault := range map[string]func(*Executor, *fakeInterruptStore, error){
		"run lookup":       func(ex *Executor, _ *fakeInterruptStore, err error) { ex.runs = &faultyRuns{err: err} },
		"question lookup":  func(_ *Executor, s *fakeInterruptStore, err error) { s.listErr = err },
		"recording answer": func(_ *Executor, s *fakeInterruptStore, err error) { s.resolveErr = err },
	} {
		t.Run(name, func(t *testing.T) {
			intrs := &fakeInterruptStore{}
			ex, stopped := parkedExecutor(intrs)
			fault(ex, intrs, errors.New("dial db-internal refused"))
			for range maxRefusedFollowups {
				if st := resumeWith(t, ex, a2asdk.NewTextPart("Yes")); st.State != a2asdk.TaskStateInputRequired {
					t.Fatalf("state %s before the limit, want INPUT_REQUIRED", st.State)
				}
			}
			st := resumeWith(t, ex, a2asdk.NewTextPart("Yes"))
			if st.State != a2asdk.TaskStateFailed || !*stopped || st.Message == nil {
				t.Fatalf("status %+v, run stopped %v; want FAILED with a reason and the run stopped", st, *stopped)
			}
			got := st.Message.Parts[0].Text()
			if !strings.Contains(got, "server fault") || strings.Contains(got, "did not answer") || strings.Contains(got, "db-internal") {
				t.Errorf("reason = %q, want it to name a server fault, without the store error", got)
			}
		})
	}
}

// TestExecutor_RefusedFollowupToAnExpiredParkFailsTheTask: with no other run
// parking, nothing reaps a park past its TTL, so a refused follow-up must not
// put one back.
func TestExecutor_RefusedFollowupToAnExpiredParkFailsTheTask(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	nowFunc = func() time.Time { return base }
	defer func() { nowFunc = time.Now }()
	ex, stopped := parkedExecutor(&fakeInterruptStore{})

	nowFunc = func() time.Time { return base.Add(defaultParkTTL) }
	if st := resumeWith(t, ex, a2asdk.NewTextPart("Maybe")); st.State != a2asdk.TaskStateInputRequired || *stopped {
		t.Fatalf("within the TTL: state %s, run stopped %v; want INPUT_REQUIRED and the run waiting", st.State, *stopped)
	}
	nowFunc = func() time.Time { return base.Add(defaultParkTTL + time.Second) }
	if st := resumeWith(t, ex, a2asdk.NewTextPart("Maybe")); st.State != a2asdk.TaskStateFailed || !*stopped {
		t.Errorf("past the TTL: state %s, run stopped %v; want FAILED and the run stopped", st.State, *stopped)
	}
	if _, ok := ex.parks.take("task-i"); ok {
		t.Error("the expired park was kept")
	}
}

// TestExecutor_FollowupStoreFaultIsLoggedNotSentToThePeer: a store error can
// name hosts and tables; it goes to the server's log, and the peer is told only
// what failed. The log never holds the message text.
func TestExecutor_FollowupStoreFaultIsLoggedNotSentToThePeer(t *testing.T) {
	for name, fault := range map[string]func(*Executor, *fakeInterruptStore, error){
		"run lookup":       func(ex *Executor, _ *fakeInterruptStore, err error) { ex.runs = &faultyRuns{err: err} },
		"question lookup":  func(_ *Executor, s *fakeInterruptStore, err error) { s.listErr = err },
		"recording answer": func(_ *Executor, s *fakeInterruptStore, err error) { s.resolveErr = err },
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			defer slog.SetDefault(prev)
			intrs := &fakeInterruptStore{}
			ex, _ := parkedExecutor(intrs)
			fault(ex, intrs, errors.New("dial db-internal refused"))

			st := resumeWith(t, ex, a2asdk.NewTextPart("Yes"))
			if st.State != a2asdk.TaskStateInputRequired || st.Message == nil {
				t.Fatalf("status = %+v, want INPUT_REQUIRED with a reason", st)
			}
			if got := st.Message.Parts[0].Text(); strings.Contains(got, "db-internal") {
				t.Errorf("the store error was sent to the peer: %q", got)
			}
			if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "db-internal") || strings.Contains(logs.String(), "Yes") {
				t.Errorf("want one warning with the store error and without the message text, got:\n%s", logs.String())
			}
		})
	}
}

// TestExecutor_AnswerToAQuestionJustClosedFollowsTheRun: another answer or the
// timeout can close the question between reading and answering it. The run is no
// longer waiting, so the task follows it to its end.
func TestExecutor_AnswerToAQuestionJustClosedFollowsTheRun(t *testing.T) {
	ex, stopped := parkedExecutor(&fakeInterruptStore{resolveErr: store.ErrInterruptAlreadyTerminal})
	if st := resumeWith(t, ex, a2asdk.NewTextPart("Yes")); st.State != a2asdk.TaskStateCompleted || *stopped {
		t.Errorf("state %s, run stopped %v; want the run's own COMPLETED", st.State, *stopped)
	}
}

// TestExecutor_RefusalReasonIsBounded: the refusal quotes the answer, and the
// task keeps the refusal.
func TestExecutor_RefusalReasonIsBounded(t *testing.T) {
	ex, _ := parkedExecutor(&fakeInterruptStore{})
	st := resumeWith(t, ex, a2asdk.NewTextPart(strings.Repeat("x", 1<<20)))
	if st.Message == nil || len(st.Message.Parts[0].Text()) > 2*maxRefusalRunes {
		t.Error("a refused answer came back in full in the refusal")
	}
}

// TestParkRegistry_RestoreKeepsTheParkTime: follow-ups that never answer must
// not hold an abandoned run past the TTL.
func TestParkRegistry_RestoreKeepsTheParkTime(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	nowFunc = func() time.Time { return base }
	defer func() { nowFunc = time.Now }()
	r := newParkRegistry()
	r.put("task-1", &parkedRun{agentID: "task-1"})
	p, _ := r.take("task-1")

	nowFunc = func() time.Time { return base.Add(defaultParkTTL / 2) }
	if why := r.restore("task-1", p); why != "" {
		t.Fatalf("restore within the TTL dropped the park: %s", why)
	}
	got, ok := r.take("task-1")
	if !ok || !got.parkedAt.Equal(base) {
		t.Fatalf("restored park = (%v, %v), want the same park at %v", got, ok, base)
	}
}
