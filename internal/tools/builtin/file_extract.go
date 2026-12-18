package builtin

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/convert"
	"github.com/denn-gubsky/loomcycle/internal/fence"
	"github.com/denn-gubsky/loomcycle/internal/files/extract"
	"github.com/denn-gubsky/loomcycle/internal/files/render"
	"github.com/denn-gubsky/loomcycle/internal/fsops"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/transcribe"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// File op=extract and op=import (RFC FF): a document kept in a volume becomes
// Markdown in the inbox, and that Markdown becomes a Document, with the
// runtime moving every byte. extract writes through the inbox writer (a
// runtime write, so a sub-agent whose inbox is read-only still extracts);
// import builds the Document through the Document tool's own import_md, so its
// scope and grant checks hold.

const (
	// FileContentKind is the untrusted-block kind an extract excerpt is
	// fenced in. The loop knows it (allowedUntrustedKinds).
	FileContentKind = "file_content"

	fileExtractTimeout = 60 * time.Second
	// fileSlotWait is the longest a call waits for an extraction slot
	// (File.Extractions) before it is answered that the server is busy. A
	// slot frees within fileExtractTimeout of being taken, so a wait this
	// long means a queue, not one slow file.
	fileSlotWait = 60 * time.Second
	// fileExcerptChars is the default and the most an excerpt may hold.
	fileExcerptChars = 30000
	// fileExtractMaxMarkdown caps the Markdown one extraction writes.
	fileExtractMaxMarkdown = 32 << 20
	// fileImportMaxBytes caps the Markdown file op=import reads.
	fileImportMaxBytes = 32 << 20
)

// extractSink writes an extraction's images into the inbox as they come and
// gathers its Markdown.
type extractSink struct {
	ctx     context.Context
	dir     string
	origin  string
	md      strings.Builder
	images  []string
	notKept []string
	// starts is where each page's Markdown begins (extract.PageSink).
	starts map[int]int
	// record and anchors are what a loomcycle-rendered file carried
	// (extract.RecordSink, file_rendered.go).
	record  []byte
	anchors []headingAnchorAt
	// maxChars, when set, is the most Markdown the caller asked for, in
	// characters (max_chars); chars counts what was taken and sampled says
	// the limit stopped the extraction. Returning ErrSinkFull is what stops
	// the converter, in this process or on a worker (which is sent a cancel).
	maxChars int
	chars    int
	sampled  bool
	// pageImages are a DjVu's pages rendered for OCR (PageImage,
	// file_djvu_ocr.go), at most pageImageCap of them and pageImageBytes
	// in all.
	pageImages     map[int][]byte
	pageImageCap   int
	pageImageBytes int
}

func (s *extractSink) StartPage(n int) {
	if s.starts == nil {
		s.starts = map[int]int{}
	}
	s.starts[n] = s.md.Len()
}

func (s *extractSink) Text(md string) error {
	if s.maxChars > 0 {
		if s.sampled {
			return extract.ErrSinkFull
		}
		if n := utf8.RuneCountInString(md); s.chars+n > s.maxChars {
			md, _ = cutRunes(md, s.maxChars-s.chars)
			s.sampled = true
		}
	}
	if s.md.Len()+len(md) > fileExtractMaxMarkdown {
		return extract.ErrSinkFull
	}
	s.md.WriteString(md)
	s.chars += utf8.RuneCountInString(md)
	if s.sampled {
		return extract.ErrSinkFull
	}
	return nil
}

// maxExtractPages bounds the pages one pages argument names: the most a PDF
// extraction reads.
const maxExtractPages = extract.MaxPDFPages

// parsePageSpec reads extract's pages: page numbers and ranges joined by
// commas ("1-10", "1-3,7"), returned ascending without repeats.
func parsePageSpec(spec string) ([]int, error) {
	seen := map[int]bool{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("%q has an empty part", spec)
		}
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil || a < 1 {
			return nil, fmt.Errorf("%q is not a page number or a range of them", part)
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(strings.TrimSpace(hi)); err != nil || b < a {
				return nil, fmt.Errorf("%q is not a range from a lower page to a higher one", part)
			}
		}
		// A page past the reader's cap is never read, and refusing it here
		// also keeps the loop below from running up to an integer's limit,
		// where n++ would wrap and never reach b.
		if b > maxExtractPages {
			return nil, fmt.Errorf("%q names a page past %d, the most a PDF extraction reads", part, maxExtractPages)
		}
		for n := a; n <= b; n++ {
			seen[n] = true
		}
		if len(seen) > maxExtractPages {
			return nil, fmt.Errorf("it names more than %d pages", maxExtractPages)
		}
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out, nil
}

// pagesRead lists, as ranges, the pages whose text was written.
func (s *extractSink) pagesRead() string {
	pages := make([]int, 0, len(s.starts))
	for n := range s.starts {
		pages = append(pages, n)
	}
	sort.Ints(pages)
	var parts []string
	for i := 0; i < len(pages); {
		j := i
		for j+1 < len(pages) && pages[j+1] == pages[j]+1 {
			j++
		}
		if i == j {
			parts = append(parts, strconv.Itoa(pages[i]))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", pages[i], pages[j]))
		}
		i = j + 1
	}
	return strings.Join(parts, ",")
}

func (s *extractSink) Image(img extract.Image) (string, error) {
	res := inbox.Capture(s.ctx, inbox.Item{Name: img.Name, MediaType: img.MediaType, Origin: s.origin, Dir: s.dir,
		Page: img.Page, Slide: img.Slide}, img.Data)
	if !res.Kept {
		if len(s.notKept) < 10 {
			s.notKept = append(s.notKept, res.Stub)
		}
		return "", nil
	}
	s.images = append(s.images, res.Record.Ref)
	return res.Record.Ref, nil
}

// ExtractionStats reports the extraction slots, those in flight and the calls
// waiting for one, for /metrics.
func (f *File) ExtractionStats() (limit, inFlight, waiting int) {
	if f.Extractions == nil {
		return 0, 0, 0
	}
	st := f.Extractions.Stats()
	return st.Limit, st.InFlight, st.Waiting
}

