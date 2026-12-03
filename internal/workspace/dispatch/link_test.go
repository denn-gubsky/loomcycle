package dispatch_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// recordingLink answers every call 202 and records each.
type recordingLink struct {
	mu    sync.Mutex
	rows  []store.WorkspaceRow
	calls []dispatch.LinkCall
}

func (r *recordingLink) fn(_ context.Context, row store.WorkspaceRow, c dispatch.LinkCall) dispatch.LinkAnswer {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows, r.calls = append(r.rows, row), append(r.calls, c)
	return dispatch.LinkAnswer{Status: http.StatusTooManyRequests, Body: []byte(`{"error":"rate_limited"}`), RetryAfter: 7}
}

func (r *recordingLink) n() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// link opens one Link stream as the fake worker and reads its answer.
func (f *fakeWorker) link(start *workspacepb.LinkStart) (*workspacepb.LinkAnswer, error) {
	f.t.Helper()
	s, err := f.client.Link(f.ctx)
	if err != nil {
		return nil, err
	}
	if err := s.Send(start); err != nil {
		return nil, err
	}
	_ = s.CloseSend()
	return s.Recv()
}

func linkStart(workerID, wsID string) *workspacepb.LinkStart {
	return &workspacepb.LinkStart{WorkerId: workerID, WorkspaceId: wsID, Call: wsspec.LinkCallPublish, Channel: "done", Body: []byte(`{"ok":true}`)}
}

// A Link stream is accepted only from the principal that attached the worker
// it names: another tenant's token naming the same declared id finds no
// worker, and the link function sees nothing.
func TestLink_StreamForAWorkerAttachedByAnotherPrincipalIsRefused(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("w1")))
	d, target := core(t, st, dispatch.Options{})
	rec := &recordingLink{}
	d.SetLink(rec.fn)
	acme := dialFake(t, target, tokAcme)
	acme.attach("w1")
	acme.heartbeat(time.Second)

	other := dialFake(t, target, tokOther)
	if _, err := other.link(linkStart("w1", "ws_a")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("another tenant's stream for acme's worker: %v, want PermissionDenied", err)
	}
	if rec.n() != 0 {
		t.Fatalf("the link function was called %d times for a refused stream", rec.n())
	}
	// The attaching principal's own stream is served, its answer carried
	// whole.
	a, err := acme.link(linkStart("w1", "ws_a"))
	if err != nil || a.GetStatus() != http.StatusTooManyRequests || string(a.GetBody()) != `{"error":"rate_limited"}` || a.GetRetryAfterS() != 7 {
		t.Fatalf("the attaching worker's own stream = %v, %v", a, err)
	}
}

// A stream that names a workspace that is not a ready, held row on that very
// worker is refused before the link function sees it: one on another of the
// tenant's workers, one opening, one releasing, a parked durable one, an
// unknown one; a stream naming another worker id of the same token too.
func TestLink_WorkspaceNotReadyOnThatWorkerIsRefused(t *testing.T) {
	opening := readyRow("ws_open", "acme", acmeID("w1"))
	opening.State = store.WorkspaceOpening
	releasing := readyRow("ws_rel", "acme", acmeID("w1"))
	releasing.State = store.WorkspaceReleasing
	parked := readyRow("ws_parked", "acme", acmeID("w1"))
	parked.OwnerKind, parked.OwnerRunID, parked.Lifetime = store.WorkspaceOwnerParked, store.WorkspaceParkedKey("ws_parked"), store.WorkspaceLifetimeDurable
	st := newMemStore(readyRow("ws_mine", "acme", acmeID("w1")), readyRow("ws_w2", "acme", acmeID("w2")), opening, releasing, parked)
	d, target := core(t, st, dispatch.Options{})
	rec := &recordingLink{}
	d.SetLink(rec.fn)
	w1 := dialFake(t, target, tokAcme)
	w1.attach("w1")
	w1.heartbeat(time.Second)
	w2 := dialFake(t, target, tokAcme)
	w2.attach("w2")
	w2.heartbeat(time.Second)

	for _, id := range []string{"ws_w2", "ws_open", "ws_rel", "ws_unknown", "ws_parked"} {
		if _, err := w1.link(linkStart("w1", id)); status.Code(err) != codes.PermissionDenied {
			t.Errorf("%s from w1: %v, want PermissionDenied", id, err)
		}
	}
	// A worker id no stream of this token attached names no worker.
	if _, err := w1.link(linkStart("w3", "ws_mine")); status.Code(err) != codes.PermissionDenied {
		t.Errorf("an id the token never attached: %v, want PermissionDenied", err)
	}
	if _, err := w1.link(linkStart("w1", "../ws_mine")); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a malformed workspace id: %v, want InvalidArgument", err)
	}
	if rec.n() != 0 {
		t.Fatalf("the link function was called %d times for refused streams", rec.n())
	}
	if _, err := w1.link(linkStart("w1", "ws_mine")); err != nil {
		t.Fatalf("w1's own ready workspace: %v", err)
	}
	if rec.rows[0].ID != "ws_mine" || rec.calls[0].Call != wsspec.LinkCallPublish || rec.calls[0].Channel != "done" || string(rec.calls[0].Body) != `{"ok":true}` {
		t.Fatalf("the link function was handed %+v, %+v", rec.rows[0], rec.calls[0])
	}
}

