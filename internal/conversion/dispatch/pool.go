package dispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/conversion/wire"
	"github.com/denn-gubsky/loomcycle/internal/conversion/workerpb"
	"github.com/denn-gubsky/loomcycle/internal/convert"
	"github.com/denn-gubsky/loomcycle/internal/files/extract"
	"github.com/denn-gubsky/loomcycle/internal/files/render"
	"github.com/denn-gubsky/loomcycle/internal/files/unpack"
	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// Bounds on what a worker may send back. Its answer is untrusted input; the
// core's own caps (the sink's Markdown cap, the inbox's per-file cap) apply
// on top when it is kept.
const (
	maxImageBytes = 64 << 20
	// maxEncodedBytes bounds encoded speech, the synthesis pass's own
	// default bound (synth.DefaultMaxBytes); the pass checks its own again.
	maxEncodedBytes = 256 << 20
	// maxMediaBytes bounds a converted recording: a WAV cannot be larger.
	maxMediaBytes = 4 << 30
	// maxFreeRetries bounds the retries that are no one's fault: a Busy, a
	// slot whose stream ended before the worker accepted the job.
	maxFreeRetries = 3
)

// job is one conversion handed to a slot.
type job struct {
	ctx       context.Context
	id        string
	kind      workerpb.JobKind
	r         io.ReaderAt
	size      int64
	mediaType string
	name      string
	opts      extract.Options
	pages     []int
	language  string
	format    string
	sink      extract.Sink
	// maxOut bounds the output a worker sends; zero is twice the input.
	maxOut int64
	// outFile, when set, takes the output instead of memory: a converted
	// recording can be larger than the core should hold.
	outFile *os.File
	// outW, when set, takes the output as it comes: an unpack's tar is
	// streamed on, never held.
	outW io.Writer
	// unpack is an archive_unpack job's options.
	unpack unpack.Options
	// timeout, when set, bounds the job in place of its kind's bound.
	timeout time.Duration
	done    chan result // buffered 1
	// tenant is the tenant of the run the job is for, from its context;
	// empty off a run. It never crosses to the worker.
	tenant string
}

// result is how a job ended on its slot.
type result struct {
	report extract.Report
	out    []byte
	// outSize is what was written to the job's outFile.
	outSize int64
	// mediaType is what the worker said the output is (image_reencode).
	mediaType string
	err       error
	// retry: nothing of the job reached the worker (Busy, or the slot went
	// away first); it may run elsewhere at no cost.
	retry bool
	// died: the worker's stream ended without Done. accepted says whether
	// the worker had taken the job; delivered whether anything reached the
	// caller's sink, after which the job cannot run again.
	died, accepted, delivered bool
}

var errProtocol = errors.New("the worker broke the protocol")

// jobStart is the frame that hands j to a worker, under timeout.
func jobStart(j *job, timeout time.Duration) *workerpb.JobStart {
	start := &workerpb.JobStart{JobId: j.id, Kind: j.kind, InputSize: j.size, MediaType: j.mediaType, Name: j.name,
		TimeoutMs: timeout.Milliseconds(), Language: j.language, Format: j.format}
	if j.kind == workerpb.JobKind_JOB_KIND_EXTRACT {
		_, records := j.sink.(extract.RecordSink)
		start.Extract = &workerpb.ExtractOptions{Images: j.opts.Images, MaxRows: wire.I32(j.opts.MaxRows), InferHeadings: j.opts.InferHeadings, Records: records,
			PageImages: wire.PageImagesToWire(j.opts.PageImages)}
	}
	if j.kind == workerpb.JobKind_JOB_KIND_ARCHIVE_UNPACK {
		start.Unpack = wire.UnpackToWire(j.unpack)
	}
	for _, p := range j.pages {
		start.Pages = append(start.Pages, wire.I32(p))
	}
	return start
}

