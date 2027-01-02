package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// runSetTests are the deletes that take whole runs: a run tree, and a session.
func runSetTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"DeleteRunSetRemovesExactlyTheSetsRows", testDeleteRunSetRemovesExactlyTheSetsRows},
		{"DeleteSessionCascadeRemovesWhatDeleteRunSetDoes", testDeleteSessionCascadeRemovesWhatDeleteRunSetDoes},
		{"DeleteAgedSessionLeavesNothingAnErasureCannotReach", testDeleteAgedSessionLeavesNothingAnErasureCannotReach},
		{"DeleteAgedSessionKeepsAChatNoLongerPrunable", testDeleteAgedSessionKeepsAChatNoLongerPrunable},
		{"InterruptPageByRunReadsEveryRowOnce", testInterruptPageByRunReadsEveryRowOnce},
		{"DeleteRunSetRefusesALiveSet", testDeleteRunSetRefusesALiveSet},
		{"DeleteRunSetRemovesANamedSessionOnlyWhenEmpty", testDeleteRunSetRemovesANamedSessionOnlyWhenEmpty},
	}
}

// runSetFixture is one tenant's worth of rows in every table DeleteRunSet
// touches, plus the usage ledger it must leave alone. census() LISTS those
// tables, so a test compares what is stored before and after a delete rather
// than believing the counts the delete returned.
type runSetFixture struct {
	t      *testing.T
	s      store.Store
	tenant string
	nonce  string
	runs   []string // every run the fixture ever created, deleted or not
	evals  map[string]bool
}

func newRunSetFixture(t *testing.T, s store.Store) *runSetFixture {
	t.Helper()
	nonce := fmt.Sprintf("%d", time.Now().UnixNano())
	return &runSetFixture{t: t, s: s, tenant: "treedel_" + nonce, nonce: nonce, evals: map[string]bool{}}
}

func (f *runSetFixture) session() store.Session {
	f.t.Helper()
	sess, err := f.s.CreateSession(context.Background(), f.tenant, "lead", "alice")
	if err != nil {
		f.t.Fatalf("CreateSession: %v", err)
	}
	if err := f.s.SessionEmbedUpsert(context.Background(), sess.ID, store.SessionEmbedding{
		Provider: "eval", Model: "m", Dimension: 2, Vector: []float32{1, 0},
	}); err != nil {
		f.t.Fatalf("SessionEmbedUpsert: %v", err)
	}
	return sess
}

// run creates a run in sess with one row in each per-run table. finish=false
// leaves it running.
func (f *runSetFixture) run(sess store.Session, parentRunID string, finish bool) store.Run {
	f.t.Helper()
	ctx := context.Background()
	n := len(f.runs)
	r, err := f.s.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: fmt.Sprintf("a_%s_%d", f.nonce, n), ParentRunID: parentRunID, UserID: "alice", TenantID: f.tenant,
	})
	if err != nil {
		f.t.Fatalf("CreateRun: %v", err)
	}
	f.runs = append(f.runs, r.ID)
	for _, typ := range []string{"user_input", "text"} {
		if err := f.s.AppendEvent(ctx, r.ID, typ, []byte(`{"text":"canary-`+r.ID+`"}`)); err != nil {
			f.t.Fatalf("AppendEvent: %v", err)
		}
	}
	if _, err := f.s.InterruptCreate(ctx, store.InterruptRow{
		InterruptID: store.MintInterruptID(time.Now()) + fmt.Sprintf("_%d", n), RunID: r.ID, UserID: "alice",
		Question: "Q?", Priority: store.InterruptPriorityNormal, CreatedAt: time.Now(),
	}); err != nil {
		f.t.Fatalf("InterruptCreate: %v", err)
	}
	if err := f.s.RunVerdictPut(ctx, store.RunVerdict{RunID: r.ID, Round: 1, Verdict: "approved", At: time.Now().UTC(), RuledBy: "bob"}); err != nil {
		f.t.Fatalf("RunVerdictPut: %v", err)
	}
	f.eval(r.ID, "")
	f.pending(sess.ID, r.ID)
	if err := f.s.RecordCallUsage(ctx, store.TokenUsageRow{
		RunID: r.ID, SessionID: sess.ID, TenantID: f.tenant, Provider: "p", Model: "m",
		CredentialSource: "operator", InputTokens: 10,
	}); err != nil {
		f.t.Fatalf("RecordCallUsage: %v", err)
	}
	if finish {
		if err := f.s.FinishRun(ctx, r.ID, store.RunCompleted, "end_turn", store.Usage{Model: "m", Provider: "p"}, ""); err != nil {
			f.t.Fatalf("FinishRun: %v", err)
		}
	}
	return r
}