// A start past the bounds is refused as malformed, and a worker of a
// protocol before the link is refused by name.
func TestLink_RefusesAnOversizedStartAndAnOldWorker(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("w1")), readyRow("ws_b", "acme", acmeID("old")))
	d, target := core(t, st, dispatch.Options{})
	rec := &recordingLink{}
	d.SetLink(rec.fn)
	w := dialFake(t, target, tokAcme)
	w.attach("w1")
	w.heartbeat(time.Second)
	for name, mut := range map[string]func(*workspacepb.LinkStart){
		"body":   func(s *workspacepb.LinkStart) { s.Body = make([]byte, workspace.ChunkSize+1) },
		"wait":   func(s *workspacepb.LinkStart) { s.WaitMs = wsspec.MaxLinkWaitMS + 1 },
		"limit":  func(s *workspacepb.LinkStart) { s.Limit = wsspec.MaxLinkReadLimit + 1 },
		"cursor": func(s *workspacepb.LinkStart) { s.Cursor = strings.Repeat("c", wsspec.MaxLinkCursorLen+1) },
	} {
		s := linkStart("w1", "ws_a")
		mut(s)
		if _, err := w.link(s); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: %v, want InvalidArgument", name, err)
		}
	}
	old := dialFake(t, target, tokAcme)
	old.attachV("old", workspace.LinkProtocolVersion-1)
	old.heartbeat(time.Second)
	if _, err := old.link(linkStart("old", "ws_b")); status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), workspace.ClassProtocolTooOld) {
		t.Errorf("an old worker's stream: %v, want FailedPrecondition %s", err, workspace.ClassProtocolTooOld)
	}
	if rec.n() != 0 {
		t.Fatalf("the link function was called %d times for refused streams", rec.n())
	}
}

// With the link off (SetLink never called) a call is answered 403, never
// performed.
func TestLink_WithoutALinkFunctionEveryCallIsRefused(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("w1")))
	_, target := core(t, st, dispatch.Options{})
	w := dialFake(t, target, tokAcme)
	w.attach("w1")
	w.heartbeat(time.Second)
	a, err := w.link(linkStart("w1", "ws_a"))
	if err != nil || a.GetStatus() != http.StatusForbidden || !strings.Contains(string(a.GetBody()), "link_off") {
		t.Fatalf("a call with the link off = %v, %v; want 403 link_off", a, err)
	}
}

