// Package dispatch is the core's side of the conversion worker pool (RFC GO
// §5.4, §5.5): the WorkerService the workers attach to, the queue of their
// idle slots, and the Pool client that hands a conversion to one of them.
//
// Workers ask for work; the dispatcher never dials a worker. A worker with a
// free slot holds an open Work stream, so the pool's free capacity is exactly
// the idle streams the dispatcher holds: there is no health probe and no
// address list to keep in step.
package dispatch

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/conversion/wire"
	"github.com/denn-gubsky/loomcycle/internal/conversion/workerpb"
	"github.com/denn-gubsky/loomcycle/internal/convert"
	"github.com/denn-gubsky/loomcycle/internal/files/render"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/workerlink"
)

// Defaults for Options left zero.
const (
	DefaultQueueWait        = 60 * time.Second
	DefaultQuarantineTTL    = time.Hour
	DefaultJobTimeout       = 60 * time.Second
	DefaultHeartbeatTimeout = 15 * time.Second
	// DefaultFirstFrameWait bounds how long an authenticated stream may hold
	// its place among the pending ones (maxPendingStreams) before its first
	// frame. A worker sends Hello or Ready as soon as the stream opens.
	DefaultFirstFrameWait = 10 * time.Second
	// acceptWait bounds how long a worker may take to accept a job it was
	// handed. Nothing of the file has been sent by then, so a worker that
	// does not answer costs a retry, never a quarantine.
	acceptWait = 30 * time.Second
	// deadlineGrace is how long past a job's time bound the core waits for
	// the worker's own Done before it stops waiting.
	deadlineGrace  = 10 * time.Second
	maxWorkerSlots = 64
	maxWorkerID    = 128

	// A tenant whose jobs kill a worker tenantCrashLimit times within
	// tenantCrashWindow is refused conversion for tenantQuarantine (ruling
	// R17, review finding G-4): a file's own quarantine is keyed by its
	// bytes, so a stream of new files could otherwise keep killing the
	// workers every tenant shares.
	tenantCrashLimit  = 3
	tenantCrashWindow = 10 * time.Minute
	tenantQuarantine  = 10 * time.Minute
)

// Bounds on the worker streams the core holds (review finding G-1). The core
// keeps a goroutine per stream, so a worker token must not be able to make
// it hold an unbounded number.
const (
	// workStreamSlack is the Work streams a worker may hold past the slots
	// it declared: a stream the worker reopened while the core had yet to
	// see the old one end. Past it a new stream is refused; the worker
	// retries it after its backoff.
	workStreamSlack = 8
	// maxPendingStreams bounds the Attach and Work streams that
	// authenticated and have not yet sent their first frame, the only state
	// in which a stream is held before the core knows its worker. Every
	// worker presents the one token, so the bound is the endpoint's.
	maxPendingStreams = 256
	// DefaultMaxWorkers bounds the workers attached at once. Every worker
	// presents the one token, so without it the token could attach any number
	// of distinct workers, each holding its slots plus workStreamSlack Work
	// streams. The pool has no configured size for remote workers; twice the
	// largest local pool conversion.local.workers admits (64) leaves room for
	// a full local pool, as many remote workers, and workers attaching again
	// while their old stream is yet to end. At most 128 x (64 + 8) Work
	// streams then.
	DefaultMaxWorkers = 128
	// attachBurst attaches may come at once; after them, one per
	// attachEvery, as on the workspace endpoint, where they are paced per
	// token grant. Here the one token is the grant, so the pace is the
	// endpoint's. A worker attaches once per connection and retries a
	// refused attach after its backoff, so a remote pool starting together
	// meets the pace only past the burst, and then waits a second per
	// worker. The runtime's own children are not paced (RegisterLocal).
	attachBurst = 20
	attachEvery = time.Second
)

