// Package worker is `loomcycle worker --role workspace` (RFC GW §4.1, §8): a
// process that holds workspaces as directories under a root of its own,
// attaches to the core's worker endpoint, keeps a pool of idle Op streams
// open for the core to use, and runs the ops it is handed.
//
// It loads no config, opens no store and holds no provider key. An op names a
// workspace by id; the id is the directory's name, checked so it can never
// leave the root (workspace.ValidID). Which run or tenant a workspace belongs
// to is the core's business, never the worker's.
//
// It runs open, remove and status for the core's bookkeeping, and for the
// Workspace tool a command (exec, through an engine.Engine) and the file
// tools' operations on the workspace's directory (read, write, edit, glob,
// grep, through internal/fsops).
package worker

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/convert"
	"github.com/denn-gubsky/loomcycle/internal/gitsource"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/workerlink"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/kernel"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// Defaults and bounds.
const (
	DefaultCapacity    = 8
	DefaultIdleStreams = 16
	// MaxIdleStreams bounds the idle streams a worker keeps by itself (RFC
	// GW §8).
	MaxIdleStreams = 32
	// maxExtraStreams bounds the one-op streams OpenStreams adds at once.
	maxExtraStreams = 64
	// maxInput bounds an op's input: the arguments of a write or an edit,
	// whose 1 MiB file body may grow up to six times as JSON.
	maxInput       = 8 << 20
	heartbeatEvery = 5 * time.Second
	// endWait bounds how long a finished op's stream may take to close.
	endWait = 10 * time.Second
)

// Options configure a workspace worker.
type Options struct {
	// MirrorIdle is how long a git mirror no workspace pins is kept after
	// its last use (workspace.git.mirror_idle_s,
	// LOOMCYCLE_WORKSPACE_MIRROR_IDLE_S); zero keeps them all.
	MirrorIdle time.Duration
	// Target is the dispatchers to attach to (workerlink.ParseTargets).
	Target string
	// Token is an operator token holding only workers:attach.
	Token string
	// ID names the worker to the core; default the host name, which must not
	// change across restarts (defaultID).
	ID string
	// ParentPID, when set, ends the worker once its parent is gone: the
	// runtime sets it on the worker it starts as its child (workspace.mode
	// local).
	ParentPID    int
	BuildVersion string
	// Root is the directory the workspaces are made in.
	Root string
	// Engine runs commands: host (the default) or container.
	Engine string
	// Container configures the container engine. The worker fills its
	// user (its own uid:gid), worker key and commands.
	Container engine.ContainerOptions
	// HostEgress gives each workspace of a host worker a loopback port its
	// commands reach their routes at (LOOMCYCLE_WORKSPACE_HOST_EGRESS; RFC
	// GW P4 plan O13). Not a boundary: the port takes a per-workspace
	// secret, which this user's own processes can read (engine.Host).
	HostEgress bool
	// browser is whether the container engine's session image carries the
	// browser, probed at the start; it adds the browser label.
	browser bool
	// snapshot is whether the session image also carries python3 and the
	// surface snapshot driver (RFC IE §4.2), probed at the start; it adds
	// the surface-snapshot label.
	snapshot bool
	// link is whether the container engine's session image carries
	// loomlink on its PATH (RFC HL ruling 9), probed at the start; it adds
	// the link label on a container worker.
	link bool
	// hostEgress is the handler a host workspace's port serves, set by
	// wireEgress.
	hostEgress func(workspace string) http.Handler
	// euid is this process's effective uid; nil is os.Geteuid. Tests set it.
	euid func() int
	// Capacity is the workspaces in use at most, parked ones not counted;
	// default DefaultCapacity.
	Capacity int
	// IdleStreams is the idle Op streams kept open; default 16, at most 32.
	IdleStreams int
	// Toolchains are reported to the core; nil probes the engine for
	// ToolchainProbes.
	Toolchains []string
	// ToolchainProbes are the toolchains the engine is probed for
	// (LOOMCYCLE_WORKSPACE_TOOLCHAINS, RFC HH §1; ParseToolchains). nil
	// probes for DefaultToolchains, and only a declared list warns of a
	// toolchain not found.
	ToolchainProbes []engine.Toolchain
	// Commands, when not empty, are the programs an exec may start with
	// (LOOMCYCLE_WORKSPACE_COMMANDS); see engine.Host.Commands.
	Commands []string
	// Personal makes this a user's own worker (RFC GW §4.5): it offers
	// Roots, directories of the user's machine named at its start, on the
	// host engine. Its token must be a personal worker token of that user.
	Personal bool
	// Roots are the directories a personal worker offers, by name.
	Roots []Root
	// Labels are the conversion labels (conversion/wire.Label*) of the
	// helpers this worker's conversion child has, reported at attach: what
	// a workspace's file can be converted to here (RFC GW D34). A worker
	// that converts nothing reports none.
	Labels []string
	// Convert runs the conversions of a workspace's files. nil starts the
	// conversion child ConvertChild describes; with neither, the worker
	// converts nothing and refuses the convert ops.
	Convert convert.Client
	// ConvertChild is the conversion child to start when Convert is nil.
	ConvertChild *ConvertChild
	// MeasureBudget bounds the walk that counts a workspace's bytes for its
	// quota; past it the count is an estimate. Zero is 10 s.
	MeasureBudget time.Duration
	// Observe, when set, is called with each op's name and arguments as
	// the op arrives. A test seam, not a setting: it is how a test sees
	// everything the core asked this worker.
	Observe  func(op string, args []byte)
	TLS      *tls.Config
	Insecure bool
	// Resolve and ResolveEvery are workerlink's.
	Resolve      func(ctx context.Context, host string) ([]string, error)
	ResolveEvery time.Duration
	Logger       *slog.Logger
}