// serve runs j on the slot's stream. Every send happens on this goroutine;
// a second one only receives.
func (d *Dispatcher) serve(ctx context.Context, stream workerpb.WorkerService_WorkServer, s *slot, j *job) (res result) {
	d.mu.Lock()
	d.inFlight++
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.inFlight--
		d.mu.Unlock()
	}()
	log := d.log.With("job_id", j.id, "worker_id", s.w.id, "kind", wire.KindName(j.kind))

	timeout := d.timeoutFor(j.kind)
	if j.timeout > 0 {
		timeout = j.timeout
	}
	start := jobStart(j, timeout)
	if err := stream.Send(&workerpb.JobFrame{Msg: &workerpb.JobFrame_Start{Start: start}}); err != nil {
		return result{retry: true}
	}

	frames := make(chan *workerpb.WorkerFrame)
	recvErr := make(chan error, 1)
	safego.Go(ctx, "conversion.dispatch.recv", func() {
		for {
			f, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			select {
			case frames <- f:
			case <-ctx.Done():
				return
			}
		}
	})

	// Accept or Busy, before any of the file is sent.
	acc := time.NewTimer(acceptWait)
	defer acc.Stop()
	select {
	case f := <-frames:
		switch {
		case f.GetBusy() != nil:
			return result{retry: true}
		case f.GetAccept() == nil:
			log.Warn("conversion worker answered a job with neither Accept nor Busy")
			return result{retry: true}
		}
	case <-recvErr:
		return result{retry: true}
	case <-ctx.Done():
		return result{retry: true}
	case <-j.ctx.Done():
		return result{err: j.ctx.Err()}
	case <-acc.C:
		log.Warn("conversion worker did not accept a job in time")
		return result{retry: true}
	}
	res.accepted = true

	// The input, in chunks.
	sr := io.NewSectionReader(j.r, 0, j.size)
	buf := make([]byte, wire.ChunkSize)
	for {
		if err := j.ctx.Err(); err != nil {
			return result{err: err, accepted: true}
		}
		n, rerr := io.ReadFull(sr, buf)
		if n > 0 {
			if err := stream.Send(&workerpb.JobFrame{Msg: &workerpb.JobFrame_InputChunk{InputChunk: &workerpb.Chunk{Data: buf[:n]}}}); err != nil {
				return result{died: true, accepted: true}
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return result{err: fmt.Errorf("reading the file to convert: %w", rerr), accepted: true}
		}
	}
	if err := stream.Send(&workerpb.JobFrame{Msg: &workerpb.JobFrame_InputEnd{InputEnd: &workerpb.InputEnd{}}}); err != nil {
		return result{died: true, accepted: true}
	}

	// The output, until Done.
	deadline := time.NewTimer(timeout + deadlineGrace)
	defer deadline.Stop()
	var (
		sinkFull, cancelled bool
		sinkErr             error
		img                 *extract.Image
		imgSize             int64
		out                 []byte
		outSize             int64
		// record is a loomcycle record arriving in Record frames (RFC GR
		// P4b); recordDone says its last frame came.
		record     []byte
		recordDone bool
		// pageImg is a page rendered for OCR arriving in PageImage frames
		// (RFC GV D7); pageImgs counts the pages and pageImgBytes their
		// bytes, each bounded as the extractor bounds its own.
		pageImg               []byte
		pageImgPage, pageImgs int
		pageImgBytes          int
	)
	maxOut := j.maxOut
	if maxOut <= 0 {
		maxOut = 2*j.size + wire.ChunkSize
	}
	if j.outFile != nil {
		// A retry starts the output again.
		if err := j.outFile.Truncate(0); err != nil {
			return result{err: fmt.Errorf("conversion output: %w", err), accepted: true}
		}
	}
	cancel := func(reason workerpb.CancelReason) bool {
		if cancelled {
			return true
		}
		cancelled = true
		return stream.Send(&workerpb.JobFrame{Msg: &workerpb.JobFrame_Cancel{Cancel: &workerpb.Cancel{Reason: reason}}}) == nil
	}
	broke := func(what string) result {
		log.Warn("conversion worker broke the protocol", "what", what)
		return result{died: true, accepted: true, delivered: res.delivered, err: errProtocol}
	}
	for {
		select {
		case f := <-frames:
			switch m := f.GetMsg().(type) {
			case *workerpb.WorkerFrame_Text:
				if j.sink == nil {
					return broke("text on a job with no sink")
				}
				if sinkFull || sinkErr != nil {
					continue
				}
				res.delivered = true
				if err := j.sink.Text(m.Text.GetMarkdown()); err != nil {
					if errors.Is(err, extract.ErrSinkFull) {
						sinkFull = true
						if !cancel(workerpb.CancelReason_CANCEL_REASON_SINK_FULL) {
							return result{died: true, accepted: true, delivered: true}
						}
					} else {
						sinkErr = err
						if !cancel(workerpb.CancelReason_CANCEL_REASON_CALLER) {
							return result{died: true, accepted: true, delivered: true}
						}
					}
				}
			case *workerpb.WorkerFrame_PageStart:
				if ps, ok := j.sink.(extract.PageSink); ok && !sinkFull && sinkErr == nil {
					ps.StartPage(int(m.PageStart.GetPage()))
				}
			case *workerpb.WorkerFrame_Record:
				// Asked for only when the sink takes it; a record past the
				// renderer's cap is a worker that does not follow the
				// protocol.
				rs, ok := j.sink.(extract.RecordSink)
				if !ok || recordDone || len(record)+len(m.Record.GetData()) > extract.MaxRecord {
					return broke("record")
				}
				record = append(record, m.Record.GetData()...)
				if m.Record.GetLast() {
					recordDone = true
					if !sinkFull && sinkErr == nil {
						rs.Record(record)
					}
				}
			case *workerpb.WorkerFrame_HeadingAnchor:
				rs, ok := j.sink.(extract.RecordSink)
				if !ok {
					return broke("heading_anchor")
				}
				if !sinkFull && sinkErr == nil {
					rs.HeadingAnchor(m.HeadingAnchor.GetName())
				}
			case *workerpb.WorkerFrame_PageImage:
				// Asked for only when the sink takes page images; one past
				// the bounds the core asked for is a worker that does not
				// follow the protocol.
				pis, ok := j.sink.(extract.PageImageSink)
				pi := m.PageImage
				n := int(pi.GetPage())
				if !ok || j.opts.PageImages == nil || n < 1 || (pageImg != nil && n != pageImgPage) ||
					len(pageImg)+len(pi.GetData()) > extract.MaxDjVuPagePNG || pageImgBytes+len(pi.GetData()) > extract.MaxDjVuRenderedBytes {
					return broke("page_image")
				}
				if pageImg == nil {
					if pageImgs >= min(j.opts.PageImages.MaxPages, extract.MaxDjVuRenderedPages) {
						return broke("page_image")
					}
					pageImgPage, pageImg = n, []byte{}
				}
				pageImg = append(pageImg, pi.GetData()...)
				pageImgBytes += len(pi.GetData())
				if pi.GetLast() {
					pageImgs++
					// After a max_chars cut too: the pages written before it
					// are the ones OCR replaces.
					if sinkErr == nil {
						_ = pis.PageImage(n, pageImg)
					}
					pageImg = nil
				}
			case *workerpb.WorkerFrame_ImageBegin:
				b := m.ImageBegin
				if img != nil || j.sink == nil || b.GetSize() < 0 || b.GetSize() > maxImageBytes {
					return broke("image_begin")
				}
				img = &extract.Image{Name: b.GetName(), MediaType: b.GetMediaType(), Alt: b.GetAlt(),
					Page: int(b.GetPage()), Slide: int(b.GetSlide()), Data: make([]byte, 0, b.GetSize())}
				imgSize = b.GetSize()
			case *workerpb.WorkerFrame_ImageChunk:
				if img == nil || int64(len(img.Data)+len(m.ImageChunk.GetData())) > imgSize {
					return broke("image_chunk")
				}
				img.Data = append(img.Data, m.ImageChunk.GetData()...)
			case *workerpb.WorkerFrame_ImageEnd:
				if img == nil || int64(len(img.Data)) != imgSize {
					return broke("image_end")
				}
				ref := ""
				if !sinkFull && sinkErr == nil {
					res.delivered = true
					r, err := j.sink.Image(*img)
					if err != nil {
						sinkErr = err
						cancel(workerpb.CancelReason_CANCEL_REASON_CALLER)
					}
					ref = r
				}
				img = nil
				if err := stream.Send(&workerpb.JobFrame{Msg: &workerpb.JobFrame_ImageRef{ImageRef: &workerpb.ImageRef{Ref: ref}}}); err != nil {
					return result{died: true, accepted: true, delivered: res.delivered}
				}
			case *workerpb.WorkerFrame_OutputChunk:
				data := m.OutputChunk.GetData()
				if outSize+int64(len(data)) > maxOut {
					// The file's output is too large, which is no crash: end
					// the job as its failure, without quarantining the file.
					cancel(workerpb.CancelReason_CANCEL_REASON_CALLER)
					return result{err: fmt.Errorf("convert: the %s output is over its %d-byte bound", wire.KindName(j.kind), maxOut),
						accepted: true, delivered: res.delivered}
				}
				switch {
				case j.outW != nil:
					// Once the caller has taken output, the job cannot run
					// again elsewhere.
					res.delivered = true
					if _, err := j.outW.Write(data); err != nil {
						cancel(workerpb.CancelReason_CANCEL_REASON_CALLER)
						return result{err: fmt.Errorf("conversion output: %w", err), accepted: true, delivered: true}
					}
				case j.outFile != nil:
					if _, err := j.outFile.WriteAt(data, outSize); err != nil {
						cancel(workerpb.CancelReason_CANCEL_REASON_CALLER)
						return result{err: fmt.Errorf("conversion output: %w", err), accepted: true}
					}
				default:
					out = append(out, data...)
				}
				outSize += int64(len(data))
			case *workerpb.WorkerFrame_Done:
				err := wire.ErrorFromWire(j.kind, m.Done.GetErrorClass(), m.Done.GetMessage())
				switch {
				case sinkErr != nil:
					err = sinkErr
				case sinkFull && (err == nil || errors.Is(err, context.Canceled)):
					err = extract.ErrSinkFull
				}
				return result{report: wire.ReportFromWire(m.Done.GetReport()), out: out, outSize: outSize, mediaType: m.Done.GetMediaType(),
					err: err, accepted: true, delivered: res.delivered}
			default:
				return broke(fmt.Sprintf("unexpected frame %T", m))
			}
		case <-recvErr:
			return result{died: true, accepted: true, delivered: res.delivered}
		case <-ctx.Done():
			return result{died: true, accepted: true, delivered: res.delivered}
		case <-j.ctx.Done():
			// Returning ends the stream; the worker stops the job.
			return result{err: j.ctx.Err(), accepted: true, delivered: res.delivered}
		case <-deadline.C:
			log.Warn("conversion worker ran past the job's time bound")
			return result{err: context.DeadlineExceeded, accepted: true, delivered: res.delivered}
		}
	}
}