// eval files an evaluation OF runID, emitted by emitterRunID ("" = external).
func (f *runSetFixture) eval(runID, emitterRunID string) string {
	f.t.Helper()
	// The id starts with the judged run's, so a census row says whose it is.
	id := fmt.Sprintf("%s/ev%d", runID, len(f.evals))
	if _, err := f.s.EvaluationSubmit(context.Background(), store.EvaluationRow{
		EvalID: id, RunID: runID, Score: 0.5, EmitterRole: "external", EmitterRunID: emitterRunID,
	}); err != nil {
		f.t.Fatalf("EvaluationSubmit: %v", err)
	}
	f.evals[id] = true
	return id
}

// runSetPendingSeq keeps pending ids unique across the contract's parallel
// subtests.
var runSetPendingSeq atomic.Int64

// pending enqueues a consolidation row naming the session and, when given,
// the run.
func (f *runSetFixture) pending(sessionID, runID string) string {
	f.t.Helper()
	// The id starts with the run it names, else the session.
	seq := runSetPendingSeq.Add(1)
	owner := runID
	if owner == "" {
		owner = sessionID
	}
	id := fmt.Sprintf("%s/mp%d", owner, seq)
	if err := f.s.MemoryPendingEnqueue(context.Background(), store.MemoryPendingRow{
		ID: id, TenantID: f.tenant, Scope: store.MemoryScopeUser, ScopeID: "alice",
		Payload: json.RawMessage(`{"m":"hi"}`), SourceSessionID: sessionID, SourceRunID: runID,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		f.t.Fatalf("MemoryPendingEnqueue: %v", err)
	}
	return id
}

// census lists what the fixture's tenant holds, table by table.
func (f *runSetFixture) census() map[string][]string {
	f.t.Helper()
	ctx := context.Background()
	out := map[string][]string{}
	add := func(table, row string) { out[table] = append(out[table], row) }

	sessions, _, err := f.s.ListSessions(ctx,
		store.SessionFilter{TenantID: f.tenant, IncludeConfigured: true, IncludeArchived: true}, 1000, 0)
	if err != nil {
		f.t.Fatalf("ListSessions: %v", err)
	}
	for _, sess := range sessions {
		add("sessions", sess.SessionID)
		runs, err := f.s.RunsForSession(ctx, sess.SessionID)
		if err != nil {
			f.t.Fatalf("RunsForSession: %v", err)
		}
		for _, r := range runs {
			add("runs", r.ID)
		}
	}
	events, _, err := f.s.ListEvents(ctx, store.EventFilter{TenantID: f.tenant}, 1000, 0)
	if err != nil {
		f.t.Fatalf("ListEvents: %v", err)
	}
	for _, ev := range events {
		add("events", fmt.Sprintf("%s/%s/%d", ev.RunID, ev.Type, ev.Seq))
	}
	embedded, err := f.s.SessionEmbedSearch(ctx, store.SessionFilter{TenantID: f.tenant}, []float32{1, 0}, 1000)
	if err != nil {
		f.t.Fatalf("SessionEmbedSearch: %v", err)
	}
	for _, e := range embedded {
		add("session_embeddings", e.SessionID)
	}
	// By every run the fixture EVER made: a row that outlived its run must
	// still be found here.
	for _, runID := range f.runs {
		ints, err := f.s.InterruptListByRun(ctx, runID, "")
		if err != nil {
			f.t.Fatalf("InterruptListByRun: %v", err)
		}
		for _, in := range ints {
			add("interrupts", in.RunID+"/"+in.InterruptID)
		}
		usage, err := f.s.TokenUsageForRun(ctx, runID)
		if err != nil {
			f.t.Fatalf("TokenUsageForRun: %v", err)
		}
		for range usage {
			add("token_usage", runID)
		}
	}
	evals, err := f.s.SnapshotReadEvaluations(ctx)
	if err != nil {
		f.t.Fatalf("SnapshotReadEvaluations: %v", err)
	}
	for _, ev := range evals {
		if f.evals[ev.EvalID] {
			add("evaluations", ev.EvalID)
		}
	}
	pending, err := f.s.SnapshotReadMemoryPending(ctx)
	if err != nil {
		f.t.Fatalf("SnapshotReadMemoryPending: %v", err)
	}
	for _, p := range pending {
		if p.TenantID == f.tenant {
			add("memory_pending", p.ID)
		}
	}
	for _, rows := range out {
		sort.Strings(rows)
	}
	return out
}

// without returns census c minus every row that is, or belongs to, one of the
// ids. The usage ledger is exempt: it is kept whatever is deleted.
func without(c map[string][]string, ids []string) map[string][]string {
	out := map[string][]string{}
	for table, list := range c {
	next:
		for _, row := range list {
			for _, id := range ids {
				if row == id || strings.HasPrefix(row, id+"/") {
					continue next
				}
			}
			out[table] = append(out[table], row)
		}
	}
	out["token_usage"] = c["token_usage"]
	return out
}

func assertCensus(t *testing.T, what string, got, want map[string][]string) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	for _, table := range []string{"sessions", "runs", "events", "session_embeddings", "interrupts", "evaluations", "memory_pending", "token_usage"} {
		if !reflect.DeepEqual(got[table], want[table]) {
			t.Errorf("%s: table %s holds\n  %v\nwant\n  %v", what, table, got[table], want[table])
		}
	}
}

