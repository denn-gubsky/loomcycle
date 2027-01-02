package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/pause"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// RFC JR part B — walk groups: a shared limit on how many walks run at once,
// and the queue of the rest.

// groupTeam is soloTeam counting its walks in group "g"; extra is more
// top-level fields, each followed by a comma.
func groupTeam(extra string) string {
	return `{"walk_limit":{"group":"g"},` + extra + strings.TrimPrefix(soloTeam, "{")
}

// stepProvider holds each member's model call until its walk's input is
// released, and keeps the order the calls came in.
type stepProvider struct {
	mu      sync.Mutex
	started []string
	now     int
	most    int
	gates   map[string]chan struct{}
	open    bool // hold nothing
}

func (p *stepProvider) ID() string                  { return "stub" }
func (p *stepProvider) Probe(context.Context) error { return nil }
func (p *stepProvider) ListModels(context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (p *stepProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}

func (p *stepProvider) gate(name string) chan struct{} {
	if p.gates == nil {
		p.gates = map[string]chan struct{}{}
	}
	if p.gates[name] == nil {
		p.gates[name] = make(chan struct{})
	}
	return p.gates[name]
}

func (p *stepProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	text := ""
	for _, m := range req.Messages {
		for _, c := range m.Content {
			text += c.Text
		}
	}
	name := strings.TrimSpace(text)
	p.mu.Lock()
	p.started = append(p.started, name)
	p.now++
	p.most = max(p.most, p.now)
	gate, open := p.gate(name), p.open
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.now--
		p.mu.Unlock()
	}()
	if open {
		time.Sleep(5 * time.Millisecond) // long enough to overlap
	} else {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Type: providers.EventText, Text: "done"}
	ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
	close(ch)
	return ch, nil
}

func (p *stepProvider) release(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	close(p.gate(name))
}

func (p *stepProvider) startedNow() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.started)
}

// fakeBoard is the board chunks' statuses.
type fakeBoard struct {
	mu sync.Mutex
	m  map[string]string
}

func (b *fakeBoard) GetChunkStatus(_ context.Context, _, id string) (string, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.m[id]
	return s, ok, nil
}

func (b *fakeBoard) SetChunkStatus(_ context.Context, _, id, status string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]string{}
	}
	b.m[id] = status
	return nil
}

func (b *fakeBoard) status(id string) string {
	s, _, _ := b.GetChunkStatus(context.Background(), "", id)
	return s
}

// startHookStore calls a test's hook the moment a walk's row says running,
// before the server knows the walk runs. With fail set, a queued walk's start
// fails instead and its row stays queued; the hook is called then too.
type startHookStore struct {
	store.Store
	hook atomic.Pointer[func(runID string)]
	fail atomic.Bool
}

func (s *startHookStore) running(id string) {
	if f := s.hook.Load(); f != nil {
		(*f)(id)
	}
}

func (s *startHookStore) CreateRun(ctx context.Context, sessionID string, identity store.RunIdentity) (store.Run, error) {
	run, err := s.Store.CreateRun(ctx, sessionID, identity)
	if err == nil && store.WalkTeam(run.AgentID) != "" {
		s.running(run.ID)
	}
	return run, err
}

func (s *startHookStore) CreateWalkInGroup(ctx context.Context, identity store.RunIdentity, req store.WalkPlaceRequest) (store.WalkPlaced, error) {
	placed, err := s.Store.CreateWalkInGroup(ctx, identity, req)
	if err == nil && placed.Holder == "" && placed.Run.Status == store.RunRunning {
		s.running(placed.Run.ID)
	}
	return placed, err
}

func (s *startHookStore) StartWalkInGroup(ctx context.Context, runID string, identity store.RunIdentity) (store.Run, error) {
	if s.fail.Load() {
		s.running(runID)
		return store.Run{}, errors.New("the store is away")
	}
	run, err := s.Store.StartWalkInGroup(ctx, runID, identity)
	if err == nil {
		s.running(run.ID)
	}
	return run, err
}

type queueHarness struct {
	t     *testing.T
	path  string
	hooks *startHookStore // the server's view of st
	srv   *Server
	st    store.Store
	prov  *stepProvider
	board *fakeBoard
	stop  context.CancelFunc
}

// newQueueHarness is a server with group g of maxRunning in acme and its queue
// running. Nothing counts in g until a team naming it is seeded.
func newQueueHarness(t *testing.T, maxRunning int) *queueHarness {
	t.Helper()
	h := &queueHarness{t: t, path: filepath.Join(t.TempDir(), "queue.db"), board: &fakeBoard{}}
	h.boot()
	h.setMax(maxRunning)
	t.Cleanup(func() { h.shutdown() })
	return h
}

// boot starts a server on the harness's database, as a process start does.
func (h *queueHarness) boot() {
	h.t.Helper()
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"worker": {Model: "stub-model", SystemPrompt: "work"}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 64, MaxQueueDepth: 4, MaxQueuedWalksPerGroup: 100},
	}
	cfg.Hooks.PrivateHostAllowlist = []string{"127.0.0.1"}
	st, err := storesqlite.Open(h.path)
	if err != nil {
		h.t.Fatal(err)
	}
	h.st, h.hooks, h.prov = st, &startHookStore{Store: st}, &stepProvider{}
	h.srv = New(cfg, &stubResolver{p: h.prov}, []tools.Tool{}, concurrency.New(64, 4, time.Second), h.hooks)
	h.srv.SetSteerRegistry(steer.NewRegistry(0))
	h.srv.SetTeamDefTool(&builtin.TeamDef{Store: st, Board: h.board})
	h.runQueue()
}

func (h *queueHarness) runQueue() {
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.srv.RunWalkQueue(ctx) }()
	h.stop = func() { stop(); <-done }
}

// shutdown ends the queue and every walk, then closes the store.
func (h *queueHarness) shutdown() {
	h.stop()
	for _, r := range h.walks() {
		if !store.IsTerminalRunStatus(r.Status) {
			_, _, _ = h.srv.CancelTurn(tenantOperatorCtx("acme"), r.ID, "test cleanup")
			h.ended(r.ID)
		}
	}
	_ = h.st.Close()
}