// Options configure a Dispatcher.
type Options struct {
	// Token is the shared secret every worker presents (RFC GO D5). Empty
	// refuses every worker.
	Token string
	// BuildVersion is this binary's version; a worker of another build is
	// admitted with a warning (D7).
	BuildVersion string
	// QueueWait is the longest a job waits for an idle slot before it is
	// answered as a busy server.
	QueueWait time.Duration
	// QuarantineTTL is how long a file that crashed a worker is refused.
	QuarantineTTL time.Duration
	// JobTimeout bounds one job, counted from when a worker accepts it.
	JobTimeout time.Duration
	// KindTimeouts bound the jobs of a kind in place of JobTimeout: a helper
	// job runs under its helper's own setting (transcription.stt.timeout_s,
	// speech.timeout_s), which the worker is told with the job.
	KindTimeouts map[workerpb.JobKind]time.Duration
	// Scratch is the directory a converted recording is spooled to in the
	// core; empty is the system temp directory.
	Scratch string
	// Configured are the helper labels (render, media, encode, write_pdf) whose command
	// the core's own configuration sets. A helper job no worker can run is
	// refused as not configured when its label is absent here (the operator
	// has a setting to make), and as a program missing on the workers when
	// it is present. nil treats every helper as configured.
	Configured map[string]bool
	// HeartbeatTimeout drops a worker that has sent nothing for this long
	// (three missed heartbeats).
	HeartbeatTimeout time.Duration
	Logger           *slog.Logger
	// FirstFrameWait is how long an Attach or Work stream may take to send
	// its first frame; zero is DefaultFirstFrameWait. A test seam, not a
	// setting.
	FirstFrameWait time.Duration
	// MaxWorkers is how many workers may be attached at once; zero is
	// DefaultMaxWorkers. A test seam, not a setting.
	MaxWorkers int
}

// Dispatcher is the worker endpoint and the pool behind it.
type Dispatcher struct {
	workerpb.UnimplementedWorkerServiceServer

	opt  Options
	log  *slog.Logger
	srv  *grpc.Server
	jobs atomic.Uint64 // job ids

	mu         sync.Mutex
	workers    map[string]*worker
	idle       []*slot // oldest idle first
	streams    streamBounds
	waiters    []*waiter
	inFlight   int
	quarantine map[string]time.Time
	outcomes   map[string]uint64
	deaths     uint64
	respawns   atomic.Uint64
	// held counts, by tenant, the slots its jobs hold: a tenant at its
	// share (half the slots) is passed over for a free slot while another
	// tenant waits (ruling R17).
	held map[string]int
	// crashes are, by tenant, when its jobs last killed a worker, within
	// tenantCrashWindow; refusedUntil is when a quarantined tenant may
	// convert again.
	crashes      map[string][]time.Time
	refusedUntil map[string]time.Time
	// now is the clock; a test seam.
	now func() time.Time

	guard atomic.Pointer[tokenGuard]
}

// tokenGuard is the limit on wrong tokens and how a call's address is read.
type tokenGuard struct {
	guard    *authguard.Guard
	clientIP workerlink.ClientIP
}

// SetGuard limits wrong tokens on the network endpoint by client address.
func (d *Dispatcher) SetGuard(g *authguard.Guard, clientIP workerlink.ClientIP) {
	d.guard.Store(&tokenGuard{guard: g, clientIP: clientIP})
}

// streamBounds is what the worker stream bounds count, under the
// dispatcher's mu.
type streamBounds struct {
	// pending is the streams yet to send their first frame.
	pending int
	// refused counts the streams refused at a bound, by "<stream>/<reason>";
	// nil until one is.
	refused map[string]uint64
	// paced is the endpoint's attach allowance: tokens refill one per
	// attachEvery up to attachBurst.
	paced struct {
		tokens float64
		at     time.Time
	}
}

type worker struct {
	id string
	// source is the client address it attached from, "" on the private socket.
	source string
	slots  int
	labels map[string]bool
	open   map[*slot]struct{}
}

// carries reports whether the worker carries every label of need.
func (w *worker) carries(need []string) bool {
	for _, l := range need {
		if !w.labels[l] {
			return false
		}
	}
	return true
}

// slot is one Work stream: an idle slot of an attached worker until a job
// is handed to it.
type slot struct {
	w *worker
	// jobs is buffered 1: handing a job never blocks. A nil job tells a
	// handler whose stream already ended that the slot taken from it was
	// given back unused.
	jobs   chan *job
	taken  bool
	ctx    context.Context
	cancel context.CancelFunc
	// tenant is the tenant whose job took the slot, counted in held while
	// taken.
	tenant string
}