// extractSlot waits for an extraction slot, at most fileSlotWait. The parsing
// an extraction does (an archive inflated, an XML tree built, a PDF read) is
// the work the slot bounds; reading the file to hash it and writing what was
// extracted are not, so a caller takes the slot just around the parse and
// gives it back before anything slow that is not extraction (an OCR model
// call, a Document write).
func (f *File) extractSlot(ctx context.Context) (release func(), err error) {
	if f.Extractions == nil {
		return func() {}, nil
	}
	wait := f.slotWait
	if wait <= 0 {
		wait = fileSlotWait
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	return f.Extractions.Acquire(wctx)
}

// converter is the client this tool's conversions run on: the worker pool
// when boot gave it one (RFC GO), else this process, under the extraction
// slots and the operator's OCR rasteriser, rendering pages in a scratch folder
// of the run's inbox.
func (f *File) converter() convert.Client {
	if f.Convert != nil {
		return f.Convert
	}
	p := &convert.InProcess{Extractions: f.Extractions, SlotWait: f.slotWait, ExtractTimeout: fileExtractTimeout,
		Scratch: func(ctx context.Context) (string, error) {
			// The run's inbox is the scratch root when it is bound. It is not
			// for an off-run export, for a run with no dynamic_root volume,
			// or for a run that has kept no file yet (the inbox is made at
			// the first one); a render into a volume or a workspace must not
			// fail for that, so it works in the conversion spool.
			if root, _, err := effectiveRoot(ctx, inbox.Name, false); err == nil {
				return root, nil
			}
			return cmp.Or(f.ScratchDir, os.TempDir()), nil
		}}
	if op := f.ocrConfig(); op != nil && op.Rasterize != nil {
		p.Rasterize = &convert.Helper{Key: "transcription.ocr.rasterize", Command: op.Rasterize.Command, Wrapper: op.Rasterize.Wrapper, Timeout: ocrRasterizeTimeout}
	}
	// DjVu is read here only with the helpers the operator wrote (RFC GV
	// D8): its parser is C++ with a history, and a worker is the place for
	// it. No default from PATH.
	if op := f.ocrConfig(); op != nil && op.DjVu != nil && op.DjVu.Text != nil {
		p.DjVuText = &convert.Helper{Key: convert.DjVuTextHelperKey, Command: op.DjVu.Text.Command, Wrapper: op.DjVu.Text.Wrapper, Timeout: convert.DjVuCallTimeout}
		if in := op.DjVu.Inspect; in != nil {
			p.DjVuInspect = &convert.Helper{Key: convert.DjVuInspectHelperKey, Command: in.Command, Wrapper: in.Wrapper, Timeout: convert.DjVuCallTimeout}
		}
		if rz := op.DjVu.Rasterize; rz != nil {
			p.DjVuRasterize = &convert.Helper{Key: convert.DjVuRasterizeHelperKey, Command: rz.Command, Wrapper: rz.Wrapper, Timeout: convert.DjVuCallTimeout}
		}
	}
	// A PDF render runs the operator's typesetter here, else Typst from
	// PATH, as the workers do (RFC GR P2); where it is not installed the
	// render says so.
	p.WritePDF = &convert.Helper{Key: convert.PDFHelperKey, Command: cmp.Or(f.PDFCommand, convert.DefaultPDFCommand), Wrapper: f.HelperWrapper, Timeout: convert.PDFRenderTimeout}
	// So does the diagram renderer (RFC GR P4d); where it is missing a
	// render's diagrams stay code.
	p.Draw = &convert.Helper{Key: convert.DiagramHelperKey, Command: cmp.Or(f.DiagramCommand, convert.DefaultDiagramCommand), Wrapper: f.HelperWrapper, Timeout: render.DiagramTimeout}
	return p
}

// slotBusy answers a call that got no extraction slot: the caller's own
// context ending is returned as that error, a wait that ran out as a busy
// server the model may try again.
func slotBusy(ctx context.Context, op string, wait time.Duration) (tools.Result, error) {
	if err := ctx.Err(); err != nil {
		return tools.Result{}, err
	}
	if wait <= 0 {
		wait = fileSlotWait
	}
	return errTransient(fmt.Sprintf("%s: the server is extracting as many files as it allows at once, and none finished within %s", op, wait),
		"Try again in a minute."), nil
}

// ---- extract ----

func (f *File) extract(ctx context.Context, in fileInput) (tools.Result, error) {
	r, err := fileRef(in.Path)
	if err != nil {
		return errValidation("extract: "+err.Error(), "Pass path, e.g. volume:inbox:documents/minutes.docx."), nil
	}
	if in.MaxRows < 0 || in.ExcerptChars < 0 || in.MaxChars < 0 {
		return errValidation("extract: max_rows, excerpt_chars and max_chars may not be negative", ""), nil
	}
	var pages []int
	if strings.TrimSpace(in.Pages) != "" {
		if pages, err = parsePageSpec(in.Pages); err != nil {
			return errValidation("extract: pages: "+err.Error(), "Pass page numbers and ranges joined by commas, e.g. 1-10 or 1-3,7."), nil
		}
	}
	excerptChars := in.ExcerptChars
	if excerptChars == 0 || excerptChars > fileExcerptChars {
		excerptChars = fileExcerptChars
	}
	oc, res, ok := f.ocrRequest(ctx, in)
	if !ok {
		return res, nil
	}
	if r.kind == refWorkspace {
		// A workspace's file is extracted on its worker (RFC GW D34).
		return f.extractWorkspace(ctx, in, r, pages, excerptChars, oc)
	}
	if strings.HasPrefix(strings.TrimSpace(in.To), "workspace:") {
		return errValidation("extract: to a workspace takes a file in a workspace, where it is extracted on the workspace's worker",
			"Copy the file into the workspace with File op=copy first, or leave to out to extract into the inbox."), nil
	}
	if !inbox.Available(ctx) {
		return errBusiness("extract: this run cannot keep files, so there is nowhere to write the extracted text",
			"An operator must configure a dynamic_root volume for the run's inbox."), nil
	}
	vfs, rel, res, ok := openRef(ctx, r, false)
	if !ok {
		return res, nil
	}
	defer vfs.Close()
	fh, err := vfs.Open(rel)
	if err != nil {
		return errNotFound(fmt.Sprintf("extract: no file at %s", r.raw), "List the folder with op=ls."), nil
	}
	defer fh.Close()
	info, err := fh.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errValidation(fmt.Sprintf("extract: %s is not a file", r.raw), ""), nil
	}
	head := make([]byte, 512)
	n, _ := fh.ReadAt(head, 0)
	name := filepath.Base(rel)
	mt := inbox.Sniff("", head[:n], name)
	if isRecording(mt) {
		// A program's extract transcribes only when its grant names File
		// transcribe and has a model budget (RFC IO §12.1): Check cannot see
		// the file's type, so it is asked here. When the grant allows it, the
		// speech-to-text call is the budget's to charge (RFC IO PR8).
		if c, app := tools.AppCallOf(ctx); app && c.Decision.ForceNoSTT {
			return tools.AppRefusal(&appgrant.Error{Code: appgrant.RefuseOpNotGranted,
				Detail: fmt.Sprintf("File extract of %s runs speech-to-text, which needs File transcribe and a model_budget in the program's grant", r.raw)}), nil
		}
		// A recording's text is its speech: extract hands it to transcribe,
		// so an agent need not know which op a file needs.
		call, res, ok := f.sttRequest(ctx, in)
		if !ok {
			return res, nil
		}
		return f.transcribeFile(ctx, call, r, rel, fh, info.Size(), mt)
	}
	djvu := extract.IsDjVu(mt, "")
	if _, ok := extract.Default().For(mt, name); !ok && !djvu {
		return errValidation(fmt.Sprintf("extract: cannot extract text from %s (%s)", r.raw, mt),
			"Extract reads DOCX, Word 97–2003 DOC, ODT, XLSX, PPTX, PDF, HTML, EPUB, FB2, MOBI, AZW3, PalmDOC, CHM, RTF, CSV and TSV, text, Markdown, VTT and SRT captions, and images; op=transcribe reads audio and video."), nil
	}
	sum := sha256.New()
	if _, err := io.Copy(sum, io.NewSectionReader(fh, 0, info.Size())); err != nil {
		return errTransient(fmt.Sprintf("extract: reading %s failed", r.raw), "Try again."), nil
	}
	digest := hex.EncodeToString(sum.Sum(nil))
	origin := "extract:" + sourceOrigin(ctx, r, rel, digest)
	// The record of the file read, while its bytes still hash to it, rides on
	// the extracted text's record: an import of that text says what it came
	// from. Read here, before extraction, from the bytes that are extracted.
	var from *inbox.Record
	if rec, ok := recordFor(ctx, r, rel, digest); ok {
		from = capturedOriginal(rec)
	}

	slug := inbox.SanitizeName(strings.TrimSuffix(name, path.Ext(name)))
	if slug == "" {
		slug = "document"
	}
	// The converter holds an extraction slot for the parse alone, and the
	// extraction's own time bound starts once it holds it: time spent queued
	// behind other files is not this file's. The OCR pass below calls a model
	// and cuts pages under slots of its own.
	sink := &extractSink{ctx: ctx, dir: path.Join(inbox.DirExtracted, slug), origin: origin, maxChars: in.MaxChars}
	// A DjVu's pages are rendered for OCR inside the extraction (RFC GV
	// D7), within pages of the OCR budget reserved now. A dry run renders
	// none, and still learns whether pages could be rendered here.
	var pageImages *extract.PageImages
	var hold *ocrHold
	if djvu && oc.active() && f.ocrAvailable() {
		pageImages = &extract.PageImages{Always: oc.mode == transcribe.OCRAlways, MinChars: oc.minChars}
		if !in.DryRun {
			if hold = f.holdDjVuPages(ctx, oc, fh, info.Size(), pages); hold != nil {
				defer func() { hold.give(hold.held) }()
				pageImages.MaxPages, sink.pageImageCap = hold.reserved, hold.reserved
			}
		}
	}
	// A dry run writes nothing, so it keeps no pictures either.
	images := (in.Images == nil || *in.Images) && !in.DryRun
	infer := in.Structure != nil && in.Structure.InferHeadings
	rep, err := f.converter().Extract(ctx, mt, fh, info.Size(), sink, extract.Options{Name: name, Images: images, MaxRows: in.MaxRows, InferHeadings: infer, Pages: pages,
		PageImages: pageImages})
	if sink.sampled && err == nil {
		// The converter finished on the very text that reached the limit.
		err = extract.ErrSinkFull
	}
	cut := false
	switch {
	case errors.Is(err, convert.ErrBusy):
		return slotBusy(ctx, "extract", f.slotWait)
	case errors.Is(err, convert.ErrTenantQuarantined):
		return errTransient("extract: "+strings.TrimPrefix(err.Error(), "convert: "), "Your files crashed the converter repeatedly; conversions resume by themselves in ten minutes. An operator can see which files in the logs."), nil
	case errors.Is(err, convert.ErrQuarantined):
		return errBusiness(fmt.Sprintf("extract: %s crashed the file converter and will not be tried again here for now", r.raw),
			"The file may be damaged or built to exhaust memory. Try a different copy of it, or ask an operator."), nil
	case errors.Is(err, convert.ErrNoWorkers):
		return errTransient("extract: no file conversion worker is running on this server", "Try again in a minute; an operator can check the conversion workers."), nil
	case djvu && (errors.Is(err, extract.ErrUnsupported) || errors.Is(err, convert.ErrNoHelper)):
		return errBusiness(fmt.Sprintf("extract: %s is a DjVu document, and this server cannot read DjVu", r.raw),
			"An operator runs conversion workers from the loomcycle-worker image (it has DjVuLibre's djvulibre-bin), or sets transcription.ocr.djvu.text to read DjVu in the server's own process."), nil
	case err == nil:
	case errors.Is(err, extract.ErrSinkFull):
		cut = true
		if sink.sampled {
			rep.Notes = append(rep.Notes, fmt.Sprintf("the text was cut at %d characters, as max_chars asked; the rest of the file was not read", in.MaxChars))
		} else {
			rep.Notes = append(rep.Notes, fmt.Sprintf("the text was cut at %d bytes", fileExtractMaxMarkdown))
		}
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		return errTransient(fmt.Sprintf("extract: %s took longer than %s", r.raw, fileExtractTimeout), "The file is too large or complex to extract here."), nil
	case ctx.Err() != nil:
		return tools.Result{}, ctx.Err()
	case extract.IsRefused(err):
		return errValidation(fmt.Sprintf("extract: %s was refused: %s", r.raw, strings.TrimPrefix(err.Error(), "extract: refused: ")), ""), nil
	default:
		return errValidation(fmt.Sprintf("extract: could not read %s as %s: %s", r.raw, rep.Format, strings.TrimPrefix(err.Error(), "extract: ")),
			"Check the file is not damaged, or that its type is the one its name says."), nil
	}
	if len(pages) > 0 && rep.Format != "pdf" && rep.Format != "djvu" {
		rep.Notes = append(rep.Notes, fmt.Sprintf("pages reads PDF pages; %s has none, so it was read from the start", rep.Format))
	}
	inferred := infer && inferFormats[rep.Format]
	if infer && !inferred {
		rep.Notes = append(rep.Notes, fmt.Sprintf("structure.infer_headings reads DOCX, DOC, HTML and EPUB; it was not applied to %s", rep.Format))
	}
	md := sink.md.String()
	if cut {
		md += "\n\n[the rest of the document was not extracted]"
	}

	// OCR: after the text layer, which says which pages need it.
	var lowYield []int
	if rep.Format == "pdf" || rep.Format == "djvu" {
		lowYield = lowYieldPages(rep, oc.minChars)
	}
	var pass *ocrPass
	ocrSet := ocrPages(rep, oc)
	if sink.sampled && (rep.Format == "pdf" || rep.Format == "djvu") {
		// The page whose text max_chars refused was parsed, so it has a
		// yield, but none of its text was written: OCR has no place for it.
		var written []int
		for _, n := range ocrSet {
			if _, ok := sink.starts[n]; ok {
				written = append(written, n)
			}
		}
		ocrSet = written
	}
	noPageOCR := ""
	if rep.Format == "djvu" && len(ocrSet) > 0 && rep.PageImagesUnavailable {
		noPageOCR = djvuNoPageOCR
		rep.Notes = append(rep.Notes, noPageOCR)
		ocrSet = nil
	}
	if pages := ocrSet; len(pages) > 0 || in.DryRun {
		var plan transcribe.Plan
		planType := mt
		if rep.Format == "djvu" {
			// Its units are its pages, rendered as PNG.
			planType = "image/png"
		}
		if len(pages) > 0 {
			if plan, err = f.OCR.Engine.Plan(ctx, planType, oc.model); err != nil {
				return errBusiness("extract: OCR cannot read "+r.raw+": "+err.Error(), "An operator configures the OCR model (transcription.ocr, or the agent's transcription.ocr_model)."), nil
			}
		}
		if in.DryRun {
			return f.ocrDryRun(ctx, oc, plan, r.raw, mt, pages, lowYield, noPageOCR)
		}
		starts := sink.starts
		if rep.Format == "image" {
			// One page: everything after the title.
			if i := strings.Index(md, "\n\n"); i >= 0 {
				starts = map[int]int{1: i}
			}
		}
		if rep.Format == "djvu" {
			pass = f.runDjVuOCR(ctx, oc, plan, hold, sink.pageImages, pages)
		} else {
			pass = f.runOCR(ctx, oc, plan, mt, pages, f.fileUnits(plan, fh, info.Size(), mt, oc.language))
		}
		md = spliceOCR(md, starts, pass)
	}

	// ctx, not xctx: an OCR pass may well outlast the extraction's bound.
	rendered := sink.rendered(md)
	kept := inbox.Capture(ctx, inbox.Item{Name: slug + ".md", MediaType: "text/markdown", Origin: origin, Dir: inbox.DirExtracted, ExtractedFrom: from,
		InferredHeadings: rep.InferredHeadings, Rendered: rendered}, []byte(md))
	if !kept.Kept {
		return errBusiness("extract: the extracted text could not be kept: "+kept.Stub, "Free inbox space with op=rm or op=clear, then try again."), nil
	}
	if pass != nil {
		tools.EventEmitter(ctx)(pass.event(ctx, r.raw, kept.Record.Ref))
		if pass.failure() != nil {
			return ocrFailure(pass, kept.Record.Ref), nil
		}
	}

	out := map[string]any{}
	if b, err := json.Marshal(rep); err == nil {
		_ = json.Unmarshal(b, &out)
	}
	excerpt, truncated := cutRunes(md, excerptChars)
	if inferred {
		// Counted even when zero: the caller asked, and none is an answer.
		out["inferred_headings"] = rep.InferredHeadings
		out["dropped_decorative_images"] = rep.DroppedDecorativeImages
	}
	out["ref"] = kept.Record.Ref
	out["source"] = r.raw
	if len(pages) > 0 && (rep.Format == "pdf" || rep.Format == "djvu") {
		// Counted even when empty: the caller asked, and none is an answer.
		out["pages_read"] = sink.pagesRead()
	}
	if sink.sampled {
		out["truncated_at"] = in.MaxChars
	}
	out["media_type"] = mt
	// A picture of a page OCR replaced is no longer in the Markdown.
	out["image_refs"] = keptImageRefs(sink.images, md)
	if len(lowYield) > 0 {
		out["low_yield_pages"] = lowYield
	}
	if pass != nil {
		out["ocr"] = pass.summary(oc.mode)
	}
	if len(sink.notKept) > 0 {
		out["images_not_kept"] = sink.notKept
	}
	if rendered != nil {
		// What op=import with reimport re-imports onto (RFC GR P4b).
		out["rendered_from"] = map[string]any{"document_id": rendered.DocumentID, "scope": rendered.Scope, "title": rendered.Title,
			"headings_matched": len(rendered.Headings)}
	}
	out["excerpt"] = fileContentBlock(kept.Record.Ref, excerpt, truncated)
	return okJSONRaw(out)
}