func (h *queueHarness) setMax(n int) {
	h.t.Helper()
	rec := h.do(tenantOperatorCtx("acme"), h.srv.handleWalkGroupPut, "PUT", "/v1/_walk_groups", fmt.Sprintf(`{"name":"g","max_running":%d}`, n))
	if rec.Code != http.StatusOK {
		h.t.Fatalf("set the group: %d %s", rec.Code, rec.Body)
	}
}

func (h *queueHarness) do(ctx context.Context, fn http.HandlerFunc, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	fn(rec, httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx))
	return rec
}

func queueAlice() context.Context {
	return alicePrincipal(authz.WithMode(context.Background(), authz.ModeCompat))
}

type runAnswer struct {
	Code          string `json:"code"`
	Name          string `json:"name"`
	RunID         string `json:"run_id"`
	Status        string `json:"status"`
	QueuePosition int    `json:"queue_position"`
	Deduplicated  bool   `json:"deduplicated"`
	QueueCapacity *int   `json:"queue_capacity"`
	QueuedNow     *int   `json:"queued_now"`
}

// run posts op=run of team over HTTP as alice, with more arguments.
func (h *queueHarness) run(team, input, more string) (int, runAnswer) {
	h.t.Helper()
	rec := h.do(queueAlice(), h.srv.handleSubstrateTeamDef, "POST", "/v1/_teamdef",
		fmt.Sprintf(`{"op":"run","name":%q,"input":%q%s}`, team, input, more))
	var out runAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		h.t.Fatalf("answer %s: %v", rec.Body, err)
	}
	return rec.Code, out
}

const detached = `,"mode":"detach"`

// start runs team detached and wants it in status.
func (h *queueHarness) start(team, input string, status store.RunStatus) string {
	h.t.Helper()
	code, out := h.run(team, input, detached)
	if code != http.StatusOK || out.Status != string(status) || out.RunID == "" {
		h.t.Fatalf("start %s %s = %d %+v, want %s", team, input, code, out, status)
	}
	return out.RunID
}

func (h *queueHarness) get(runID string) store.Run {
	h.t.Helper()
	run, err := h.st.GetRun(context.Background(), runID)
	if err != nil {
		h.t.Fatal(err)
	}
	return run
}

func (h *queueHarness) waitStatus(runID string, want store.RunStatus) store.Run {
	h.t.Helper()
	waitFor(h.t, "walk "+runID+" to be "+string(want), func() bool { return h.get(runID).Status == want })
	return h.get(runID)
}

func (h *queueHarness) ended(runID string) store.Run {
	h.t.Helper()
	waitFor(h.t, "walk "+runID+" to end", func() bool { return store.IsTerminalRunStatus(h.get(runID).Status) })
	return h.get(runID)
}

func (h *queueHarness) walks() []store.Run {
	runs, _, err := store.CollectWalks(context.Background(), h.st, store.WalkFilter{}, func(store.Run) bool { return true }, 100, "")
	if err != nil {
		h.t.Fatal(err)
	}
	return runs
}

