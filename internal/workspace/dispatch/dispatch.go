// Package dispatch is the core's side of the workspace workers (RFC GW §8):
// the WorkspaceService workers attach to on the worker endpoint, the registry
// of attached workers, each worker's pool of idle Op streams, placement, and
// Do, which runs one op on a worker.
//
// A worker authenticates with an operator token holding only workers:attach
// (auth.WorkerAttachment). Its id here is what its token grants (its tenant,
// or "shared") joined to the id it declares, so two tenants' workers never
// share an id, a rotated token's worker keeps its id, and an Op stream is
// accepted only when its own token grants that same id. The store's
// worker-keyed queries are not tenant-scoped; this keying is what makes them
// safe to use.
//
// The worker the runtime starts as its own child (workspace.mode local)
// attaches on a private Unix socket with a per-boot token instead
// (RegisterLocal); its id is "local:<tenant>/<id>".
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/toolchainname"
	"github.com/denn-gubsky/loomcycle/internal/workerid"
	"github.com/denn-gubsky/loomcycle/internal/workerlink"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// Defaults for Options left zero, and bounds on what a worker declares.
const (
	DefaultHeartbeatTimeout = 15 * time.Second
	DefaultStreamWait       = 30 * time.Second
	DefaultMaxOutput        = 8 << 20
	// DefaultRecheckEvery is how often an attached worker's bearer is
	// resolved and decided again, so a revoked, rotated or re-bound token
	// stops serving within it rather than when the connection next drops.
	DefaultRecheckEvery = 60 * time.Second
	// maxDeclaredID bounds the id a worker declares.
	maxDeclaredID = 128
	// maxCapacity bounds the workspaces a worker may say it holds at most.
	maxCapacity = 10000
	// maxHeld bounds the held_workspaces list of a Hello.
	maxHeld = 10000
	// maxListed bounds the toolchains and labels of a Hello.
	maxListed = 64
	// lowWater is the idle streams under which the core asks a worker for
	// more; refill is how many it asks for at once.
	lowWater = 2
	refill   = 4
	// maxFreeRetries bounds the retries of an op whose stream went away
	// before anything of the op reached the worker.
	maxFreeRetries = 3
	// maxDetail bounds a worker's error_detail.
	maxDetail = 1024

	// workerDefaultIdle and workerMaxIdle are the idle Op streams a worker
	// keeps by default and at most (worker.DefaultIdleStreams,
	// worker.MaxIdleStreams; a test holds them equal): a Hello naming none,
	// from an older worker, keeps the default.
	workerDefaultIdle = 16
	workerMaxIdle     = 32
	// opStreamSlack is the idle Op streams a worker may hold past what it
	// declared and the core asked for: a stream that reopens while a refill
	// is on its way. Past it a new stream is refused (review finding G-1).
	opStreamSlack = 8
	// A worker's requests out held at once: egressPerWorkspace for each
	// workspace it may hold, within minEgress and maxEgress.
	egressPerWorkspace = 16
	minEgress          = 64
	maxEgress          = 512
	// maxPendingPerGrant bounds the streams of one token grant that have
	// authenticated and not yet sent their first frame, the only state in
	// which a stream is held before the core knows its worker.
	maxPendingPerGrant = 256
	// DefaultFirstFrameWait bounds how long a stream may hold its grant's
	// pending place before its first frame. A worker sends Hello, Ready or
	// EgressStart as soon as the stream opens.
	DefaultFirstFrameWait = 10 * time.Second
	// attachBurst attaches of one grant may come at once; after them, one
	// per attachEvery. A worker attaches once per connection and retries a
	// refused attach with backoff, so only a token used to churn attaches
	// (each reconciles the worker's rows against the store) meets it.
	attachBurst = 20
	attachEvery = time.Second
	// maxPaced bounds the grants whose attach pace is kept.
	maxPaced = 1024
	// DefaultOpDeadlineSlack is how far past an op's own timeout the core
	// waits for the worker's answer before it ends the op itself (review
	// finding G-5): the worker's kill and report of a timed-out command.
	DefaultOpDeadlineSlack = 30 * time.Second
)

// Resolver resolves a bearer to the principal it stands for, as the API's
// transports do; (_, false) for an unknown, expired or retired token.
type Resolver func(ctx context.Context, bearer string) (auth.Principal, bool)

// Store is what the dispatcher reads and writes of the workspaces table.
type Store interface {
	WorkspaceListByWorker(ctx context.Context, workerID string, states ...store.WorkspaceState) ([]store.WorkspaceRow, error)
	WorkspaceDelete(ctx context.Context, tenantID, id string) (bool, error)
	WorkspaceCountActiveByWorker(ctx context.Context, workerID string) (int, error)
	WorkspaceSetState(ctx context.Context, tenantID, id string, from, to store.WorkspaceState) (bool, error)
	// GetRun reads a lost workspace's owner run at reconciliation.
	GetRun(ctx context.Context, runID string) (store.Run, error)
	// WorkspaceTouchByWorker marks a worker's active rows as seen, so the
	// sweeper, on whichever replica, does not mark them lost.
	WorkspaceTouchByWorker(ctx context.Context, workerID string) (int, error)
}

// Options configure a Dispatcher.
type Options struct {
	// BuildVersion is this binary's version; a worker of another build is
	// admitted with a warning.
	BuildVersion string
	// HeartbeatTimeout drops a worker that has sent nothing for this long.
	HeartbeatTimeout time.Duration
	// StreamWait is the longest an op waits for one of its worker's idle
	// streams.
	StreamWait time.Duration
	// MaxOutput bounds the output of an op that names no bound of its own.
	MaxOutput int64
	// RecheckEvery is how often an attached worker's token is checked
	// again; zero is DefaultRecheckEvery. A test seam, not a setting.
	RecheckEvery time.Duration
	// LocalToken is the per-boot token of the worker the runtime starts as
	// its own child (workspace.mode local). It is accepted only on a stream
	// a RegisterLocal server serves, the runtime's private Unix socket, and
	// refused everywhere else; empty when there is no local worker.
	LocalToken string
	// LocalTenant is the one tenant the local worker serves
	// (workspace.local.tenant).
	LocalTenant string
	// PersonalWorkers reports whether workspace.personal_workers is on (RFC
	// GW P13), read at every attach and recheck, so turning it off detaches
	// every personal worker within one check. Nil is off.
	PersonalWorkers func() bool
	// OpDeadlineSlack is how far past an op's own timeout the core waits for
	// its answer; zero is DefaultOpDeadlineSlack. A test seam, not a setting.
	OpDeadlineSlack time.Duration
	// FirstFrameWait is how long an Attach, Op or Egress stream may take to
	// send its first frame; zero is DefaultFirstFrameWait. A test seam, not
	// a setting.
	FirstFrameWait time.Duration
	// ReplicaID is this replica's id (LOOMCYCLE_REPLICA_ID), told to each
	// worker at attach so it can send an app call to the replica that runs
	// the call's run (RFC IO Q-A). Empty on a single instance.
	ReplicaID string
	Logger    *slog.Logger
}