// ---- the client ----

// Client is the pool as a convert.Client: every job runs on a worker.
func (d *Dispatcher) Client() convert.Client { return poolClient{d} }

type poolClient struct{ d *Dispatcher }

func (p poolClient) Extract(ctx context.Context, mediaType string, r io.ReaderAt, size int64, sink extract.Sink, opts extract.Options) (extract.Report, error) {
	j := &job{kind: workerpb.JobKind_JOB_KIND_EXTRACT, r: r, size: size, mediaType: mediaType, name: opts.Name, opts: opts, sink: sink, pages: opts.Pages}
	// Workers older than the pages option are attached and none newer: the
	// whole file is read, and the report says so. The caller's own cut
	// (a sink that stops taking text) still bounds what it costs.
	allPages := len(opts.Pages) > 0 && !p.d.canRun(wire.LabelExtractPages) && p.d.canRun(wire.LabelExtract)
	if allPages {
		j.pages, j.opts.Pages = nil, nil
	}
	// Page images go only to a DjVu worker that renders. With DjVu workers
	// and none that renders (no ddjvu, or older), the book is read for its
	// text and the report says rendering is not available here, as an
	// in-process converter without a rasterize helper says it.
	noRender := false
	if opts.PageImages != nil {
		switch {
		case !wire.IsDjVuJob(mediaType, opts.Name):
			j.opts.PageImages = nil
		case !p.d.canRun(wire.LabelDjVu, wire.LabelDjVuRender) && p.d.canRun(wire.LabelDjVu):
			j.opts.PageImages, noRender = nil, true
		}
	}
	res, err := p.d.run(ctx, j)
	if err != nil {
		return extract.Report{}, err
	}
	if allPages {
		res.report.Notes = append(res.report.Notes, "the pages asked for were not applied: the conversion workers are older than that option, so every page was read")
	}
	if noRender {
		res.report.PageImagesUnavailable = true
	}
	return res.report, res.err
}

