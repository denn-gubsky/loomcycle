package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/conversion/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/conversion/local"
	"github.com/denn-gubsky/loomcycle/internal/conversion/wire"
	"github.com/denn-gubsky/loomcycle/internal/conversion/workerpb"
	"github.com/denn-gubsky/loomcycle/internal/convert"
	"github.com/denn-gubsky/loomcycle/internal/files/render"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/workerlink"
	wsdispatch "github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
)

// minWorkerToken is the shortest LOOMCYCLE_WORKER_TOKEN a worker endpoint on
// the network accepts: a token that can be guessed lets anyone who reaches
// the port read every file sent for conversion.
const minWorkerToken = 32

// startConversion starts the conversion worker pool when conversion.mode asks
// for one (RFC GO) and returns the dispatcher every conversion goes through;
// nil in mode inprocess, where nothing is started and every conversion runs
// in this process as before.
//
// Mode local: a Unix socket in a private directory, and conversion.local.workers
// children of this binary that attach to it. Mode remote: workers of their
// own attach with LOOMCYCLE_WORKER_TOKEN to the worker endpoint, which
// serveWorkerEndpoint opens. local+remote: both, one pool. The children are
// stopped, and the listeners closed, at shutdown.
func (b *boot) startConversion() *dispatch.Dispatcher {
	cv := b.cfg.Conversion.Resolved()
	if !cv.LocalWorkers() && !cv.RemoteWorkers() {
		return nil
	}
	// The children's binary and socket come first. Local workers that
	// cannot start stop the boot, whether the mode was written or is the
	// default: converting in process instead would parse hostile files and
	// run the helper programs inside the runtime, which only an explicit
	// conversion.mode: inprocess may choose (ruling R4 of the 2026-11-29
	// re-grade).
	var (
		bin, socket string
		localL      net.Listener
		closeSocket func()
	)
	if cv.LocalWorkers() {
		var err error
		bin, err = os.Executable()
		if err == nil {
			localL, socket, closeSocket, err = local.Listen()
		}
		if err != nil {
			fatal("conversion: cannot start local workers (write conversion.mode: inprocess to convert in this process instead)", "err", err)
		}
	}
	token, err := conversionToken(cv)
	if err != nil {
		fatal("conversion: "+err.Error(), "mode", cv.Mode)
	}
	h := conversionHelpers(b.cfg)
	d := dispatch.New(dispatch.Options{
		Scratch:       conversionSpoolDir(b.cfg),
		Configured:    h.configured(),
		Token:         token,
		BuildVersion:  buildVersion,
		QueueWait:     time.Duration(cv.QueueWaitS) * time.Second,
		QuarantineTTL: time.Duration(cv.QuarantineTTLS) * time.Second,
		KindTimeouts:  h.timeouts,
		Logger:        slog.Default(),
	})
	// The worker endpoint's server is shared with the workspace service
	// (RFC GW), registered on it before this; its flow-control windows apply
	// to every service.
	srv := b.workerServer()
	d.Register(srv)
	// closers end the listeners after the server stops; stopChildren runs
	// before it, so no child is mid-job when its streams end.
	var (
		closers      []func()
		stopChildren = func() {}
	)
	if cv.LocalWorkers() {
		// The private socket has a server of its own, so the dispatcher
		// knows a stream from it by the server that serves it, never by
		// what the worker sends: the runtime's own children attach
		// unpaced. Same windows as the shared endpoint's server.
		localSrv := grpc.NewServer(workerlink.ServerOptions()...)
		d.RegisterLocal(localSrv)
		safego.Go(context.Background(), "conversion.dispatcher.local", func() {
			if err := localSrv.Serve(localL); err != nil {
				slog.Warn("conversion dispatcher stopped", "err", err, "addr", localL.Addr().String())
			}
		})
		closers = append(closers, localSrv.Stop)
		sup := local.Start(local.Options{
			Binary: bin, Socket: socket, Token: token,
			Workers: cv.Local.Workers, MemoryLimitMB: cv.Local.MemoryLimitMB,
			Rasterize: h.rasterize, Media: h.media, Encode: h.encode, Wrapper: b.cfg.Env.HelperWrapper,
			WritePDF: b.cfg.Env.RenderPDFCommand, Draw: b.cfg.Env.RenderDiagramCommand,
			DjVuText: h.djvuText, DjVuInspect: h.djvuInspect, DjVuRasterize: h.djvuRasterize,
			OnRespawn: d.AddRespawn, Logger: slog.Default(),
		})
		stopChildren = sup.Stop
		closers = append(closers, closeSocket)
		slog.Info("conversion workers started", "workers", cv.Local.Workers, "memory_limit_mb", cv.Local.MemoryLimitMB)
	}
	b.addCleanup(func() {
		stopChildren()
		srv.Stop()
		for _, c := range closers {
			c()
		}
	})
	slog.Info("conversion pool started", "mode", cv.Mode)
	return d
}

