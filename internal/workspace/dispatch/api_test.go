package dispatch_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// RFC IO PR4: the Api stream, the core's half of a workspace program's call.

// recordingApi answers every call with answer and records each.
type recordingApi struct {
	mu     sync.Mutex
	rows   []store.WorkspaceRow
	calls  []dispatch.ApiCall
	answer dispatch.ApiAnswer
}

func (r *recordingApi) fn(_ context.Context, row store.WorkspaceRow, c dispatch.ApiCall) dispatch.ApiAnswer {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows, r.calls = append(r.rows, row), append(r.calls, c)
	if r.answer.Status == 0 && r.answer.WrongReplica == "" {
		return dispatch.ApiAnswer{Status: http.StatusOK, Body: []byte(`{"ok":true}`)}
	}
	return r.answer
}

func (r *recordingApi) n() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

// apiAnswer is what came back on an Api stream.
type apiAnswer struct {
	status       int
	wrongReplica string
	body         []byte
	chunks       int
	done         string
}

// api opens one Api stream as the fake worker, sends start and body (in 64
// KB chunks), and reads the answer to its end.
func (f *fakeWorker) api(start *workspacepb.ApiStart, body []byte) (apiAnswer, error) {
	f.t.Helper()
	s, err := f.client.Api(f.ctx)
	if err != nil {
		return apiAnswer{}, err
	}
	start.HasBody = body != nil
	if err := s.Send(&workspacepb.ApiFromWorker{Msg: &workspacepb.ApiFromWorker_Start{Start: start}}); err != nil && !errors.Is(err, io.EOF) {
		return apiAnswer{}, err
	}
	if body != nil {
		for off := 0; off < len(body); off += workspace.ChunkSize {
			chunk := append([]byte(nil), body[off:min(off+workspace.ChunkSize, len(body))]...)
			if err := s.Send(&workspacepb.ApiFromWorker{Msg: &workspacepb.ApiFromWorker_Body{Body: &workspacepb.Chunk{Data: chunk}}}); err != nil {
				break
			}
		}
		_ = s.Send(&workspacepb.ApiFromWorker{Msg: &workspacepb.ApiFromWorker_BodyEnd{BodyEnd: &workspacepb.InputEnd{}}})
	}
	_ = s.CloseSend()
	var a apiAnswer
	for {
		m, err := s.Recv()
		if err != nil {
			return a, err
		}
		switch {
		case m.GetHead() != nil:
			a.status, a.wrongReplica = int(m.GetHead().GetStatus()), m.GetHead().GetWrongReplica()
		case m.GetBody() != nil:
			if len(m.GetBody().GetData()) > workspace.ChunkSize {
				f.t.Errorf("an answer chunk of %d bytes, over 64 KB", len(m.GetBody().GetData()))
			}
			a.body = append(a.body, m.GetBody().GetData()...)
			a.chunks++
		case m.GetDone() != nil:
			a.done = m.GetDone().GetError()
			return a, nil
		}
	}
}

func apiStart(workerID, wsID string) *workspacepb.ApiStart {
	return &workspacepb.ApiStart{WorkerId: workerID, WorkspaceId: wsID, Call: workspace.ApiCallCall}
}

// attachEngine attaches the fake as a worker named id on engine, speaking
// protocol.
func (f *fakeWorker) attachEngine(id, engine string, protocol uint32) {
	f.t.Helper()
	if _, err := f.hello(&workspacepb.Hello{WorkerId: id, ProtocolVersion: protocol, Engine: engine, Capacity: 4}); err != nil {
		f.t.Fatalf("attach: %v", err)
	}
	f.heartbeat(time.Second)
}

// apiCore is a dispatcher answering Api streams with rec, the host engine
// allowed when allowHost holds.
func apiCore(t *testing.T, st *memStore, rec *recordingApi, allowHost *atomic.Bool) string {
	t.Helper()
	d, target := core(t, st, dispatch.Options{})
	d.SetApi(rec.fn, allowHost.Load)
	return target
}

// A call on a container worker reaches the function with the workspace's
// row, read from the store, and its body whole.
func TestApi_ACallReachesTheFunctionWithTheStoredRow(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("w1")))
	rec := &recordingApi{}
	target := apiCore(t, st, rec, &atomic.Bool{})
	w := dialFake(t, target, tokAcme)
	w.attachEngine("w1", workspace.EngineContainer, workspace.ProtocolVersion)
	a, err := w.api(apiStart("w1", "ws_a"), []byte(`{"tool":"Path","input":{}}`))
	if err != nil || a.status != http.StatusOK || string(a.body) != `{"ok":true}` {
		t.Fatalf("a call = %+v, %v", a, err)
	}
	if rec.rows[0].ID != "ws_a" || rec.rows[0].OwnerRunID != "run-ws_a" || rec.calls[0].Call != workspace.ApiCallCall || string(rec.calls[0].Body) != `{"tool":"Path","input":{}}` {
		t.Fatalf("the function was handed %+v, %+v", rec.rows[0], rec.calls[0])
	}
}