func (p poolClient) SelectPages(ctx context.Context, r io.ReaderAt, size int64, pages []int) ([]byte, error) {
	return p.bytes(ctx, &job{kind: workerpb.JobKind_JOB_KIND_PDF_SELECT_PAGES, r: r, size: size, mediaType: "application/pdf", pages: pages})
}

func (p poolClient) RenderPage(ctx context.Context, onePagePDF []byte, language string) ([]byte, error) {
	return p.bytes(ctx, &job{kind: workerpb.JobKind_JOB_KIND_PDF_RENDER, r: bytesReader(onePagePDF), size: int64(len(onePagePDF)),
		mediaType: "application/pdf", language: language, maxOut: convert.MaxRenderedPage})
}

func (p poolClient) EncodeAudio(ctx context.Context, wav []byte, format string) ([]byte, error) {
	return p.bytes(ctx, &job{kind: workerpb.JobKind_JOB_KIND_AUDIO_ENCODE, r: bytesReader(wav), size: int64(len(wav)),
		mediaType: "audio/wav", format: format, maxOut: maxEncodedBytes})
}

func (p poolClient) ReencodeImage(ctx context.Context, data []byte) ([]byte, string, error) {
	res, err := p.d.run(ctx, &job{kind: workerpb.JobKind_JOB_KIND_IMAGE_REENCODE, r: bytesReader(data), size: int64(len(data)), maxOut: maxImageBytes})
	if err != nil {
		return nil, "", err
	}
	if res.err != nil {
		return nil, "", res.err
	}
	// What the core embeds must be one of the two types it asked for.
	if res.mediaType != "image/png" && res.mediaType != "image/jpeg" {
		return nil, "", fmt.Errorf("convert: the worker re-encoded the image as %q, not PNG or JPEG", res.mediaType)
	}
	return res.out, res.mediaType, nil
}

