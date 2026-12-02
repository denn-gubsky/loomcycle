// Package convert is the one seam every file conversion the runtime does
// passes through (RFC GO): extracting a document's text, cutting pages out of
// a PDF, rendering a page for OCR, turning a recording into a WAV, encoding
// synthesized speech, re-encoding an image a model refused, writing a
// Document back out as a file (RFC GR), and unpacking an archive in a
// workspace (RFC GW D34).
//
// These are the jobs whose memory a hostile or merely large file decides, so
// they are the ones a deployment may want out of the core's process. A Client
// is handed bytes and returns bytes, never a path: whatever runs the job needs
// no access to a run's volumes, which is what lets it run elsewhere.
//
// InProcess runs every job in this process, as the runtime always has. A
// pool of worker processes behind a dispatcher implements the same Client
// (RFC GO P1).
package convert

import (
	"context"
	"errors"
	"io"

	"github.com/denn-gubsky/loomcycle/internal/files/extract"
	"github.com/denn-gubsky/loomcycle/internal/files/unpack"
)

// Client runs conversion jobs.
type Client interface {
	// Extract reads a document of mediaType and writes its Markdown and
	// images to sink, as extract.Registry.Extract does. ErrUnsupported when
	// no extractor reads the type.
	Extract(ctx context.Context, mediaType string, r io.ReaderAt, size int64, sink extract.Sink, opts extract.Options) (extract.Report, error)
	// SelectPages cuts the given pages (counted from 1) out of a PDF into a
	// PDF of their own.
	SelectPages(ctx context.Context, r io.ReaderAt, size int64, pages []int) ([]byte, error)
	// RenderPage renders a one-page PDF to a PNG for OCR. language is the
	// OCR language hint the operator's rasteriser may take.
	RenderPage(ctx context.Context, onePagePDF []byte, language string) ([]byte, error)
	// ConvertMedia turns a recording into a PCM WAV the speech-to-text pass
	// cuts. The returned Spool is the caller's to close.
	ConvertMedia(ctx context.Context, r io.ReaderAt, size int64, mediaType, language string) (Spool, error)
	// EncodeAudio encodes a WAV into format (mp3, opus, ...).
	EncodeAudio(ctx context.Context, wav []byte, format string) ([]byte, error)
	// ReencodeImage decodes an image and encodes it again, scaled to fit the
	// vision models' edge, returning the new bytes and their media type.
	ReencodeImage(ctx context.Context, data []byte) ([]byte, string, error)
	// Render writes a document bundle (render.EncodeBundle) as a file of
	// format (md, html, docx, or pdf through the typesetter helper), at most
	// render.MaxOutput bytes (RFC GR). Its refusals errors.Is
	// render.ErrUnsupported, render.ErrBadBundle and render.ErrTooLarge; a
	// PDF with no typesetter is ErrNotConfigured or ErrNoHelper.
	Render(ctx context.Context, bundle []byte, format string) ([]byte, error)
	// DrawDiagram draws a Mermaid diagram's source as a PNG at twice its
	// size with the diagram helper (RFC GR P4d). With no helper,
	// ErrNotConfigured or ErrNoHelper.
	DrawDiagram(ctx context.Context, src []byte) ([]byte, error)
	// Unpack walks a ZIP or RAR archive under opt's bounds and writes what
	// it keeps to out as an unpack tar (unpack.WriteTar), which the caller
	// reads with an unpack.Replayer (RFC GW D34). An archive refused whole
	// is an *unpack.Refusal, with nothing written.
	Unpack(ctx context.Context, r io.ReaderAt, size int64, opt unpack.Options, out io.Writer) error
}

// Spool is a converted file the caller reads at random and then closes; its
// storage is gone once it is closed.
type Spool interface {
	io.ReaderAt
	Size() int64
	Close() error
}

var (
	// ErrBusy is wrapped by the error of a job that got no conversion slot
	// within the wait, beside the context error that ended the wait. A caller
	// whose own context is still live tells the model the server is busy and
	// may be tried again.
	ErrBusy = extract.ErrBusy
	// ErrNotConfigured is returned by a job whose operator command (the
	// rasteriser, the media converter, the encoder) is not set. The caller
	// names the setting.
	ErrNotConfigured = errors.New("convert: the helper command for this job is not configured")
	// ErrQuarantined refuses a file that crashed a conversion worker: it is
	// not sent to another one, or one hostile file would walk the pool and
	// kill each worker in turn (RFC GO §5.5).
	ErrQuarantined = errors.New("convert: this file crashed the converter and will not be tried again here for now")
	// ErrTenantQuarantined refuses every conversion of a tenant whose jobs
	// killed a conversion worker three times within ten minutes: a new file
	// is a new quarantine key, so the per-file quarantine alone lets one
	// tenant keep the shared pool's workers restarting (RFC GO pool, review
	// finding G-4). The refusal ends by itself.
	ErrTenantQuarantined = errors.New("convert: this tenant's conversions killed a conversion worker 3 times in 10 minutes and are refused for 10 minutes")
	// ErrNoWorkers refuses a job when no conversion worker that can run it is
	// attached. The core never falls back to converting in its own process.
	ErrNoWorkers = errors.New("convert: no conversion worker is attached")
	// ErrNoHelper refuses a helper job when workers are attached and none
	// can run its helper: the setting is made, and the program is not
	// installed where the workers run. Distinct from ErrNotConfigured, which
	// callers word as a setting to make.
	ErrNoHelper = errors.New("convert: no attached conversion worker has this helper's program installed")
)

// PoolStats is a worker pool's state, for /metrics.
type PoolStats struct {
	// Workers attached, the slots they offer, the slots idle and the jobs
	// running, and the jobs waiting for a slot.
	Workers, Slots, Idle, InFlight, Waiting int
	// Quarantined is the files refused for now.
	Quarantined int
	// Jobs counts finished jobs by "<kind>/<outcome>".
	Jobs map[string]uint64
	// Deaths counts workers lost mid-job or to missed heartbeats; Respawns
	// the workers the dispatcher started again.
	Deaths, Respawns uint64
	// StreamsRefused counts the worker streams refused at a bound, by
	// "<stream>/<reason>": stream attach or work; reason over_limit,
	// pending, no_first_frame, paced or over_workers.
	StreamsRefused map[string]uint64
}