// keptImageRefs are the pictures the Markdown still links.
func keptImageRefs(refs []string, md string) []string {
	out := []string{}
	for _, r := range refs {
		if strings.Contains(md, "]("+r+")") {
			out = append(out, r)
		}
	}
	return out
}

// sourceOrigin is where a file came from: its capture record's origin while
// its bytes still hash to it, the volume it is in otherwise.
func sourceOrigin(ctx context.Context, r dataRef, rel, digest string) string {
	if rec, ok := recordFor(ctx, r, rel, digest); ok && rec.Origin != "" {
		return rec.Origin
	}
	if r.volume == "" {
		return "volume"
	}
	return "volume:" + r.volume
}

// capturedOriginal is the capture a trusted record stands for: the file an
// extraction read when the record is of extracted text, the record itself
// when it is of a file a tool returned. nil for text extracted from a file
// that was never captured (one of the agent's own volumes): nothing about
// that file was recorded.
func capturedOriginal(rec inbox.Record) *inbox.Record {
	if rec.ExtractedFrom != nil {
		return rec.ExtractedFrom
	}
	if strings.HasPrefix(rec.Origin, "extract:") {
		return nil
	}
	return &rec
}

// fileContentBlock fences a document's text for the model: everything in it
// is the document's, so it is escaped (fence.EscapeUntrusted) and nothing in
// it can close the block or open a tag of its own.
func fileContentBlock(ref, text string, truncated bool) string {
	return fmt.Sprintf("<%s path=%q truncated=\"%t\">\n%s\n</%s>",
		FileContentKind, fence.EscapeUntrusted(ref), truncated, fence.EscapeUntrusted(text), FileContentKind)
}