// Render has a worker write a document bundle as format. A format or a
// bundle the worker would refuse is refused here, before anything is sent.
func (p poolClient) Render(ctx context.Context, bundle []byte, format string) ([]byte, error) {
	if !render.Supported(format) {
		return nil, fmt.Errorf("%w: %q", render.ErrUnsupported, format)
	}
	if len(bundle) > render.MaxBundle {
		return nil, fmt.Errorf("%w: the bundle is %d MiB, more than %d MiB", render.ErrTooLarge, len(bundle)>>20, render.MaxBundle>>20)
	}
	return p.bytes(ctx, &job{kind: workerpb.JobKind_JOB_KIND_DOCUMENT_RENDER, r: bytesReader(bundle), size: int64(len(bundle)),
		mediaType: "application/zip", format: format, maxOut: render.MaxOutput})
}

// DrawDiagram has a worker carrying the diagram helper draw a Mermaid
// diagram as a PNG. The picture is untrusted like any worker output: the
// caller holds it to render.DrawDiagrams' checks.
func (p poolClient) DrawDiagram(ctx context.Context, src []byte) ([]byte, error) {
	if len(src) == 0 || len(src) > render.MaxDiagramSource {
		return nil, fmt.Errorf("%w: a diagram of %d bytes, not 1 to %d", render.ErrTooLarge, len(src), render.MaxDiagramSource)
	}
	return p.bytes(ctx, &job{kind: workerpb.JobKind_JOB_KIND_DIAGRAM_DRAW, r: bytesReader(src), size: int64(len(src)),
		mediaType: "text/vnd.mermaid", maxOut: render.MaxImage})
}

