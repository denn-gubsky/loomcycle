package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// ApiCall is one call a workspace's program made on its app address (RFC IO
// §4.1, §4.2), as its worker described it: the call and its body. It names
// no run: the function resolves the run from the row.
type ApiCall struct {
	// Call is workspace.ApiCallCall or workspace.ApiCallSelf.
	Call string
	// Body is a call's request body, at most workspace.ApiMaxRequestBytes.
	Body []byte
}

// ApiAnswer is a call's answer, as the program's HTTP answer.
type ApiAnswer struct {
	Status int
	Body   []byte
	// RetryAfter is the seconds a 429 says to wait; 0 for none.
	RetryAfter int
	// WrongReplica is set when the run the call acts as runs on another
	// replica: that replica's id. Status and Body are then unused, and the
	// worker sends the call again there.
	WrongReplica string
}

// ApiFunc answers one call of a workspace's program. row is the
// workspace's row as the store holds it, read here and never taken from the
// worker: its owning run is who the call acts as. A refusal is an answer like
// any other.
type ApiFunc func(ctx context.Context, row store.WorkspaceRow, call ApiCall) ApiAnswer

// SetApi sets what answers the workers' Api streams, and how the operator's
// workspace.app.allow_host_engine is read (per call, so a config reload
// takes effect at the next call). Called once at boot, only when
// workspace.app is on; until then, and when never called, every call is
// refused.
func (d *Dispatcher) SetApi(f ApiFunc, allowHostEngine func() bool) {
	d.apiHost.Store(&allowHostEngine)
	d.api.Store(&f)
}

// apiAnswerJSON is a refusal of the dispatcher's own, in the shape the
// function answers one.
func apiAnswerJSON(code int, class, detail string) ApiAnswer {
	b, _ := json.Marshal(map[string]string{"error": class, "detail": detail})
	return ApiAnswer{Status: code, Body: b}
}

// The refusals the dispatcher answers itself.
const (
	// ApiOff: this runtime serves no app address (workspace.app is off).
	ApiOff = "app_off"
	// ApiHostEngine: the worker runs the host engine, where any program of
	// its user could read the address, and the operator did not allow it,
	// or the worker serves more than one tenant.
	ApiHostEngine = "app_host_engine"
	// ApiBindingEnded: the workspace is not one whose program may call (not
	// ready, parked, released, a principal's, on another worker). Named as
	// the binding's end is, so a worker learns nothing of rows not its own.
	ApiBindingEnded = "binding_ended"
	// ApiTooLarge: the request is over workspace.ApiMaxRequestBytes.
	ApiTooLarge = "too_large"
)

// apiBodyEnded is a request body that ended before InputEnd.
var apiBodyEnded = errors.New("the worker's request stream ended before its body did")