// Dispatcher is the workspace worker service and the registry behind it.
type Dispatcher struct {
	workspacepb.UnimplementedWorkspaceServiceServer

	opt Options
	log *slog.Logger
	// onLost is told of each row reconciliation marks lost (SetOnLost).
	onLost func(context.Context, store.WorkspaceRow)
	// onReady is told of each lost row reconciliation put back in service
	// (SetOnReady).
	onReady func(context.Context, store.WorkspaceRow)
	// deps are the store and the token resolver, set by Activate.
	deps atomic.Pointer[deps]
	// guard limits wrong bearers by client address (SetGuard); nil
	// limits nothing.
	guard atomic.Pointer[bearerGuard]
	// egress answers the Egress streams (SetEgress); nil refuses them.
	egress atomic.Pointer[EgressFunc]
	git    atomic.Pointer[GitEgressFunc]
	// surface answers a program's posts to its surface's data (SetSurfacePost);
	// nil refuses them.
	surface atomic.Pointer[EgressFunc]
	// link answers the Link streams (SetLink); nil refuses them.
	link atomic.Pointer[LinkFunc]
	// api answers the Api streams (SetApi); nil refuses them. apiHost
	// reads workspace.app.allow_host_engine.
	api     atomic.Pointer[ApiFunc]
	apiHost atomic.Pointer[func() bool]

	mu      sync.Mutex
	srv     *grpc.Server
	workers map[string]*worker
	ops     map[string]uint64
	deaths  uint64
	// outBytes counts the output bytes received, by op label.
	outBytes map[string]uint64
	// pending counts, by grant, the streams yet to send their first frame.
	pending map[string]int
	// refused counts the streams refused at a bound, by "stream/reason".
	refused map[string]uint64
	// paced is each grant's attach allowance.
	paced map[string]*pace
}

// pace is a grant's attach allowance: tokens refill one per attachEvery up
// to attachBurst.
type pace struct {
	tokens float64
	at     time.Time
}

// worker is one attached worker, as its Hello described it.
type worker struct {
	id       string // the core's id: the token's identity and the declared id
	declared string
	serves   auth.WorkerAttach
	// local is the runtime's own child, attached on its private socket.
	local  bool
	engine string
	// protocol is the version the worker attached with.
	protocol uint32
	tools    map[string]bool
	labels   []string
	capacity int
	// idleDeclared is the idle Op streams the worker said it keeps.
	idleDeclared int
	// ctl queues control messages for the Attach stream's one sender.
	ctl chan *workspacepb.CoreControl
	// lost is closed when the worker detaches.
	lost chan struct{}
	// gone is the error an op in flight fails with once lost is closed:
	// ErrWorkerLost, or ErrWorkerRevoked when its token stopped holding.
	// Set under Dispatcher.mu before lost closes.
	gone *OpError

	// Under Dispatcher.mu.
	idle      []*opStream // oldest first
	waiters   []chan *opStream
	inFlight  int
	diedMidOp bool // an op's stream broke before its answer
	requested int  // streams asked for with OpenStreams, not yet arrived
	// egressLive is the Egress streams being served.
	egressLive int
	// linkLive is the Link calls being served.
	linkLive int
	// apiLive is the Api calls being served.
	apiLive int
	// pending are the releasing rows a Remove named, awaiting Removed.
	pending map[string]store.WorkspaceRow
	// streams are every Op stream of the worker, idle or busy, so a detach
	// can end them all.
	streams map[*opStream]struct{}
}

// opStream is one Op stream: idle until an op is handed to it.
type opStream struct {
	w *worker
	// ops is buffered 1, so handing an op never blocks. nil tells a
	// handler whose stream already ended that it was given back unused.
	ops    chan *op
	taken  bool
	ctx    context.Context
	cancel context.CancelFunc
}

// bearerGuard is the limit on wrong bearers and how a call's address is read.
type bearerGuard struct {
	guard    *authguard.Guard
	clientIP func(peer netip.Addr, header func(name string) []string) net.IP
}

type deps struct {
	store   Store
	resolve Resolver
}

// New builds a dispatcher. It answers every worker Unavailable until
// Activate.
func New(opt Options) *Dispatcher {
	if opt.RecheckEvery <= 0 {
		opt.RecheckEvery = DefaultRecheckEvery
	}
	if opt.HeartbeatTimeout <= 0 {
		opt.HeartbeatTimeout = DefaultHeartbeatTimeout
	}
	if opt.StreamWait <= 0 {
		opt.StreamWait = DefaultStreamWait
	}
	if opt.MaxOutput <= 0 {
		opt.MaxOutput = DefaultMaxOutput
	}
	if opt.OpDeadlineSlack <= 0 {
		opt.OpDeadlineSlack = DefaultOpDeadlineSlack
	}
	if opt.FirstFrameWait <= 0 {
		opt.FirstFrameWait = DefaultFirstFrameWait
	}
	log := opt.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Dispatcher{opt: opt, log: log.With("component", "workspace-dispatcher"),
		workers: map[string]*worker{}, ops: map[string]uint64{},
		pending: map[string]int{}, refused: map[string]uint64{}, paced: map[string]*pace{}}
}

// Activate gives the dispatcher the store and the way a worker's bearer is
// resolved. The runtime builds the worker endpoint before the store and the
// server that resolves tokens exist, so it activates the dispatcher once they
// do; until then an attach is answered Unavailable and the worker tries
// again.
func (d *Dispatcher) Activate(st Store, r Resolver) { d.deps.Store(&deps{store: st, resolve: r}) }

// SetGuard limits wrong bearers on the network endpoint by client
// address; clientIP names the client of a call from its peer and metadata.
func (d *Dispatcher) SetGuard(g *authguard.Guard, clientIP func(peer netip.Addr, header func(name string) []string) net.IP) {
	d.guard.Store(&bearerGuard{guard: g, clientIP: clientIP})
}

// source is the call's client address, "" when it has none.
func (g *bearerGuard) source(ctx context.Context, md metadata.MD) string {
	pr, ok := peer.FromContext(ctx)
	if !ok || pr.Addr == nil {
		return ""
	}
	ap, err := netip.ParseAddrPort(pr.Addr.String())
	if err != nil {
		return ""
	}
	if ip := g.clientIP(ap.Addr(), md.Get); ip != nil {
		return ip.String()
	}
	return ""
}

// errUnverified is the one answer to a bearer that cannot be verified, is a
// hand-set secret that may not attach, or comes from a blocked address, so
// a guesser cannot tell them apart. It is retried by a worker.
func errUnverified() error {
	return status.Error(codes.Unavailable, "the runtime could not verify this worker's token")
}

// bearerRefusal is an authorize error that depends on what the bearer is: one
// that resolves to nothing, or to a principal that may not attach.
type bearerRefusal struct{ error }

// GRPCStatus keeps the wrapped error's code and message on the wire.
func (r bearerRefusal) GRPCStatus() *status.Status { return status.Convert(r.error) }

// store is the activated store; nil before Activate.
func (d *Dispatcher) store() Store {
	if dp := d.deps.Load(); dp != nil {
		return dp.store
	}
	return nil
}

// Register adds the workspace service to srv, the worker endpoint's server.
func (d *Dispatcher) Register(srv grpc.ServiceRegistrar) {
	workspacepb.RegisterWorkspaceServiceServer(srv, d)
}

// RegisterLocal adds the workspace service to srv, the server of the
// runtime's private socket, for the local worker alone: every stream it
// serves is authenticated against LocalToken, never the token resolver.
func (d *Dispatcher) RegisterLocal(srv grpc.ServiceRegistrar) {
	workspacepb.RegisterWorkspaceServiceServer(srv, localService{d: d})
}

// localKey marks the context of a stream the private socket serves. Only
// localService sets it, and only RegisterLocal registers localService, so a
// stream from the network endpoint can never carry it.
type localKey struct{}

func isLocal(ctx context.Context) bool { return ctx.Value(localKey{}) != nil }

// localService is the workspace service on the private socket: the
// dispatcher's own, each stream's context marked as local.
type localService struct {
	workspacepb.UnimplementedWorkspaceServiceServer
	d *Dispatcher
}

func (l localService) Attach(s workspacepb.WorkspaceService_AttachServer) error {
	return l.d.Attach(localAttach{s, context.WithValue(s.Context(), localKey{}, true)})
}

func (l localService) Op(s workspacepb.WorkspaceService_OpServer) error {
	return l.d.Op(localOp{s, context.WithValue(s.Context(), localKey{}, true)})
}

func (l localService) Egress(s workspacepb.WorkspaceService_EgressServer) error {
	return l.d.Egress(localEgress{s, context.WithValue(s.Context(), localKey{}, true)})
}

func (l localService) Link(s workspacepb.WorkspaceService_LinkServer) error {
	return l.d.Link(localLink{s, context.WithValue(s.Context(), localKey{}, true)})
}