// cutRunes returns the first n characters of s.
func cutRunes(s string, n int) (string, bool) {
	if utf8.RuneCountInString(s) <= n {
		return s, false
	}
	i := 0
	for range n {
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
	}
	return s[:i], true
}

// okJSONRaw is okJSON without HTML escaping, so a fenced block reads as the
// tags it is rather than < escapes.
func okJSONRaw(v any) (tools.Result, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return errFrom("encode result: "+err.Error(), err), nil
	}
	return tools.Result{Text: strings.TrimSuffix(b.String(), "\n")}, nil
}

// ---- import ----

func (f *File) importDoc(ctx context.Context, in fileInput) (tools.Result, error) {
	if f.Docs == nil {
		return errBusiness("import: documents are not available here", "An operator must enable SQL Memory for the Document tool."), nil
	}
	r, err := fileRef(in.Path)
	if err != nil {
		return errValidation("import: "+err.Error(), "Pass path, e.g. volume:inbox:extracted/minutes.md."), nil
	}
	scope := in.Scope
	if scope == "" {
		scope = "user"
	}
	switch scope {
	case "agent", "user", "tenant":
	default:
		return errValidation("import: scope must be agent, user or tenant", ""), nil
	}
	src, err := in.Source.normalize()
	if err != nil {
		return errValidation("import: "+err.Error(),
			"Pass source.url as the item's http(s) web link (a SharePoint webUrl, an email's webLink), and source.kind as one of "+strings.Join(ImportSourceKinds, ", ")+"."), nil
	}
	// Import writes a Document as import_md would, so the run must hold
	// Document and Document's hooks judge it. The scope's own grants are
	// checked by the Document tool itself, below.
	if res, ok := fileDocumentGrant(ctx, in, scope); !ok {
		return res, nil
	}
	// A workspace file (RFC GW P2) is read through its workspace grant and
	// hook; any other through its volume, as before.
	var ws *workspaceLoc
	var vfs *fsops.VolumeFS
	var rel string
	if r.kind == refWorkspace {
		l, res, ok := f.workspaceLoc(ctx, r, false, FileToolName)
		if !ok {
			return res, nil
		}
		if res, ok := l.hook(ctx, wsHookRead); !ok {
			return res, nil
		}
		ws, rel = l, l.path
	} else {
		v, p, res, ok := openRef(ctx, r, false)
		if !ok {
			return res, nil
		}
		vfs, rel = v, p
	}
	// Reading the file and rewriting its text (headings, neutralizing,
	// pictures hoisted) are passes over up to fileImportMaxBytes of someone
	// else's text, made under an extraction slot; the Document write after
	// them is not.
	release, err := f.extractSlot(ctx)
	if err != nil {
		if vfs != nil {
			vfs.Close()
		}
		return slotBusy(ctx, "import", f.slotWait)
	}
	defer release()
	var b []byte
	var wsInfo workspace.FileInfo
	var res tools.Result
	var ok bool
	if ws != nil {
		b, wsInfo, res, ok = readWorkspaceMarkdown(ctx, ws, r)
	} else {
		b, res, ok = readMarkdown(vfs, rel, r)
		vfs.Close()
	}
	if !ok {
		return res, nil
	}
	// Headings are applied to the text read, never to the file: the bytes
	// still hash to their capture record, so the document keeps it.
	text := string(b)
	if len(in.Headings) > 0 {
		structured, err := applyImportHeadings(text, in.Headings)
		if err != nil {
			return errValidation("import: headings: "+err.Error()+". Nothing was imported.",
				"Give each entry a line of the file (counted from 1), in increasing order, a level from 2 to 6, and as heading or marker; a marker needs a one-line title. A drop names a line that is already a heading and takes nothing else. To change an existing heading's level use as level with its line and the new level, never as heading."), nil
		}
		text = structured
	}
	sum := sha256.Sum256(b)
	digest := hex.EncodeToString(sum[:])
	origin := strings.TrimPrefix(sourceOrigin(ctx, r, rel, digest), "extract:")
	prov, titleName, recorded := importFileProvenance(ctx, r, rel, digest)
	if ws != nil {
		origin = "workspace:" + ws.name
		prov = workspaceImportProvenance(ctx, ws, wsInfo, b)
	}
	// Headings the extraction that wrote this file inferred, and the document
	// it was rendered from, while its bytes still hash to that extraction's
	// record.
	inferredHeadings := 0
	var rendered *inbox.Rendered
	if rec, ok := recordFor(ctx, r, rel, digest); ok {
		inferredHeadings = rec.InferredHeadings
		rendered = rec.Rendered
	}
	documentID := ""
	if in.Document != "" && (rendered == nil || !in.Reimport || in.WorkKey != "") {
		return errValidation("import: document names the document a file loomcycle rendered is re-imported onto, with reimport and no work_key; this file carries no such record. Nothing was imported.",
			"Drop document, or extract a file op=render wrote with metadata: embed."), nil
	}
	if rendered != nil {
		if in.Reimport && in.WorkKey == "" {
			// Onto the document the file was rendered from (D22), in its
			// own scope; the Document tool asks for write on it there. The
			// caller names it: the record is someone's file, and may confirm
			// a target but never choose one (a run with wide write access
			// would otherwise let a file's author pick what it overwrites).
			if in.Document == "" {
				return errValidation(fmt.Sprintf("import: the file was rendered from document %s; name it to re-import onto it. Nothing was imported.", rendered.DocumentID),
					"Pass document: "+rendered.DocumentID+" (extract's rendered_from) if that is the document to update, or import without reimport to make a new one."), nil
			}
			if in.Document != rendered.DocumentID {
				return errValidation(fmt.Sprintf("import: the file was rendered from document %s, not %s. Nothing was imported.", rendered.DocumentID, in.Document),
					"Re-import a file onto the document it was rendered from, or import it as a new document."), nil
			}
			if len(in.Headings) > 0 {
				return errValidation("import: headings cannot be given when re-importing a file loomcycle rendered: its headings are matched to the document's parts as they are. Nothing was imported.",
					"Drop headings, or import it as a new document (no reimport)."), nil
			}
			if in.Scope != "" && in.Scope != rendered.Scope {
				return errValidation(fmt.Sprintf("import: the file was rendered from a document of the %s scope, not %s. Nothing was imported.", rendered.Scope, in.Scope),
					"Drop scope, or pass scope "+rendered.Scope+"."), nil
			}
			if scope != rendered.Scope {
				scope = rendered.Scope
				if res, ok := fileDocumentGrant(ctx, in, scope); !ok {
					return res, nil
				}
			}
			documentID = rendered.DocumentID
		} else if !in.Reimport {
			prov.fields[importFieldRenderedFrom] = map[string]any{"document_id": rendered.DocumentID, "scope": rendered.Scope}
		}
	}
	if inferredHeadings > 0 && len(in.Headings) == 0 {
		prov.fields[importFieldStructured] = map[string]any{"headings": inferredHeadings, "by": inferredHeadingsBy}
	}
	if len(in.Headings) > 0 {
		dropped, relevelled := 0, 0
		for _, h := range in.Headings {
			switch h.As {
			case importHeadingAsDrop:
				dropped++
			case importHeadingAsLevel:
				relevelled++
			}
		}
		by := tools.RunID(ctx)
		if inferredHeadings > 0 {
			// The run corrected an inferred outline (RFC GB D4): both made it.
			by = inferredHeadingsBy + "+" + by
		}
		// headings counts the heading lines the run added or changed: a
		// re-levelled heading is structure the run decided, like an added one,
		// and relevelled says how many of them it only re-levelled.
		structured := map[string]any{"headings": len(in.Headings) - dropped, "by": by}
		// Each omitted when zero, so an import without drops or re-levels
		// records exactly what it did before they existed.
		if dropped > 0 {
			structured["dropped"] = dropped
		}
		if relevelled > 0 {
			structured["relevelled"] = relevelled
		}
		prov.fields[importFieldStructured] = structured
	}
	// An inbox file whose bytes match no record changed after it was
	// captured: say so, and tag no source rather than source/volume/inbox,
	// which reads like one.
	unrecordedInbox := r.kind == refVolume && r.volume == inbox.Name && !recorded
	// A downloaded file links back to its download, as the record keeps it
	// (no query), unless the importer names its source: importFileProvenance
	// set it, and withSource replaces it only with a URL the importer gave.
	prov = prov.withSource(src)

	// The file is untrusted text: no raw HTML or loom metadata acts on the
	// import. Image references are left to the reader below, which follows
	// only the ones op=extract wrote.
	md := extract.Neutralize(text, false)
	if documentID != "" {
		// After neutralising: these comments are the runtime's, from the
		// extraction's own record, and the only ones the text keeps.
		md = withChunkIDs(md, rendered.Headings)
	}
	md = withRootHeading(md, in.Title, fileTitle(titleName))
	// Relative image links of a workspace file name images in the same
	// workspace, which are imported with it (RFC GW P2 §3.4).
	var wsImages map[string]bool
	if ws != nil {
		md, wsImages = workspaceImageLinks(md, ws.name, rel)
	}
	md = hoistImages(md, wsImages)
	release()

	call, _ := json.Marshal(importMDCall(in, scope, md))
	ictx := withImportProvenance(withVolumeImageFields(withVolumeAssetReader(ctx, readExtractedImage), extractedImageFields), prov)
	if ws != nil {
		ictx = withWorkspaceImageReader(ictx, workspaceImageReader(ws, wsImages))
	}
	out, err := f.Docs.Execute(ictx, call)
	if err != nil {
		return tools.Result{}, err
	}
	if out.IsError {
		return out, nil
	}
	var imported map[string]any
	if err := json.Unmarshal([]byte(out.Text), &imported); err != nil {
		return errTransient("import: could not read the import's result", ""), nil
	}
	docID := asStr(imported["document_id"])
	tags := slices.Clone(in.Tags)
	if !unrecordedInbox {
		tags = append(tags, sourceTag(origin))
	}
	tags = append(tags, "untrusted")
	result := map[string]any{
		"document_id":   docID,
		"root_chunk_id": imported["root_chunk_id"],
		"chunks":        imported["chunks_created"],
		"image_chunks":  imported["image_chunks"],
		"skipped":       imported["skipped"],
		"source":        origin,
	}
	if s, ok := imported["skipped_images"]; ok {
		result["skipped_images"] = s
	}
	if p, ok := imported["provenance"]; ok {
		result["provenance"] = p
	}
	if w, ok := imported["warnings"]; ok {
		result["warnings"] = w
	}
	if unrecordedInbox {
		result["provenance_note"] = importNoRecordNote
	}
	if in.Reimport {
		// A new edition reports what it reconciled, not chunks made.
		for _, k := range []string{"chunks", "image_chunks", "skipped"} {
			delete(result, k)
		}
		for _, k := range []string{"reimport", "edition_date", "work_key", "changed_chunk_ids", "not_announced"} {
			if v, ok := imported[k]; ok {
				result[k] = v
			}
		}
	}
	tagCall, _ := json.Marshal(map[string]any{"op": "add_tags", "scope": scope, "document_id": docID, "tags": tags})
	tres, err := f.Docs.Execute(ctx, tagCall)
	switch {
	case err != nil:
		return tools.Result{}, err
	case tres.IsError:
		result["tags_error"] = tres.Text
	default:
		var t map[string]any
		_ = json.Unmarshal([]byte(tres.Text), &t)
		result["tags"] = t["tags"]
	}
	return okJSON(result)
}