// Api serves one Api stream: one call of a workspace's program, through its
// worker.
//
// The stream is accepted exactly as an Egress stream is: only from the
// principal that attached the worker id it names, of a protocol that has the
// stream. The workspace must be a ready row on that worker held by a run;
// who the call acts as is that run, which the function resolves. A worker on
// the host engine is refused unless the operator allows it, and never when
// it serves more than one tenant.
func (d *Dispatcher) Api(stream workspacepb.WorkspaceService_ApiServer) error {
	outcome := "refused"
	defer func() { d.count("api", outcome) }()
	owner, _, _, firstFrame, err := d.openStream(stream.Context(), "api")
	if err != nil {
		return err
	}
	defer firstFrame()
	first, err := recvFirst(stream.Context(), d, "api", stream.Recv)
	firstFrame()
	if err != nil {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "the first Api frame must be ApiStart")
	}
	if !workspace.ValidID(start.GetWorkspaceId()) {
		return status.Error(codes.InvalidArgument, "a malformed workspace id")
	}
	if c := start.GetCall(); c != workspace.ApiCallCall && c != workspace.ApiCallSelf {
		return status.Error(codes.InvalidArgument, "an Api call is call or self")
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	d.mu.Lock()
	// The id is built from what this stream's own token grants: a stream
	// naming a worker another principal attached finds nothing.
	w := d.workers[owner+"/"+start.GetWorkerId()]
	if w == nil {
		d.mu.Unlock()
		return status.Error(codes.PermissionDenied, "no worker this token grants is attached under that id")
	}
	// Bounded as the worker's requests out are, counted apart: each call
	// holds a stream and a goroutine, a body's receive a second one.
	if limit := w.egressLimit(); w.apiLive >= limit {
		d.refuseLocked("api", "over_limit")
		d.mu.Unlock()
		return status.Errorf(codes.ResourceExhausted, "the worker already has %d app calls in flight, its bound; this one is refused", limit)
	}
	w.apiLive++
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		w.apiLive--
		d.mu.Unlock()
	}()
	select {
	case <-w.lost:
		return status.Error(codes.PermissionDenied, "the worker is no longer attached")
	default:
	}
	// A worker that predates the stream never gave a process the address:
	// one that opens it is refused by name.
	if w.protocol < workspace.ApiProtocolVersion {
		return status.Errorf(codes.FailedPrecondition, "%s: the worker speaks workspace protocol %d; the app address needs %d", workspace.ClassProtocolTooOld, w.protocol, workspace.ApiProtocolVersion)
	}
	// A worker lost mid-call ends the call.
	safego.Go(ctx, "workspace.dispatch.api-lost", func() {
		select {
		case <-w.lost:
			cancel()
		case <-ctx.Done():
		}
	})
	f := d.api.Load()
	if f == nil {
		return sendApiAnswer(stream, apiAnswerJSON(http.StatusForbidden, ApiOff, "this runtime serves no app address (workspace.app is off)"))
	}
	if refusal, ok := d.apiEngineRefusal(w); !ok {
		return sendApiAnswer(stream, refusal)
	}
	body, tooBig, err := receiveApiBody(stream, start.GetHasBody())
	if err != nil {
		if ctx.Err() != nil {
			outcome = "cancelled"
			return ctx.Err()
		}
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if tooBig {
		return sendApiAnswer(stream, apiAnswerJSON(http.StatusRequestEntityTooLarge, ApiTooLarge, "a call's request is at most 1 MiB"))
	}
	row, ok, err := d.apiRow(ctx, w, start.GetWorkspaceId())
	if err != nil {
		return err
	}
	if !ok {
		return sendApiAnswer(stream, apiAnswerJSON(http.StatusGone, ApiBindingEnded, "no workspace of that id whose program may call the runtime is on this worker"))
	}
	ans := (*f)(ctx, row, ApiCall{Call: start.GetCall(), Body: body})
	if ctx.Err() != nil {
		outcome = "cancelled"
		return ctx.Err()
	}
	switch {
	case ans.WrongReplica != "":
		outcome = "wrong_replica"
	case ans.Status >= 500:
		outcome = "failed"
	case ans.Status < 400:
		outcome = "ok"
	}
	if err := sendApiAnswer(stream, ans); err != nil {
		outcome = "cancelled"
		return err
	}
	return nil
}

// apiEngineRefusal refuses the app address on a worker whose engine is no
// boundary (RFC IO §4.5): on the host engine every program of the worker's
// OS user can read a process's environment (/proc/<pid>/environ) and reach
// its loopback, so the address is open to all of them. The operator of a
// single-person install may allow it, and then only on a worker that serves
// one person: a personal worker (one user of one tenant), or the local
// worker, which allow_host_engine already holds to an install where one
// principal can sign in (CheckWorkspaceAppHostEngine, at boot and at every
// mint). A tenant-bound worker serves every user of its tenant as one OS
// user, and a shared worker every tenant: never, whatever the operator says.
func (d *Dispatcher) apiEngineRefusal(w *worker) (ApiAnswer, bool) {
	if workspace.EngineRank(w.engine) > workspace.EngineRank(workspace.EngineHost) {
		return ApiAnswer{}, true
	}
	if !hostEngineOnePerson(w.serves, w.local) {
		return apiAnswerJSON(http.StatusForbidden, ApiHostEngine, "a host-engine worker serving more than one person gives no app address; run workspaces on the container engine"), false
	}
	allow := d.apiHost.Load()
	if allow == nil || *allow == nil || !(*allow)() {
		return apiAnswerJSON(http.StatusForbidden, ApiHostEngine, "the app address is offered on the container engine only (workspace.app.allow_host_engine is off)"), false
	}
	return ApiAnswer{}, true
}

// hostEngineOnePerson reports whether a host-engine worker serving as serves
// says (the local worker when local) serves one person.
func hostEngineOnePerson(serves auth.WorkerAttach, local bool) bool {
	if serves.Shared {
		return false
	}
	return serves.Personal || local
}

