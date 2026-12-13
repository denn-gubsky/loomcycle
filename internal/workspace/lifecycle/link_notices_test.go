package lifecycle

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacetest"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC HL §4, P2 plan PR 7: the runtime's notices on a linked workspace's
// _runtime channel, end to end through the real dispatcher, worker and
// handler, as boot wires them (cmd/loomcycle wireWorkspaceLink).

// wireLink answers the dispatcher's Link streams with the real handler over
// the fixture's store, and tells m's lost workspaces' runs through it.
func (f *fixture) wireLink(t *testing.T, ms ...*Manager) *workspacelink.Handler {
	t.Helper()
	bus := channels.NewBus()
	h := workspacelink.NewHandler(f.st, &channels.StorePublisher{Store: f.st, Bus: bus}, bus, 20)
	f.h.D.SetLink(func(ctx context.Context, row store.WorkspaceRow, c dispatch.LinkCall) dispatch.LinkAnswer {
		a := h.Serve(ctx, row, workspacelink.Call{Name: c.Call, Channel: c.Channel, Body: c.Body, Wait: c.Wait, Limit: c.Limit, Cursor: c.Cursor})
		return dispatch.LinkAnswer{Status: a.Status, Body: a.Body, RetryAfter: a.RetryAfter}
	})
	for _, m := range append([]*Manager{f.m}, ms...) {
		m.SetLostNotifier(h.NoticeLost)
		m.SetReadyNotifier(h.NoticeReady)
	}
	return h
}