// DeleteRunSet removes the named runs' rows from every table and nothing
// else: an unrelated tree, a session's other run, and the usage ledger stay.
func testDeleteRunSetRemovesExactlyTheSetsRows(t *testing.T, s store.Store) {
	ctx := context.Background()
	f := newRunSetFixture(t, s)

	// The tree: root → child → grandchild, each in its own session.
	sessA, sessA1, sessA2 := f.session(), f.session(), f.session()
	rA := f.run(sessA, "", true)
	rA1 := f.run(sessA1, rA.ID, true)
	rA2 := f.run(sessA2, rA1.ID, true)
	// A queue row naming the child's SESSION and no run: it goes with the session.
	orphanPending := f.pending(sessA1.ID, "")

	// A continued session: one run is in the tree, the other is not. The
	// session, its embedding and the other run's rows must stay.
	sessC := f.session()
	rC1 := f.run(sessC, rA.ID, true)
	rC2 := f.run(sessC, "", true)
	keptPending := f.pending(sessC.ID, "")

	// An unrelated tree in the same tenant.
	sessB, sessB1 := f.session(), f.session()
	rB := f.run(sessB, "", true)
	rB1 := f.run(sessB1, rB.ID, true)
	// A judgement the deleted root filed ABOUT the unrelated run belongs to
	// that run's record.
	evalByDeleted := f.eval(rB.ID, rA.ID)

	before := f.census()
	if n := len(before["runs"]); n != 7 {
		t.Fatalf("fixture has %d runs, want 7 (the census is not listing them)", n)
	}
	if n := len(before["events"]); n != 14 {
		t.Fatalf("fixture has %d events, want 14", n)
	}

	set := []string{rA.ID, rA1.ID, rA2.ID, rC1.ID}
	got, err := s.DeleteRunSet(ctx, set, nil)
	if err != nil {
		t.Fatalf("DeleteRunSet: %v", err)
	}
	wantRemoved := []string{sessA.ID, sessA1.ID, sessA2.ID}
	sort.Strings(wantRemoved)
	want := store.RunSetDeletion{
		Runs: 4, Events: 8, Sessions: 3, SessionEmbeddings: 3,
		Interrupts: 4, Evaluations: 4, MemoryPending: 5, ReviewVerdicts: 4, RemovedSessionIDs: wantRemoved,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DeleteRunSet = %+v\nwant %+v", got, want)
	}

	after := f.census()
	expect := without(before, append(append([]string{}, set...), wantRemoved...))
	assertCensus(t, "after the delete", after, expect)
	if len(after["token_usage"]) != 7 {
		t.Errorf("usage rows after = %d, want all 7 kept", len(after["token_usage"]))
	}
	// Spelled out, the cases the census comparison covers.
	if hasRow(after["memory_pending"], orphanPending) {
		t.Errorf("the queue row naming only a removed session is still there")
	}
	if !hasRow(after["memory_pending"], keptPending) {
		t.Errorf("the queue row naming only the surviving session was deleted")
	}
	if !hasRow(after["evaluations"], evalByDeleted) {
		t.Errorf("the evaluation of an unrelated run was deleted because a deleted run emitted it")
	}
	if len(after["runs"]) != 3 || len(after["events"]) != 6 || len(after["evaluations"]) != 4 || len(after["memory_pending"]) != 4 {
		t.Errorf("left %d runs, %d events, %d evaluations, %d queue rows; want 3, 6, 4, 4",
			len(after["runs"]), len(after["events"]), len(after["evaluations"]), len(after["memory_pending"]))
	}

	if left, err := s.RunVerdictsOf(ctx, f.runs); err != nil || len(left) != 3 {
		t.Errorf("verdicts left = %v, %v, want those of the 3 kept runs", left, err)
	}

	// The surviving session still reads back, with only its other run's events.
	if _, err := s.GetSession(ctx, sessC.ID); err != nil {
		t.Errorf("the continued session was removed though a run of it is left: %v", err)
	}
	evs, err := s.GetTranscript(ctx, sessC.ID)
	if err != nil {
		t.Fatalf("GetTranscript: %v", err)
	}
	for _, ev := range evs {
		if ev.RunID != rC2.ID {
			t.Errorf("surviving session still holds an event of run %s", ev.RunID)
		}
	}
	if len(evs) != 2 {
		t.Errorf("surviving session has %d events, want the other run's 2", len(evs))
	}
	for _, id := range set {
		if _, err := s.GetRun(ctx, id); err == nil {
			t.Errorf("run %s still present", id)
		}
	}
	_ = rB1

	// A second call finds nothing and changes nothing.
	again, err := s.DeleteRunSet(ctx, set, nil)
	if err != nil {
		t.Fatalf("second DeleteRunSet: %v", err)
	}
	if !reflect.DeepEqual(again, store.RunSetDeletion{}) {
		t.Errorf("second DeleteRunSet = %+v, want all zero", again)
	}
	assertCensus(t, "after the second delete", f.census(), expect)
}