// ErrRefused is the core refusing this worker for good: a token that may not
// attach a worker, another protocol version.
var ErrRefused = workerlink.ErrRefused

// Run serves the dispatchers until ctx ends, reconnecting with backoff.
func Run(ctx context.Context, opt Options) error {
	if opt.Token == "" {
		return errors.New("workspace worker: LOOMCYCLE_WORKER_TOKEN is not set")
	}
	if opt.Target == "" {
		return errors.New("workspace worker: no dispatcher address (--dispatcher)")
	}
	if opt.Root == "" {
		return errors.New("workspace worker: LOOMCYCLE_WORKSPACE_ROOT is not set")
	}
	if opt.Engine == "" {
		opt.Engine = workspace.EngineHost
	}
	if opt.Engine != workspace.EngineHost && opt.Engine != workspace.EngineContainer {
		return fmt.Errorf("workspace worker: engine %q is not one this worker runs (want host or container)", opt.Engine)
	}
	if err := engine.CheckToolchains(opt.ToolchainProbes); err != nil {
		return fmt.Errorf("workspace worker: %w", err)
	}
	if opt.Capacity <= 0 {
		opt.Capacity = DefaultCapacity
	}
	if opt.IdleStreams <= 0 {
		opt.IdleStreams = DefaultIdleStreams
	}
	opt.IdleStreams = min(opt.IdleStreams, MaxIdleStreams)
	if opt.ID == "" {
		opt.ID = defaultID()
	}
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	root, err := filepath.Abs(opt.Root)
	if err != nil {
		return fmt.Errorf("workspace worker: the root: %w", err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("workspace worker: making the root: %w", err)
	}
	opt.Root = root
	switch {
	case opt.Personal && opt.Engine != workspace.EngineHost:
		return errors.New("workspace worker: a personal worker runs on the host engine (RFC GW §4.5)")
	case opt.Personal && len(opt.Roots) == 0:
		return errors.New("workspace worker: a personal worker needs at least one --root name=path")
	case !opt.Personal && len(opt.Roots) > 0:
		return errors.New("workspace worker: --root is for a personal worker (--personal)")
	}
	if opt.Personal {
		roots, err := checkRoots(root, opt.Roots)
		if err != nil {
			return fmt.Errorf("workspace worker: %w", err)
		}
		opt.Roots = roots
	}
	targets, err := workerlink.ParseTargets(opt.Target)
	if err != nil {
		return err
	}
	log := opt.Logger.With("component", "workspace-worker", "worker_id", opt.ID)
	if opt.ParentPID > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		safego.Go(ctx, "workspace.worker.parent", func() { workerlink.WatchParent(ctx, opt.ParentPID, cancel) })
	}
	// The session network's requests reach this worker's egress handler
	// (RFC GW §6.3); self is set below, before any session can start.
	var self *worker
	wireEgress(&opt, &self)
	// A git workspace's session sees its mirror's objects read-only (RFC GW
	// §4.2): the container engine asks which mirror when it makes one.
	opt.Container.MirrorKeyFor = func(id string) string {
		if self == nil {
			return ""
		}
		return self.MirrorKeyOf(id)
	}
	// go-git's HTTP clients go through gitsource's dispatcher, which takes
	// each operation's transport from its context: here, the op's Egress
	// streams to the core.
	gitsource.InstallTransport()
	eng, err := newEngine(ctx, &opt, log)
	if err != nil {
		return err
	}
	defer eng.Close()
	if opt.Convert == nil && opt.ConvertChild != nil {
		c, stop, err := startConverter(opt.BuildVersion, opt.ConvertChild, log)
		if err != nil {
			log.Warn("cannot start the conversion child; this worker converts no workspace file", "err", err)
		} else {
			defer stop()
			opt.Convert = c
		}
	}
	if opt.Convert == nil {
		opt.Labels = nil
	}
	// After the conversion labels, which the line above may clear: the
	// browser is the session image's, not the conversion child's.
	if opt.browser {
		opt.Labels = append(opt.Labels, workspace.LabelBrowser)
		log.Info("the session image carries a browser; this worker takes screenshots")
	}
	if opt.snapshot {
		opt.Labels = append(opt.Labels, workspace.LabelSurfaceSnapshot)
		log.Info("the session image carries the snapshot driver; this worker draws surface snapshots")
	}
	// The checkpoint mechanism is the disk's, probed once and reported as a
	// label (RFC GW §5.4).
	mech := probeMechanism(root)
	opt.Labels = append(opt.Labels, workspace.CheckpointLabelPrefix+mech, workspace.GitLabel)
	// A host worker gives a linked workspace's processes the link's address
	// and loomlink (RFC HL §3). A container worker does so through a relay
	// in the session, and only when its image carries loomlink (ruling 9):
	// otherwise it is placed no linked workspace.
	if opt.Engine == workspace.EngineHost || opt.link {
		opt.Labels = append(opt.Labels, workspace.LinkLabel)
	} else {
		log.Info("the session image carries no loomlink; this worker opens no workspace with channels")
	}
	log.Info("checkpoints are recorded by this mechanism", "mechanism", mech)
	w := &worker{opt: opt, log: log, engine: eng, mech: mech}
	if opt.Personal {
		w.opt.Labels = append(w.opt.Labels, w.rootLabels()...)
		if err := w.loadBindings(); err != nil {
			return fmt.Errorf("workspace worker: reading the roots' bindings: %w", err)
		}
		log.Warn("a personal worker: agents of this user reach these directories, and by absolute path beyond them, with this user's rights", "roots", len(opt.Roots))
	}
	self = w
	// The kernels die with the worker; the next cell after it comes back
	// says kernel_restarted (RFC GW §5.7). A host worker writes the drivers
	// it carries into its root; a session image carries its own copies
	// (Dockerfile.workspace), at a path only the session sees.
	kopt := kernel.Options{Engine: eng, DriverDir: filepath.Join(root, driversDir), MarkDir: root, Logger: log, EnvFor: w.kernelLinkEnv, PathFor: w.kernelLinkPath}
	if opt.Engine == workspace.EngineContainer {
		kopt.Drivers = &kernel.Drivers{Python: kernel.ImageDriversDir + "/python_driver.py", Node: kernel.ImageDriversDir + "/node_driver.js"}
	}
	w.kernels = kernel.NewManager(kopt)
	defer w.kernels.Close()
	// The servers die with the worker, before the engine closes.
	defer w.servers.Close()
	w.cleanWork()
	// Before any server starts: a marker now is one the last run left.
	w.loadLinkMarkers()
	w.runMirrorSweep(ctx)
	return workerlink.Serve(ctx, targets, workerlink.Options{
		TLS: opt.TLS, Insecure: opt.Insecure, Resolve: opt.Resolve, ResolveEvery: opt.ResolveEvery,
		Name: "workspace.worker", Logger: log,
	}, w.session)
}