// importMDCall is the Document import_md call an import makes. A reimport's
// fields pass through unchanged: import_md checks them.
func importMDCall(in fileInput, scope, md string) map[string]any {
	call := map[string]any{"op": "import_md", "scope": scope, "markdown": md, "path": in.DocPath}
	if in.Document != "" {
		// The document a rendered file is re-imported onto: in the call the
		// Document hooks judge, as in the one that writes.
		call["document_id"] = in.Document
	}
	if in.Reimport {
		call["reimport"] = true
	}
	if in.WorkKey != "" {
		call["work_key"] = in.WorkKey
	}
	if in.EditionDate != nil {
		call["edition_date"] = *in.EditionDate
	}
	if in.AmendingDocumentID != "" {
		call["amending_document_id"] = in.AmendingDocumentID
	}
	return call
}

// importFileProvenance is what an import of the file at rel records on the
// document, from the capture record while the bytes still hash to it
// (digest): the captured file's name, type, sha256, where it was captured
// from, when and by which run, and, for a download, its URL as the record
// keeps it (in source_url, for the caller to keep unless a source is given).
// For text op=extract wrote, the captured file is the one it was extracted
// from, whose bytes extract hashed when it read them. titleName is the name
// a document without a heading is titled after: the captured file's, else
// the imported file's, never its inbox folder. recorded reports whether the
// bytes matched a capture record at all.
func importFileProvenance(ctx context.Context, r dataRef, rel, digest string) (prov importProvenance, titleName string, recorded bool) {
	prov = newImportProvenance()
	titleName = path.Base(filepath.ToSlash(rel))
	rec, ok := recordFor(ctx, r, rel, digest)
	if !ok {
		return prov, titleName, false
	}
	orig := capturedOriginal(rec)
	if orig == nil {
		return prov, titleName, true
	}
	f := prov.fields
	f[importFieldFile] = path.Base(orig.Path)
	f[importFieldMediaType] = orig.MediaType
	f[importFieldSHA256] = orig.SHA256
	f[importFieldCapturedFrom] = orig.Origin
	if !orig.CapturedAt.IsZero() {
		f[importFieldCapturedAt] = orig.CapturedAt.UTC().Format(time.RFC3339)
	}
	if orig.RunID != "" {
		f[importFieldRunID] = orig.RunID
	}
	if strings.HasPrefix(orig.Origin, "download:") && orig.URL != "" {
		f[importFieldSourceURL] = orig.URL
	}
	return prov, path.Base(orig.Path), true
}