type waiter struct {
	// need are the labels a slot's worker must carry, all of them.
	need []string
	// tenant is the tenant of the job waiting.
	tenant string
	// ch receives the slot handed to this waiter, or nil when no attached
	// worker can run its job any more.
	ch chan *slot
}

// New builds a dispatcher.
func New(opt Options) *Dispatcher {
	if opt.QueueWait <= 0 {
		opt.QueueWait = DefaultQueueWait
	}
	if opt.QuarantineTTL <= 0 {
		opt.QuarantineTTL = DefaultQuarantineTTL
	}
	if opt.JobTimeout <= 0 {
		opt.JobTimeout = DefaultJobTimeout
	}
	if opt.HeartbeatTimeout <= 0 {
		opt.HeartbeatTimeout = DefaultHeartbeatTimeout
	}
	if opt.FirstFrameWait <= 0 {
		opt.FirstFrameWait = DefaultFirstFrameWait
	}
	if opt.MaxWorkers <= 0 {
		opt.MaxWorkers = DefaultMaxWorkers
	}
	log := opt.Logger
	if log == nil {
		log = slog.Default()
	}
	d := &Dispatcher{opt: opt, log: log.With("component", "conversion-dispatcher"),
		workers: map[string]*worker{}, quarantine: map[string]time.Time{}, outcomes: map[string]uint64{},
		held: map[string]int{}, crashes: map[string][]time.Time{}, refusedUntil: map[string]time.Time{}, now: time.Now}
	d.streams.paced.tokens, d.streams.paced.at = attachBurst, time.Now()
	return d
}

// Register adds the conversion worker service to srv. The runtime builds the
// worker endpoint's server itself, so that another worker service (RFC GW)
// can share the endpoint, and serves it.
func (d *Dispatcher) Register(srv grpc.ServiceRegistrar) {
	workerpb.RegisterWorkerServiceServer(srv, d)
}

// RegisterLocal adds the conversion worker service to srv, the server of the
// runtime's private socket its own children attach to (conversion.mode
// local). Their attaches are not paced: the runtime starts them itself, and
// a pool of more children than the burst would otherwise fill one a second.
// The bound on attached workers holds for them as for any.
func (d *Dispatcher) RegisterLocal(srv grpc.ServiceRegistrar) {
	workerpb.RegisterWorkerServiceServer(srv, localService{d: d})
}

// localKey marks the context of a stream the private socket serves. Only
// localService sets it, and only RegisterLocal registers localService, so a
// stream from the network endpoint can never carry it, whatever the worker
// sends.
type localKey struct{}

func isLocal(ctx context.Context) bool { return ctx.Value(localKey{}) != nil }

// localService is the conversion worker service on the private socket: the
// dispatcher's own, each stream's context marked as local.
type localService struct {
	workerpb.UnimplementedWorkerServiceServer
	d *Dispatcher
}

func (l localService) Attach(s workerpb.WorkerService_AttachServer) error {
	return l.d.Attach(localAttach{s, context.WithValue(s.Context(), localKey{}, true)})
}

func (l localService) Work(s workerpb.WorkerService_WorkServer) error {
	return l.d.Work(localWork{s, context.WithValue(s.Context(), localKey{}, true)})
}

type localAttach struct {
	workerpb.WorkerService_AttachServer
	ctx context.Context
}

func (s localAttach) Context() context.Context { return s.ctx }

type localWork struct {
	workerpb.WorkerService_WorkServer
	ctx context.Context
}

func (s localWork) Context() context.Context { return s.ctx }

// Serve serves the conversion worker service alone on l, on a server of its
// own built as the runtime builds the endpoint's, until Stop: an endpoint for
// tests and harnesses that need nothing else on it.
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

// Stop ends every worker stream and the listener of a Serve.
func (d *Dispatcher) Stop() {
	d.mu.Lock()
	srv := d.srv
	d.mu.Unlock()
	if srv != nil {
		srv.Stop()
	}
}

// AddRespawn counts a worker the supervisor started again, for /metrics.
func (d *Dispatcher) AddRespawn() { d.respawns.Add(1) }