// A linked workspace goes only to a worker that reported the link label and
// speaks the link's protocol: a version-3 worker claiming the label is never
// chosen.
func TestPlace_ALinkedWorkspaceNeedsTheLabelAndTheLinkProtocol(t *testing.T) {
	d, target := core(t, newMemStore(), dispatch.Options{})
	ctx := context.Background()
	linked := dispatch.PlaceRequest{TenantID: "acme", Labels: []string{workspace.LinkLabel}}
	for _, c := range []struct {
		id       string
		protocol uint32
		labels   []string
	}{
		{"nolabel", workspace.ProtocolVersion, nil},
		{"v3", workspace.LinkProtocolVersion - 1, []string{workspace.LinkLabel}},
	} {
		fw := dialFake(t, target, tokAcme)
		if _, err := fw.hello(&workspacepb.Hello{WorkerId: c.id, ProtocolVersion: c.protocol, Engine: workspace.EngineHost, Capacity: 4, Labels: c.labels}); err != nil {
			t.Fatal(err)
		}
		fw.heartbeat(time.Second)
		waitAttached(t, d, acmeID(c.id))
		if got, err := d.Place(ctx, linked); dispatch.ClassOf(err) != workspace.ClassNoWorker {
			t.Fatalf("worker %s placed a linked workspace: %v, %v", c.id, got, err)
		}
		if !d.Lacks(acmeID(c.id), workspace.LinkLabel) {
			t.Errorf("worker %s is not reported lacking the link", c.id)
		}
	}
	fw := dialFake(t, target, tokAcme)
	if _, err := fw.hello(&workspacepb.Hello{WorkerId: "linked", ProtocolVersion: workspace.LinkProtocolVersion, Engine: workspace.EngineHost, Capacity: 4, Labels: []string{workspace.LinkLabel}}); err != nil {
		t.Fatal(err)
	}
	fw.heartbeat(time.Second)
	waitAttached(t, d, acmeID("linked"))
	if got, err := d.Place(ctx, linked); err != nil || len(got) != 1 || got[0] != acmeID("linked") {
		t.Fatalf("place a linked workspace = %v, %v", got, err)
	}
	if d.Lacks(acmeID("linked"), workspace.LinkLabel) {
		t.Error("the linked worker is reported lacking the link")
	}
	// A worker this replica does not hold is not known to lack it.
	if d.Lacks(acmeID("elsewhere"), workspace.LinkLabel) {
		t.Error("an unknown worker is reported lacking the link")
	}
}

// Request.Link reaches the worker on the op's start, and an op without it
// says so: the worker gives the link's address only on the former.
func TestDo_CarriesTheLinkFlagOnTheStart(t *testing.T) {
	d, target := core(t, newMemStore(), dispatch.Options{})
	f := dialFake(t, target, tokAcme)
	f.attach("f1")
	f.heartbeat(time.Second)
	for _, link := range []bool{true, false} {
		s := f.stream("f1")
		go func() {
			_, _ = d.Do(context.Background(), acmeID("f1"), dispatch.Request{TenantID: "acme", WorkspaceID: "ws1", Op: workspace.OpExec, Args: []byte(`{}`), Link: link})
		}()
		m, err := s.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if got := m.GetStart().GetLink(); got != link {
			t.Errorf("Request.Link %v reached the worker as %v", link, got)
		}
		_ = s.Send(&workspacepb.OpFromWorker{Msg: &workspacepb.OpFromWorker_Done{Done: &workspacepb.OpDone{}}})
	}
}

// A host worker reports the link label at attach, so a linked workspace is
// placed on it (RFC HL §7).
func TestPlace_AHostWorkerReportsTheLinkLabel(t *testing.T) {
	d, target := core(t, newMemStore(), dispatch.Options{})
	realWorker(t, target, tokAcme, "w1", worker.Options{})
	waitAttached(t, d, acmeID("w1"))
	var labels []string
	for _, w := range d.Workers() {
		labels = w.Labels
	}
	if !slices.Contains(labels, workspace.LinkLabel) {
		t.Fatalf("a host worker's labels %v lack %q", labels, workspace.LinkLabel)
	}
	if got, err := d.Place(context.Background(), dispatch.PlaceRequest{TenantID: "acme", Labels: []string{workspace.LinkLabel}}); err != nil || len(got) != 1 {
		t.Fatalf("place a linked workspace on it = %v, %v", got, err)
	}
}