// workerServer is the worker endpoint's gRPC server, built on first use.
// Every worker service registers on it before any listener serves it: the
// workspace service (startWorkspace), then the conversion service
// (startConversion), then the network listener (serveWorkerEndpoint).
func (b *boot) workerServer() *grpc.Server {
	if b.workerSrv == nil {
		b.workerSrv = grpc.NewServer(workerlink.ServerOptions()...)
		srv := b.workerSrv
		// Registered first, so it runs after the services' own cleanups;
		// a second Stop is a no-op.
		b.addCleanup(srv.Stop)
	}
	return b.workerSrv
}

// serveWorkerEndpoint opens the worker endpoint on the network when
// conversion.mode or workspace.mode attaches workers of their own, and serves
// every service registered on it.
func (b *boot) serveWorkerEndpoint() {
	cv := b.cfg.Conversion.Resolved()
	ws := b.cfg.Workspace.Resolved()
	if b.workerSrv == nil || (!cv.RemoteWorkers() && !ws.RemoteWorkers()) {
		return
	}
	ep := b.cfg.ResolvedWorkerEndpoint()
	l, err := net.Listen("tcp", ep.Listen)
	if err != nil {
		fatal("cannot open the worker endpoint", "listen", ep.Listen, "err", err)
	}
	if ep.TLS.Enabled() {
		tc, err := workerlink.ServerTLS(ep.TLS.CertFile, ep.TLS.KeyFile, ep.TLS.ClientCAFile)
		if err != nil {
			fatal("worker_endpoint.tls: "+err.Error(), "listen", ep.Listen)
		}
		l = workerlink.TLSListener(l, tc)
	}
	srv := b.workerSrv
	safego.Go(context.Background(), "worker.endpoint", func() {
		if err := srv.Serve(l); err != nil {
			slog.Warn("worker endpoint stopped", "err", err, "addr", l.Addr().String())
		}
	})
	b.addCleanup(func() { l.Close() })
	slog.Info("worker endpoint listening", "listen", ep.Listen, "tls", ep.TLS.Enabled(), "client_certs", ep.TLS.ClientCAFile != "",
		"conversion", cv.RemoteWorkers(), "workspace", ws.RemoteWorkers())
}

// startWorkspace builds the workspace dispatcher (RFC GW) when workspace.mode
// serves workspaces, and returns it; nil when off. In mode remote (and
// local+remote) it registers on the worker endpoint; in mode local (and
// local+remote) it starts the local worker on a private socket
// (startLocalWorkspace). It answers workers Unavailable until the boot
// activates it with the store and the token resolver, which exist only later.
func (b *boot) startWorkspace() *wsdispatch.Dispatcher {
	ws := b.cfg.Workspace.Resolved()
	if !ws.Serves() {
		return nil
	}
	// The replica id is told to each worker at attach, so a workspace
	// program's call reaches the replica that runs its run (RFC IO Q-A).
	opt := wsdispatch.Options{BuildVersion: buildVersion, ReplicaID: b.cfg.Env.ReplicaID, Logger: slog.Default()}
	// RFC GW P13: read through the server's live config at each attach and
	// recheck. The server is built after this, but before Activate, and the
	// dispatcher reads its activation first on every attach, so nothing
	// asks before b.srv is set; nil is off.
	opt.PersonalWorkers = func() bool { return b.srv != nil && b.srv.PersonalWorkersOn() }
	var token, tenant, why string
	if ws.LocalWorker() {
		var err error
		if token, err = local.NewToken(); err != nil {
			fatal("workspace: cannot make the local worker's token", "err", err)
		}
		tenant, why = b.cfg.WorkspaceLocalTenant()
		opt.LocalToken, opt.LocalTenant = token, tenant
	}
	d := wsdispatch.New(opt)
	if ws.RemoteWorkers() {
		d.Register(b.workerServer())
		slog.Warn("workspace: serving workspace workers; the host engine runs an agent's commands as the worker's user, with no isolation")
	}
	if ws.LocalWorker() {
		b.startLocalWorkspace(d, token, tenant, why)
	}
	return d
}

