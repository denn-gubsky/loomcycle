package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// putVolume stores a volume row with the given definition.
func putVolume(t *testing.T, st store.Store, tenant, name, definition string) {
	t.Helper()
	if _, err := st.VolumeDefCreate(context.Background(), store.VolumeDefRow{
		TenantID: tenant, Name: name, Definition: json.RawMessage(definition),
	}, store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
}

// refusalBody decodes a refusal's JSON body; ok is false for any other body.
func refusalBody(body string) (code, msg string, ok bool) {
	var b struct{ Code, Error string }
	err := json.Unmarshal([]byte(body), &b)
	return b.Code, b.Error, err == nil
}

// corruptVolumeErr is the error of resolving a volume whose stored definition
// cannot be decoded.
func corruptVolumeErr(t *testing.T) error {
	t.Helper()
	srv, _, _, _ := volumeFaultServer(t)
	putVolume(t, srv.store, "", "stored", `{}`)
	_, _, err := lookup.VolumeDef(context.Background(), srv.cfg(), srv.store, "acme", "stored")
	if err == nil {
		t.Fatal("fixture: an undecodable volume resolved")
	}
	return err
}

// ---- what a start answers ----

// A volume that cannot be read answers the JSON shape of the other transient
// refusals, so a client reads the code and not the text.
func TestRunStart_UnreadableVolumeAnswersATypedBody(t *testing.T) {
	_, _, failing, ts := volumeFaultServer(t)
	failing.Store(true)

	status, body := postWorker(t, ts, "a_typed")
	code, msg, ok := refusalBody(body)
	if status != http.StatusServiceUnavailable || !ok || code != "volume_unavailable" || !strings.Contains(msg, `"stored"`) {
		t.Fatalf("status = %d body = %q, want 503 with code volume_unavailable naming the volume", status, body)
	}
}

// A stored volume whose row is corrupt is the server's fault and no retry
// clears it: a 500 with its own code, not a 400 that blames the request.
func TestRunStart_CorruptVolumeAnswersInternalWithItsCode(t *testing.T) {
	srv, prov, _, ts := volumeFaultServer(t)
	putVolume(t, srv.store, "", "stored", `{}`)

	status, body := postWorker(t, ts, "a_corrupt")
	code, msg, ok := refusalBody(body)
	if status != http.StatusInternalServerError || !ok || code != "volume_corrupt" || !strings.Contains(msg, `"stored"`) {
		t.Fatalf("status = %d body = %q, want 500 with code volume_corrupt naming the volume", status, body)
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.reqs) != 0 {
		t.Errorf("the model was called %d times for a refused run", len(prov.reqs))
	}
}

// A configured run's start answers a volume fault as a plain start does.
func TestConfiguredRunStart_VolumeFaultsKeepTheirCodes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{store.ErrVolumeUnavailable, http.StatusServiceUnavailable, "volume_unavailable"},
		{corruptVolumeErr(t), http.StatusInternalServerError, "volume_corrupt"},
	} {
		w := httptest.NewRecorder()
		writeRunOnceError(w, tc.err)
		code, _, _ := refusalBody(w.Body.String())
		if w.Code != tc.status || code != tc.code {
			t.Errorf("%v → %d %q, want %d %s", tc.err, w.Code, w.Body, tc.status, tc.code)
		}
	}
}

// A surface's event whose run is refused for a volume says so.
func TestSurfaceStartRefusalReason_NamesTheVolumeFaults(t *testing.T) {
	if got := surfaceStartRefusalReason(store.ErrVolumeUnavailable); got != "volume_unavailable" {
		t.Errorf("unreadable volume → %q, want volume_unavailable", got)
	}
	if got := surfaceStartRefusalReason(corruptVolumeErr(t)); got != "volume_corrupt" {
		t.Errorf("corrupt volume → %q, want volume_corrupt", got)
	}
}

// tenantVolumeFault fails the volume reads of one tenant.
type tenantVolumeFault struct {
	store.Store
	tenant  string
	failing *atomic.Bool
}

func (s tenantVolumeFault) VolumeDefGetByName(ctx context.Context, tenantID, name string) (store.VolumeDefRow, error) {
	if tenantID == s.tenant && s.failing.Load() {
		return store.VolumeDefRow{}, errors.New("connection reset")
	}
	return s.Store.VolumeDefGetByName(ctx, tenantID, name)
}