func (l localService) Api(s workspacepb.WorkspaceService_ApiServer) error {
	return l.d.Api(localApi{s, context.WithValue(s.Context(), localKey{}, true)})
}

type localApi struct {
	workspacepb.WorkspaceService_ApiServer
	ctx context.Context
}

func (s localApi) Context() context.Context { return s.ctx }

type localLink struct {
	workspacepb.WorkspaceService_LinkServer
	ctx context.Context
}

func (s localLink) Context() context.Context { return s.ctx }

type localEgress struct {
	workspacepb.WorkspaceService_EgressServer
	ctx context.Context
}

func (s localEgress) Context() context.Context { return s.ctx }

type localAttach struct {
	workspacepb.WorkspaceService_AttachServer
	ctx context.Context
}

func (s localAttach) Context() context.Context { return s.ctx }

type localOp struct {
	workspacepb.WorkspaceService_OpServer
	ctx context.Context
}

func (s localOp) Context() context.Context { return s.ctx }

// Serve serves the workspace service alone on l, on a server of its own
// built as the runtime builds the endpoint's, until Stop: for tests and
// harnesses.
func (d *Dispatcher) Serve(l net.Listener) error {
	d.mu.Lock()
	if d.srv == nil {
		d.srv = grpc.NewServer(workerlink.ServerOptions()...)
		d.Register(d.srv)
	}
	srv := d.srv
	d.mu.Unlock()
	return srv.Serve(l)
}

// Stop ends every stream and the listener of a Serve.
func (d *Dispatcher) Stop() {
	d.mu.Lock()
	srv := d.srv
	d.mu.Unlock()
	if srv != nil {
		srv.Stop()
	}
}

// authenticate resolves the stream's bearer and decides whether it may
// attach a workspace worker. owner is what the token grants (grantKey), the
// prefix of every id its workers get.
func (d *Dispatcher) authenticate(ctx context.Context) (owner string, att auth.WorkerAttach, bearer string, err error) {
	md, _ := metadata.FromIncomingContext(ctx)
	vals := md.Get(workspace.MDAuthorization)
	const pfx = "Bearer "
	if len(vals) != 1 || len(vals[0]) <= len(pfx) || !strings.EqualFold(vals[0][:len(pfx)], pfx) {
		return "", att, "", status.Error(codes.Unauthenticated, "missing bearer token")
	}
	bearer = vals[0][len(pfx):]
	// The guard is for the network endpoint. The recheck of an attached worker
	// (stillAuthorized) does not come this way.
	if isLocal(ctx) {
		owner, att, err = d.authorize(ctx, bearer)
		return owner, att, bearer, err
	}
	try := authguard.Attempt{Surface: authguard.SurfaceWorker, Credential: bearer}
	var guard *authguard.Guard
	if g := d.guard.Load(); g != nil {
		try.Source, guard = g.source(ctx, md), g.guard
	}
	if guard.Before(ctx, &try) == authguard.Refuse {
		return "", att, "", errUnverified()
	}
	owner, att, err = d.authorize(ctx, bearer)
	var refusal bearerRefusal
	refused := errors.As(err, &refusal)
	guard.After(ctx, &try, !refused)
	// A bearer of a minted token's form may be told why it is refused: it
	// cannot be guessed.
	if refused && !auth.LooksMinted(bearer) {
		// Counted and answered alike whether the secret is unknown or real
		// and may not attach: the difference would confirm a guess. The
		// operator finds the reason here.
		if status.Code(refusal.error) == codes.PermissionDenied {
			d.log.WarnContext(ctx, "a hand-set secret may not attach a worker", "err", status.Convert(refusal.error).Message())
		}
		err = errUnverified()
	}
	return owner, att, bearer, err
}

// openStream authenticates a stream of the worker service and holds it as
// pending, one of its grant's streams yet to send a first frame, until
// firstFrame is called (the handler defers it as well). Before its first
// frame a stream names no worker, so no worker's bound holds it; this one
// does. Every handler of the service opens its stream through here, which a
// census test holds them to.
func (d *Dispatcher) openStream(ctx context.Context, stream string) (owner string, att auth.WorkerAttach, bearer string, firstFrame func(), err error) {
	owner, att, bearer, err = d.authenticate(ctx)
	if err != nil {
		return "", att, "", nil, err
	}
	d.mu.Lock()
	if d.pending[owner] >= maxPendingPerGrant {
		d.refuseLocked(stream, "pending")
		d.mu.Unlock()
		return "", att, "", nil, status.Errorf(codes.ResourceExhausted, "this worker token already has %d streams that sent no first frame; no more are held", maxPendingPerGrant)
	}
	d.pending[owner]++
	d.mu.Unlock()
	var once sync.Once
	return owner, att, bearer, func() {
		once.Do(func() {
			d.mu.Lock()
			if d.pending[owner]--; d.pending[owner] <= 0 {
				delete(d.pending, owner)
			}
			d.mu.Unlock()
		})
	}, nil
}