// newEngine makes the engine opt names and fills opt.Toolchains when it is
// nil: on host, what the machine's PATH has; on container, what the session
// image has, found by starting one session under the same confinement. The
// container engine also removes the sessions a previous run of this worker
// left.
func newEngine(ctx context.Context, opt *Options, log *slog.Logger) (engine.Engine, error) {
	probes, declared := opt.ToolchainProbes, opt.ToolchainProbes != nil
	if !declared {
		probes = DefaultToolchains()
	}
	if opt.Engine == workspace.EngineHost {
		euid := os.Geteuid
		if opt.euid != nil {
			euid = opt.euid
		}
		if err := workspace.HostEngineUserError(euid()); err != nil {
			return nil, fmt.Errorf("workspace worker: %w", err)
		}
		log.Warn("the host engine runs commands as this process's user, with no isolation; use it only on a trusted machine", "root", opt.Root)
		if opt.Toolchains == nil {
			opt.Toolchains = DetectToolchains(probes)
			if declared {
				warnMissing(log, probes, opt.Toolchains)
			}
		}
		return &engine.Host{Commands: opt.Commands, Egress: opt.hostEgress}, nil
	}
	co := opt.Container
	// The session runs as this process's user: files the worker writes and
	// files a command writes then have one owner. NewContainer refuses root.
	co.User = fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	co.WorkerKey = engine.WorkerKey(opt.ID, opt.Root)
	co.Commands = opt.Commands
	c, err := engine.NewContainer(co)
	if err != nil {
		return nil, fmt.Errorf("workspace worker: %w", err)
	}
	tc, err := c.Probe(ctx, probes)
	if err != nil {
		return nil, fmt.Errorf("workspace worker: %w", err)
	}
	if opt.Toolchains == nil {
		opt.Toolchains = tc
		if declared {
			warnMissing(log, probes, tc)
		}
	}
	// A failed probe is no browser: the worker then never offers a
	// screenshot (fail closed), and says why.
	if ok, err := c.ProbeBrowser(ctx); err != nil {
		log.Warn("cannot tell whether the session image carries a browser; this worker takes no screenshot", "err", err)
	} else {
		opt.browser = ok
	}
	// The same for the snapshot driver (RFC IE §4.2).
	if ok, err := c.ProbeSnapshot(ctx); err != nil {
		log.Warn("cannot tell whether the session image carries the snapshot driver; this worker draws no surface snapshot", "err", err)
	} else {
		opt.snapshot = ok
	}
	// The same for loomlink: a failed probe is no link label.
	if ok, err := c.ProbeLink(ctx); err != nil {
		log.Warn("cannot tell whether the session image carries loomlink; this worker opens no workspace with channels", "err", err)
	} else {
		opt.link = ok
	}
	if err := c.Reconcile(ctx); err != nil {
		return nil, fmt.Errorf("workspace worker: %w", err)
	}
	log.Info("commands run in a container per workspace", "image", co.Image, "runtime", co.Runtime, "toolchains", opt.Toolchains)
	return c, nil
}