// openLinked opens name declaring a done channel.
func (f *fixture) openLinked(t *testing.T, o Owner, name string) store.WorkspaceRow {
	t.Helper()
	decl, err := workspacelink.ParseDeclaration(json.RawMessage(`{"done":{"from":"app","wake":true}}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.m.Open(context.Background(), o, OpenRequest{Name: name, Toolchains: []string{"python", "node"}, Channels: &decl})
	if err != nil {
		t.Fatalf("open %s: %v", name, err)
	}
	if r.Channels == nil {
		t.Fatalf("open %s declared nothing", name)
	}
	return r
}

// notices is what workspace id's _runtime channel holds, oldest first.
func (f *fixture) notices(t *testing.T, id string) []map[string]any {
	t.Helper()
	msgs, err := f.st.ChannelPeek(context.Background(), "acme", wsspec.StoredName(id, wsspec.RuntimeChannel), store.MemoryScopeTenant, "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		if m.PublishedByUserID != wsspec.PublisherRuntime {
			t.Errorf("a notice published by %q", m.PublishedByUserID)
		}
		var v map[string]any
		if err := json.Unmarshal(m.Payload, &v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func (f *fixture) waitNotices(t *testing.T, id string, n int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got := f.notices(t, id)
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("_runtime of %s holds %v, want %d notices", id, got, n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (f *fixture) do(t *testing.T, r store.WorkspaceRow, op string, args any) []byte {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.m.Do(context.Background(), r, dispatch.Request{Op: op, Args: raw})
	if err != nil {
		t.Fatalf("%s: %v", op, err)
	}
	return res.Output
}

// RFC HL P2 acceptance 4: a job killed outside stop is reported exited.
// The agent starts a server in a workspace that declares channels; another
// command kills it; the run's _runtime channel says exited, code 137 (128 plus SIGKILL).
func TestLinkNotices_AServerKilledOutsideStopIsReportedExited(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	f.wireLink(t)
	r := f.openLinked(t, f.run(t, "alice"), "sim")
	var info workspace.ServerInfo
	if err := json.Unmarshal(f.do(t, r, workspace.OpServerStart, workspace.ServerStartArgs{Command: "echo $$ > pid; echo started; exec sleep 600"}), &info); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(f.h.Dir(r.ID), "pid")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, err := os.ReadFile(pidFile); err == nil && strings.TrimSpace(string(b)) != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the server wrote no pid")
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.do(t, r, workspace.OpExec, workspace.ExecArgs{Command: "kill -9 $(cat pid)", TimeoutMS: 10_000})
	got := f.waitNotices(t, r.ID, 1)
	if len(got) != 1 || got[0]["notice"] != wsspec.NoticeExited || got[0]["server"] != info.Server || got[0]["exit_code"] != float64(128+9) || got[0]["output_tail"] != "started\n" {
		t.Fatalf("_runtime = %v, want one exited of %s, code 137, tail started", got, info.Server)
	}
}

// A worker that restarts while a linked server runs reports the workspace
// lost once (ruling 5): its row stays ready, and a later restart with no
// linked server running sends nothing more.
func TestLinkNotices_AWorkerRestartedUnderALinkedServerSendsLostOnce(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	f.wireLink(t)
	r := f.openLinked(t, f.run(t, "alice"), "sim")
	f.do(t, r, workspace.OpServerStart, workspace.ServerStartArgs{Command: "sleep 600"})
	f.h.StopWorker()
	f.h.StartWorker()
	got := f.waitNotices(t, r.ID, 1)
	if len(got) != 1 || got[0]["notice"] != wsspec.NoticeLost {
		t.Fatalf("_runtime = %v, want one lost", got)
	}
	if row, err := f.st.WorkspaceGet(context.Background(), "acme", r.ID); err != nil || row.State != store.WorkspaceReady {
		t.Fatalf("the row after the restart: %+v, %v", row, err)
	}
	// The core publishes lost before it answers, and the worker removes the
	// workspace's marker only once that answer is back. A stop in between
	// keeps the marker (at least once, by design), and the next start would
	// send lost again. Before the second restart, wait until the first pass
	// is over: its marker is gone.
	marker := filepath.Join(f.h.Root, r.ID+".link")
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Lstat(marker); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker kept the workspace's marker after reporting it lost")
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.h.StopWorker()
	f.h.StartWorker()
	time.Sleep(time.Second)
	if got := f.notices(t, r.ID); len(got) != 1 {
		t.Fatalf("after a second restart _runtime = %v, want still one lost", got)
	}
}

// A linked workspace marked lost by the sweep tells its run lost; one
// without a declaration has no _runtime channel and is told nothing there.
func TestLinkNotices_MarkLostTellsALinkedWorkspacesRun(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4, LostAfter: time.Minute}, worker.Options{})
	var mu sync.Mutex
	var told []string
	f.wireLink(t)
	h := f.m.lostNotice.Load()
	f.m.SetLostNotifier(func(ctx context.Context, r store.WorkspaceRow) error {
		mu.Lock()
		told = append(told, r.Name)
		mu.Unlock()
		return (*h)(ctx, r)
	})
	o := f.run(t, "alice")
	linked := f.openLinked(t, o, "sim")
	plain := f.open(t, o, "plain")
	f.h.StopWorker()
	f.m.now = func() time.Time { return time.Now().Add(time.Hour) }
	if n, err := f.m.MarkLost(context.Background()); err != nil || n != 2 {
		t.Fatalf("marked lost %d, %v; want 2", n, err)
	}
	if got := f.notices(t, linked.ID); len(got) != 1 || got[0]["notice"] != wsspec.NoticeLost {
		t.Fatalf("_runtime of the linked workspace = %v, want one lost", got)
	}
	if got := f.notices(t, plain.ID); len(got) != 0 {
		t.Errorf("_runtime of a workspace without channels = %v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(told) != 1 || told[0] != "sim" {
		t.Errorf("the notifier was asked for %v, want only sim", told)
	}
}

// staleBarrier holds each replica's stale list until both have read it, so
// the two sweeps race on the same ready rows.
type staleBarrier struct {
	Store
	both *sync.WaitGroup
}

func (s staleBarrier) WorkspaceListStale(ctx context.Context, before time.Time) ([]store.WorkspaceRow, error) {
	rows, err := s.Store.WorkspaceListStale(ctx, before)
	s.both.Done()
	s.both.Wait()
	return rows, err
}

// Two replicas sweeping at once mark a linked workspace lost once: both
// read the same ready rows, the compare-and-set has one winner, and only it
// publishes lost.
func TestLinkNotices_TwoReplicasMarkingLostPublishOnce(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 8, LostAfter: time.Minute}, worker.Options{})
	var both sync.WaitGroup
	both.Add(2)
	l := Limits{MaxPerRun: 8, LostAfter: time.Minute}
	replicas := []*Manager{New(f.h.D, staleBarrier{f.st, &both}, l, nil), New(f.h.D, staleBarrier{f.st, &both}, l, nil)}
	f.wireLink(t, replicas...)
	o := f.run(t, "alice")
	var ids []string
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		ids = append(ids, f.openLinked(t, o, name).ID)
	}
	f.h.StopWorker()
	var wg sync.WaitGroup
	counts := make([]int, len(replicas))
	for i, m := range replicas {
		m.now = func() time.Time { return time.Now().Add(time.Hour) }
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := m.MarkLost(context.Background())
			if err != nil {
				t.Error(err)
			}
			counts[i] = n
		}()
	}
	wg.Wait()
	if counts[0]+counts[1] != len(ids) {
		t.Errorf("the replicas marked %v lost, want %d in all", counts, len(ids))
	}
	for _, id := range ids {
		if got := f.notices(t, id); len(got) != 1 || got[0]["notice"] != wsspec.NoticeLost {
			t.Errorf("_runtime of %s = %v, want one lost", id, got)
		}
	}
}

// agedStore reads every workspace as made an hour ago: the dispatcher marks
// lost at attach only a row older than its grace.
type agedStore struct{ *storesqlite.Store }

func (s agedStore) WorkspaceListByWorker(ctx context.Context, workerID string, states ...store.WorkspaceState) ([]store.WorkspaceRow, error) {
	rows, err := s.Store.WorkspaceListByWorker(ctx, workerID, states...)
	for i := range rows {
		rows[i].CreatedAt = rows[i].CreatedAt.Add(-time.Hour)
	}
	return rows, err
}

// A worker that comes back without a linked workspace's directory marks it
// lost at its attach (dispatch's markAbsentLost), and the run is told lost.
func TestLinkNotices_AWorkerBackWithoutTheDirectoryTellsTheRunLost(t *testing.T) {
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "ws.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := workspacetest.Start(t, agedStore{st}, "acme", worker.Options{})
	sess, err := st.CreateSession(context.Background(), "acme", "a", "alice")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{st: st, h: h, m: New(h.D, st, Limits{MaxPerRun: 4}, nil), sess: sess.ID}
	f.wireLink(t)
	r := f.openLinked(t, f.run(t, "alice"), "sim")
	f.h.StopWorker()
	if err := os.RemoveAll(f.h.Dir(r.ID)); err != nil {
		t.Fatal(err)
	}
	f.h.StartWorker()
	waitState(t, f, r.ID, store.WorkspaceLost)
	if got := f.waitNotices(t, r.ID, 1); len(got) != 1 || got[0]["notice"] != wsspec.NoticeLost {
		t.Fatalf("_runtime = %v, want one lost", got)
	}
}

// A linked workspace its worker comes back with tells its run ready on
// _runtime, after the lost, so a run that lost woke can wake on the return;
// a second attach finds the row ready and publishes nothing more. One
// without a declaration has no _runtime channel and is told nothing there.
func TestLinkNotices_AWorkspaceBackFromLostTellsItsRunReady(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4, LostAfter: time.Minute}, worker.Options{})
	f.wireLink(t)
	ctx := context.Background()
	o := f.run(t, "alice")
	linked := f.openLinked(t, o, "sim")
	plain := f.open(t, o, "plain")
	f.h.StopWorker()
	f.m.now = func() time.Time { return time.Now().Add(time.Hour) }
	if n, err := f.m.MarkLost(ctx); err != nil || n != 2 {
		t.Fatalf("marked lost %d, %v; want 2", n, err)
	}
	f.m.now = time.Now
	f.h.StartWorker()
	waitState(t, f, linked.ID, store.WorkspaceReady)
	got := f.waitNotices(t, linked.ID, 2)
	if len(got) != 2 || got[0]["notice"] != wsspec.NoticeLost || got[1]["notice"] != wsspec.NoticeReady {
		t.Fatalf("_runtime = %v, want lost then ready", got)
	}
	f.h.StopWorker()
	f.h.StartWorker()
	waitState(t, f, linked.ID, store.WorkspaceReady)
	time.Sleep(200 * time.Millisecond)
	if got := f.notices(t, linked.ID); len(got) != 2 {
		t.Errorf("_runtime after a second attach = %v, want the same two notices", got)
	}
	if got := f.notices(t, plain.ID); len(got) != 0 {
		t.Errorf("a workspace without a declaration got notices %v", got)
	}
}