// fileDocumentGrant refuses an import the run could not make with the
// Document tool: without Document in its tools, or when Document's pre-hooks
// deny the equivalent import_md. An off-run substrate plane holds the wildcard
// tools ceiling, which names no tool, so it is refused here; the File twin is
// off-run too and grants Document by name for import alone.
func fileDocumentGrant(ctx context.Context, in fileInput, scope string) (tools.Result, bool) {
	if !slices.Contains(tools.PolicyOf(ctx).Tools, "Document") {
		return errPermission("import needs the Document tool, which this run does not have", "Ask an operator to grant the tool."), false
	}
	// The hooks see the import_md call the import makes, its reimport fields
	// included, less the file's text: a hook refusing a work key must not be
	// stepped around by importing through File.
	call := importMDCall(in, scope, "")
	delete(call, "markdown")
	if in.DocPath == "" {
		delete(call, "path")
	}
	call["via"] = FileToolName
	b, _ := json.Marshal(call)
	// A program's import makes an import_md its grant must name, path and
	// reimport included (RFC IO Amendment 1 §4).
	if res, refused := tools.AppNestedRefusal(ctx, "Document", b); refused {
		return res, false
	}
	if res, ok := tools.HookPreCheck(ctx, "Document", b); !ok {
		return classified("import: refused by a Document hook: "+res.Text, tools.CategoryPermission, false,
			"Ask the operator about the hook."), false
	}
	return tools.Result{}, true
}