// defaultID is the host's name. It must stay the same across restarts: the
// core keys a worker's workspace rows on it, and a worker that came back
// under a new id would have every directory it holds read as unknown and
// removed. Two workers on one host each need an --id of their own.
func defaultID() string {
	host, _ := os.Hostname()
	// A hostname may carry characters the core refuses in an id.
	out := []byte(host)
	for i, c := range out {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '-', c == '_':
		default:
			out[i] = '-'
		}
	}
	if len(out) > 128 {
		out = out[:128]
	}
	if len(out) == 0 {
		return "workspace-worker"
	}
	return string(out)
}

type worker struct {
	opt    Options
	log    *slog.Logger
	engine engine.Engine
	// kernels are the workspaces' interpreters; nil runs none.
	kernels *kernel.Manager
	// servers are the workspaces' long-lived commands (RFC GW §5.3).
	servers servers
	// lost are the linked workspaces a previous run of the worker left
	// running servers in (link_notices.go).
	lost lostNotices
	// mu serialises open's capacity check with the directory it makes, or
	// with the parked workspace it puts back in use. It guards working.
	mu sync.Mutex
	// working are the ops in each workspace, which a park ends.
	working map[string]*inFlight
	// mirrorMu guards mirrorLocks, one lock per mirror (git.go).
	mirrorMu    sync.Mutex
	mirrorLocks map[string]chan struct{}
	// quotas is each workspace's disk count and write lock.
	quotas quotas
	// disk measures the workspaces something runs in (disk_watch.go).
	disk diskWatches
	// measured, when a test sets it, is called after each count
	// measureLocked makes.
	measured func()
	// extra counts the one-op streams OpenStreams opened and still open.
	extra atomic.Int32
	// links are the attached connections a session's request out is sent
	// to the core on (egress_client.go).
	links egressLinks
	// apiWaitForTest, when set, replaces apiAnswerWait. Tests only.
	apiWaitForTest time.Duration
	// freeDiskForTest, when set, replaces freeDisk. Tests only.
	freeDiskForTest func(dir string) (int64, bool)
	// mech is the checkpoint mechanism probed at start (RFC GW §5.4);
	// empty copies.
	mech string
	// loomlinkMu guards loomlinkBin, the folder the host engine's copy of
	// loomlink was written to (link.go), once written.
	loomlinkMu  sync.Mutex
	loomlinkBin string
	// rootMu guards bound, the workspace ids bound to a root on a personal
	// worker (RFC GW §4.5), id → root name.
	rootMu sync.Mutex
	bound  map[string]string
	// tplMu serialises the template cache: a copy out of it, a tree put
	// into it, and an eviction (RFC GW §5.5).
	tplMu sync.Mutex
	// shots holds the workspaces a screenshot is being taken of: one
	// browser per workspace at a time (P10 plan §10).
	shots sync.Map
	// shotTimeout is one shot's bound; zero is workspace.ScreenshotTimeout.
	shotTimeout time.Duration
}