// ConvertMedia spools the worker's WAV into a file of the core's scratch
// directory; closing the Spool removes it.
func (p poolClient) ConvertMedia(ctx context.Context, r io.ReaderAt, size int64, mediaType, language string) (convert.Spool, error) {
	f, err := os.CreateTemp(p.d.opt.Scratch, "loomcycle-wav-*")
	if err != nil {
		return nil, fmt.Errorf("conversion output: %w", err)
	}
	discard := func() {
		f.Close()
		os.Remove(f.Name())
	}
	res, err := p.d.run(ctx, &job{kind: workerpb.JobKind_JOB_KIND_MEDIA_CONVERT, r: r, size: size, mediaType: mediaType,
		language: language, maxOut: maxMediaBytes, outFile: f})
	if err == nil {
		err = res.err
	}
	if err != nil {
		discard()
		return nil, err
	}
	return &fileSpool{File: f, size: res.outSize}, nil
}

// Bounds of an unpack's tar beyond the bytes it inflates: a header (its
// path and the archive's name for it in a PAX record) and padding per file,
// and the answer.
const (
	unpackEntryOverhead = 16 << 10
	unpackAnswerBound   = 16 << 20
)

// Unpack has a worker carrying the unpack label walk an archive, its tar
// streamed to out as it comes. The walk ends itself at unpack.Timeout; the
// job's bound leaves it the time to send what it kept.
func (p poolClient) Unpack(ctx context.Context, r io.ReaderAt, size int64, opt unpack.Options, out io.Writer) error {
	maxOut := max(opt.Budget, 0) + int64(opt.Limits.Written+2)*unpackEntryOverhead + unpackAnswerBound
	res, err := p.d.run(ctx, &job{kind: workerpb.JobKind_JOB_KIND_ARCHIVE_UNPACK, r: r, size: size, mediaType: "application/octet-stream",
		unpack: opt, outW: out, maxOut: maxOut, timeout: unpack.Timeout + time.Minute})
	if err != nil {
		return err
	}
	return res.err
}

// bytes runs a job whose answer is its output bytes.
func (p poolClient) bytes(ctx context.Context, j *job) ([]byte, error) {
	res, err := p.d.run(ctx, j)
	if err != nil {
		return nil, err
	}
	if res.err != nil {
		return nil, res.err
	}
	return res.out, nil
}

func bytesReader(b []byte) io.ReaderAt { return bytes.NewReader(b) }

// fileSpool is a converted recording in the core's scratch directory.
type fileSpool struct {
	*os.File
	size int64
}

func (f *fileSpool) Size() int64 { return f.size }

func (f *fileSpool) Close() error {
	err := f.File.Close()
	os.Remove(f.File.Name())
	return err
}