// On the host engine every program of the worker's user can read a
// process's environment, so the address is open to all of them (RFC IO
// §4.5): the core refuses the call unless the operator allows the host
// engine, and then only on a worker that serves one person. A personal
// worker with the opt-in is served; without it, refused, and the function
// never sees the call.
func TestApi_HostEngineRefusedWithoutOptIn(t *testing.T) {
	alice := personalID("acme", "alice", "laptop")
	st := newMemStore(readyRow("ws_a", "acme", alice))
	rec := &recordingApi{}
	allow := &atomic.Bool{}
	d, target := core(t, st, personalOn())
	d.SetApi(rec.fn, allow.Load)
	w := helloPersonal(t, target, tokPersonal, "laptop")
	waitAttached(t, d, alice)
	a, err := w.api(apiStart("laptop", "ws_a"), []byte(`{}`))
	if err != nil || a.status != http.StatusForbidden || !strings.Contains(string(a.body), dispatch.ApiHostEngine) {
		t.Fatalf("a host-engine call without the opt-in = %+v, %v; want 403 %s", a, err, dispatch.ApiHostEngine)
	}
	if rec.n() != 0 {
		t.Fatal("the function saw a refused host-engine call")
	}
	allow.Store(true)
	if a, err := w.api(apiStart("laptop", "ws_a"), []byte(`{}`)); err != nil || a.status != http.StatusOK || rec.n() != 1 {
		t.Fatalf("a personal host-engine call with the opt-in = %+v, %v (function calls %d)", a, err, rec.n())
	}
}

// A host-engine worker serving more than one person never gives the
// address, whatever the operator allows: a tenant-bound worker runs every
// user of its tenant as one OS user, so user X could read user Y's address
// from /proc/<pid>/environ and act as Y's run. A shared worker cannot attach
// on the host engine at all, and the dispatcher's own check refuses one
// that somehow did. The local worker is allowed: workspace.app's
// allow_host_engine is refused at boot and at every mint unless one
// principal can sign in (CheckWorkspaceAppHostEngine).
func TestApi_HostEngineRefusedOnAWorkerServingMoreThanOnePerson(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("w1")))
	rec := &recordingApi{}
	allow := &atomic.Bool{}
	allow.Store(true)
	target := apiCore(t, st, rec, allow)
	w := dialFake(t, target, tokAcme)
	w.attachEngine("w1", workspace.EngineHost, workspace.ProtocolVersion)
	a, err := w.api(apiStart("w1", "ws_a"), []byte(`{}`))
	if err != nil || a.status != http.StatusForbidden || !strings.Contains(string(a.body), dispatch.ApiHostEngine) {
		t.Fatalf("a tenant-bound host worker's call with the opt-in = %+v, %v; want 403 %s", a, err, dispatch.ApiHostEngine)
	}
	if rec.n() != 0 {
		t.Fatal("the function saw a call from a worker serving more than one person")
	}
	s := dialFake(t, target, tokShared)
	if _, err := s.hello(&workspacepb.Hello{WorkerId: "s1", ProtocolVersion: workspace.ProtocolVersion, Engine: workspace.EngineHost, Capacity: 4}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a shared worker on the host engine attached: %v", err)
	}
	for name, c := range map[string]struct {
		serves auth.WorkerAttach
		local  bool
		engine string
		ok     bool
	}{
		"shared host":       {auth.WorkerAttach{Shared: true}, false, workspace.EngineHost, false},
		"tenant host":       {auth.WorkerAttach{TenantID: "acme"}, false, workspace.EngineHost, false},
		"personal host":     {auth.WorkerAttach{TenantID: "acme", Personal: true, UserID: "alice"}, false, workspace.EngineHost, true},
		"local host":        {auth.WorkerAttach{TenantID: "acme"}, true, workspace.EngineHost, true},
		"local shared host": {auth.WorkerAttach{Shared: true}, true, workspace.EngineHost, false},
		"shared container":  {auth.WorkerAttach{Shared: true}, false, workspace.EngineContainer, true},
		"tenant container":  {auth.WorkerAttach{TenantID: "acme"}, false, workspace.EngineContainer, true},
	} {
		if _, ok := dispatch.ApiEngineRefusalFor(c.serves, c.local, c.engine, allow.Load); ok != c.ok {
			t.Errorf("%s: allowed %v, want %v", name, ok, c.ok)
		}
	}
}