// readMarkdown reads the file to import: UTF-8 text, at most
// fileImportMaxBytes.
func readMarkdown(vfs *fsops.VolumeFS, rel string, r dataRef) ([]byte, tools.Result, bool) {
	fh, err := vfs.Open(rel)
	if err != nil {
		return nil, errNotFound(fmt.Sprintf("import: no file at %s", r.raw), "List the folder with op=ls."), false
	}
	defer fh.Close()
	info, err := fh.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errValidation(fmt.Sprintf("import: %s is not a file", r.raw), ""), false
	}
	if info.Size() > fileImportMaxBytes {
		return nil, errValidation(fmt.Sprintf("import: %s is over %d bytes", r.raw, fileImportMaxBytes), "Split the document."), false
	}
	b, err := io.ReadAll(io.LimitReader(fh, fileImportMaxBytes+1))
	if err != nil {
		return nil, errTransient(fmt.Sprintf("import: reading %s failed", r.raw), "Try again."), false
	}
	if len(b) > fileImportMaxBytes {
		return nil, errValidation(fmt.Sprintf("import: %s is over %d bytes", r.raw, fileImportMaxBytes), "Split the document."), false
	}
	if !utf8.Valid(b) {
		return nil, errValidation(fmt.Sprintf("import: %s is not UTF-8 text", r.raw), "Import a Markdown file, e.g. one op=extract wrote."), false
	}
	return b, tools.Result{}, true
}

// readExtractedImage is the only volume read an import through this tool
// makes: an image op=extract wrote, in the inbox's extracted folder. A file
// being imported is someone else's text, so a reference it names to any
// other file, in the inbox or in the agent's own volumes, is not followed:
// the importer would otherwise copy a file the text chose into a document.
func readExtractedImage(ctx context.Context, r dataRef, max int64) ([]byte, error) {
	if !isExtractedRef(r) {
		return nil, errors.New("only images op=extract wrote are attached by File op=import")
	}
	return readVolumeBytes(ctx, r, max)
}

// extractedImageFields gives an extracted picture's image chunk the page or
// slide it was on, from its capture record, while the bytes read are still
// the ones captured.
func extractedImageFields(ctx context.Context, r dataRef, data []byte) map[string]any {
	sum := sha256.Sum256(data)
	rec, ok := recordFor(ctx, r, path.Clean(r.path), hex.EncodeToString(sum[:]))
	if !ok {
		return nil
	}
	out := map[string]any{}
	if rec.Page > 0 {
		out["page"] = rec.Page
	}
	if rec.Slide > 0 {
		out["slide"] = rec.Slide
	}
	return out
}