// While a tenant's own volume cannot be read, its run does not get the shared
// volume of the same name; once it can be, the run is bound to the tenant's.
func TestRunStart_UnreadableTenantVolumeIsNotReplacedByTheShared(t *testing.T) {
	e := aclResumeFixture(t, false, map[string][][]providers.Event{"worker": {probeTurn("tu_v"), endTurn()}})
	def := e.srv.cfg().Agents["worker"]
	def.Volumes = []string{"stored"}
	e.srv.cfg().Agents["worker"] = def
	putVolume(t, e.st, "", "stored", `{"path":"/pool/_shared/stored","mode":"rw"}`)
	putVolume(t, e.st, "acme", "stored", `{"path":"/pool/acme/stored","mode":"rw"}`)
	failing := &atomic.Bool{}
	failing.Store(true)
	e.srv.store = tenantVolumeFault{Store: e.st, tenant: "acme", failing: failing}

	body := `{"agent":"worker","agent_id":"a_shared_%","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`
	status, out := bearerCall(t, e.ts, workerBearer, "POST", "/v1/runs", strings.Replace(body, "%", "1", 1))
	if status != http.StatusServiceUnavailable || len(e.probe.calls()) != 0 {
		t.Fatalf("status %d, %d tool calls, want a 503 and none: %s", status, len(e.probe.calls()), out)
	}

	failing.Store(false)
	if status, out = bearerCall(t, e.ts, workerBearer, "POST", "/v1/runs", strings.Replace(body, "%", "2", 1)); status != http.StatusOK {
		t.Fatalf("status %d: %s", status, out)
	}
	got := e.waitProbes(t, 1)[0].Volumes.Bindings
	if len(got) != 1 || got[0].Root != "/pool/acme/stored" {
		t.Errorf("bound to %+v, want the tenant's own volume", got)
	}
}

// ---- a queued run ----

// blockingVolumeStore holds a volume read, once armed, until its ctx ends, as a
// database read a cancel interrupts does.
type blockingVolumeStore struct {
	store.Store
	armed   *atomic.Bool
	reading chan struct{}
}

func (s blockingVolumeStore) VolumeDefGetByName(ctx context.Context, tenantID, name string) (store.VolumeDefRow, error) {
	if !s.armed.Load() {
		return s.Store.VolumeDefGetByName(ctx, tenantID, name)
	}
	s.reading <- struct{}{}
	<-ctx.Done()
	return store.VolumeDefRow{}, ctx.Err()
}

// A run cancelled while its volume is being read is a cancelled run, not one
// that failed on its volume.
func TestRunOnce_CancelledDuringTheVolumeReadEndsCancelled(t *testing.T) {
	s, gate := newGatedBatchServer(t, 1)
	s.sem = concurrency.New(1, 8, 0)
	def := s.cfg().Agents["r"]
	def.Volumes = []string{"stored"}
	s.cfg().Agents["r"] = def
	st := blockingVolumeStore{Store: s.store, armed: &atomic.Bool{}, reading: make(chan struct{}, 1)}
	s.store = st
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	holder := startRunOnce(s, ctx, runner.RunInput{Agent: "r", Segments: oneUserSeg("holds")})
	holder.ids(t)
	queued := startRunOnce(s, ctx, runner.RunInput{Agent: "r", Segments: oneUserSeg("waits")})
	agentID, runID := queued.ids(t)

	st.armed.Store(true)
	gate <- struct{}{}
	_ = holder.wait(t)
	select {
	case <-st.reading:
	case <-time.After(5 * time.Second):
		t.Fatal("the queued run never read its volume")
	}
	if _, ok := s.cancelReg.Cancel(agentID, "test"); !ok {
		t.Fatal("cancel registry has no entry for the run")
	}
	err := queued.wait(t)
	if !errors.Is(err, context.Canceled) || errors.Is(err, store.ErrVolumeUnavailable) {
		t.Errorf("err = %v, want the cancellation and not a volume fault", err)
	}
	waitRunStatus(t, s.store, runID, store.RunCancelled)
}