// A worker that predates the stream is refused by name, before the function
// is asked.
func TestApi_OldWorkerProtocolIsRefused(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("old")))
	rec := &recordingApi{}
	target := apiCore(t, st, rec, &atomic.Bool{})
	w := dialFake(t, target, tokAcme)
	w.attachEngine("old", workspace.EngineContainer, workspace.ApiProtocolVersion-1)
	_, err := w.api(apiStart("old", "ws_a"), nil)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), workspace.ClassProtocolTooOld) {
		t.Fatalf("an old worker's Api stream: %v, want FailedPrecondition %s", err, workspace.ClassProtocolTooOld)
	}
	if rec.n() != 0 {
		t.Fatal("the function saw an old worker's call")
	}
}

// A call names a workspace of its own worker only: another worker's, one of
// another tenant, an unknown one, one not ready, a parked durable one and a
// principal's are all answered binding_ended alike, and never reach the
// function. A worker id the stream's token did not attach finds nothing.
func TestApi_AddressOfAnotherWorkspaceIsRefused(t *testing.T) {
	releasing := readyRow("ws_rel", "acme", acmeID("w1"))
	releasing.State = store.WorkspaceReleasing
	parked := readyRow("ws_parked", "acme", acmeID("w1"))
	parked.OwnerKind, parked.OwnerRunID, parked.Lifetime = store.WorkspaceOwnerParked, store.WorkspaceParkedKey("ws_parked"), store.WorkspaceLifetimeDurable
	principal := readyRow("ws_mcp", "acme", acmeID("w1"))
	principal.OwnerKind = store.WorkspaceOwnerPrincipal
	st := newMemStore(readyRow("ws_mine", "acme", acmeID("w1")), readyRow("ws_w2", "acme", acmeID("w2")), readyRow("ws_other", "other", otherID("w1")), releasing, parked, principal)
	rec := &recordingApi{}
	target := apiCore(t, st, rec, &atomic.Bool{})
	w1 := dialFake(t, target, tokAcme)
	w1.attachEngine("w1", workspace.EngineContainer, workspace.ProtocolVersion)
	w2 := dialFake(t, target, tokAcme)
	w2.attachEngine("w2", workspace.EngineContainer, workspace.ProtocolVersion)
	for _, id := range []string{"ws_w2", "ws_other", "ws_unknown", "ws_rel", "ws_parked", "ws_mcp"} {
		a, err := w1.api(apiStart("w1", id), []byte(`{}`))
		if err != nil || a.status != http.StatusGone || !strings.Contains(string(a.body), dispatch.ApiBindingEnded) {
			t.Errorf("%s from w1 = %+v, %v; want 410 %s", id, a, err, dispatch.ApiBindingEnded)
		}
	}
	if _, err := w1.api(apiStart("w3", "ws_mine"), nil); status.Code(err) != codes.PermissionDenied {
		t.Errorf("a worker id the token never attached: %v, want PermissionDenied", err)
	}
	other := dialFake(t, target, tokOther)
	if _, err := other.api(apiStart("w1", "ws_mine"), nil); status.Code(err) != codes.PermissionDenied {
		t.Errorf("another tenant's stream for acme's worker: %v, want PermissionDenied", err)
	}
	if _, err := w1.api(&workspacepb.ApiStart{WorkerId: "w1", WorkspaceId: "ws_mine", Call: "spawn"}, nil); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an unknown call: %v, want InvalidArgument", err)
	}
	if rec.n() != 0 {
		t.Fatalf("the function saw %d refused calls", rec.n())
	}
	if a, err := w1.api(apiStart("w1", "ws_mine"), []byte(`{}`)); err != nil || a.status != http.StatusOK {
		t.Fatalf("w1's own workspace = %+v, %v", a, err)
	}
}