// settle gives the queue time to do what it must not.
func (h *queueHarness) settle() {
	h.t.Helper()
	for range 3 {
		if err := h.srv.runWalkQueueOnce(context.Background()); err != nil {
			h.t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWalkQueue_TheLimitHoldsAcrossTheTeamsOfAGroup(t *testing.T) {
	h := newQueueHarness(t, 3)
	h.prov.open = true
	teams := []string{"dev", "docs", "ops"}
	for _, team := range teams {
		seedTenantTeam(t, h.st, "acme", team, groupTeam(""))
	}
	var wg sync.WaitGroup
	ids := make([]string, 20)
	for i := range ids {
		wg.Go(func() {
			code, out := h.run(teams[i%3], fmt.Sprintf("w%d", i), detached)
			if code == http.StatusOK {
				ids[i] = out.RunID
			}
		})
	}
	wg.Wait()
	for i, id := range ids {
		if id == "" {
			t.Fatalf("start %d was refused", i)
		}
		if run := h.ended(id); run.Status != store.RunCompleted {
			t.Errorf("walk %d = %s (%s), want completed", i, run.Status, run.ErrorMsg)
		}
	}
	if h.prov.most > 3 || len(h.prov.started) != 20 {
		t.Errorf("%d walks at once, %d members started; want at most 3 and 20", h.prov.most, len(h.prov.started))
	}
}

func TestWalkQueue_WaitingWalksStartInTheOrderTheyCame(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	seedTenantTeam(t, h.st, "acme", "docs", groupTeam(""))
	names := []string{"w0", "w1", "w2", "w3"}
	ids := []string{h.start("dev", "w0", store.RunRunning)}
	for i, name := range names[1:] {
		code, out := h.run([]string{"docs", "dev"}[i%2], name, detached)
		if code != http.StatusOK || out.Status != "queued" || out.QueuePosition != i+1 {
			t.Fatalf("start %s = %d %+v, want queued at %d", name, code, out, i+1)
		}
		ids = append(ids, out.RunID)
	}
	// The reads show the place.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/v1/runs/"+ids[2], nil).WithContext(queueAlice())
	req.SetPathValue("run_id", ids[2])
	h.srv.handleGetRun(rec, req)
	if !strings.Contains(rec.Body.String(), `"queue_position":2`) || !strings.Contains(rec.Body.String(), `"queue_reason":"walk_limit"`) {
		t.Errorf("GET run = %s, want position 2 for walk_limit", rec.Body)
	}
	list := h.do(queueAlice(), h.srv.handleListWalks, "GET", "/v1/walks?status=queued", "").Body.String()
	if strings.Count(list, `"queue_reason":"walk_limit"`) != 3 || !strings.Contains(list, `"queue_position":3`) {
		t.Errorf("GET /v1/walks = %s, want three waiting with their positions", list)
	}
	for i, name := range names {
		h.waitStatus(ids[i], store.RunRunning)
		waitFor(t, name+"'s member", func() bool { return len(h.prov.startedNow()) == i+1 })
		h.settle()
		if got := h.prov.startedNow(); !slices.Equal(got, names[:i+1]) {
			t.Fatalf("started %v, want %v", got, names[:i+1])
		}
		h.prov.release(name)
		if run := h.ended(ids[i]); run.Status != store.RunCompleted {
			t.Errorf("%s = %s (%s)", name, run.Status, run.ErrorMsg)
		}
	}
}

// Starting a version written before the team named its group does not leave
// the group.
func TestWalkQueue_AnOlderVersionCountsInThePromotedVersionsGroup(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	if _, err := h.st.TeamDefCreate(context.Background(), store.TeamDefRow{DefID: "tdf_old", Name: "dev", TenantID: "acme",
		Definition: json.RawMessage(soloTeam), ContentSHA256: "old"}); err != nil {
		t.Fatal(err)
	}
	h.start("dev", "w0", store.RunRunning)
	rec := h.do(queueAlice(), h.srv.handleSubstrateTeamDef, "POST", "/v1/_teamdef", `{"op":"run","def_id":"tdf_old","input":"w1","mode":"detach"}`)
	if !strings.Contains(rec.Body.String(), `"status":"queued"`) {
		t.Errorf("the older version = %s, want queued", rec.Body)
	}
}

func TestWalkQueue_TheNumberTakesEffectAtOnce(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	ids := []string{h.start("dev", "w0", store.RunRunning)}
	for i := 1; i < 6; i++ {
		ids = append(ids, h.start("dev", fmt.Sprintf("w%d", i), store.RunQueued))
	}
	h.setMax(3)
	h.waitStatus(ids[1], store.RunRunning)
	h.waitStatus(ids[2], store.RunRunning)
	h.settle()
	if got := h.get(ids[3]).Status; got != store.RunQueued {
		t.Fatalf("the fourth walk = %s, want queued", got)
	}
	h.setMax(1)
	h.prov.release("w0")
	h.ended(ids[0])
	h.settle()
	if a, b, c := h.get(ids[1]).Status, h.get(ids[2]).Status, h.get(ids[3]).Status; a != store.RunRunning || b != store.RunRunning || c != store.RunQueued {
		t.Errorf("after lowering to 1: %s %s %s, want running running queued", a, b, c)
	}
}

func TestWalkQueue_RefusalsSayWhatTheGroupHolds(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	seedTenantTeam(t, h.st, "acme", "lost", strings.Replace(groupTeam(""), `"g"`, `"none"`, 1))
	h.start("dev", "w0", store.RunRunning)

	if code, out := h.run("dev", "w1", detached+`,"admission":"reject"`); code != http.StatusTooManyRequests || out.Code != "walk_limit" {
		t.Errorf("admission reject = %d %+v, want 429 walk_limit", code, out)
	}
	h.srv.cfg().Concurrency.MaxQueuedWalksPerGroup = 1
	waiting := h.start("dev", "w1", store.RunQueued)
	code, out := h.run("dev", "w2", detached)
	if code != http.StatusTooManyRequests || out.Code != "walk_queue_full" || out.QueueCapacity == nil || *out.QueueCapacity != 1 || out.QueuedNow == nil || *out.QueuedNow != 1 {
		t.Errorf("a full queue = %d %+v, want 429 walk_queue_full 1/1", code, out)
	}
	if code, out := h.run("lost", "w3", detached); code != http.StatusConflict || out.Code != "walk_group_not_found" {
		t.Errorf("a missing group = %d %+v, want 409 walk_group_not_found", code, out)
	}
	if n := len(h.walks()); n != 2 {
		t.Errorf("%d walks exist, want the two that were accepted", n)
	}
	rec := h.do(queueAlice(), h.srv.handleSubstrateTeamDef, "POST", "/v1/_teamdef", `{"op":"verify","name":"lost"}`)
	if b := rec.Body.String(); !strings.Contains(b, `"runnable":false`) || !strings.Contains(b, "walk_group_not_found") {
		t.Errorf("verify = %s, want not runnable for walk_group_not_found", b)
	}

	del := func(name string) int {
		return h.do(tenantOperatorCtx("acme"), h.srv.handleWalkGroupDelete, "DELETE", "/v1/_walk_groups?name="+name, "").Code
	}
	if code := del("g"); code != http.StatusConflict {
		t.Errorf("deleting a group in use = %d, want 409", code)
	}
	list := h.do(queueAlice(), h.srv.handleWalkGroupsList, "GET", "/v1/_walk_groups", "")
	if !strings.Contains(list.Body.String(), `"running":1,"queued":1`) {
		t.Errorf("list = %s, want 1 running and 1 queued", list.Body)
	}
	if other := h.do(tenantOperatorCtx("other"), h.srv.handleWalkGroupsList, "GET", "/v1/_walk_groups", ""); strings.Contains(other.Body.String(), `"g"`) {
		t.Errorf("another tenant reads the group: %s", other.Body)
	}
	_ = waiting
}

// However a walk ends, its place goes to the next.
func TestWalkQueue_APlaceComesBackHoweverTheWalkEnds(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	first, second, third := h.start("dev", "w0", store.RunRunning), h.start("dev", "w1", store.RunQueued), h.start("dev", "w2", store.RunQueued)
	if _, _, err := h.srv.CancelTurn(tenantOperatorCtx("acme"), first, "stop"); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(second, store.RunRunning)
	// As a sweep ends a dead server's walk: by its row alone.
	if err := h.st.FinishRun(context.Background(), second, store.RunFailed, "replica_died", store.Usage{}, "gone"); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(third, store.RunRunning)
}

func TestWalkQueue_ACancelledWaitingWalkNeverStartsAndItsRunEndSaysSo(t *testing.T) {
	h := newQueueHarness(t, 1)
	end := newRecordingHook(t, `{}`)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(fmt.Sprintf(`"hooks":{"run_end":[{"name":"log","url":%q}]},`, end.srv.URL)))
	h.start("dev", "w0", store.RunRunning)
	_, out := h.run("dev", "w1", detached+`,"board_chunk_id":"c1","labels":{"project":"p-17"}`)
	id := out.RunID

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/v1/runs/"+id+"/breakpoints", strings.NewReader(`{"breakpoints":["work"]}`)).WithContext(queueAlice())
	req.SetPathValue("run_id", id)
	h.srv.handlePutRunBreakpoints(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "walk_queued") {
		t.Errorf("arming a waiting walk = %d %s, want 409 walk_queued", rec.Code, rec.Body)
	}

	bob := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate}})
	if stopped, _, err := h.srv.CancelTurn(bob, id, "mine"); err == nil || stopped {
		t.Fatalf("another member cancelled the waiting walk (%v)", err)
	}
	stopped, parked, err := h.srv.CancelTurn(queueAlice(), id, "not needed")
	if err != nil || !stopped || parked {
		t.Fatalf("cancel = (%v, %v, %v), want stopped", stopped, parked, err)
	}
	if run := h.get(id); run.Status != store.RunCancelled || run.StopReason != "not needed" {
		t.Errorf("row = %s %q, want cancelled with the reason", run.Status, run.StopReason)
	}
	walk, _ := endedWalk(t, end, id)
	if walk["started"] != false || walk["board_chunk_id"] != "c1" || walk["team"] != "dev" {
		t.Errorf("run_end walk = %v, want dev's walk of c1, not started", walk)
	}
	if s := h.board.status("c1"); s != "" {
		t.Errorf("the chunk's status became %q", s)
	}
	h.prov.release("w0")
	h.settle()
	if got := h.prov.startedNow(); !slices.Equal(got, []string{"w0"}) {
		t.Errorf("started %v, want only w0", got)
	}
}