// admit checks a stream's token through the guard and returns its client
// address, "" when there is none. The runtime's private socket has one caller,
// its own children: nothing there is counted.
//
// A paused address is told to retry, whether or not its token is right. A
// wrong token is told so, and the worker that sent it stops: it would send
// the same one for ever.
func (d *Dispatcher) admit(ctx context.Context, slot bool) (source string, err error) {
	g := d.guard.Load()
	if g == nil || isLocal(ctx) {
		return "", d.authorize(ctx)
	}
	try := authguard.Attempt{Surface: authguard.SurfaceConversion, Source: workerlink.Source(ctx, g.clientIP)}
	if g.guard.Before(ctx, &try) == authguard.Refuse {
		// A worker that is attached already keeps its slots, or a
		// neighbour's stale token would leave it attached and unable to
		// work. Before has held the answer, so a slot opens that much
		// later; a wrong token gets the paused address's answer.
		if slot && d.attachedFrom(try.Source) && d.authorize(ctx) == nil {
			return try.Source, nil
		}
		return "", status.Error(codes.Unavailable, "workers from this address are not admitted right now; try again later")
	}
	err = d.authorize(ctx)
	g.guard.After(ctx, &try, err == nil)
	return try.Source, err
}

// attachedFrom reports whether a worker from source is attached.
func (d *Dispatcher) attachedFrom(source string) bool {
	if source == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, w := range d.workers {
		if w.source == source {
			return true
		}
	}
	return false
}

// authorize checks the worker's bearer in constant time.
func (d *Dispatcher) authorize(ctx context.Context) error {
	if d.opt.Token == "" {
		return status.Error(codes.Unauthenticated, "no worker token is configured")
	}
	md, _ := metadata.FromIncomingContext(ctx)
	got := ""
	if v := md.Get(wire.MDAuthorization); len(v) == 1 {
		got = v[0]
	}
	want := "Bearer " + d.opt.Token
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return status.Error(codes.Unauthenticated, "bad worker token")
	}
	return nil
}

// firstFrame receives an authenticated stream's first frame, holding the
// stream meanwhile as one of at most maxPendingStreams that sent none yet,
// or refuses it when that many are held already. Before its first frame a
// stream names no worker, so no worker's bound holds it; this one does. A
// stream that sends nothing within FirstFrameWait is ended, so stalled
// streams cannot keep the places for good. The place is given back on
// every way out, once.
func firstFrame[T any](ctx context.Context, d *Dispatcher, stream string, recv func() (T, error)) (T, error) {
	var zero T
	d.mu.Lock()
	if d.streams.pending >= maxPendingStreams {
		d.refuseLocked(stream, "pending")
		d.mu.Unlock()
		return zero, status.Errorf(codes.ResourceExhausted, "%d worker streams already sent no first frame; no more are held", maxPendingStreams)
	}
	d.streams.pending++
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.streams.pending--
		d.mu.Unlock()
	}()

	type frame struct {
		f   T
		err error
	}
	got := make(chan frame, 1) // buffered: a receive that ends after the deadline never blocks
	safego.Go(ctx, "conversion.dispatch.first_frame", func() {
		f, err := recv()
		got <- frame{f, err}
	})
	t := time.NewTimer(d.opt.FirstFrameWait)
	defer t.Stop()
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

// ---- Attach ----