// A queued run a restart cannot start because its volume cannot be read stays
// queued, as one whose caller's rules cannot be read does, and the next restart
// starts it.
func TestRestartQueuedRuns_UnreadableVolumeLeavesTheRunQueued(t *testing.T) {
	srv, prov, failing, _ := volumeFaultServer(t)
	ctx := context.Background()
	sess, err := srv.store.CreateSession(ctx, "", "worker", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := srv.store.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_q_vol", UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	srv.recordQueuedInput(ctx, run.ID, "", "", runner.RunInput{Agent: "worker", UserID: "alice", Segments: oneUserSeg("queued")})
	restart := func() {
		t.Helper()
		if _, _, err := srv.RestartQueuedRuns(ctx, time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}

	failing.Store(true)
	restart()
	waitFor(t, "the refused run to let go of its registration", func() bool {
		_, live := srv.cancelReg.Get(run.AgentID)
		return !live
	})
	got, err := srv.store.GetRun(ctx, run.ID)
	if err != nil || got.Status != store.RunQueued {
		t.Fatalf("run is %q (%q, %v); want it still queued", got.Status, got.ErrorMsg, err)
	}
	if st := srv.sem.Stats(); st.Active != 0 || st.Queued != 0 {
		t.Errorf("the held run keeps %d slots and %d places in the queue", st.Active, st.Queued)
	}
	prov.mu.Lock()
	calls := len(prov.reqs)
	prov.mu.Unlock()
	if calls != 0 {
		t.Errorf("the held run made %d model calls", calls)
	}

	failing.Store(false)
	restart()
	waitRunStatus(t, srv.store, run.ID, store.RunCompleted)
}

// A corrupt volume row is not worth another restart: the run fails and says why.
func TestRestartQueuedRuns_CorruptVolumeFailsTheRun(t *testing.T) {
	srv, _, _, _ := volumeFaultServer(t)
	putVolume(t, srv.store, "", "stored", `{}`)
	ctx := context.Background()
	sess, err := srv.store.CreateSession(ctx, "", "worker", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := srv.store.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_q_corrupt", UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	srv.recordQueuedInput(ctx, run.ID, "", "", runner.RunInput{Agent: "worker", UserID: "alice", Segments: oneUserSeg("queued")})
	if _, _, err := srv.RestartQueuedRuns(ctx, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if got := waitRunStatus(t, srv.store, run.ID, store.RunFailed); !strings.Contains(got.ErrorMsg, "volume_corrupt") {
		t.Errorf("failed with %q, want volume_corrupt", got.ErrorMsg)
	}
}

// ---- a fan-out parent whose child is refused on resume ----

// resumeFaultStore fails, while failing is set, the reads a resume makes of a
// stored volume and of the user carol.
type resumeFaultStore struct {
	store.Store
	volumes, carol *atomic.Bool
}

func (s resumeFaultStore) VolumeDefGetByName(ctx context.Context, tenantID, name string) (store.VolumeDefRow, error) {
	if s.volumes.Load() {
		return store.VolumeDefRow{}, errors.New("connection reset")
	}
	return s.Store.VolumeDefGetByName(ctx, tenantID, name)
}

func (s resumeFaultStore) UserGet(ctx context.Context, tenantID, subject string) (store.UserRow, error) {
	if subject == "carol" && s.carol.Load() {
		return store.UserRow{}, errors.New("connection reset")
	}
	return s.Store.UserGet(ctx, tenantID, subject)
}

// switchedACLStore fails the read of a caller's rules while failing is set.
type switchedACLStore struct {
	aclres.Store
	failing *atomic.Bool
}

func (s switchedACLStore) AclVersion(ctx context.Context, tenantID string) (int64, error) {
	if s.failing.Load() {
		return 0, errors.New("connection reset")
	}
	return s.Store.AclVersion(ctx, tenantID)
}

type fanoutFaultEnv struct {
	srv                 *Server
	volumes, carol, acl *atomic.Bool
}

// fanoutFaultFixture serves "breeder" (holds no volume), "mid" (a breeder that
// binds the stored volume) and "worker" (binds it too).
func fanoutFaultFixture(t *testing.T) *fanoutFaultEnv {
	t.Helper()
	srv, _, _, _ := volumeFaultServer(t)
	srv.cfg().Agents["breeder"] = config.AgentDef{Model: "stub-model", Tools: []string{"Agent"}, SystemPrompt: "role:breeder."}
	srv.cfg().Agents["mid"] = config.AgentDef{Model: "stub-model", Tools: []string{"Agent"}, Volumes: []string{"stored"}, SystemPrompt: "role:mid."}
	e := &fanoutFaultEnv{srv: srv, volumes: &atomic.Bool{}, carol: &atomic.Bool{}, acl: &atomic.Bool{}}
	st := srv.store
	srv.store = resumeFaultStore{Store: st, volumes: e.volumes, carol: e.carol}
	srv.SetACLResolver(aclres.New(switchedACLStore{Store: st, failing: e.acl}, authz.ModeCompat, 0))
	return e
}

// pausedRun is a paused run of agent under parent ("" for a top-level run). A
// child's record says its parent was not confined, so its resume reads its own
// definition's volumes.
func (e *fanoutFaultEnv) pausedRun(t *testing.T, agent, user, parent string, rec runConfigRecord) store.Run {
	t.Helper()
	ctx := context.Background()
	sess, err := e.srv.store.CreateSession(ctx, "", agent, user)
	if err != nil {
		t.Fatal(err)
	}
	if parent != "" {
		rec.Spawn = spawnRecordOf(tools.VolumePolicyValue{}, 0)
	}
	run, err := e.srv.store.CreateRun(ctx, sess.ID, store.RunIdentity{
		AgentID: "a_" + agent, UserID: user, Model: "stub-model", ParentRunID: parent, RunConfig: rec.marshal(),
	})
	if err != nil {
		t.Fatal(err)
	}
	appendResumeEvent(t, e.srv, run.ID, "user_input", oneUserSeg("go"))
	if err := e.srv.store.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	return run
}

// blockOn makes parent a run parked in a parallel_spawn of child.
func (e *fanoutFaultEnv) blockOn(t *testing.T, parent, child store.Run, agent string) {
	t.Helper()
	appendResumeEvent(t, e.srv, parent.ID, "tool_call", providers.Event{
		Type:    providers.EventToolCall,
		ToolUse: &providers.ToolUse{ID: "tu_fan", Name: "Agent", Input: json.RawMessage(`{"op":"parallel_spawn","spawns":[{"name":"` + agent + `","prompt":"go"}]}`)},
	})
	appendResumeEvent(t, e.srv, parent.ID, string(providers.EventSpawnChildStarted), providers.Event{
		Type:       providers.EventSpawnChildStarted,
		SpawnChild: &providers.SpawnChildEventInfo{ToolUseID: "tu_fan", Index: 0, RunID: child.ID, Agent: agent},
	})
}

// waitEnded waits for the run's end: a retry and the parent's poll take a
// second or two, which a loaded machine stretches.
func (e *fanoutFaultEnv) waitEnded(t *testing.T, run store.Run) store.Run {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		got, err := e.srv.store.GetRun(context.Background(), run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if isTerminalRunStatus(got.Status) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s is still %s/%s; it waits for a child nothing resumes", run.AgentID, got.Status, got.PauseState)
		}
	}
}

// fanoutResult is the one child's row in the result the parent was given.
func (e *fanoutFaultEnv) fanoutResult(t *testing.T, parent store.Run) builtin.ParallelSpawnResult {
	t.Helper()
	for _, raw := range eventsOf(t, e.srv.store, parent, "tool_result") {
		var ev providers.Event
		var env struct {
			Results []builtin.ParallelSpawnResult `json:"results"`
		}
		if json.Unmarshal([]byte(raw), &ev) == nil && json.Unmarshal([]byte(ev.Text), &env) == nil && len(env.Results) == 1 {
			return env.Results[0]
		}
	}
	t.Fatal("the parent was given no fan-out result")
	return builtin.ParallelSpawnResult{}
}

// A child refused on resume by a passing store fault is tried again in the same
// process, and its fan-out parent, resumed and waiting for it, gets its result.
// On one replica no later pass runs, so before, the parent waited for ever.
func TestResume_RefusedChildIsRetriedForItsFanoutParent(t *testing.T) {
	for _, tc := range []struct {
		name string
		user string
		rec  runConfigRecord
		flag func(*fanoutFaultEnv) *atomic.Bool
	}{
		{"volume", "alice", runConfigRecord{}, func(e *fanoutFaultEnv) *atomic.Bool { return e.volumes }},
		{"owner", "carol", runConfigRecord{}, func(e *fanoutFaultEnv) *atomic.Bool { return e.carol }},
		{"caller rules", "alice", runConfigRecord{ACLOrigin: &aclOriginRecord{Subject: "alice", Class: "member"}}, func(e *fanoutFaultEnv) *atomic.Bool { return e.acl }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onFakeClock(t, func(t *testing.T) {
				e := fanoutFaultFixture(t)
				parent := e.pausedRun(t, "breeder", "alice", "", runConfigRecord{})
				child := e.pausedRun(t, "worker", tc.user, parent.ID, tc.rec)
				e.blockOn(t, parent, child, "worker")

				tc.flag(e).Store(true)
				report := e.srv.resumePausedRunsReport(context.Background())
				if report.Resumed != 1 || len(report.Warnings) != 1 {
					t.Fatalf("report = %+v, want the parent resumed and the child refused", report)
				}
				if _, live := e.srv.cancelReg.Get(child.AgentID); live || !stillPaused(t, e.srv, child) {
					t.Fatalf("the refused child is live=%v; want it paused with nothing registered", live)
				}

				tc.flag(e).Store(false)
				if got := e.waitEnded(t, parent); got.Status != store.RunCompleted {
					t.Fatalf("the parent ended %s: %s", got.Status, got.ErrorMsg)
				}
				if res := e.fanoutResult(t, parent); !res.Ok || res.RunID != child.ID {
					t.Errorf("the parent's result is %+v, want the child's", res)
				}
			})
		})
	}
}

// A refused child that itself waits for a refused child: both are tried again.
func TestResume_RefusedChildrenAreRetriedDownTheTree(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		e := fanoutFaultFixture(t)
		top := e.pausedRun(t, "breeder", "alice", "", runConfigRecord{})
		mid := e.pausedRun(t, "mid", "alice", top.ID, runConfigRecord{})
		leaf := e.pausedRun(t, "worker", "alice", mid.ID, runConfigRecord{})
		e.blockOn(t, top, mid, "mid")
		e.blockOn(t, mid, leaf, "worker")

		e.volumes.Store(true)
		if report := e.srv.resumePausedRunsReport(context.Background()); report.Resumed != 1 || len(report.Warnings) != 2 {
			t.Fatalf("report = %+v, want only the top run resumed", report)
		}
		e.volumes.Store(false)
		for _, run := range []store.Run{top, mid, leaf} {
			if got := e.waitEnded(t, run); got.Status != store.RunCompleted {
				t.Errorf("%s ended %s: %s", run.AgentID, got.Status, got.ErrorMsg)
			}
		}
	})
}