// A walk's row says running a moment before the server holds the walk. A cancel
// in that moment was refused as not in flight, and the walk ran on.
func TestWalkStart_ACancelWhileItStartsEndsIt(t *testing.T) {
	bob := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate}})
	ownerCancel := func(h *queueHarness, id string) (bool, error) {
		stopped, _, err := h.srv.CancelTurn(queueAlice(), id, "not needed")
		return stopped, err
	}
	for _, tc := range []struct {
		name   string
		queued bool // its turn comes, where it otherwise starts at once
		team   string
		fail   bool // the store refuses the start, and the walk stays queued
		cancel func(h *queueHarness, id string) (bool, error)
		runsOn bool
	}{
		{name: "a walk whose turn came", queued: true, team: groupTeam(""), cancel: ownerCancel},
		{name: "a walk let in at once", team: groupTeam(""), cancel: ownerCancel},
		{name: "a walk of no group", team: soloTeam, cancel: ownerCancel},
		{name: "by another replica, which asked about the caller", queued: true, team: groupTeam(""),
			cancel: func(h *queueHarness, id string) (bool, error) { return h.srv.stopLocalWalk(id, "not needed"), nil }},
		{name: "by the schedule that started it", team: soloTeam,
			cancel: func(h *queueHarness, id string) (bool, error) {
				return h.srv.CancelScheduledRun(context.Background(), id, "not needed")
			}},
		{name: "a start that fails", queued: true, team: groupTeam(""), fail: true,
			cancel: func(h *queueHarness, id string) (bool, error) { return h.srv.stopLocalWalk(id, "not needed"), nil }},
		{name: "by a member it does not belong to", team: soloTeam, runsOn: true,
			cancel: func(h *queueHarness, id string) (bool, error) {
				stopped, _, err := h.srv.CancelTurn(bob, id, "mine")
				if !errors.Is(err, connector.ErrRunNotInFlight) {
					return stopped, fmt.Errorf("bob's cancel = %v, want ErrRunNotInFlight", err)
				}
				return !stopped, nil
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newQueueHarness(t, 1)
			seedTenantTeam(t, h.st, "acme", "dev", tc.team)
			if tc.queued {
				h.start("dev", "w0", store.RunRunning)
			}
			var once sync.Once
			cancelled := make(chan error, 1)
			hook := func(id string) {
				once.Do(func() {
					ok, err := tc.cancel(h, id)
					if err == nil && !ok {
						err = errors.New("nothing was stopped")
					}
					cancelled <- err
				})
			}
			h.hooks.fail.Store(tc.fail)
			h.hooks.hook.Store(&hook)
			_, out := h.run("dev", "w1", detached)
			if tc.queued {
				h.prov.release("w0")
			}
			select {
			case err := <-cancelled:
				if err != nil {
					t.Fatalf("cancel while the walk starts: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the walk did not start")
			}
			if tc.runsOn {
				waitFor(t, "w1's member to start", func() bool { return slices.Contains(h.prov.startedNow(), "w1") })
				return
			}
			if run := h.ended(out.RunID); run.Status != store.RunCancelled || run.StopReason != "not needed" {
				t.Errorf("walk = %s %q, want cancelled with the reason", run.Status, run.StopReason)
			}
			if slices.Contains(h.prov.startedNow(), "w1") {
				t.Error("its member called the model")
			}
		})
	}
}