// Attach registers a worker for as long as the stream lives and it keeps
// heartbeating. When it ends, the worker's idle slots are dropped, and a job
// running on one of them fails as the worker's death.
func (d *Dispatcher) Attach(stream workerpb.WorkerService_AttachServer) error {
	source, err := d.admit(stream.Context(), false)
	if err != nil {
		return err
	}
	first, err := firstFrame(stream.Context(), d, "attach", stream.Recv)
	if err != nil {
		return err
	}
	// Paced after the first frame: before it the pending bound holds the
	// stream, and an attach that never says hello admits nothing. The
	// runtime's own children (the private socket) are not paced.
	allowed := true
	if !isLocal(stream.Context()) {
		d.mu.Lock()
		if allowed = d.attachAllowedLocked(time.Now()); !allowed {
			d.refuseLocked("attach", "paced")
		}
		d.mu.Unlock()
	}
	if !allowed {
		// Not a refusal for good: the worker retries after its backoff.
		return status.Errorf(codes.ResourceExhausted, "workers attach too often (%d at once, then one a second); try again later", attachBurst)
	}
	hello := first.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "the first Attach frame must be Hello")
	}
	if hello.GetProtocolVersion() != wire.ProtocolVersion {
		return status.Errorf(codes.FailedPrecondition, "this dispatcher speaks worker protocol %d, the worker %d: run the same loomcycle release on both", wire.ProtocolVersion, hello.GetProtocolVersion())
	}
	id := hello.GetWorkerId()
	if id == "" || len(id) > maxWorkerID {
		return status.Error(codes.InvalidArgument, "a worker id of 1 to 128 bytes is required")
	}
	if b := hello.GetBuildVersion(); b != d.opt.BuildVersion {
		d.log.Warn("conversion worker runs another build", "worker_id", id, "worker_build", b, "build", d.opt.BuildVersion)
	}
	w := &worker{id: id, source: source, slots: min(max(int(hello.GetSlots()), 1), maxWorkerSlots), labels: map[string]bool{}, open: map[*slot]struct{}{}}
	for _, l := range hello.GetLabels() {
		w.labels[l] = true
	}
	d.mu.Lock()
	if _, dup := d.workers[id]; dup {
		d.mu.Unlock()
		return status.Errorf(codes.AlreadyExists, "a worker named %q is already attached", id)
	}
	if len(d.workers) >= d.opt.MaxWorkers {
		d.refuseLocked("attach", "over_workers")
		d.mu.Unlock()
		// The worker retries after its backoff, and gets in once another
		// one has detached.
		return status.Errorf(codes.ResourceExhausted, "%d conversion workers are attached already; no more are held", d.opt.MaxWorkers)
	}
	d.workers[id] = w
	d.mu.Unlock()
	d.log.Info("conversion worker attached", "worker_id", id, "slots", w.slots, "labels", hello.GetLabels())
	defer d.detach(w)

	if err := stream.Send(&workerpb.DispatcherControl{Msg: &workerpb.DispatcherControl_Welcome{Welcome: &workerpb.Welcome{BuildVersion: d.opt.BuildVersion}}}); err != nil {
		return err
	}
	beats := make(chan struct{}, 1)
	errc := make(chan error, 1)
	safego.Go(stream.Context(), "conversion.dispatch.attach", func() {
		for {
			if _, err := stream.Recv(); err != nil {
				errc <- err
				return
			}
			select {
			case beats <- struct{}{}:
			default:
			}
		}
	})
	t := time.NewTimer(d.opt.HeartbeatTimeout)
	defer t.Stop()
	for {
		select {
		case <-beats:
			t.Reset(d.opt.HeartbeatTimeout)
		case err := <-errc:
			d.log.Info("conversion worker detached", "worker_id", id, "err", err)
			return nil
		case <-t.C:
			d.log.Warn("conversion worker missed its heartbeats; dropping it", "worker_id", id, "after", d.opt.HeartbeatTimeout)
			d.mu.Lock()
			d.deaths++
			d.mu.Unlock()
			return status.Error(codes.DeadlineExceeded, "missed heartbeats")
		case <-stream.Context().Done():
			return nil
		}
	}
}

// detach removes a worker and ends its Work streams. Waiters whose job no
// remaining worker can run are told so at once rather than left to time out.
func (d *Dispatcher) detach(w *worker) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.workers[w.id] == w {
		delete(d.workers, w.id)
	}
	for s := range w.open {
		s.cancel()
	}
	kept := d.waiters[:0]
	for _, wt := range d.waiters {
		if d.canRunLocked(wt.need...) {
			kept = append(kept, wt)
			continue
		}
		wt.ch <- nil
	}
	d.waiters = kept
}

// canRun reports whether an attached worker carries every label of need.
func (d *Dispatcher) canRun(need ...string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.canRunLocked(need...)
}

func (d *Dispatcher) canRunLocked(need ...string) bool {
	for _, w := range d.workers {
		if w.carries(need) {
			return true
		}
	}
	return false
}