// recvFirst receives a stream opened through openStream its first frame,
// ending the stream when none comes within FirstFrameWait: without it a
// stream that sends nothing keeps its grant's pending place for good, and
// maxPendingPerGrant of them refuse every new stream of the grant's own
// workers. The handler's deferred release gives the place back.
func recvFirst[T any](ctx context.Context, d *Dispatcher, stream string, recv func() (T, error)) (T, error) {
	type frame struct {
		f   T
		err error
	}
	got := make(chan frame, 1) // buffered: a receive that ends after the deadline never blocks
	safego.Go(ctx, "workspace.dispatch.first_frame", func() {
		f, err := recv()
		got <- frame{f, err}
	})
	t := time.NewTimer(d.opt.FirstFrameWait)
	defer t.Stop()
	var zero T
	select {
	case fr := <-got:
		return fr.f, fr.err
	case <-t.C:
		// Returning ends the stream, which ends the receive above.
		d.mu.Lock()
		d.refuseLocked(stream, "no_first_frame")
		d.mu.Unlock()
		return zero, status.Errorf(codes.DeadlineExceeded, "no first frame within %s", d.opt.FirstFrameWait)
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// refuseLocked counts a stream refused at a bound.
func (d *Dispatcher) refuseLocked(stream, reason string) { d.refused[stream+"/"+reason]++ }

// attachAllowedLocked takes one attach from owner's allowance, or reports
// that it has none left.
func (d *Dispatcher) attachAllowedLocked(owner string, now time.Time) bool {
	refill := func(p *pace) {
		p.tokens = min(attachBurst, p.tokens+float64(now.Sub(p.at))/float64(attachEvery))
		p.at = now
	}
	p := d.paced[owner]
	if p == nil {
		if len(d.paced) >= maxPaced {
			// A full allowance is what a new grant gets anyway: dropping
			// those keeps the map to the grants attaching now.
			for k, q := range d.paced {
				if refill(q); q.tokens >= attachBurst {
					delete(d.paced, k)
				}
			}
		}
		p = &pace{tokens: attachBurst, at: now}
		d.paced[owner] = p
	}
	refill(p)
	if p.tokens < 1 {
		return false
	}
	p.tokens--
	return true
}

// authorize resolves bearer and decides whether it may attach a workspace
// worker: at attach, on every Op stream, and again every RecheckEvery while
// a worker stays attached.
func (d *Dispatcher) authorize(ctx context.Context, bearer string) (owner string, att auth.WorkerAttach, err error) {
	dp := d.deps.Load()
	if dp == nil {
		return "", att, status.Error(codes.Unavailable, "the runtime is starting")
	}
	// The local worker's token is compared, in constant time, only on the
	// private socket, and the socket takes no other: a token that reached
	// the network could never attach there, and a network token, whatever
	// tenant it grants, could never take the local worker's id ("local:..."
	// is no grantKey) or its Op streams.
	local := d.opt.LocalToken != "" && auth.CompareBearer(bearer, d.opt.LocalToken)
	if isLocal(ctx) {
		if !local {
			return "", att, status.Error(codes.PermissionDenied, "the runtime's private worker socket accepts only its local worker's token")
		}
		att = auth.WorkerAttach{TenantID: d.opt.LocalTenant}
		return "local:" + d.opt.LocalTenant, att, nil
	}
	if local {
		return "", att, status.Error(codes.PermissionDenied, "the local worker's token is accepted only on the runtime's private socket")
	}
	p, ok := dp.resolve(ctx, bearer)
	if !ok {
		// The resolver answers an unknown token and a store it could not
		// read alike, so neither is final: Unavailable, which the worker
		// retries with its backoff. A token that never resolves is refused
		// at every attach and so never served; one that recovers attaches
		// afresh. Only a principal that did resolve is refused for good.
		return "", att, bearerRefusal{errUnverified()}
	}
	att, err = auth.WorkerAttachment(p)
	if err != nil {
		return "", att, bearerRefusal{status.Error(codes.PermissionDenied, err.Error())}
	}
	// A personal worker (RFC GW P13) attaches only where the operator turned
	// personal workers on, read at every attach and recheck, and only from
	// a loopback peer (D-P13-8, behind the boot check on worker_endpoint):
	// a proxy or a later listener change cannot carry a remote one in.
	if att.Personal {
		if d.opt.PersonalWorkers == nil || !d.opt.PersonalWorkers() {
			return "", att, bearerRefusal{status.Error(codes.PermissionDenied, "personal workers are off on this runtime (workspace.personal_workers)")}
		}
		pr, ok := peer.FromContext(ctx)
		if !ok || !LoopbackPeer(pr.Addr) {
			return "", att, bearerRefusal{status.Error(codes.PermissionDenied, "a personal worker attaches only from this machine (a loopback address)")}
		}
	}
	return grantKey(att), att, nil
}

// stillAuthorized decides an attached worker's bearer again. It must still
// resolve, still be admitted by auth.WorkerAttachment, and still grant what
// it granted at attach.
func (d *Dispatcher) stillAuthorized(ctx context.Context, bearer, owner string) error {
	o, _, err := d.authorize(ctx, bearer)
	switch {
	case err != nil:
		return err
	case o != owner:
		return status.Error(codes.PermissionDenied, "the worker's token now serves other tenants")
	}
	return nil
}

// grantKey is what a worker token grants, the prefix of its workers' ids:
// "tenant:<id>" for a tenant-bound worker, "shared" for a shared one. It
// names the grant, not the token, so a rotated token's worker attaches under
// the id it had and its workspaces' rows still name it; the tenant in it
// keeps two tenants' workers from ever sharing an id.
func grantKey(att auth.WorkerAttach) string {
	if att.Shared {
		return "shared"
	}
	if att.Personal {
		// "user:<tenant>/<h>", h the first 16 hex of SHA-256 of the user
		// (D-P13-5): a subject may hold bytes an id may not, and the id
		// names the grant, never the token, so a rotated token keeps its
		// worker's rows. No other prefix starts "user:".
		return workerid.PersonalGrantKey(att.TenantID, att.UserID)
	}
	return "tenant:" + att.TenantID
}

// validDeclaredID reports whether a worker's own id is 1 to maxDeclaredID
// bytes of letters, digits, '.', '-' and '_'.
func validDeclaredID(id string) bool {
	if id == "" || len(id) > maxDeclaredID {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// ---- Attach ----

// Attach registers a worker for as long as the stream lives and it keeps
// heartbeating, and reconciles what it holds against the store.
func (d *Dispatcher) Attach(stream workspacepb.WorkspaceService_AttachServer) error {
	ctx := stream.Context()
	owner, att, bearer, firstFrame, err := d.openStream(ctx, "attach")
	if err != nil {
		return err
	}
	defer firstFrame()
	d.mu.Lock()
	allowed := d.attachAllowedLocked(owner, time.Now())
	if !allowed {
		d.refuseLocked("attach", "paced")
	}
	d.mu.Unlock()
	if !allowed {
		// Not a refusal for good: the worker retries with its backoff.
		return status.Errorf(codes.ResourceExhausted, "this worker token attaches too often (%d at once, then one a second); try again later", attachBurst)
	}
	first, err := recvFirst(ctx, d, "attach", stream.Recv)
	firstFrame()
	if err != nil {
		return err
	}
	w, held, err := d.admit(owner, att, first.GetHello())
	if err != nil {
		return err
	}
	w.local = isLocal(ctx)
	d.mu.Lock()
	if _, dup := d.workers[w.id]; dup {
		d.mu.Unlock()
		return status.Errorf(codes.AlreadyExists, "a worker named %q is already attached", w.declared)
	}
	d.workers[w.id] = w
	d.mu.Unlock()
	log := d.log.With("worker_id", w.id)
	log.Info("workspace worker attached", "engine", w.engine, "capacity", w.capacity, "shared", att.Shared, "tenant", att.TenantID)
	died := false
	gone := ErrWorkerLost
	defer func() { d.detach(w, died, gone) }()

	if err := stream.Send(&workspacepb.CoreControl{Msg: &workspacepb.CoreControl_Welcome{Welcome: &workspacepb.Welcome{BuildVersion: d.opt.BuildVersion, ReplicaId: d.opt.ReplicaID}}}); err != nil {
		return err
	}
	d.touch(ctx, w, log)
	if rm := d.reconcile(ctx, w, held, log); len(rm) > 0 {
		if err := stream.Send(&workspacepb.CoreControl{Msg: &workspacepb.CoreControl_Remove{Remove: &workspacepb.Remove{WorkspaceIds: rm}}}); err != nil {
			return err
		}
	}

	in := make(chan *workspacepb.WorkerMessage)
	errc := make(chan error, 1)
	safego.Go(ctx, "workspace.dispatch.attach", func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				errc <- err
				return
			}
			select {
			case in <- m:
			case <-ctx.Done():
				return
			}
		}
	})
	t := time.NewTimer(d.opt.HeartbeatTimeout)
	defer t.Stop()
	recheck := time.NewTicker(d.opt.RecheckEvery)
	defer recheck.Stop()
	for {
		select {
		case <-recheck.C:
			// The bearer is kept only for the life of this stream, never
			// logged. A token that no longer resolves ends the attachment
			// with Unavailable (the worker retries, and attaches only once
			// it resolves again); one that is refused or now serves other
			// tenants ends it with PermissionDenied, which the worker reads
			// as final.
			if err := d.stillAuthorized(ctx, bearer, owner); err != nil {
				log.Warn("workspace worker's token no longer attaches it; detaching", "err", err)
				gone = ErrWorkerRevoked
				return err
			}
			d.touch(ctx, w, log)
			// A release made on a replica this worker is not attached to
			// leaves its row releasing; this replica, which the worker is
			// on, finishes it now rather than at the worker's next attach
			// (RFC GW P12 plan §3.5, G-A).
			if rm := d.releasingToRemove(ctx, w, log); len(rm) > 0 {
				if err := stream.Send(&workspacepb.CoreControl{Msg: &workspacepb.CoreControl_Remove{Remove: &workspacepb.Remove{WorkspaceIds: rm}}}); err != nil {
					return err
				}
			}
		case m := <-in:
			t.Reset(d.opt.HeartbeatTimeout)
			if r := m.GetRemoved(); r != nil {
				d.confirmRemoved(ctx, w, r.GetWorkspaceIds(), log)
			}
		case c := <-w.ctl:
			if err := stream.Send(c); err != nil {
				return err
			}
		case err := <-errc:
			log.Info("workspace worker detached", "err", err)
			return nil
		case <-t.C:
			log.Warn("workspace worker missed its heartbeats; dropping it", "after", d.opt.HeartbeatTimeout)
			died = true
			return status.Error(codes.DeadlineExceeded, "missed heartbeats")
		case <-ctx.Done():
			return nil
		}
	}
}

// admit checks a worker's Hello and builds its registry entry. held are the
// valid workspace ids it reports on its disk.
func (d *Dispatcher) admit(owner string, att auth.WorkerAttach, h *workspacepb.Hello) (*worker, []string, error) {
	if h == nil {
		return nil, nil, status.Error(codes.InvalidArgument, "the first Attach frame must be Hello")
	}
	if v := h.GetProtocolVersion(); v < workspace.MinProtocolVersion || v > workspace.ProtocolVersion {
		return nil, nil, status.Errorf(codes.FailedPrecondition, "this runtime serves workspace protocols %d to %d, the worker speaks %d: run the same loomcycle release on both", workspace.MinProtocolVersion, workspace.ProtocolVersion, v)
	}
	if !validDeclaredID(h.GetWorkerId()) {
		return nil, nil, status.Error(codes.InvalidArgument, "a worker id of 1 to 128 letters, digits, '.', '-' or '_' is required")
	}
	if workspace.EngineRank(h.GetEngine()) == 0 {
		return nil, nil, status.Errorf(codes.InvalidArgument, "unknown engine %q", h.GetEngine())
	}
	if !engineServes(att, h.GetEngine()) {
		// The principal resolved and is a shared worker's: a definite
		// refusal, which the worker reads as final.
		return nil, nil, status.Error(codes.PermissionDenied, "a shared worker must use an isolating engine; the host engine can serve one tenant only")
	}
	if len(h.GetToolchains()) > maxListed || len(h.GetLabels()) > maxListed || len(h.GetHeldWorkspaces()) > maxHeld {
		return nil, nil, status.Error(codes.InvalidArgument, "the Hello lists too many toolchains, labels or workspaces")
	}
	// A guard against a broken or hostile worker, not an authority (RFC HH
	// §2): the attach token already trusts it, and a false name only
	// misplaces its own tenant's workspaces.
	for _, t := range h.GetToolchains() {
		if !toolchainname.Valid(t) {
			return nil, nil, status.Errorf(codes.InvalidArgument, "toolchain name %q is not 1 to %d of a-z 0-9 . + _ - starting with a letter", t, toolchainname.MaxLen)
		}
	}
	if b := h.GetBuildVersion(); b != d.opt.BuildVersion {
		d.log.Warn("workspace worker runs another build", "worker", h.GetWorkerId(), "worker_build", b, "build", d.opt.BuildVersion)
	}
	w := &worker{
		id: owner + "/" + h.GetWorkerId(), declared: h.GetWorkerId(), serves: att, engine: h.GetEngine(),
		protocol: h.GetProtocolVersion(),
		tools:    map[string]bool{}, labels: append([]string(nil), h.GetLabels()...),
		capacity: min(max(int(h.GetCapacity()), 1), maxCapacity),
		ctl:      make(chan *workspacepb.CoreControl, 16), lost: make(chan struct{}),
		pending: map[string]store.WorkspaceRow{}, streams: map[*opStream]struct{}{},
	}
	w.idleDeclared = min(int(h.GetIdleStreams()), workerMaxIdle)
	if w.idleDeclared <= 0 {
		w.idleDeclared = workerDefaultIdle
	}
	for _, t := range h.GetToolchains() {
		w.tools[t] = true
	}
	var held []string
	for _, id := range h.GetHeldWorkspaces() {
		// An id the worker could not have been sent is not ours to name in a
		// Remove; the worker keeps it.
		if workspace.ValidID(id) {
			held = append(held, id)
		}
	}
	return w, held, nil
}

// servesTenant reports whether w may be given a workspace or an op of
// tenant. It is the one place the decision is made: placement, Attached and
// Do all ask it.
//
// The empty tenant is what a run carries on an install with no
// authentication (open mode) when its request names none. Only the local
// worker, the runtime's own child on its private socket, configured for the
// empty tenant (workspace.local.tenant resolved to ""), serves it: such an
// install is a single user's, and its local worker is the one meant for it.
// A network worker never serves it, tenant-bound or shared: its token names
// a tenant, and an empty tenant reaching it would mean a run with no
// tenant's identity was handed to a machine some tenant's token attached.
func (w *worker) servesTenant(tenant string) bool {
	if tenant == "" {
		return w.local && !w.serves.Shared && w.serves.TenantID == ""
	}
	return w.serves.Serves(tenant)
}

// servesUser is servesTenant for user of tenant: a personal worker (RFC GW
// P13) serves its own (tenant, user) only, and a request that names no user
// is refused there (D-P13-12), so a call site that forgot it is never
// served. Every other worker is user-blind.
func (w *worker) servesUser(tenant, user string) bool {
	if w.serves.Personal {
		return w.serves.ServesUser(tenant, user)
	}
	return w.servesTenant(tenant)
}

// engineServes reports whether a worker on engine may hold workspaces for the
// tenants att grants. On the host engine every command runs as the worker's
// own user over the worker's whole disk, so the workspaces of every tenant it
// served would be open to each tenant's commands: a host worker serves one
// tenant only, and a shared worker needs an engine that isolates one
// workspace from another.
func engineServes(att auth.WorkerAttach, engine string) bool {
	return !att.Shared || workspace.EngineRank(engine) > workspace.EngineRank(workspace.EngineHost)
}

// reconcile compares what a worker holds with the store's rows for it and
// returns the ids to remove: those released while it was away (releasing)
// and those no row knows. A releasing row whose directory the worker no
// longer holds is deleted at once; one it holds waits for its Removed. A lost
// row whose directory came back is ready again while its owner run lives,
// and removed like a released one once that run has ended (recoverLost). A
// store that cannot be read removes nothing: a directory is never removed on
// a guess.
func (d *Dispatcher) reconcile(ctx context.Context, w *worker, held []string, log *slog.Logger) []string {
	rows, err := d.store().WorkspaceListByWorker(ctx, w.id)
	if err != nil {
		log.Warn("cannot read the worker's workspaces; reconciling at its next attach", "err", err)
		return nil
	}
	byID := make(map[string]store.WorkspaceRow, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	onDisk := make(map[string]bool, len(held))
	var remove []string
	for _, id := range held {
		onDisk[id] = true
		r, known := byID[id]
		switch {
		case !known:
			remove = append(remove, id)
		case r.State == store.WorkspaceReleasing:
			d.markPending(w, r)
			remove = append(remove, id)
		case r.State == store.WorkspaceLost:
			if d.recoverLost(ctx, w, r, log) {
				remove = append(remove, id)
			}
		}
	}
	for _, r := range rows {
		if r.State == store.WorkspaceReleasing && !onDisk[r.ID] {
			d.deleteRow(ctx, r, log)
		}
	}
	d.markAbsentLost(ctx, rows, onDisk, log)
	if len(remove) > 0 {
		log.Info("removing workspaces released or unknown while the worker was away", "count", len(remove))
	}
	return remove
}

// touch records that the worker is attached here, on its active rows: a
// replica sees only its own attachments, so the sweeper's lost check reads
// this mark, which every replica the worker attaches to keeps fresh. It runs
// at attach and with each recheck (RecheckEvery); a fault waits for the next.
func (d *Dispatcher) touch(ctx context.Context, w *worker, log *slog.Logger) {
	if _, err := d.store().WorkspaceTouchByWorker(ctx, w.id); err != nil {
		log.Warn("cannot mark the worker's workspaces as seen", "err", err)
	}
}

func (d *Dispatcher) markPending(w *worker, r store.WorkspaceRow) {
	d.mu.Lock()
	w.pending[r.ID] = r
	d.mu.Unlock()
}

// recoverLost settles a lost row whose directory the worker came back with.
// A principal's row (opened over the MCP server) is ready again. Its owner
// run still live: the row is ready again (a compare-and-set from
// lost, so a sweeper that moved it meanwhile wins). Its owner run ended or
// gone: the directory is to be removed and the row deleted once the worker
// confirms, which recoverLost reports by returning true. A run that cannot
// be read changes nothing until the next attach.
func (d *Dispatcher) recoverLost(ctx context.Context, w *worker, r store.WorkspaceRow, log *slog.Logger) (remove bool) {
	if r.OwnerKind == store.WorkspaceOwnerPrincipal || r.Lifetime == store.WorkspaceLifetimeDurable {
		// No run owns it (RFC GW D35), or it outlives its run (a durable
		// workspace, RFC GW §8 "Worker death": durable disks keep their
		// workspaces): it comes back into service, and its own release rule
		// decides when it ends (the principal pass; for a durable one pinned
		// to an ended run, the sweeper parks it). Read as a run, its pin key
		// names no run row, and it would be removed.
		if ok, err := d.store().WorkspaceSetState(ctx, r.TenantID, r.ID, store.WorkspaceLost, store.WorkspaceReady); err != nil {
			log.Warn("cannot mark a returned workspace ready", "workspace_id", r.ID, "err", err)
		} else if ok {
			log.Info("a lost workspace came back with its worker", "workspace_id", r.ID)
			d.readyAgain(ctx, r)
		}
		return false
	}
	run, err := d.store().GetRun(ctx, r.OwnerRunID)
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
	case err != nil:
		log.Warn("cannot read a lost workspace's owner run; settling it at the worker's next attach", "workspace_id", r.ID, "err", err)
		return false
	case !store.IsTerminalRunStatus(run.Status):
		ok, err := d.store().WorkspaceSetState(ctx, r.TenantID, r.ID, store.WorkspaceLost, store.WorkspaceReady)
		if err != nil {
			log.Warn("cannot mark a returned workspace ready", "workspace_id", r.ID, "err", err)
		} else if ok {
			log.Info("a lost workspace came back with its worker", "workspace_id", r.ID)
			d.readyAgain(ctx, r)
		}
		return false
	}
	d.markPending(w, r)
	return true
}

// readyAgain tells onReady of r, which this call's compare-and-set just put
// back in service from lost: of several replicas, only the one whose set won
// tells it, and a row already ready (a second attach) is never told again.
func (d *Dispatcher) readyAgain(ctx context.Context, r store.WorkspaceRow) {
	if d.onReady != nil {
		r.State = store.WorkspaceReady
		d.onReady(ctx, r)
	}
}

// confirmRemoved deletes the rows a Remove named (released, or lost with
// their run ended) once the worker says their directories are gone. An id no
// Remove named is ignored.
func (d *Dispatcher) confirmRemoved(ctx context.Context, w *worker, ids []string, log *slog.Logger) {
	var rows []store.WorkspaceRow
	d.mu.Lock()
	for _, id := range ids {
		if r, ok := w.pending[id]; ok {
			rows = append(rows, r)
			delete(w.pending, id)
		}
	}
	d.mu.Unlock()
	for _, r := range rows {
		d.deleteRow(ctx, r, log)
	}
}

func (d *Dispatcher) deleteRow(ctx context.Context, r store.WorkspaceRow, log *slog.Logger) {
	if _, err := d.store().WorkspaceDelete(ctx, r.TenantID, r.ID); err != nil {
		log.Warn("cannot delete a released workspace's row; its worker's next attach tries again", "workspace_id", r.ID, "err", err)
	}
}

// detach removes a worker, ends every one of its streams and tells the ops
// waiting for one of them that it is gone; gone is what an op in flight
// fails with.
func (d *Dispatcher) detach(w *worker, died bool, gone *OpError) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.workers[w.id] == w {
		delete(d.workers, w.id)
	}
	if died || w.inFlight > 0 || w.diedMidOp {
		d.deaths++
	}
	w.gone = gone
	close(w.lost)
	// Every stream, busy ones too: an op in flight on a worker whose token
	// was revoked must not finish there.
	for s := range w.streams {
		s.cancel()
	}
	w.idle = nil
	for _, wt := range w.waiters {
		wt <- nil
	}
	w.waiters = nil
}