// A call without a mode waits for its turn and then for its walk; its caller's
// departure ends the wait.
func TestWalkQueue_AWaitedCallWaitsForItsTurn(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	h.start("dev", "w0", store.RunRunning)
	answer := make(chan runAnswer, 1)
	go func() {
		rec := h.do(queueAlice(), h.srv.handleSubstrateTeamDef, "POST", "/v1/_teamdef", `{"op":"run","name":"dev","input":"w1"}`)
		var out runAnswer
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		answer <- out
	}()
	waitFor(t, "the call to queue", func() bool { return len(h.walks()) == 2 })
	h.settle()
	h.prov.release("w1")
	h.prov.release("w0")
	select {
	case out := <-answer:
		if out.Status != "completed" {
			t.Errorf("answer = %+v, want completed", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call never answered")
	}

	h.start("dev", "w2", store.RunRunning)
	ctx, leave := context.WithCancel(queueAlice())
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		h.do(ctx, h.srv.handleSubstrateTeamDef, "POST", "/v1/_teamdef", `{"op":"run","name":"dev","input":"w3"}`)
	}()
	var waiting store.Run
	waitFor(t, "the second call to queue", func() bool {
		for _, r := range h.walks() {
			if r.Status == store.RunQueued {
				waiting = r
			}
		}
		return waiting.ID != ""
	})
	leave()
	<-gone
	if run := h.ended(waiting.ID); run.Status != store.RunCancelled {
		t.Errorf("the walk of a caller that left = %s, want cancelled", run.Status)
	}
}

// A poll-mode walk shows its wait in its caller's table.
func TestWalkQueue_APollWalkIsQueuedThenRunningInItsCallersTable(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	h.start("dev", "w0", store.RunRunning)
	s := h.agentIn("")
	bg := tools.NewBackground(context.Background())
	ctx := tools.WithBackground(s, bg)
	res, err := h.srv.TeamDef(ctx, json.RawMessage(`{"op":"run","name":"dev","input":"w1","mode":"poll"}`))
	if err != nil || res.IsError || !strings.Contains(res.Text, `"state":"queued"`) {
		t.Fatalf("poll start = %v %s, want state queued", err, res.Text)
	}
	var out runAnswer
	_ = json.Unmarshal([]byte(res.Text), &out)
	poll := func() string {
		res, _ := h.srv.TeamDef(ctx, json.RawMessage(`{"op":"poll","run_id":"`+out.RunID+`"}`))
		return res.Text
	}
	if got := poll(); !strings.Contains(got, `"queued"`) {
		t.Errorf("poll while it waits = %s, want queued", got)
	}
	h.prov.release("w0")
	h.waitStatus(out.RunID, store.RunRunning)
	waitFor(t, "the table to say running", func() bool { return strings.Contains(poll(), `"running"`) })
	h.prov.release("w1")
	waitFor(t, "the table to say completed", func() bool { return strings.Contains(poll(), `"completed"`) })
}

// agentIn is the ctx of an agent's run in acme, started inside the run parent.
func (h *queueHarness) agentIn(parent string) context.Context {
	h.t.Helper()
	sessionID, runID, err := h.srv.openOrCreateSessionAndRun(context.Background(), "", "lead", "acme", "alice",
		store.RunIdentity{AgentID: "a_" + store.NewRunID(), TenantID: "acme", UserID: "alice", ParentRunID: parent})
	if err != nil {
		h.t.Fatal(err)
	}
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_lead", TenantID: "acme", UserID: "alice", SessionID: sessionID, RootRunID: runID})
	return tools.WithRunID(ctx, runID)
}

// A team that waits for a helper team of its own group would otherwise wait for
// the place it holds itself.
func TestWalkQueue_AWalkItsCallerWaitsForInsideAWalkDoesNotQueue(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	seedTenantTeam(t, h.st, "acme", "helper", groupTeam(""))
	outer := h.start("dev", "w0", store.RunRunning)
	member := h.agentIn(outer)
	h.prov.release("w1")
	res, err := h.srv.TeamDef(member, json.RawMessage(`{"op":"run","name":"helper","input":"w1"}`))
	if err != nil || res.IsError || !strings.Contains(res.Text, `"completed"`) {
		t.Fatalf("the helper = %v %s, want completed", err, res.Text)
	}
	// Nobody waits for a detached one: it queues like any other.
	res, err = h.srv.TeamDef(member, json.RawMessage(`{"op":"run","name":"helper","input":"w2","mode":"detach"}`))
	if err != nil || !strings.Contains(res.Text, `"status":"queued"`) {
		t.Errorf("a detached helper = %v %s, want queued", err, res.Text)
	}
}

func TestWalkQueue_OneWalkPerChunkInAGroup(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	seedTenantTeam(t, h.st, "acme", "docs", groupTeam(""))
	seedTenantTeam(t, h.st, "acme", "free", soloTeam)
	const onChunk = `,"board_chunk_id":"c1","board_scope":"tenant"`
	_, first := h.run("dev", "w0", detached+onChunk)
	for i := range 4 {
		code, out := h.run([]string{"dev", "docs"}[i%2], "again", detached+onChunk)
		if code != http.StatusOK || !out.Deduplicated || out.RunID != first.RunID || out.Name != "dev" || out.Status != "running" {
			t.Errorf("start %d on the chunk = %d %+v, want dev's running walk", i, code, out)
		}
	}
	_, queued := h.run("docs", "w1", detached+strings.Replace(onChunk, "c1", "c2", 1))
	// A call that would wait is answered too.
	if _, out := h.run("dev", "again", strings.Replace(onChunk, "c1", "c2", 1)); !out.Deduplicated || out.RunID != queued.RunID || out.Name != "docs" || out.QueuePosition != 1 {
		t.Errorf("a waited start on a waiting walk's chunk = %+v, want docs' walk at 1", out)
	}
	// Somebody who may not read that walk is not given its id.
	bob := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate}})
	rec := h.do(bob, h.srv.handleSubstrateTeamDef, "POST", "/v1/_teamdef", `{"op":"run","name":"dev","input":"x"`+detached+onChunk+`}`)
	if b := rec.Body.String(); !strings.Contains(b, `"deduplicated":true`) || strings.Contains(b, first.RunID) || strings.Contains(b, "run_id") {
		t.Errorf("another member's start = %s, want deduplicated with no run id", b)
	}
	// A member of the walk hands its chunk to a helper team.
	h.prov.release("help")
	res, err := h.srv.TeamDef(h.agentIn(first.RunID), json.RawMessage(`{"op":"run","name":"docs","input":"help"`+onChunk+`}`))
	if err != nil || res.IsError || strings.Contains(res.Text, "deduplicated") {
		t.Errorf("a helper on the walk's own chunk = %v %s, want its own walk", err, res.Text)
	}
	// Outside the group nothing changes.
	if _, out := h.run("free", "w5", detached+onChunk); out.Deduplicated || out.Status != "running" {
		t.Errorf("a team with no group = %+v, want its own walk", out)
	}
}

func TestWalkQueue_TheBoardIsReadWhenTheTurnComes(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	h.start("dev", "w0", store.RunRunning)
	_, out := h.run("dev", "w1", detached+`,"board_chunk_id":"c1","board_scope":"tenant"`)
	_ = h.board.SetChunkStatus(context.Background(), "tenant", "c1", "done")
	h.prov.release("w0")
	if run := h.ended(out.RunID); run.Status != store.RunCompleted {
		t.Errorf("walk = %s (%s), want completed from the chunk's own status", run.Status, run.ErrorMsg)
	}
	if got := h.prov.startedNow(); !slices.Equal(got, []string{"w0"}) {
		t.Errorf("started %v: the walk began at its entry, not where the chunk stood", got)
	}
}

func TestWalkQueue_ARefusalAtTheTurnEndsTheWalkAndTheNextIsTried(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	seedTenantTeam(t, h.st, "acme", "docs", groupTeam(""))
	h.start("dev", "w0", store.RunRunning)
	retired, next := h.start("docs", "w1", store.RunQueued), h.start("dev", "w2", store.RunQueued)
	if err := h.st.TeamDefSetRetired(context.Background(), "tdf_acme_docs", true); err != nil {
		t.Fatal(err)
	}
	h.prov.release("w0")
	h.waitStatus(next, store.RunRunning)
	if run := h.get(retired); run.Status != store.RunFailed || !strings.Contains(run.ErrorMsg, "retired") {
		t.Errorf("the retired team's walk = %s %q, want failed as retired", run.Status, run.ErrorMsg)
	}
}