// ---- Work ----

// Work holds one idle slot of an attached worker until a job is handed to it,
// runs that job on the stream, and ends.
func (d *Dispatcher) Work(stream workerpb.WorkerService_WorkServer) error {
	if _, err := d.admit(stream.Context(), true); err != nil {
		return err
	}
	first, err := firstFrame(stream.Context(), d, "work", stream.Recv)
	if err != nil {
		return err
	}
	ready := first.GetReady()
	if ready == nil {
		return status.Error(codes.InvalidArgument, "the first Work frame must be Ready")
	}
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	s := &slot{jobs: make(chan *job, 1), ctx: ctx, cancel: cancel}
	d.mu.Lock()
	w := d.workers[ready.GetWorkerId()]
	if w == nil {
		d.mu.Unlock()
		return status.Error(codes.FailedPrecondition, "attach before opening a work slot")
	}
	// A worker holds one stream per slot it declared; one past that and the
	// slack is a stream it was never meant to open, and the core keeps a
	// goroutine per stream it holds, so it holds no more (G-1).
	if len(w.open) >= w.slots+workStreamSlack {
		d.refuseLocked("work", "over_limit")
		d.mu.Unlock()
		return status.Errorf(codes.ResourceExhausted, "worker %q already holds %d work streams for its %d slots; this one is refused", w.id, len(w.open), w.slots)
	}
	s.w = w
	w.open[s] = struct{}{}
	d.offerLocked(s)
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(w.open, s)
		d.dropIdleLocked(s)
		d.untakeLocked(s)
		d.mu.Unlock()
	}()

	select {
	case j := <-s.jobs:
		if j == nil {
			return ctx.Err()
		}
		res := d.serve(ctx, stream, s, j)
		// The slot is given back before the job's caller hears, so a job it
		// starts next is counted against the right tenant.
		d.mu.Lock()
		d.untakeLocked(s)
		d.mu.Unlock()
		j.done <- res
		return nil
	case <-ctx.Done():
		d.mu.Lock()
		taken := s.taken
		d.dropIdleLocked(s)
		d.untakeLocked(s)
		d.mu.Unlock()
		if taken {
			// A job was handed to this slot as it went away: nothing of it
			// reached the worker, so it is retried elsewhere.
			if j := <-s.jobs; j != nil {
				j.done <- result{retry: true}
			}
		}
		return ctx.Err()
	}
}

// offerLocked hands an idle slot to the first waiter whose job it can run and
// whose tenant holds less than its share, else to the first whose job it can
// run, or keeps it idle. So a tenant at its share runs more only while no
// other tenant waits (ruling R17), and a slot never idles while a job it can
// run waits.
func (d *Dispatcher) offerLocked(s *slot) {
	pick, share := -1, d.shareLocked()
	for i, wt := range d.waiters {
		if !s.w.carries(wt.need) {
			continue
		}
		if pick < 0 {
			pick = i
		}
		if d.held[wt.tenant] < share {
			pick = i
			break
		}
	}
	if pick < 0 {
		d.idle = append(d.idle, s)
		return
	}
	wt := d.waiters[pick]
	d.waiters = append(d.waiters[:pick], d.waiters[pick+1:]...)
	d.takeLocked(s, wt.tenant)
	wt.ch <- s
}

// shareLocked is the slots one tenant may hold while another waits: half of
// the attached workers' slots, at least one.
func (d *Dispatcher) shareLocked() int {
	total := 0
	for _, w := range d.workers {
		total += w.slots
	}
	return max(total/2, 1)
}

// takeLocked marks s taken by a job of tenant.
func (d *Dispatcher) takeLocked(s *slot, tenant string) {
	s.taken, s.tenant = true, tenant
	d.held[tenant]++
}

// untakeLocked gives s's tenant its slot back; a slot not taken is left as
// it is, so every exit may call it.
func (d *Dispatcher) untakeLocked(s *slot) {
	if !s.taken {
		return
	}
	if d.held[s.tenant]--; d.held[s.tenant] <= 0 {
		delete(d.held, s.tenant)
	}
	s.taken, s.tenant = false, ""
}