func hasRow(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// A set holding a run that is running, paused or pausing is refused whole,
// and so is a set that is no longer a whole tree. A never-started draft is
// not live.
func testDeleteRunSetRefusesALiveSet(t *testing.T, s store.Store) {
	ctx := context.Background()
	f := newRunSetFixture(t, s)
	sessA, sessA1 := f.session(), f.session()
	root := f.run(sessA, "", true)
	child := f.run(sessA1, root.ID, false) // still running
	before := f.census()

	refused := func(what string, ids []string, wantID string, wantOutside bool) {
		t.Helper()
		_, err := s.DeleteRunSet(ctx, ids, nil)
		var live *store.ErrRunLive
		if !errors.As(err, &live) {
			t.Fatalf("%s: DeleteRunSet err = %v, want *store.ErrRunLive", what, err)
		}
		if live.RunID != wantID || live.Outside != wantOutside {
			t.Errorf("%s: refusal names %q outside=%v, want %q outside=%v", what, live.RunID, live.Outside, wantID, wantOutside)
		}
		assertCensus(t, what, f.census(), before)
	}
	refused("a running child", []string{root.ID, child.ID}, child.ID, false)
	// The root alone is finished, but its child is not in the set.
	refused("a child outside the set", []string{root.ID}, child.ID, true)

	if err := s.FinishRun(ctx, child.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{store.PauseStatePausing, store.PauseStatePaused} {
		if err := s.SetRunPauseState(ctx, child.ID, state); err != nil {
			t.Fatalf("SetRunPauseState(%s): %v", state, err)
		}
		refused("a "+state+" child", []string{root.ID, child.ID}, child.ID, false)
	}
	if err := s.SetRunPauseState(ctx, child.ID, store.PauseStateRunning); err != nil {
		t.Fatal(err)
	}

	// A draft never ran: it is deleted with the tree.
	sessD := f.session()
	draft, err := s.CreateConfiguredRun(ctx, sessD.ID,
		store.RunIdentity{AgentID: "a_draft_" + f.nonce, ParentRunID: root.ID, UserID: "alice", TenantID: f.tenant},
		json.RawMessage(`{"agent":"lead"}`))
	if err != nil {
		t.Fatalf("CreateConfiguredRun: %v", err)
	}
	got, err := s.DeleteRunSet(ctx, []string{root.ID, child.ID, draft.ID}, nil)
	if err != nil {
		t.Fatalf("DeleteRunSet with a draft: %v", err)
	}
	if got.Runs != 3 || got.Sessions != 3 {
		t.Errorf("deleted %d runs and %d sessions, want 3 and 3", got.Runs, got.Sessions)
	}
	left := f.census()
	if len(left["runs"])+len(left["sessions"])+len(left["events"]) != 0 {
		t.Errorf("rows left after deleting the whole fixture: %v", left)
	}
}

// sessionIDs names sessions to remove when they hold no run: an empty one
// goes, one whose runs are not in the set stays.
func testDeleteRunSetRemovesANamedSessionOnlyWhenEmpty(t *testing.T, s store.Store) {
	ctx := context.Background()
	f := newRunSetFixture(t, s)
	empty, busy := f.session(), f.session()
	kept := f.run(busy, "", true)
	queued := f.pending(empty.ID, "")

	got, err := s.DeleteRunSet(ctx, nil, []string{empty.ID, busy.ID, "s_no_such_session"})
	if err != nil {
		t.Fatalf("DeleteRunSet: %v", err)
	}
	want := store.RunSetDeletion{Sessions: 1, SessionEmbeddings: 1, MemoryPending: 1, RemovedSessionIDs: []string{empty.ID}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DeleteRunSet = %+v\nwant %+v", got, want)
	}
	c := f.census()
	if !reflect.DeepEqual(c["sessions"], []string{busy.ID}) || !reflect.DeepEqual(c["runs"], []string{kept.ID}) {
		t.Errorf("left sessions %v runs %v, want only the session that holds a run", c["sessions"], c["runs"])
	}
	if hasRow(c["memory_pending"], queued) {
		t.Errorf("the queue row naming the removed session is still there")
	}
}

// DeleteSessionCascade (an erasure) leaves nothing about the
// session's runs behind, in the same tables DeleteRunSet clears: the questions
// and answers, the evaluations and the queued memory hold the chat's text too.
// Another session, a judgement a deleted run filed about it, and the usage
// ledger stay.
func testDeleteSessionCascadeRemovesWhatDeleteRunSetDoes(t *testing.T, s store.Store) {
	ctx := context.Background()
	f := newRunSetFixture(t, s)

	gone := f.session()
	r1 := f.run(gone, "", true)
	r2 := f.run(gone, "", true)
	f.pending(gone.ID, "") // names the session and no run

	kept := f.session()
	rKept := f.run(kept, "", true)
	evalByDeleted := f.eval(rKept.ID, r1.ID)

	before := f.census()
	for table, n := range map[string]int{"sessions": 2, "runs": 3, "events": 6, "session_embeddings": 2,
		"interrupts": 3, "evaluations": 4, "memory_pending": 4, "token_usage": 3} {
		if len(before[table]) != n {
			t.Fatalf("fixture: %s holds %d rows, want %d", table, len(before[table]), n)
		}
	}
	expect := without(before, []string{gone.ID, r1.ID, r2.ID})
	if !hasRow(expect["evaluations"], evalByDeleted) {
		t.Fatal("the expectation drops the evaluation of the kept run")
	}

	// Twice: an unknown session deletes nothing and is not an error.
	for pass := 1; pass <= 2; pass++ {
		if err := s.DeleteSessionCascade(ctx, gone.ID); err != nil {
			t.Fatalf("DeleteSessionCascade pass %d: %v", pass, err)
		}
		assertCensus(t, fmt.Sprintf("after pass %d", pass), f.census(), expect)
	}
}

// Chat retention, then a tenant-scoped erasure of the chat's user. An erasure
// finds interrupts, evaluations and most queued memory only through the runs and
// the session, so retention must take those rows along: whatever it leaves, the
// erasure has to be able to delete. Only the person's own unconsolidated facts
// may stay in between.
func testDeleteAgedSessionLeavesNothingAnErasureCannotReach(t *testing.T, s store.Store) {
	ctx := context.Background()
	f := newRunSetFixture(t, s)
	aged := f.session() // alice's
	run := f.run(aged, "", true)
	other := f.session()
	f.run(other, "", true)

	// f.run queued one undrained row into alice's own memory; one more names only
	// the session. The rest is queued from her chat into a memory that is not hers.
	own := append([]string{f.pending(aged.ID, "")}, onlyOf(f.census()["memory_pending"], run.ID)...)
	queue := func(id string, scope store.MemoryScope, scopeID, runID string) string {
		if err := s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{ID: id, TenantID: f.tenant, Scope: scope, ScopeID: scopeID,
			Payload: json.RawMessage(`{"m":"said by alice"}`), SourceSessionID: aged.ID, SourceRunID: runID, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatalf("MemoryPendingEnqueue: %v", err)
		}
		return id
	}
	queue(aged.ID+"/agent", store.MemoryScopeAgent, "lead", run.ID)
	queue(aged.ID+"/tenant", store.MemoryScopeTenant, f.tenant, run.ID)
	queue(aged.ID+"/bob", store.MemoryScopeUser, "bob", run.ID)
	queue(aged.ID+"/agent-no-run", store.MemoryScopeAgent, "lead", "")
	drained := queue(aged.ID+"/drained", store.MemoryScopeUser, "alice", run.ID)
	if err := s.MemoryPendingAck(ctx, f.tenant, store.MemoryScopeUser, "alice", []string{drained}); err != nil {
		t.Fatalf("MemoryPendingAck: %v", err)
	}

	before := f.census() // lists the undrained queue rows only
	if n := len(before["memory_pending"]); n != 7 || len(own) != 2 {
		t.Fatalf("fixture queues %d undrained rows, %d of them alice's own; want 7, 2", n, len(own))
	}
	// The export's list is what the delete takes: all but alice's own two.
	listed, err := s.MemoryPendingOfAgedSession(ctx, aged.ID)
	if err != nil {
		t.Fatalf("MemoryPendingOfAgedSession: %v", err)
	}
	var listedIDs []string
	for _, r := range listed {
		listedIDs = append(listedIDs, r.ID)
	}
	sort.Strings(listedIDs)
	want := []string{drained}
	for _, id := range before["memory_pending"] {
		if (strings.HasPrefix(id, aged.ID+"/") || strings.HasPrefix(id, run.ID+"/")) && !hasRow(own, id) {
			want = append(want, id)
		}
	}
	sort.Strings(want)
	if len(want) != 5 || !reflect.DeepEqual(listedIDs, want) {
		t.Errorf("MemoryPendingOfAgedSession = %v, want the five rows %v", listedIDs, want)
	}
	if deleted, err := s.DeleteAgedSession(ctx, aged.ID, time.Now().Add(time.Hour)); err != nil || !deleted {
		t.Fatalf("DeleteAgedSession = %v, %v; want it deleted", deleted, err)
	}
	expect := without(before, []string{aged.ID, run.ID})
	expect["memory_pending"] = append(expect["memory_pending"], own...)
	sort.Strings(expect["memory_pending"])
	assertCensus(t, "after retention", f.census(), expect)
	if left, err := s.MemoryPendingPruneDrained(ctx, time.Now().Add(time.Hour), 100); err != nil || left != 0 {
		t.Errorf("%d drained queue rows outlived the chat, %v; want 0", left, err)
	}

	// What an erasure of alice does to these tables, in its order.
	if _, err := s.SubjectTraceErase(ctx, f.tenant, "alice"); err != nil {
		t.Fatalf("SubjectTraceErase: %v", err)
	}
	if _, err := s.InterruptDeleteAllByUser(ctx, "alice", f.tenant); err != nil {
		t.Fatalf("InterruptDeleteAllByUser: %v", err)
	}
	if _, err := s.MemoryDeleteScope(ctx, f.tenant, store.MemoryScopeUser, "alice"); err != nil {
		t.Fatalf("MemoryDeleteScope: %v", err)
	}
	if err := s.DeleteSessionCascade(ctx, other.ID); err != nil {
		t.Fatalf("DeleteSessionCascade: %v", err)
	}
	after := f.census()
	for _, table := range []string{"interrupts", "evaluations", "memory_pending"} {
		if len(after[table]) != 0 {
			t.Errorf("after the erasure %s still holds %v", table, after[table])
		}
	}
}

// Retention lists a batch of chats and deletes them one by one. A chat pinned or
// continued in between is kept, with everything stored about it.
func testDeleteAgedSessionKeepsAChatNoLongerPrunable(t *testing.T, s store.Store) {
	ctx := context.Background()
	f := newRunSetFixture(t, s)
	cutoff := time.Now().Add(time.Hour)

	pinned, continued, young, aged := f.session(), f.session(), f.session(), f.session()
	for _, sess := range []store.Session{pinned, continued, young, aged} {
		f.run(sess, "", true)
	}
	yes := true
	if err := s.SetSessionMeta(ctx, pinned.ID, store.SessionMetaPatch{Pinned: &yes}); err != nil {
		t.Fatalf("SetSessionMeta: %v", err)
	}
	f.run(continued, "", false) // a new turn, still running

	before := f.census()
	for name, c := range map[string]struct {
		id     string
		cutoff time.Time
	}{
		"pinned":             {pinned.ID, cutoff},
		"continued":          {continued.ID, cutoff},
		"finished since":     {young.ID, time.Now().Add(-time.Hour)},
		"an unknown session": {"no-such-session", cutoff},
	} {
		if deleted, err := s.DeleteAgedSession(ctx, c.id, c.cutoff); err != nil || deleted {
			t.Errorf("%s: DeleteAgedSession = %v, %v; want it kept", name, deleted, err)
		}
	}
	assertCensus(t, "after the refused deletes", f.census(), before)
	if deleted, err := s.DeleteAgedSession(ctx, aged.ID, cutoff); err != nil || !deleted {
		t.Errorf("the chat still prunable: DeleteAgedSession = %v, %v; want it deleted", deleted, err)
	}
}

// onlyOf returns the census rows that belong to id.
func onlyOf(rows []string, id string) []string {
	var out []string
	for _, r := range rows {
		if strings.HasPrefix(r, id+"/") {
			out = append(out, r)
		}
	}
	return out
}

// Every interrupt of a run comes back once, past the 200 rows the list returns,
// with many of one creation time and pages that end inside them.
func testInterruptPageByRunReadsEveryRowOnce(t *testing.T, s store.Store) {
	ctx := context.Background()
	f := newRunSetFixture(t, s)
	sess := f.session()
	run, other := f.run(sess, "", true), f.run(sess, "", true)
	at := time.Now().Truncate(time.Microsecond)
	const n = 205
	for i := 0; i < n; i++ {
		if _, err := s.InterruptCreate(ctx, store.InterruptRow{InterruptID: fmt.Sprintf("page_%s_%03d", f.nonce, i), RunID: run.ID,
			Question: "Q?", Priority: store.InterruptPriorityNormal, CreatedAt: at.Add(time.Duration(i/50) * time.Second)}); err != nil {
			t.Fatalf("InterruptCreate: %v", err)
		}
	}
	seen := map[string]bool{}
	var last store.InterruptRow
	for pages := 1; ; pages++ {
		page, err := s.InterruptPageByRun(ctx, run.ID, last, 20)
		if err != nil {
			t.Fatalf("InterruptPageByRun: %v", err)
		}
		for _, r := range page {
			if r.RunID != run.ID || seen[r.InterruptID] {
				t.Fatalf("page %d: row %s of run %s is another run's or a repeat (other run %s)", pages, r.InterruptID, r.RunID, other.ID)
			}
			if r.CreatedAt.Before(last.CreatedAt) {
				t.Fatalf("page %d goes back in time", pages)
			}
			seen[r.InterruptID], last = true, r
		}
		if len(page) < 20 {
			break
		}
	}
	if len(seen) != n+1 { // and the one the fixture made
		t.Errorf("read %d interrupts, want %d", len(seen), n+1)
	}
}