// ---- Op ----

// Op holds one idle stream of an attached worker until an op is handed to
// it, runs that op on the stream, and ends.
func (d *Dispatcher) Op(stream workspacepb.WorkspaceService_OpServer) error {
	owner, _, _, firstFrame, err := d.openStream(stream.Context(), "op")
	if err != nil {
		return err
	}
	defer firstFrame()
	first, err := recvFirst(stream.Context(), d, "op", stream.Recv)
	firstFrame()
	if err != nil {
		return err
	}
	ready := first.GetReady()
	if ready == nil {
		return status.Error(codes.InvalidArgument, "the first Op frame must be Ready")
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	s := &opStream{ops: make(chan *op, 1), ctx: ctx, cancel: cancel}
	d.mu.Lock()
	// The id is built from what this stream's own token grants: a stream
	// naming a worker of another tenant (or a shared worker, from a tenant
	// token) finds nothing.
	w := d.workers[owner+"/"+ready.GetWorkerId()]
	if w == nil {
		d.mu.Unlock()
		return status.Error(codes.PermissionDenied, "no worker this token grants is attached under that id")
	}
	select {
	case <-w.lost:
		d.mu.Unlock()
		return status.Error(codes.PermissionDenied, "the worker is no longer attached")
	default:
	}
	// An idle stream past what the worker declared and the core asked for
	// is one it was never asked for: the core keeps a goroutine per stream
	// it holds, so it holds no more (G-1). A stream an op is waiting for is
	// always taken, and busy streams are bounded by the core's own ops.
	if limit := w.idleDeclared + w.requested + opStreamSlack; len(w.waiters) == 0 && len(w.idle) >= limit {
		d.refuseLocked("op", "over_limit")
		d.mu.Unlock()
		return status.Errorf(codes.ResourceExhausted, "the worker already holds %d idle op streams, all it declared and was asked for; this one is refused", len(w.idle))
	}
	s.w = w
	w.streams[s] = struct{}{}
	w.requested = max(w.requested-1, 0)
	d.offerLocked(s)
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.dropIdleLocked(s)
		delete(w.streams, s)
		d.mu.Unlock()
	}()

	select {
	case o := <-s.ops:
		if o == nil {
			return ctx.Err()
		}
		o.done <- d.serve(ctx, stream, w, o)
		return nil
	case <-ctx.Done():
		d.mu.Lock()
		taken := s.taken
		d.dropIdleLocked(s)
		d.mu.Unlock()
		if taken {
			// An op was handed to this stream as it went away: nothing of it
			// reached the worker, so it may run on another stream.
			if o := <-s.ops; o != nil {
				o.done <- result{retry: true}
			}
		}
		return ctx.Err()
	}
}