// flakyACLStore cannot be read while down.
type flakyACLStore struct {
	aclres.Store
	down atomic.Bool
}

func (s *flakyACLStore) AclVersion(ctx context.Context, tenant string) (int64, error) {
	if s.down.Load() {
		return 0, errors.New("acl store unreachable")
	}
	return s.Store.AclVersion(ctx, tenant)
}

// The starter's rules are asked again at the turn: a right taken away starts
// nothing, and rules that cannot be read hold the walk where it is.
func TestWalkQueue_TheStartersRulesAreReadAgainAtTheTurn(t *testing.T) {
	for _, mode := range []string{"detach", "wait"} {
		t.Run(mode, func(t *testing.T) {
			h := newQueueHarness(t, 1)
			seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
			seedTenantTeam(t, h.st, "acme", "docs", groupTeam(""))
			rules := &flakyACLStore{Store: h.st}
			resolver := aclres.New(rules, authz.ModeEnforce, 0)
			h.srv.SetACLResolver(resolver)
			first := h.start("dev", "w0", store.RunRunning)

			eff, err := resolver.ResolveSubject(context.Background(), authz.Subject{TenantID: "acme", ID: "alice",
				Class: aclres.ClassKey(auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeTenant}})})
			if err != nil {
				t.Fatal(err)
			}
			alice := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeEnforce),
				auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeTenant}, Effective: eff})
			body := `{"op":"run","name":"docs","input":"w1"}`
			if mode == "detach" {
				body = `{"op":"run","name":"docs","input":"w1","mode":"detach"}`
			}
			go h.do(alice, h.srv.handleSubstrateTeamDef, "POST", "/v1/_teamdef", body)
			var waiting store.Run
			waitFor(t, "the walk to queue", func() bool {
				for _, r := range h.walks() {
					if r.Status == store.RunQueued {
						waiting = r
					}
				}
				return waiting.ID != ""
			})

			rules.down.Store(true)
			h.prov.release("w0")
			h.ended(first)
			h.settle()
			if run := h.get(waiting.ID); run.Status != store.RunQueued {
				t.Fatalf("with unreadable rules the walk = %s (%s), want queued", run.Status, run.ErrorMsg)
			}

			if _, err := h.st.AclDefPut(context.Background(), store.AclDefRow{TenantID: "acme", Name: "no-docs",
				Rules: json.RawMessage(`[{"effect":"deny","actions":["run"],"resources":["team:docs"]}]`)}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.st.AclBindingPut(context.Background(), store.AclBindingRow{TenantID: "acme", ACLName: "no-docs", SubjectKind: "user", SubjectID: "alice"}); err != nil {
				t.Fatal(err)
			}
			rules.down.Store(false)
			if run := h.ended(waiting.ID); run.Status != store.RunFailed {
				t.Errorf("after the deny the walk = %s, want failed", run.Status)
			}
			if got := h.prov.startedNow(); !slices.Equal(got, []string{"w0"}) {
				t.Errorf("started %v, want no member of the refused walk", got)
			}
		})
	}
}