// attachAllowedLocked takes one attach from the endpoint's allowance, or
// reports that it has none left.
func (d *Dispatcher) attachAllowedLocked(now time.Time) bool {
	p := &d.streams.paced
	p.tokens = min(attachBurst, p.tokens+float64(now.Sub(p.at))/float64(attachEvery))
	p.at = now
	if p.tokens < 1 {
		return false
	}
	p.tokens--
	return true
}

// refuseLocked counts a stream refused at a bound.
func (d *Dispatcher) refuseLocked(stream, reason string) {
	if d.streams.refused == nil {
		d.streams.refused = map[string]uint64{}
	}
	d.streams.refused[stream+"/"+reason]++
}

func (d *Dispatcher) dropIdleLocked(s *slot) {
	for i, x := range d.idle {
		if x == s {
			d.idle = append(d.idle[:i], d.idle[i+1:]...)
			return
		}
	}
}

// timeoutFor is the time bound of a job of kind.
func (d *Dispatcher) timeoutFor(kind workerpb.JobKind) time.Duration {
	if t := d.opt.KindTimeouts[kind]; t > 0 {
		return t
	}
	return d.opt.JobTimeout
}

// errNoSlot is the wait for an idle slot running out.
var errNoSlot = fmt.Errorf("%w: every conversion worker stayed busy", convert.ErrBusy)

// acquire takes the oldest idle slot whose worker carries every label of
// need for a job of tenant, waiting up to QueueWait. Waiters are served
// first come, first served (D9), except that a tenant at its share waits
// while another tenant is below its own (offerLocked).
func (d *Dispatcher) acquire(ctx context.Context, tenant string, need ...string) (*slot, error) {
	d.mu.Lock()
	if !d.canRunLocked(need...) {
		attached := len(d.workers) > 0
		// The label no attached worker carries says why; a need every
		// label of which some worker carries, but no one worker all of,
		// reads as no worker for it.
		label := ""
		for _, l := range need {
			if !d.canRunLocked(l) {
				label = l
				break
			}
		}
		d.mu.Unlock()
		if attached && wire.HelperLabel(label) && d.opt.Configured != nil && !d.opt.Configured[label] {
			return nil, convert.ErrNotConfigured
		}
		if attached && label == wire.LabelDjVu {
			return nil, fmt.Errorf("%w (%s): no conversion worker has DjVuLibre's %s; install djvulibre-bin where the workers run (the loomcycle-worker image carries it)", convert.ErrNoHelper, label, convert.DjVuTextProgram)
		}
		if attached && wire.HelperLabel(label) {
			// Workers are up, and none has this helper's program: an install
			// to fix where the workers run, not a pool that is down.
			return nil, fmt.Errorf("%w (%s): install it where the workers run (the loomcycle-worker image carries ffmpeg, pdftoppm, typst and merman-cli)", convert.ErrNoHelper, label)
		}
		if attached && label == wire.LabelWriteBook {
			// Workers are up, and every one predates the format: an
			// upgrade to make where the workers run.
			return nil, fmt.Errorf("%w: the conversion workers are older than this format; update them to this server's version", render.ErrUnsupported)
		}
		return nil, convert.ErrNoWorkers
	}
	// An idle slot that can run this job has no waiter that it could run
	// (offerLocked would have handed it over), so no other tenant waits for
	// it: it is taken whatever this tenant holds.
	for i, s := range d.idle {
		if s.w.carries(need) {
			d.idle = append(d.idle[:i], d.idle[i+1:]...)
			d.takeLocked(s, tenant)
			d.mu.Unlock()
			return s, nil
		}
	}
	wt := &waiter{need: need, tenant: tenant, ch: make(chan *slot, 1)}
	d.waiters = append(d.waiters, wt)
	d.mu.Unlock()

	t := time.NewTimer(d.opt.QueueWait)
	defer t.Stop()
	var cause error
	select {
	case s := <-wt.ch:
		if s == nil {
			return nil, convert.ErrNoWorkers
		}
		return s, nil
	case <-ctx.Done():
		cause = ctx.Err()
	case <-t.C:
		cause = errNoSlot
	}
	d.mu.Lock()
	for i, x := range d.waiters {
		if x == wt {
			d.waiters = append(d.waiters[:i], d.waiters[i+1:]...)
			d.mu.Unlock()
			if errors.Is(cause, errNoSlot) {
				return nil, errNoSlot
			}
			return nil, fmt.Errorf("%w: %w", convert.ErrBusy, cause)
		}
	}
	d.mu.Unlock()
	// A slot (or the news that none is left) was handed over as the wait
	// ended: give a slot back rather than lose it.
	if s := <-wt.ch; s != nil {
		d.mu.Lock()
		if s.ctx.Err() != nil {
			// Its stream is gone; its handler may already be waiting for
			// the job it was promised.
			d.mu.Unlock()
			s.jobs <- nil
		} else {
			d.untakeLocked(s)
			d.offerLocked(s)
			d.mu.Unlock()
		}
	}
	if errors.Is(cause, errNoSlot) {
		return nil, errNoSlot
	}
	return nil, fmt.Errorf("%w: %w", convert.ErrBusy, cause)
}