// A request of up to 1 MiB of input in its envelope reaches the function
// whole across many chunks; one past the bound is refused too_large without
// the function. An answer of up to 8 MiB comes back in chunks of at most 64
// KB, whole; one past the bound is replaced by a refusal.
func TestApi_ChunkedRequestAndStreamedResultWithinBounds(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("w1")))
	rec := &recordingApi{}
	target := apiCore(t, st, rec, &atomic.Bool{})
	w := dialFake(t, target, tokAcme)
	w.attachEngine("w1", workspace.EngineContainer, workspace.ProtocolVersion)

	big := bytes.Repeat([]byte("r"), workspace.ApiMaxRequestBytes)
	if a, err := w.api(apiStart("w1", "ws_a"), big); err != nil || a.status != http.StatusOK {
		t.Fatalf("a request at the bound = %+v, %v", a, err)
	}
	if got := rec.calls[0].Body; !bytes.Equal(got, big) {
		t.Fatalf("the function got %d bytes, want %d whole", len(got), len(big))
	}
	if a, err := w.api(apiStart("w1", "ws_a"), append(big, 'x')); err != nil || a.status != http.StatusRequestEntityTooLarge || !strings.Contains(string(a.body), dispatch.ApiTooLarge) {
		t.Fatalf("a request over the bound = %+v, %v; want 413", a, err)
	}
	if rec.n() != 1 {
		t.Fatalf("the function saw an oversize request (%d calls)", rec.n())
	}

	result := bytes.Repeat([]byte("a"), 8<<20)
	rec.answer = dispatch.ApiAnswer{Status: http.StatusOK, Body: result}
	a, err := w.api(apiStart("w1", "ws_a"), []byte(`{}`))
	if err != nil || a.status != http.StatusOK || !bytes.Equal(a.body, result) || a.done != "" {
		t.Fatalf("an 8 MiB answer = status %d, %d bytes, done %q, %v", a.status, len(a.body), a.done, err)
	}
	if want := (len(result) + workspace.ChunkSize - 1) / workspace.ChunkSize; a.chunks != want {
		t.Errorf("an 8 MiB answer came in %d chunks, want %d", a.chunks, want)
	}
	rec.answer = dispatch.ApiAnswer{Status: http.StatusOK, Body: make([]byte, workspace.ApiMaxAnswerBytes+1)}
	if a, err := w.api(apiStart("w1", "ws_a"), []byte(`{}`)); err != nil || a.status != http.StatusBadGateway || len(a.body) > 1024 {
		t.Fatalf("an answer over the bound = status %d, %d bytes, %v; want a short 502", a.status, len(a.body), err)
	}
}

// A function answering wrong_replica sends only the replica's id: no status
// and no body.
func TestApi_WrongReplicaIsAnsweredWithTheReplicaAlone(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("w1")))
	rec := &recordingApi{answer: dispatch.ApiAnswer{Status: http.StatusOK, Body: []byte("x"), WrongReplica: "r2"}}
	target := apiCore(t, st, rec, &atomic.Bool{})
	w := dialFake(t, target, tokAcme)
	w.attachEngine("w1", workspace.EngineContainer, workspace.ProtocolVersion)
	a, err := w.api(apiStart("w1", "ws_a"), []byte(`{}`))
	if err != nil || a.wrongReplica != "r2" || len(a.body) != 0 {
		t.Fatalf("a wrong-replica answer = %+v, %v", a, err)
	}
}

// With no function set (workspace.app off) every call is refused, and the
// welcome names the replica the worker attached to.
func TestApi_OffRefusesAndTheWelcomeNamesTheReplica(t *testing.T) {
	st := newMemStore(readyRow("ws_a", "acme", acmeID("w1")))
	_, target := core(t, st, dispatch.Options{ReplicaID: "r1"})
	w := dialFake(t, target, tokAcme)
	ctl, err := w.hello(&workspacepb.Hello{WorkerId: "w1", ProtocolVersion: workspace.ProtocolVersion, Engine: workspace.EngineContainer, Capacity: 4})
	if err != nil || ctl.GetWelcome().GetReplicaId() != "r1" {
		t.Fatalf("welcome = %v, %v; want replica r1", ctl, err)
	}
	w.heartbeat(time.Second)
	a, err := w.api(apiStart("w1", "ws_a"), []byte(`{}`))
	if err != nil || a.status != http.StatusForbidden || !strings.Contains(string(a.body), dispatch.ApiOff) {
		t.Fatalf("a call with the app off = %+v, %v", a, err)
	}
}

// ApiOffered gives no address where every call would be refused: before
// SetApi, on an unknown worker, and on a host worker serving more than one
// person; a container worker is offered it.
func TestApi_OfferedOnlyWhereACallWouldBeServed(t *testing.T) {
	st := newMemStore()
	d, target := core(t, st, dispatch.Options{})
	host := dialFake(t, target, tokAcme)
	host.attachEngine("h1", workspace.EngineHost, workspace.ProtocolVersion)
	ctr := dialFake(t, target, tokAcme)
	ctr.attachEngine("c1", workspace.EngineContainer, workspace.ProtocolVersion)
	if d.ApiOffered(acmeID("c1")) {
		t.Error("offered before SetApi")
	}
	allow := func() bool { return true }
	d.SetApi((&recordingApi{}).fn, allow)
	if !d.ApiOffered(acmeID("c1")) {
		t.Error("a container worker was not offered the address")
	}
	if d.ApiOffered(acmeID("h1")) {
		t.Error("a tenant-bound host worker was offered the address with the opt-in")
	}
	if d.ApiOffered(acmeID("nope")) {
		t.Error("an unknown worker was offered the address")
	}
}