func TestWalkQueue_NothingStartsDuringAPause(t *testing.T) {
	h := newQueueHarness(t, 1)
	mgr := pause.NewManager(h.st, 50*time.Millisecond)
	h.stop()
	h.srv.SetPauseManager(mgr)
	h.runQueue()
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	first, second := h.start("dev", "w0", store.RunRunning), h.start("dev", "w1", store.RunQueued)
	if _, err := mgr.Pause(context.Background(), 50*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	// By its row: a member held in its call does not park.
	if err := h.st.FinishRun(context.Background(), first, store.RunFailed, "test", store.Usage{}, "gone"); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if got := h.get(second).Status; got != store.RunQueued {
		t.Fatalf("during the pause the walk = %s, want queued", got)
	}
	if _, err := mgr.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(second, store.RunRunning)
}

// A restart starts the stored walks, in order and once each, and ends the ones
// that waited with the old process.
func TestWalkQueue_ARestartStartsTheStoredWalksAndEndsTheWaitedOnes(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	running := h.start("dev", "w0", store.RunRunning)
	stored := []string{h.start("dev", "w1", store.RunQueued)}
	res, err := h.srv.TeamDef(h.agentIn(""), json.RawMessage(`{"op":"run","name":"dev","input":"agents","mode":"detach","board_chunk_id":"c1","board_scope":"tenant"}`))
	var fromRun runAnswer
	if err != nil || json.Unmarshal([]byte(res.Text), &fromRun) != nil || fromRun.Status != "queued" {
		t.Fatalf("a detached start inside a run = %v %s, want queued", err, res.Text)
	}
	stored = append(stored, h.start("dev", "w2", store.RunQueued))

	// The process dies: nothing of it writes any more. Its store stays open to
	// its goroutines, which wait on gates nobody opens.
	h.stop()
	old := h.srv
	t.Cleanup(func() { old.walkQueue.endWait(fromRun.RunID) })
	h.boot()
	if err := h.st.FinishRun(context.Background(), running, store.RunFailed, "replica_died", store.Usage{}, "gone"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.srv.RestartQueuedRuns(context.Background(), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if run := h.get(fromRun.RunID); run.Status != store.RunFailed || run.StopReason != "queue_lost" {
		t.Errorf("the walk an agent's run started = %s %q, want failed queue_lost", run.Status, run.StopReason)
	}
	if s := h.board.status("c1"); s != "" {
		t.Errorf("its chunk's status became %q", s)
	}
	for i, name := range []string{"w1", "w2"} {
		h.waitStatus(stored[i], store.RunRunning)
		waitFor(t, name+"'s member", func() bool { return len(h.prov.startedNow()) == i+1 })
		h.prov.release(name)
		run := h.ended(stored[i])
		if run.Status != store.RunCompleted || run.UserID != "alice" || run.TenantID != "acme" {
			t.Errorf("%s = %s (%s) of %s/%s, want alice's, completed", name, run.Status, run.ErrorMsg, run.TenantID, run.UserID)
		}
	}
	if got := h.prov.startedNow(); !slices.Equal(got, []string{"w1", "w2"}) {
		t.Errorf("started %v after the restart, want w1 then w2", got)
	}
}

// A start that carries a credential is not written to the row.
func TestWalkQueue_AStartHoldingASecretIsNotStored(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	h.start("dev", "w0", store.RunRunning)
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{
		TenantID: "acme", UserID: "alice", UserBearer: "bearer-xyzzy"})
	res, err := h.srv.TeamDef(ctx, json.RawMessage(`{"op":"run","name":"dev","input":"w1","mode":"detach"}`))
	var out runAnswer
	if err != nil || json.Unmarshal([]byte(res.Text), &out) != nil || out.Status != "queued" {
		t.Fatalf("start = %v %s", err, res.Text)
	}
	q, err := h.st.GetQueuedRun(context.Background(), out.RunID)
	if err != nil || len(q.Input) != 0 {
		t.Errorf("stored request = %q (%v), want none", q.Input, err)
	}
	place, _, _ := h.st.WalkPlaceGet(context.Background(), out.RunID)
	if !place.Waited {
		t.Error("the walk is not marked as waited for here")
	}
	h.prov.release("w0")
	h.waitStatus(out.RunID, store.RunRunning)
}

// A schedule or webhook queues like a detached start, and a full queue reads as
// load, to be tried again; a missing group as the definition's fault.
func TestWalkQueue_TriggersQueueAndKnowTheRefusals(t *testing.T) {
	h := newQueueHarness(t, 1)
	seedTenantTeam(t, h.st, "acme", "dev", groupTeam(""))
	seedTenantTeam(t, h.st, "acme", "lost", strings.Replace(groupTeam(""), `"g"`, `"none"`, 1))
	h.start("dev", "w0", store.RunRunning)
	h.srv.cfg().Concurrency.MaxQueuedWalksPerGroup = 1
	in := runner.TeamWalkInput{Team: "dev", TenantID: "acme", Input: "w1", IdempotencyKey: "d1"}
	id, err := h.srv.StartTeamWalk(context.Background(), in)
	if err != nil || h.get(id).Status != store.RunQueued {
		t.Fatalf("a triggered walk = %q %v, want queued", id, err)
	}
	if run, ok, err := h.st.RunByDeliveryKeys(context.Background(), []string{"d1", ""}); err != nil || !ok || run.ID != id {
		t.Errorf("the delivery's key finds %q (%v), want the waiting walk", run.ID, err)
	}
	if _, err := h.srv.StartTeamWalk(context.Background(), runner.TeamWalkInput{Team: "dev", TenantID: "acme", Input: "w2"}); !errors.Is(err, runner.ErrBackpressure) {
		t.Errorf("a full queue = %v, want ErrBackpressure", err)
	}
	if _, err := h.srv.StartTeamWalk(context.Background(), runner.TeamWalkInput{Team: "lost", TenantID: "acme"}); !errors.Is(err, runner.ErrTeamNotStartable) {
		t.Errorf("a missing group = %v, want ErrTeamNotStartable", err)
	}
	h.prov.release("w1")
	h.prov.release("w0")
	if run := h.ended(id); run.Status != store.RunCompleted || run.IdempotencyKey != "d1" {
		t.Errorf("the triggered walk = %s (%s) with key %q, want completed with its key", run.Status, run.ErrorMsg, run.IdempotencyKey)
	}
}

// A subscription does not queue: its message waits on the channel, and the
// refusal is no failure to back off from.
func TestWalkQueue_ASubscriptionLeavesItsMessageUntilThereIsRoom(t *testing.T) {
	e := subscriptionFixture(t, false, map[string][][]providers.Event{"worker": {endTurn()}})
	ctx := context.Background()
	if err := e.st.WalkGroupPut(ctx, store.WalkGroupRow{TenantID: "acme", Name: "g", MaxRunning: 1}); err != nil {
		t.Fatal(err)
	}
	def := `{"walk_limit":{"group":"g"},` + strings.TrimPrefix(subscribedProbeTeam, "{")
	if _, err := e.st.TeamDefCreate(ctx, store.TeamDefRow{DefID: "tdf_probe_sub_g", Name: subscribedTeamName, TenantID: "acme",
		Definition: json.RawMessage(def), ContentSHA256: "g"}); err != nil {
		t.Fatal(err)
	}
	e.defID = "tdf_probe_sub_g"
	e.promoteAsDev(t)
	holder, err := e.st.CreateWalkInGroup(ctx, store.RunIdentity{TenantID: "acme", AgentID: "team:other"}, store.WalkPlaceRequest{Group: "g"})
	if err != nil {
		t.Fatal(err)
	}
	e.publish(t)
	e.sweep(t)
	if _, ok := e.walkRun(t); ok || !e.sourceStillHasWork(t) {
		t.Fatal("the sweep started or queued a walk, or took the message, while the group was full")
	}
	if err := e.st.FinishRun(ctx, holder.Run.ID, store.RunCompleted, "", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	e.sweep(t)
	if run, ok := e.walkRun(t); !ok || run.Status != store.RunCompleted {
		t.Errorf("once there is room the walk = %+v, want completed on the next sweep", run.Status)
	}
}

// A walk that waited gives its member exactly what the same walk started at
// once gives: no more than the run that started it held, no less than a walk
// nobody's run started.
func TestWalkQueue_AMemberHoldsTheSameAfterAWait(t *testing.T) {
	narrow := func() context.Context {
		ctx := tools.WithRunID(substrateAdminCtx(queueAlice()), "r_starter")
		return tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
			p.Workspace = tools.WorkspacePolicyValue{}
			p.GitRemote = tools.GitRemotePolicyValue{}
		})
	}
	teamDef := func(ctx func() context.Context, body string) func(*testing.T, *walkHarness) {
		return func(t *testing.T, h *walkHarness) {
			if res, err := h.srv.TeamDef(ctx(), json.RawMessage(body)); err != nil || res.IsError {
				t.Errorf("op=run: %v %s", err, res.Text)
			}
		}
	}
	for name, start := range map[string]func(*testing.T, *walkHarness){
		"over HTTP, stored": func(_ *testing.T, h *walkHarness) {
			h.postTeamDef(alicePrincipal, `{"op":"run","name":"one","input":"go","mode":"detach"}`)
		},
		"over HTTP, waited for": func(_ *testing.T, h *walkHarness) {
			h.postTeamDef(alicePrincipal, `{"op":"run","name":"one","input":"go"}`)
		},
		"by a trigger": func(t *testing.T, h *walkHarness) {
			if _, err := h.srv.StartTeamWalk(compatCtx(), runner.TeamWalkInput{Team: "one", TenantID: "acme", UserID: "alice", Input: "go"}); err != nil {
				t.Error(err)
			}
		},
		"inside a run, detached": teamDef(narrow, `{"op":"run","name":"one","input":"go","mode":"detach"}`),
		"inside a run":           teamDef(narrow, `{"op":"run","name":"one","input":"go"}`),
	} {
		t.Run(name, func(t *testing.T) {
			member := func(queued bool) tools.RunPolicy {
				h, prov := newMemberGrantHarness(t)
				ctx, stop := context.WithCancel(context.Background())
				defer stop()
				if !queued {
					start(t, h)
				} else {
					h.srv.cfg().Concurrency.MaxQueuedWalksPerGroup = 10
					if err := h.st.WalkGroupPut(ctx, store.WalkGroupRow{TenantID: "acme", Name: "g", MaxRunning: 1}); err != nil {
						t.Fatal(err)
					}
					row, err := h.st.TeamDefCreate(ctx, store.TeamDefRow{DefID: "tdf_grouped", Name: "one", TenantID: "acme",
						Definition: json.RawMessage(`{"walk_limit":{"group":"g"},` + oneMemberTeam[1:]), ContentSHA256: "g"})
					if err != nil {
						t.Fatal(err)
					}
					if err := h.st.TeamDefSetActive(ctx, "acme", "one", row.DefID, "a_test", store.TeamDefPromoter{}); err != nil {
						t.Fatal(err)
					}
					holder, err := h.st.CreateWalkInGroup(ctx, store.RunIdentity{TenantID: "acme", AgentID: "team:other"}, store.WalkPlaceRequest{Group: "g"})
					if err != nil {
						t.Fatal(err)
					}
					done := make(chan struct{})
					go func() { defer close(done); start(t, h) }()
					waitFor(t, "the walk to queue", func() bool {
						g, err := h.st.WalkGroupGet(ctx, "acme", "g")
						return err == nil && g.Queued == 1
					})
					if err := h.st.FinishRun(ctx, holder.Run.ID, store.RunCompleted, "", store.Usage{}, ""); err != nil {
						t.Fatal(err)
					}
					go h.srv.RunWalkQueue(ctx)
					<-done
				}
				waitFor(t, "the walk to end", func() bool {
					runs, _, err := store.CollectWalks(ctx, h.st, store.WalkFilter{Team: "one"}, func(store.Run) bool { return true }, 10, "")
					return err == nil && len(runs) == 1 && store.IsTerminalRunStatus(runs[0].Status)
				})
				return prov.only(t)
			}
			at, after := member(false), member(true)
			// Held behind an atomic pointer: compared by its value.
			if got, want := after.Interruption.Load(), at.Interruption.Load(); !reflect.DeepEqual(got, want) {
				t.Errorf("after a wait the member's Interruption = %+v, want %+v", got, want)
			}
			at.Interruption, after.Interruption = nil, nil
			for i, typ := 0, reflect.TypeOf(at); i < typ.NumField(); i++ {
				got, want := reflect.ValueOf(after).Field(i).Interface(), reflect.ValueOf(at).Field(i).Interface()
				if !reflect.DeepEqual(got, want) {
					t.Errorf("after a wait the member's %s = %+v, want %+v", typ.Field(i).Name, got, want)
				}
			}
			// So that the comparison is of something.
			if inside := strings.HasPrefix(name, "inside"); after.GitRemote.Push == inside {
				t.Errorf("git push = %v, want %v", after.GitRemote.Push, !inside)
			}
		})
	}
}

// A walk started inside a run keeps the rules that run is held to: rules made
// looser while it waited do not reach its members. One started outside a run
// walks under its starter's rules of now.
func TestWalkQueue_RulesMadeLooserDuringTheWaitDoNotReachARunsWalk(t *testing.T) {
	h := newQueueHarness(t, 1)
	ctx := context.Background()
	if _, err := h.st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: "no-docs",
		Rules: json.RawMessage(`[{"effect":"deny","actions":["run"],"resources":["team:docs"]}]`)}); err != nil {
		t.Fatal(err)
	}
	bind := store.AclBindingRow{TenantID: "acme", ACLName: "no-docs", SubjectKind: "user", SubjectID: "alice"}
	if _, err := h.st.AclBindingPut(ctx, bind); err != nil {
		t.Fatal(err)
	}
	resolver := aclres.New(h.st, authz.ModeEnforce, 0)
	h.srv.SetACLResolver(resolver)
	held, err := resolver.ResolveSubject(ctx, authz.Subject{TenantID: "acme", ID: "alice",
		Class: aclres.ClassKey(auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeTenant}})})
	if err != nil {
		t.Fatal(err)
	}
	// The list now denies nothing.
	if _, err := h.st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: "no-docs",
		Rules: json.RawMessage(`[{"effect":"deny","actions":["run"],"resources":["team:none"]}]`)}); err != nil {
		t.Fatal(err)
	}
	docs := authz.Surface{Action: "run", Type: "team", Name: "docs"}
	for name, runID := range map[string]string{"inside a run": "r_starter", "outside a run": ""} {
		start := tools.UpdateRunPolicy(authz.WithMode(ctx, authz.ModeEnforce), func(p *tools.RunPolicy) { p.ACL = held })
		if runID != "" {
			start = tools.WithRunID(start, runID)
		}
		turn, err := h.srv.walkTurnCtx(start, "dev")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if kept := tools.PolicyOf(turn).ACL == held; kept != (runID != "") {
			t.Errorf("%s: the starting set is kept = %v", name, kept)
		}
		if runID != "" {
			continue
		}
		if err := h.srv.aclAdmit(turn, auth.Principal{TenantID: "acme", Subject: "alice", Effective: tools.PolicyOf(turn).ACL}, docs); err != nil {
			t.Errorf("outside a run the rules of now refuse docs: %v", err)
		}
	}
}