// conversionToken is the token workers present. A worker endpoint on the
// network takes the operator's LOOMCYCLE_WORKER_TOKEN and refuses to start
// without one of at least minWorkerToken characters (RFC GO §5.9); the local
// children then present it too. Local alone makes one for this boot.
func conversionToken(cv config.ConversionConfig) (string, error) {
	if !cv.RemoteWorkers() {
		return local.NewToken()
	}
	token := strings.TrimSpace(os.Getenv("LOOMCYCLE_WORKER_TOKEN"))
	if len(token) < minWorkerToken {
		return "", fmt.Errorf("mode %s listens on the network and needs LOOMCYCLE_WORKER_TOKEN of at least %d characters (for example: openssl rand -hex 32)", cv.Mode, minWorkerToken)
	}
	return token, nil
}

// helperSettings are the operator's helper command lines a local worker runs
// and the time bound of each helper's jobs.
type helperSettings struct {
	rasterize, media, encode string
	// djvuText, djvuInspect and djvuRasterize are transcription.ocr.djvu's
	// commands.
	djvuText, djvuInspect, djvuRasterize string
	timeouts                             map[workerpb.JobKind]time.Duration
}

// conversionHelpers reads the helper settings from the transcription and
// speech blocks: a job runs under the same bound in a worker as it would in
// this process.
func conversionHelpers(cfg *config.Config) helperSettings {
	h := helperSettings{timeouts: map[workerpb.JobKind]time.Duration{
		workerpb.JobKind_JOB_KIND_PDF_RENDER: convert.RasterizeTimeout,
		// A PDF render is the slow one; md, html and docx are bound inside
		// the worker by convert.RenderTimeout.
		workerpb.JobKind_JOB_KIND_DOCUMENT_RENDER: convert.PDFRenderTimeout,
		workerpb.JobKind_JOB_KIND_DIAGRAM_DRAW:    render.DiagramTimeout,
	}}
	t := cfg.Transcription.Resolved()
	if t.OCR != nil && t.OCR.Rasterize != nil {
		h.rasterize = t.OCR.Rasterize.Command
	}
	if t.OCR != nil && t.OCR.DjVu != nil {
		if t.OCR.DjVu.Text != nil {
			h.djvuText = t.OCR.DjVu.Text.Command
		}
		if t.OCR.DjVu.Inspect != nil {
			h.djvuInspect = t.OCR.DjVu.Inspect.Command
		}
		if t.OCR.DjVu.Rasterize != nil {
			h.djvuRasterize = t.OCR.DjVu.Rasterize.Command
		}
	}
	if t.STT != nil {
		if t.STT.Media != nil {
			h.media = t.STT.Media.Command
		}
		if t.STT.TimeoutSeconds > 0 {
			h.timeouts[workerpb.JobKind_JOB_KIND_MEDIA_CONVERT] = time.Duration(t.STT.TimeoutSeconds) * time.Second
		}
	}
	if sp := cfg.Speech.Resolved(); sp != nil {
		if sp.Encode != nil {
			h.encode = sp.Encode.Command
		}
		if sp.TimeoutSeconds > 0 {
			h.timeouts[workerpb.JobKind_JOB_KIND_AUDIO_ENCODE] = time.Duration(sp.TimeoutSeconds) * time.Second
		}
	}
	return h
}

// configured are the helper labels whose command the core sets.
func (h helperSettings) configured() map[string]bool {
	return map[string]bool{
		wire.LabelRender: h.rasterize != "",
		wire.LabelMedia:  h.media != "",
		wire.LabelEncode: h.encode != "",
		// PDF renders have a default helper (Typst) on every worker that
		// has the program: a worker lacking it is a program to install.
		wire.LabelWritePDF: true,
		// Diagrams likewise: a worker with the renderer installed draws them,
		// and a render with none left draws nothing (RFC GR P4d).
		wire.LabelDraw: true,
		// DjVu likewise (RFC GV P3): a worker with DjVuLibre installed reads
		// it, so a worker without is a program to install.
		wire.LabelDjVu: true,
		// And rendering its pages for OCR (RFC GV P4) with ddjvu.
		wire.LabelDjVuRender: true,
	}
}

// conversionSpoolDir is where the core spools a converted recording from a
// worker: a directory of the data dir, on disk, rather than the system temp
// directory, which a container often keeps in memory. Empty (the system temp
// directory) when there is no data dir or it cannot be made.
func conversionSpoolDir(cfg *config.Config) string {
	if cfg.Env.DataDir == "" {
		return ""
	}
	dir := filepath.Join(cfg.Env.DataDir, "conversion-spool")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		slog.Warn("conversion: cannot make the spool directory; using the system temp directory", "dir", dir, "err", err)
		return ""
	}
	return dir
}