// run hands j to a slot and follows it to its end: retried at no cost when
// nothing reached a worker, quarantined when it killed one (a multi-slot
// worker's death is ambiguous, so its job is retried once first, if nothing
// of it reached the caller yet).
func (d *Dispatcher) run(ctx context.Context, j *job) (result, error) {
	kind := wire.KindName(j.kind)
	j.tenant = runident.From(ctx).TenantID
	if until := d.tenantRefusedUntil(j.tenant); !until.IsZero() {
		d.count(kind, "tenant_quarantined", false)
		return result{}, fmt.Errorf("%w (until %s)", convert.ErrTenantQuarantined, until.UTC().Format(time.RFC3339))
	}
	digest, err := digestOf(ctx, j.r, j.size)
	if err != nil {
		return result{}, err
	}
	key := kind + "|" + digest
	if d.quarantined(key) {
		d.count(kind, "quarantined", false)
		return result{}, convert.ErrQuarantined
	}
	j.ctx = ctx
	j.id = strconv.FormatUint(d.jobs.Add(1), 10)
	need := []string{wire.LabelForJob(j.kind, j.format)}
	if j.kind == workerpb.JobKind_JOB_KIND_EXTRACT {
		need = wire.ExtractLabels(j.mediaType, j.name, len(j.pages) > 0, j.opts.PageImages != nil)
	}
	free, ambiguous := maxFreeRetries, 1
	for {
		s, err := d.acquire(ctx, j.tenant, need...)
		if err != nil {
			switch {
			case errors.Is(err, convert.ErrNoWorkers):
				d.count(kind, "no_worker", false)
			case errors.Is(err, convert.ErrNoHelper):
				d.count(kind, "no_helper", false)
			case errors.Is(err, convert.ErrNotConfigured):
				d.count(kind, "not_configured", false)
			case errors.Is(err, render.ErrUnsupported):
				d.count(kind, "unsupported", false)
			case ctx.Err() == nil:
				d.count(kind, "busy", false)
			}
			return result{}, err
		}
		j.done = make(chan result, 1)
		s.jobs <- j
		var res result
		select {
		case res = <-j.done:
		case <-ctx.Done():
			// The slot's handler sees the same context and ends the job.
			return result{}, ctx.Err()
		}
		switch {
		case res.retry || (res.died && !res.accepted):
			if free == 0 {
				d.count(kind, "busy", false)
				return result{}, errNoSlot
			}
			free--
			continue
		case res.died:
			if s.w.slots > 1 && ambiguous > 0 && !res.delivered {
				ambiguous--
				d.count(kind, "retried_after_death", true)
				continue
			}
			d.quarantineFor(key)
			d.count(kind, "crashed", true)
			d.log.Warn("a conversion killed its worker; the file is quarantined", "job_id", j.id, "worker_id", s.w.id, "kind", kind, "for", d.opt.QuarantineTTL)
			if d.noteCrash(j.tenant) {
				d.log.Warn("a tenant's conversions killed workers repeatedly; its conversions are refused", "tenant", j.tenant, "crashes", tenantCrashLimit, "within", tenantCrashWindow, "for", tenantQuarantine)
			}
			return result{}, convert.ErrQuarantined
		}
		outcome := "ok"
		if res.err != nil {
			outcome = "error"
		}
		d.count(kind, outcome, false)
		return res, nil
	}
}

// digestOf is the input's SHA-256, the quarantine key: one more read of a
// bounded local file, made before anything is sent, so a quarantined file
// never reaches a worker.
func digestOf(ctx context.Context, r io.ReaderAt, size int64) (string, error) {
	h := sha256.New()
	sr := io.NewSectionReader(r, 0, size)
	buf := make([]byte, 256<<10)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := sr.Read(buf)
		h.Write(buf[:n])
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("reading the file to convert: %w", err)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