// ---- quarantine and stats ----

// tenantRefusedUntil is when tenant may convert again, zero when it may now.
func (d *Dispatcher) tenantRefusedUntil(tenant string) time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	until, ok := d.refusedUntil[tenant]
	if ok && !d.now().Before(until) {
		delete(d.refusedUntil, tenant)
		return time.Time{}
	}
	return until
}

// noteCrash records that a job of tenant killed its worker, and refuses the
// tenant's conversions for tenantQuarantine once that is tenantCrashLimit
// times within tenantCrashWindow. It reports whether it did. A job with no
// tenant is never counted: off a run it is the operator's own, on a
// single-tenant install it is everyone's, and a workspace worker's
// conversion child, which serves the tenants of a shared worker alike, sees
// no tenant at all; refusing "" would stop them all for one's crashes.
func (d *Dispatcher) noteCrash(tenant string) bool {
	if tenant == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	kept := d.crashes[tenant][:0]
	for _, at := range d.crashes[tenant] {
		if now.Sub(at) < tenantCrashWindow {
			kept = append(kept, at)
		}
	}
	kept = append(kept, now)
	if len(kept) < tenantCrashLimit {
		d.crashes[tenant] = kept
		return false
	}
	delete(d.crashes, tenant)
	d.refusedUntil[tenant] = now.Add(tenantQuarantine)
	return true
}

func (d *Dispatcher) quarantined(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	until, ok := d.quarantine[key]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(d.quarantine, key)
		return false
	}
	return true
}

func (d *Dispatcher) quarantineFor(key string) {
	d.mu.Lock()
	d.quarantine[key] = time.Now().Add(d.opt.QuarantineTTL)
	d.mu.Unlock()
}

func (d *Dispatcher) count(kind, outcome string, died bool) {
	d.mu.Lock()
	d.outcomes[kind+"/"+outcome]++
	if died {
		d.deaths++
	}
	d.mu.Unlock()
}

// Stats reports the pool for /metrics.
func (d *Dispatcher) Stats() convert.PoolStats {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	for k, until := range d.quarantine {
		if now.After(until) {
			delete(d.quarantine, k)
		}
	}
	st := convert.PoolStats{Workers: len(d.workers), Idle: len(d.idle), InFlight: d.inFlight, Waiting: len(d.waiters),
		Quarantined: len(d.quarantine), Jobs: make(map[string]uint64, len(d.outcomes)), Deaths: d.deaths, Respawns: d.respawns.Load()}
	for _, w := range d.workers {
		st.Slots += w.slots
	}
	for k, v := range d.outcomes {
		st.Jobs[k] = v
	}
	st.StreamsRefused = make(map[string]uint64, len(d.streams.refused))
	for k, v := range d.streams.refused {
		st.StreamsRefused[k] = v
	}
	return st
}

// ExtractionStats feeds the existing extraction gauges from the pool: its
// slots, the jobs running and the jobs waiting.
func (d *Dispatcher) ExtractionStats() (limit, inFlight, waiting int) {
	st := d.Stats()
	return st.Slots, st.InFlight, st.Waiting
}