// offerLocked hands an idle stream to the first op waiting for one of its
// worker's streams, or keeps it idle.
func (d *Dispatcher) offerLocked(s *opStream) {
	w := s.w
	if len(w.waiters) > 0 {
		wt := w.waiters[0]
		w.waiters = w.waiters[1:]
		s.taken = true
		wt <- s
		return
	}
	w.idle = append(w.idle, s)
}

func (d *Dispatcher) dropIdleLocked(s *opStream) {
	w := s.w
	for i, x := range w.idle {
		if x == s {
			w.idle = append(w.idle[:i], w.idle[i+1:]...)
			return
		}
	}
}

// askForStreamsLocked asks the worker for more streams when its idle ones
// run low, once until they arrive.
func (d *Dispatcher) askForStreamsLocked(w *worker) {
	if len(w.idle) >= lowWater || w.requested > 0 {
		return
	}
	select {
	case w.ctl <- &workspacepb.CoreControl{Msg: &workspacepb.CoreControl_OpenStreams{OpenStreams: &workspacepb.OpenStreams{N: refill}}}:
		w.requested = refill
	default:
		// The control queue is full; the next op asks again.
	}
}

// acquire takes w's oldest idle stream, waiting up to StreamWait.
func (d *Dispatcher) acquire(ctx context.Context, w *worker) (*opStream, error) {
	d.mu.Lock()
	select {
	case <-w.lost:
		gone := w.gone
		d.mu.Unlock()
		return nil, gone
	default:
	}
	if len(w.idle) > 0 {
		s := w.idle[0]
		w.idle = w.idle[1:]
		s.taken = true
		d.askForStreamsLocked(w)
		d.mu.Unlock()
		return s, nil
	}
	wt := make(chan *opStream, 1)
	w.waiters = append(w.waiters, wt)
	d.askForStreamsLocked(w)
	d.mu.Unlock()

	t := time.NewTimer(d.opt.StreamWait)
	defer t.Stop()
	var cause error
	select {
	case s := <-wt:
		if s == nil {
			d.mu.Lock()
			gone := w.gone
			d.mu.Unlock()
			return nil, gone
		}
		return s, nil
	case <-ctx.Done():
		cause = ctx.Err()
	case <-t.C:
		cause = &OpError{Class: workspace.ClassBusy, Detail: "the worker kept no stream free"}
	}
	d.mu.Lock()
	for i, x := range w.waiters {
		if x == wt {
			w.waiters = append(w.waiters[:i], w.waiters[i+1:]...)
			d.mu.Unlock()
			return nil, cause
		}
	}
	d.mu.Unlock()
	// A stream (or the news that the worker is gone) was handed over as the
	// wait ended: give a stream back rather than lose it.
	if s := <-wt; s != nil {
		d.mu.Lock()
		if s.ctx.Err() != nil {
			d.mu.Unlock()
			s.ops <- nil
		} else {
			s.taken = false
			d.offerLocked(s)
			d.mu.Unlock()
		}
	}
	return nil, cause
}