func (w *worker) outgoing(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, workspace.MDAuthorization, "Bearer "+w.opt.Token)
}

// held lists the workspace directories under the root.
func (w *worker) held() ([]string, error) {
	ents, err := os.ReadDir(w.opt.Root)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() && workspace.ValidID(e.Name()) {
			out = append(out, e.Name())
		}
	}
	// A workspace bound to a root on a personal worker is held too.
	return append(out, w.boundIDs()...), nil
}

// refused reports whether a status from the core says retrying cannot help.
func refused(err error) bool {
	switch status.Code(err) {
	case codes.Unauthenticated, codes.PermissionDenied, codes.FailedPrecondition, codes.InvalidArgument:
		return true
	}
	return false
}

// session is one attachment: Hello, Welcome, heartbeats, the core's control
// messages, and the idle Op streams.
func (w *worker) session(parent context.Context, conn *grpc.ClientConn, log *slog.Logger) error {
	client := workspacepb.NewWorkspaceServiceClient(conn)
	ctx, cancel := context.WithCancel(w.outgoing(parent))
	defer cancel()
	held, err := w.held()
	if err != nil {
		return fmt.Errorf("listing the workspaces on disk: %w", err)
	}
	att, err := client.Attach(ctx)
	if err != nil {
		return err
	}
	if err := att.Send(&workspacepb.WorkerMessage{Msg: &workspacepb.WorkerMessage_Hello{Hello: &workspacepb.Hello{
		WorkerId: w.opt.ID, ProtocolVersion: workspace.ProtocolVersion, BuildVersion: w.opt.BuildVersion,
		Engine: w.opt.Engine, Toolchains: w.opt.Toolchains, Labels: w.opt.Labels,
		Capacity: uint32(w.opt.Capacity), HeldWorkspaces: held, IdleStreams: uint32(w.opt.IdleStreams),
	}}}); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	// A Send that met io.EOF means the core already ended the stream, a
	// refusal sent before it read the Hello; only Recv returns its status.
	ctl, err := att.Recv()
	if err != nil {
		if refused(err) {
			return fmt.Errorf("%w: %v", ErrRefused, status.Convert(err).Message())
		}
		return err
	}
	if b := ctl.GetWelcome().GetBuildVersion(); b != w.opt.BuildVersion {
		log.Warn("the dispatcher runs another build", "dispatcher_build", b, "build", w.opt.BuildVersion)
	}
	log.Info("attached to the dispatcher", "engine", w.opt.Engine, "capacity", w.opt.Capacity, "toolchains", w.opt.Toolchains, "held", len(held))
	// While attached, this connection can carry the sessions' requests out.
	defer w.links.add(client, ctl.GetWelcome().GetReplicaId())()

	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	// What the worker's last run left running is reported lost over the
	// first connection that gets it through (RFC HL §4, ruling 5).
	wg.Add(1)
	safego.Go(ctx, "workspace.worker.lost-notices", func() {
		defer wg.Done()
		w.sendLostNotices(ctx, client, log)
	})
	for range w.opt.IdleStreams {
		wg.Add(1)
		safego.Go(ctx, "workspace.worker.stream", func() {
			defer wg.Done()
			for ctx.Err() == nil {
				if err := w.serveOne(ctx, client); err != nil && ctx.Err() == nil {
					log.Warn("an op stream ended", "err", err)
					select {
					case <-ctx.Done():
					case <-time.After(workerlink.BackoffMin):
					}
				}
			}
		})
	}

	// Control messages arrive on a goroutine of their own; every Send on the
	// Attach stream happens below, on this one.
	// It is in wg itself, so the Adds it makes for extra streams never race
	// the Wait above with the count at zero.
	removes := make(chan []string, 4)
	errc := make(chan error, 1)
	wg.Add(1)
	safego.Go(ctx, "workspace.worker.control", func() {
		defer wg.Done()
		for {
			m, err := att.Recv()
			if err != nil {
				errc <- err
				return
			}
			switch {
			case m.GetRemove() != nil:
				select {
				case removes <- m.GetRemove().GetWorkspaceIds():
				case <-ctx.Done():
					return
				}
			case m.GetOpenStreams() != nil:
				w.openExtra(ctx, client, &wg, int(m.GetOpenStreams().GetN()), log)
			}
		}
	})
	t := time.NewTicker(heartbeatEvery)
	defer t.Stop()
	for {
		select {
		case err := <-errc:
			return err
		case ids := <-removes:
			gone := w.removeAll(ids, log)
			if err := att.Send(&workspacepb.WorkerMessage{Msg: &workspacepb.WorkerMessage_Removed{Removed: &workspacepb.Removed{WorkspaceIds: gone}}}); err != nil {
				return err
			}
		case <-t.C:
			n, _ := w.held()
			if err := att.Send(&workspacepb.WorkerMessage{Msg: &workspacepb.WorkerMessage_Heartbeat{Heartbeat: &workspacepb.Heartbeat{Held: uint32(len(n))}}}); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// openExtra opens n streams that each carry one op, within maxExtraStreams.
func (w *worker) openExtra(ctx context.Context, client workspacepb.WorkspaceServiceClient, wg *sync.WaitGroup, n int, log *slog.Logger) {
	for range n {
		if w.extra.Add(1) > maxExtraStreams {
			w.extra.Add(-1)
			return
		}
		wg.Add(1)
		safego.Go(ctx, "workspace.worker.extra-stream", func() {
			defer wg.Done()
			defer w.extra.Add(-1)
			if err := w.serveOne(ctx, client); err != nil && ctx.Err() == nil {
				log.Warn("an extra op stream ended", "err", err)
			}
		})
	}
}

// removeAll removes the directories of ids the core named, and returns the
// ids now gone. An id that is not a workspace id is never touched.
func (w *worker) removeAll(ids []string, log *slog.Logger) []string {
	var gone []string
	for _, id := range ids {
		if !workspace.ValidID(id) {
			continue
		}
		if _, ok := w.boundRoot(id); ok {
			// A root is the user's own: only its binding goes.
			if a := w.removeBound(context.Background(), id); a.class != "" {
				log.Warn("cannot unbind a root workspace the dispatcher released", "workspace_id", id, "err", a.detail)
				continue
			}
			gone = append(gone, id)
			continue
		}
		w.kernels.Drop(id)
		w.servers.Drop(id)
		// The session first, so nothing still running writes into the
		// directory while it is removed.
		if err := w.engine.Forget(context.Background(), id); err != nil {
			log.Warn("cannot end the session of a workspace the dispatcher released", "workspace_id", id, "err", err)
			continue
		}
		if err := w.removeOwnDir(id); err != nil {
			log.Warn("cannot remove a workspace the dispatcher released", "workspace_id", id, "err", err)
			continue
		}
		w.dropGitSoon(id, log)
		if err := w.dropCheckpoints(id); err != nil {
			log.Warn("cannot remove the checkpoints of a workspace the dispatcher released", "workspace_id", id, "err", err)
			continue
		}
		w.dropQuota(id)
		_ = w.unpark(id)
		gone = append(gone, id)
	}
	if len(gone) > 0 {
		log.Info("removed workspaces released while away", "count", len(gone))
	}
	return gone
}