// isExtractedRef reports a reference into the inbox's extracted folder,
// written relative to the volume root.
func isExtractedRef(r dataRef) bool {
	if r.kind != refVolume || r.volume != inbox.Name || strings.HasPrefix(r.path, "/") || strings.Contains(r.path, "\\") {
		return false
	}
	p := path.Clean(r.path)
	return p == r.path && strings.HasPrefix(p, inbox.DirExtracted+"/")
}

// fileTitle is a file name without its extension.
func fileTitle(name string) string {
	t := strings.TrimSpace(strings.TrimSuffix(name, path.Ext(name)))
	if t == "" {
		return "Document"
	}
	return t
}

// withRootHeading makes the Markdown open with the heading import_md roots
// the document at: the given title replaces the first heading's text, and a
// file that does not open with a heading gets one, so text above the first
// heading is not lost.
func withRootHeading(md, titleArg, fallback string) string {
	titleArg = strings.Join(strings.Fields(titleArg), " ")
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if m := mdHeadingRe.FindStringSubmatch(l); m != nil {
			if titleArg != "" {
				lines[i] = m[1] + " " + titleArg
			}
			return strings.Join(lines, "\n")
		}
		break
	}
	t := titleArg
	if t == "" {
		t = fallback
	}
	return "# " + t + "\n\n" + strings.Join(lines, "\n")
}

// hoistExtractedImages gives each extracted image a chunk of its own.
// import_md attaches an image only to a chunk whose whole body is the image,
// and op=extract writes a picture in place, inside a section's text. A line
// that is exactly one extracted image, in a section that holds more than it,
// moves to a sub-heading after the section's text. Fenced code is left alone.
func hoistExtractedImages(md string) string { return hoistImages(md, nil) }

// hoistImages is hoistExtractedImages that also moves the workspace image
// references in ws (an import from a workspace wrote them).
func hoistImages(md string, ws map[string]bool) string {
	lines := strings.Split(md, "\n")
	var out, raw, body, images []string
	level := 0
	n := 0
	flush := func() {
		nonBlank := 0
		for _, l := range body {
			if strings.TrimSpace(l) != "" {
				nonBlank++
			}
		}
		if len(images) == 0 || (nonBlank == 0 && len(images) == 1) || level == 0 {
			// Nothing to move, or the image already is the whole body.
			out = append(out, raw...)
		} else {
			out = append(out, body...)
			for _, img := range images {
				n++
				alt, _, _ := classifyImportImage(img)
				h := strings.Join(strings.Fields(alt), " ")
				if h == "" {
					h = fmt.Sprintf("Image %d", n)
				}
				if t, cut := cutRunes(h, 80); cut {
					h = t + "…"
				}
				out = append(out, "", strings.Repeat("#", min(level+1, 6))+" "+h, "", img)
			}
		}
		raw, body, images = nil, nil, nil
	}
	var fenceChar byte
	fenceRun := 0
	for _, l := range lines {
		if c, run := mdFenceDelim(l); run > 0 {
			switch {
			case fenceRun == 0:
				fenceChar, fenceRun = c, run
			case c == fenceChar && run >= fenceRun:
				fenceRun = 0
			}
			raw, body = append(raw, l), append(body, l)
			continue
		}
		if fenceRun > 0 {
			raw, body = append(raw, l), append(body, l)
			continue
		}
		if m := mdHeadingRe.FindStringSubmatch(l); m != nil {
			flush()
			out = append(out, l)
			level = len(m[1])
			continue
		}
		raw = append(raw, l)
		if _, ref, ok := classifyImportImage(l); ok && strings.TrimSpace(l) == l {
			if r, err := parseDataRef(ref); err == nil && (isExtractedRef(r) || (r.kind == refWorkspace && ws[ref])) {
				images = append(images, l)
				continue
			}
		}
		body = append(body, l)
	}
	flush()
	return strings.Join(out, "\n")
}

// sourceTag is the document tag naming where a file came from:
// source/mcp/<server>, source/download/<host>, source/http, source/webfetch,
// source/volume/<name>, or source/file when unknown.
func sourceTag(origin string) string {
	kind, rest, _ := strings.Cut(origin, ":")
	seg := func(s string) string {
		var b strings.Builder
		for _, c := range strings.ToLower(s) {
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
				b.WriteRune(c)
			} else {
				b.WriteByte('-')
			}
		}
		return strings.Trim(b.String(), "-")
	}
	switch kind {
	case "mcp":
		server, _, _ := strings.Cut(rest, "/")
		if s := seg(server); s != "" {
			return "source/mcp/" + s
		}
		return "source/mcp"
	case "download":
		if s := seg(rest); s != "" {
			return "source/download/" + s
		}
		return "source/download"
	case "http", "webfetch":
		return "source/" + kind
	case "volume":
		if s := seg(rest); s != "" {
			return "source/volume/" + s
		}
		return "source/volume"
	case "workspace":
		// Not per name: a workspace's name is the run's own and short-lived.
		return "source/workspace"
	}
	return "source/file"
}

// ScopeGrants implements tools.ScopedTool: op=import writes a document, so
// its scope is the Document tool's, judged by the Document tool's own check.
func (f *File) ScopeGrants(ctx context.Context) []tools.ScopeField {
	check := func(s string) error {
		if f.Docs == nil {
			return errors.New("documents are not available here")
		}
		_, _, err := f.Docs.resolveScope(ctx, s)
		return err
	}
	return []tools.ScopeField{{Applies: "import", Grants: scopeGrants(f.InputSchema(), check)},
		{Applies: "render", Grants: scopeGrants(f.InputSchema(), check)}}
}

// ExtractStructure is File op=extract's structure option (RFC GB §6).
type ExtractStructure struct {
	// InferHeadings promotes lines that look like headings to headings
	// (extract.Options.InferHeadings).
	InferHeadings bool `json:"infer_headings"`
}

// inferFormats are the extract formats structure.infer_headings reads.
var inferFormats = map[string]bool{"docx": true, "doc": true, "html": true, "epub": true}

// inferredHeadingsBy is the provenance structured.by of headings an
// extraction inferred.
const inferredHeadingsBy = "extract:infer_headings"