// ---- placement and stats ----

// PlaceRequest is what a workspace needs of its worker.
type PlaceRequest struct {
	// TenantID is the tenant the workspace is for; a worker is placed only
	// when it serves that tenant.
	TenantID string
	// UserID is the user the workspace is for: a personal worker (RFC GW
	// §4.5) is placed only for its own user.
	UserID string
	// Root, set, asks for a workspace on the user's folder of that name: only
	// a personal worker of (TenantID, UserID) offering it is placed. Unset,
	// no personal worker is (D-P13-4).
	Root string
	// Toolchains are the toolchains the worker must carry, all of them.
	Toolchains []string
	// Engine is the least isolating engine accepted; "" accepts any.
	Engine string
	// Labels are the labels the worker must have reported, all of them.
	// workspace.GitLabel also needs workspace.GitProtocolVersion, and
	// workspace.LinkLabel workspace.LinkProtocolVersion.
	Labels []string
}

// Place returns the attached workers a workspace may be opened on, least
// loaded first: each serves the tenant, carries every toolchain asked, runs
// an engine at least as isolating as asked, and holds fewer active
// workspaces (counted from the store, so replicas agree) than its capacity.
// The caller opens on the first and moves to the next when one answers
// at_capacity. An error is an *OpError of class no_worker or at_capacity, or
// the store's.
func (d *Dispatcher) Place(ctx context.Context, req PlaceRequest) ([]string, error) {
	type cand struct {
		id        string
		used, cap int
	}
	var matched []cand
	// carriesAll: some eligible worker carries every toolchain asked, so
	// the toolchains are not why nothing matched.
	carriesAll := false
	d.mu.Lock()
	for _, w := range d.workers {
		if !w.eligible(req) {
			continue
		}
		ok := true
		for _, t := range req.Toolchains {
			ok = ok && w.tools[t]
		}
		carriesAll = carriesAll || ok
		for _, l := range req.Labels {
			ok = ok && slices.Contains(w.labels, l) && w.speaksLabel(l)
		}
		if ok {
			matched = append(matched, cand{id: w.id, cap: w.capacity})
		}
	}
	var offered map[string][]string
	if len(matched) == 0 && !carriesAll {
		offered = d.offeredLocked(req)
	}
	d.mu.Unlock()
	if len(matched) == 0 {
		detail := "no attached workspace worker serves this tenant with the toolchains and engine asked"
		if req.Root != "" {
			detail = fmt.Sprintf("no personal worker of yours is attached offering root %q", req.Root)
		} else if req.TenantID == "" {
			detail = "the run has no tenant, and only a local worker configured for the empty tenant (workspace.mode local, workspace.local.tenant unset, no authentication) serves one"
		} else if !carriesAll && len(req.Toolchains) > 0 {
			detail = toolchainDetail(req.Toolchains, offered)
		} else if carriesAll && len(req.Labels) > 0 {
			// A worker serves the tenant with the toolchains: what is
			// missing is a label, so name it rather than the toolchains.
			detail = labelDetail(req.Labels)
		}
		return nil, &OpError{Class: workspace.ClassNoWorker, Detail: detail}
	}
	var free []cand
	for _, c := range matched {
		n, err := d.store().WorkspaceCountActiveByWorker(ctx, c.id)
		if err != nil {
			return nil, fmt.Errorf("workspace placement: counting a worker's workspaces: %w", err)
		}
		if n < c.cap {
			c.used = n
			free = append(free, c)
		}
	}
	if len(free) == 0 {
		return nil, &OpError{Class: workspace.ClassAtCapacity, Detail: "every workspace worker that could take it is full"}
	}
	sort.Slice(free, func(i, j int) bool {
		// used/cap ascending, without division.
		li, lj := free[i].used*free[j].cap, free[j].used*free[i].cap
		if li != lj {
			return li < lj
		}
		return free[i].id < free[j].id
	})
	out := make([]string, len(free))
	for i, c := range free {
		out[i] = c.id
	}
	return out, nil
}

// labelDetail says which of the labels asked no worker serving the tenant
// with the toolchains offers, in words a model can act on.
func labelDetail(labels []string) string {
	var says []string
	for _, l := range labels {
		switch l {
		case workspace.LinkLabel:
			says = append(says, "the link a workspace with channels needs (open it without channels, or ask the operator for a worker that gives it)")
		case workspace.GitLabel:
			says = append(says, "git workspaces")
		default:
			says = append(says, fmt.Sprintf("the %q label", l))
		}
	}
	return "no attached workspace worker serving this tenant with the toolchains and engine asked offers " + strings.Join(says, ", or ")
}

// Lacks reports whether the worker workerID, attached to this replica,
// lacks label l or the protocol l needs. A worker this replica does not
// hold (attached to another, or between reconnects) is not known to lack
// it: false. That fails open on purpose: refusing would refuse every
// workspace whose worker sits on another replica. The cost is narrow: a
// worker that reattaches without the label after a declaration passed
// here carries nothing from the workspace's programs.
func (d *Dispatcher) Lacks(workerID, l string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.workers[workerID]
	return w != nil && (!slices.Contains(w.labels, l) || !w.speaksLabel(l))
}

// speaksLabel reports whether w's protocol carries what label l needs: a
// worker claiming git or link on a protocol before it would have the
// workspace's requests refused once placed. Under Dispatcher.mu.
func (w *worker) speaksLabel(l string) bool {
	switch l {
	case workspace.GitLabel:
		return w.protocol >= workspace.GitProtocolVersion
	case workspace.LinkLabel:
		return w.protocol >= workspace.LinkProtocolVersion
	}
	return true
}

// eligible reports whether w may hold a workspace req asks for, before its
// toolchains, labels and load are looked at: it serves the tenant (and the
// user, for a personal worker), runs an engine at least as isolating as
// asked, and is a personal worker exactly when a root is asked for, offering
// that root. Under Dispatcher.mu.
func (w *worker) eligible(req PlaceRequest) bool {
	// engineServes is checked at attach too; again here so a shared host
	// worker can never be handed a workspace, whatever let it in.
	if !w.servesUser(req.TenantID, req.UserID) || !engineServes(w.serves, w.engine) || workspace.EngineRank(w.engine) < workspace.EngineRank(req.Engine) {
		return false
	}
	// A personal worker takes only its user's root workspaces, on a root it
	// offers; any other worker never takes one (D-P13-4).
	return w.serves.Personal == (req.Root != "") &&
		(req.Root == "" || slices.Contains(w.labels, workspace.RootLabelPrefix+req.Root))
}