// A child that stays refused does not hold its parent for ever: past the
// backstop the parent goes on, told that the child has no result.
func TestResume_FanoutParentGivesUpOnAChildThatStaysRefused(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		e := fanoutFaultFixture(t)
		life, stop := context.WithCancel(context.Background())
		defer stop() // the child's retry goes on after its parent gave up
		e.srv.SetLifetime(life)
		e.srv.childAwaitBackstop = time.Second
		parent := e.pausedRun(t, "breeder", "alice", "", runConfigRecord{})
		child := e.pausedRun(t, "worker", "alice", parent.ID, runConfigRecord{})
		e.blockOn(t, parent, child, "worker")

		e.volumes.Store(true)
		e.srv.resumePausedRunsReport(context.Background())
		if got := e.waitEnded(t, parent); got.Status != store.RunCompleted {
			t.Fatalf("the parent ended %s: %s", got.Status, got.ErrorMsg)
		}
		if res := e.fanoutResult(t, parent); res.Ok {
			t.Errorf("the parent's result is %+v, want the child reported as not finished", res)
		}
	})
}

// Only a run somebody waits for is tried again by the pass: a refused top-level
// run stays paused for the next one.
func TestResume_RefusedTopLevelRunIsLeftForTheNextPass(t *testing.T) {
	e := fanoutFaultFixture(t)
	run := e.pausedRun(t, "worker", "alice", "", runConfigRecord{})
	e.volumes.Store(true)
	if report := e.srv.resumePausedRunsReport(context.Background()); len(report.Warnings) != 1 {
		t.Fatalf("report = %+v, want the run refused", report)
	}
	if _, pending := e.srv.resumeRetries.Load(run.ID); pending {
		t.Error("a retry is pending for a run nobody waits for")
	}
}