// apiRow is the row of workspace id on worker w whose program may call: ready,
// held by a run, on w, of a tenant and user w serves. ok false for any other,
// alike, so a worker learns nothing of rows not its own.
func (d *Dispatcher) apiRow(ctx context.Context, w *worker, id string) (store.WorkspaceRow, bool, error) {
	st := d.store()
	if st == nil {
		return store.WorkspaceRow{}, false, status.Error(codes.Unavailable, "the runtime is starting")
	}
	rows, err := st.WorkspaceListByWorker(ctx, w.id, store.WorkspaceReady)
	if err != nil {
		return store.WorkspaceRow{}, false, status.Error(codes.Unavailable, "the runtime could not read the workspace")
	}
	for _, r := range rows {
		// The query asks for both already; checked again so a store that
		// ever answered wider cannot hand one worker another's workspace.
		// Only a run's workspace has a program that acts as a run: a
		// principal's (RFC GW D35, out of scope, RFC IO Q9) and a parked
		// durable one are held by none.
		if r.ID == id && r.WorkerID == w.id && r.State == store.WorkspaceReady && runOwned(r) && w.servesUser(r.TenantID, r.UserID) {
			return r, true, nil
		}
	}
	return store.WorkspaceRow{}, false, nil
}

// runOwned reports whether a run holds r's pin: an empty kind is a run's,
// as the store writes it.
func runOwned(r store.WorkspaceRow) bool {
	return slices.Contains([]string{"", store.WorkspaceOwnerRun}, r.OwnerKind) && r.OwnerRunID != ""
}

// receiveApiBody reads the request body's chunks until InputEnd, at most
// workspace.ApiMaxRequestBytes; tooBig reports one past it (the rest is not
// read: the answer ends the stream).
func receiveApiBody(stream workspacepb.WorkspaceService_ApiServer, has bool) (body []byte, tooBig bool, err error) {
	if !has {
		return nil, false, nil
	}
	for {
		m, err := stream.Recv()
		if err != nil {
			return nil, false, apiBodyEnded
		}
		switch {
		case m.GetBody() != nil:
			data := m.GetBody().GetData()
			if len(data) > workspace.ChunkSize {
				return nil, false, errors.New("a request body chunk over 64 KB")
			}
			if len(body)+len(data) > workspace.ApiMaxRequestBytes {
				return nil, true, nil
			}
			body = append(body, data...)
		case m.GetBodyEnd() != nil:
			return body, false, nil
		default:
			return nil, false, errors.New("an unexpected frame in a request body")
		}
	}
}

// sendApiAnswer sends ans: its head, its body in chunks of at most 64 KB, and
// ApiDone. A wrong_replica answer is its head and ApiDone alone. A body over
// workspace.ApiMaxAnswerBytes is replaced by a refusal: the function bounds
// a result before this, so it is a fault, never passed on.
func sendApiAnswer(stream workspacepb.WorkspaceService_ApiServer, ans ApiAnswer) error {
	if ans.WrongReplica != "" {
		ans = ApiAnswer{WrongReplica: ans.WrongReplica}
	} else if len(ans.Body) > workspace.ApiMaxAnswerBytes {
		ans = apiAnswerJSON(http.StatusBadGateway, "app_call_failed", "the runtime's answer is over the app address's bound")
	}
	code := ans.Status
	if ans.WrongReplica == "" && (code < 100 || code > 599) {
		code = http.StatusBadGateway
	}
	retry := uint32(0)
	if ans.RetryAfter > 0 {
		retry = uint32(ans.RetryAfter) // #nosec G115 -- a few seconds, set by the core
	}
	if err := stream.Send(&workspacepb.ApiToWorker{Msg: &workspacepb.ApiToWorker_Head{Head: &workspacepb.ApiHead{
		Status: int32(code), WrongReplica: ans.WrongReplica, RetryAfterS: retry, // #nosec G115 -- an HTTP status
	}}}); err != nil {
		return err
	}
	for off := 0; off < len(ans.Body); off += workspace.ChunkSize {
		// A buffer of its own for every chunk: gRPC may still hold the
		// previous one (RFC GW §8, spike B).
		chunk := append([]byte(nil), ans.Body[off:min(off+workspace.ChunkSize, len(ans.Body))]...)
		if err := stream.Send(&workspacepb.ApiToWorker{Msg: &workspacepb.ApiToWorker_Body{Body: &workspacepb.Chunk{Data: chunk}}}); err != nil {
			return err
		}
	}
	return stream.Send(&workspacepb.ApiToWorker{Msg: &workspacepb.ApiToWorker_Done{Done: &workspacepb.ApiDone{}}})
}

// ApiOffered reports whether a process on attached worker id would be
// served at its app address: the Api streams are answered (SetApi) and the
// worker's engine passes apiEngineRefusal. The bookkeeping asks it before it
// sets OpStart.api, so no address is given where every call would be
// refused. A worker not attached is offered nothing.
func (d *Dispatcher) ApiOffered(id string) bool {
	if f := d.api.Load(); f == nil || *f == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.workers[id]
	if w == nil {
		return false
	}
	_, ok := d.apiEngineRefusal(w)
	return ok
}