// toolchainDetail explains a no_worker refusal that the toolchains asked
// caused (RFC HH §3): those no eligible worker carries, else that no one
// worker carries them together; and in both cases what is on offer.
func toolchainDetail(asked []string, offered map[string][]string) string {
	var missing []string
	for _, t := range asked {
		if _, ok := offered[t]; !ok && !slices.Contains(missing, t) {
			missing = append(missing, t)
		}
	}
	names := make([]string, 0, len(offered))
	for t := range offered {
		names = append(names, t)
	}
	sort.Strings(names)
	offer := "none are on offer"
	if len(names) > 0 {
		offer = "on offer: " + strings.Join(names, ", ")
	}
	if len(missing) > 0 {
		return fmt.Sprintf("no attached workspace worker serving you carries the toolchain(s) %s (%s)", strings.Join(missing, ", "), offer)
	}
	return fmt.Sprintf("no one worker carries %s together (%s); ask for fewer, or for those one worker has", strings.Join(asked, ", "), offer)
}

// OfferedToolchains is what a workspace for user of tenant, on an engine at
// least as isolating as minEngine, may ask for (RFC HH §3): each toolchain a
// worker eligible for it carries, with the engines it is carried on, sorted.
// No root is asked for, so no personal worker counts: it takes only root
// workspaces, and a root names no toolchain. Names only, never which worker
// or how many: a caller learns nothing of the fleet beyond what it may use.
func (d *Dispatcher) OfferedToolchains(tenant, user, minEngine string) map[string][]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.offeredLocked(PlaceRequest{TenantID: tenant, UserID: user, Engine: minEngine})
}

// offeredLocked is OfferedToolchains for req's tenant, user, engine and
// root. Under Dispatcher.mu.
func (d *Dispatcher) offeredLocked(req PlaceRequest) map[string][]string {
	out := map[string][]string{}
	for _, w := range d.workers {
		if !w.eligible(req) {
			continue
		}
		for t := range w.tools {
			if !slices.Contains(out[t], w.engine) {
				out[t] = append(out[t], w.engine)
			}
		}
	}
	for _, engines := range out {
		sort.Strings(engines)
	}
	return out
}

// Attached reports whether a worker of this id is attached to this replica
// and serves user of tenant.
func (d *Dispatcher) Attached(workerID, tenant, user string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	w := d.workers[workerID]
	return w != nil && w.servesUser(tenant, user)
}

// LoopbackPeer reports whether a is a loopback TCP address. Anything else,
// no address included, is not.
func LoopbackPeer(a net.Addr) bool {
	t, ok := a.(*net.TCPAddr)
	return ok && t != nil && t.IP.IsLoopback()
}

// WorkerInfo is one attached worker as its Hello described it.
type WorkerInfo struct {
	// ID is the core's id for it: what a workspace row's worker_id holds.
	ID string
	// Declared is the id the worker gave itself.
	Declared   string
	TenantID   string
	Shared     bool
	Engine     string
	Toolchains []string
	// Labels are the conversion labels the worker reported: the helpers
	// its conversion child has (RFC GW D34).
	Labels   []string
	Capacity int
}

// Workers lists the workers attached to this replica, by id.
func (d *Dispatcher) Workers() []WorkerInfo {
	d.mu.Lock()
	out := make([]WorkerInfo, 0, len(d.workers))
	for _, w := range d.workers {
		info := WorkerInfo{ID: w.id, Declared: w.declared, TenantID: w.serves.TenantID, Shared: w.serves.Shared, Engine: w.engine, Capacity: w.capacity,
			Labels: append([]string(nil), w.labels...)}
		for t := range w.tools {
			info.Toolchains = append(info.Toolchains, t)
		}
		sort.Strings(info.Toolchains)
		out = append(out, info)
	}
	d.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Stats reports the workers and ops for /metrics.
func (d *Dispatcher) Stats() workspace.Stats {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := workspace.Stats{Workers: len(d.workers), Ops: make(map[string]uint64, len(d.ops)), Deaths: d.deaths,
		OutputBytes: make(map[string]uint64, len(d.outBytes)), StreamsRefused: make(map[string]uint64, len(d.refused))}
	for k, v := range d.refused {
		st.StreamsRefused[k] = v
	}
	for k, v := range d.ops {
		st.Ops[k] = v
	}
	for k, v := range d.outBytes {
		st.OutputBytes[k] = v
	}
	return st
}

// countOutput adds n bytes received for op.
func (d *Dispatcher) countOutput(op string, n int) {
	d.mu.Lock()
	if d.outBytes == nil {
		d.outBytes = map[string]uint64{}
	}
	d.outBytes[opLabel(op)] += uint64(n)
	d.mu.Unlock()
}

func (d *Dispatcher) count(opName, outcome string) {
	d.mu.Lock()
	d.ops[opName+"/"+outcome]++
	d.mu.Unlock()
}

// releasingToRemove is the ids of w's releasing rows not yet named in a
// Remove on this attachment, each recorded as pending so its row is deleted
// once the worker says the directory is gone. Every replica the worker is
// attached to may name one; the row is deleted by id once, and a worker
// asked twice removes a directory once.
func (d *Dispatcher) releasingToRemove(ctx context.Context, w *worker, log *slog.Logger) []string {
	rows, err := d.store().WorkspaceListByWorker(ctx, w.id, store.WorkspaceReleasing)
	if err != nil {
		log.Warn("cannot read the worker's released workspaces; finishing them at the next recheck", "err", err)
		return nil
	}
	var ids []string
	d.mu.Lock()
	for _, r := range rows {
		if r.WorkerID != w.id {
			continue
		}
		if _, named := w.pending[r.ID]; named {
			continue
		}
		w.pending[r.ID] = r
		ids = append(ids, r.ID)
	}
	d.mu.Unlock()
	return ids
}

// SetOnLost sets who is told of a workspace reconciliation marked lost (its
// pages close, RFC GW P12). Wiring only, before the first attach.
func (d *Dispatcher) SetOnLost(fn func(context.Context, store.WorkspaceRow)) { d.onLost = fn }

// SetOnReady sets who is told of a lost workspace reconciliation put back in
// service (its run is told workspace_ready). Wiring only, before the first
// attach.
func (d *Dispatcher) SetOnReady(fn func(context.Context, store.WorkspaceRow)) { d.onReady = fn }

// absentGrace is how old a ready row must be before a worker that attaches
// without its directory marks it lost: one made in the last minutes may be
// one another replica is opening on this worker as it attaches, its
// directory made after the worker listed what it holds.
const absentGrace = 2 * time.Minute

// markAbsentLost marks lost the ready rows of w whose directories w did not
// come back with (RFC GW P12 plan §3.4, G-C): their files are gone, so they
// must not answer ready. Opening and releasing rows are not touched.
func (d *Dispatcher) markAbsentLost(ctx context.Context, rows []store.WorkspaceRow, onDisk map[string]bool, log *slog.Logger) {
	now := time.Now()
	for _, r := range rows {
		// A row with no creation time says nothing of its age (every store
		// stamps it): it is left, never marked lost on a guess.
		if r.State != store.WorkspaceReady || onDisk[r.ID] || r.CreatedAt.IsZero() || now.Sub(r.CreatedAt) < absentGrace {
			continue
		}
		ok, err := d.store().WorkspaceSetState(ctx, r.TenantID, r.ID, store.WorkspaceReady, store.WorkspaceLost)
		if err != nil {
			log.Warn("cannot mark lost a workspace its worker came back without", "workspace_id", r.ID, "err", err)
			continue
		}
		if !ok {
			continue
		}
		log.Warn("a worker came back without a workspace's directory; it is lost", "workspace_id", r.ID)
		if d.onLost != nil {
			r.State = store.WorkspaceLost
			d.onLost(ctx, r)
		}
	}
}
