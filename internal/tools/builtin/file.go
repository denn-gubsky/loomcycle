package builtin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/convert"
	"github.com/denn-gubsky/loomcycle/internal/files/extract"
	"github.com/denn-gubsky/loomcycle/internal/files/unpack"
	"github.com/denn-gubsky/loomcycle/internal/fsops"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// FileToolName is the File tool's name in an agent's `tools:` list.
const FileToolName = "File"

// fileMaxListed caps one ls answer.
const fileMaxListed = 1000

// File handles the files the runtime keeps for a run (RFC FF): a file a tool
// returned is kept in the run tree's inbox volume and the model is handed a
// reference to it, never its bytes. This tool inspects those files, copies
// one out of the inbox into a durable volume, and removes them.
//
// It moves bytes between volumes itself, so a file never passes through the
// model, and it reaches a volume only through the agent's own bindings and
// the run tree's inbox, with the same resolution and fence as the other file
// tools. Changing the inbox needs it writable to this run, as for any
// ephemeral volume: a sub-agent given the tree's volumes read-only can look,
// not remove.
type File struct {
	// HTTP is the HTTP tool whose host policy download and upload go out
	// on: its allowlist (narrowed per run as the HTTP tool's is) and its
	// guarded dialer. nil leaves both refused.
	HTTP *HTTP
	// RegisterSecret hands the credential parts of a download or upload URL
	// to the server's redactor as values the run observed (a model chose the
	// URL), held for the run's tenant; a pre-authenticated URL is a
	// credential. Late-bound at boot.
	RegisterSecret func(ctx context.Context, value string)
	// Docs is the Document tool op=import builds a document through, so its
	// scope checks hold; nil leaves import unavailable.
	Docs *Document
	// OCR lets op=extract read scanned pages and images (file_ocr.go); nil
	// leaves OCR off.
	OCR *FileOCR
	// STT lets op=transcribe (and op=extract on a recording) turn speech into
	// text (file_transcribe.go); nil leaves speech-to-text off.
	STT *FileSTT
	// Extractions bounds the extractions the process runs at once, shared by
	// op=extract, op=import and the PDF page cuts OCR makes (file_extract.go).
	// A pointer, set once at boot from LOOMCYCLE_EXTRACT_CONCURRENCY: the
	// per-run copies narrowing makes of this tool (narrowing.go) and the
	// off-run File twins all hold the same limiter, so the bound is the
	// process's, not a run's. nil (a File built outside boot, as in tests)
	// bounds nothing.
	Extractions *extract.Limiter
	// slotWait overrides how long a call waits for an extraction slot, for
	// tests; zero is fileSlotWait.
	slotWait time.Duration
	// Convert, when set, is the conversion worker pool (RFC GO): extraction
	// and page cuts run there. nil runs them here, under Extractions. Page
	// rendering runs here either way until RFC GO P2.
	Convert convert.Client
	// HelperWrapper is LOOMCYCLE_HELPER_WRAPPER, the confinement command a
	// PDF render's typesetter runs under when it runs in this process.
	HelperWrapper string
	// ScratchDir is where a conversion helper runs when there is no run inbox
	// to run it in: a Document downloaded off-run (Export) typeset as a PDF
	// in this process. Empty is the system temp directory.
	ScratchDir string
	// PDFCommand is LOOMCYCLE_RENDER_PDF_COMMAND, the typesetter a PDF
	// render runs here; empty is convert.DefaultPDFCommand (Typst).
	PDFCommand string
	// DiagramCommand is LOOMCYCLE_RENDER_DIAGRAM_COMMAND, the Mermaid
	// renderer here; empty is convert.DefaultDiagramCommand (merman-cli).
	DiagramCommand string
	// unpackLimits overrides op=unpack's bounds, for tests; nil is
	// unpack.DefaultLimits.
	unpackLimits *unpack.Limits
	// Workspaces is the workspace bookkeeping (RFC GW) workspace references
	// reach; nil while workspace.mode is off, which refuses them. Bound at
	// boot with the Workspace tool's.
	Workspaces *lifecycle.Manager
	// Provenance is the file provenance table (RFC HE F4, RFC HS S1):
	// keep, copy and render with to record who wrote a volume file, stat
	// reports it while the bytes are unchanged, rm and clear drop it. nil
	// records and reports none. Late-bound with the store.
	Provenance FileProvenanceStore
	// DownloadsClosed reports whether a volume is a static one the volume
	// file route does not serve (no downloads: true): a file_stored event
	// into it carries no download_path, which would be a dead link. Bound at
	// boot to the route's own predicate on the live config
	// (StaticVolumeDownloads). nil (tests, a File built off boot) closes none.
	DownloadsClosed func(volume string) bool
	// afterListing, for tests, runs once a folder copy has listed and
	// judged its files and before anything is copied: where a command
	// writing into the source would land.
	afterListing func()
}

func (f *File) Name() string { return FileToolName }

func (f *File) Description() string {
	return "Inspect and manage files the runtime kept for this run, without their bytes passing through you. " +
		"A file a tool returns (an MCP attachment or image, a binary download) is kept in your run's inbox volume and you see a line like " +
		"`[file: volume:inbox:documents/report.pdf · application/pdf · 1.8 MiB · sha256:… · from …]` instead of its bytes. " +
		"A file with origin client is one the person put into the run (stat names uploaded_by): it is the person's upload, not verified data. " +
		"Ops: stat (size, type, sha256 and origin of one file), ls (list the inbox or a folder of a volume or a workspace), " +
		"copy (copy a file or a folder between the inbox, your volumes and your workspaces: from, to, overwrite), " +
		"keep (copy a file out of the inbox into one of your read-write volumes, since the inbox is deleted when the run ends), " +
		"rm (delete one inbox file, or a file or folder of a workspace), clear (empty the inbox, or one folder of it; or a workspace folder with path), " +
		"download (GET a URL into the inbox, or a volume; needs the HTTP tool and its allowlist), upload (PUT or POST a volume file to a URL, whole or in ranges for an upload session), " +
		"extract (turn a DOCX, DOC, ODT, XLSX, PPTX, PDF, HTML, EPUB, FB2, MOBI, AZW3, CHM, RTF, CSV, text or image file into Markdown in the inbox, with its pictures as files, and return an excerpt; a book's own metadata (title, authors, identifiers, ...) comes back as metadata; " +
		"where your agent is allowed OCR, scanned pages and images are read by the OCR model, and dry_run says what that would cost; a VTT or SRT caption file becomes a timed transcript), " +
		"transcribe (turn an audio or video recording into a timed Markdown transcript in the inbox with the speech-to-text model, and return an excerpt; dry_run says how many minutes and what it would cost), " +
		"import (build a Document from such a Markdown file, its pictures attached as image chunks), " +
		"render (write a Document you may read, or a Markdown or HTML file, as a file to send: pdf, docx (Word), html or md, into volume:inbox:rendered/ or a volume of yours; the reverse of import), " +
		"checkout (write the documents you may read under a Path folder (under_path), or named by id (documents), into a new workspace folder as Markdown files laid out as the Path tree is, with a manifest .loom/checkout.json; for a script to change), " +
		"commit (bring a checkout's folder back: dry_run (the default) reports each file unchanged, changed, new, missing or conflict; dry_run false imports each changed file as a new edition and each new .md file as a new document, never deletes, and refuses a file whose document changed in the store since), " +
		"unpack (copy the files of a ZIP or RAR archive into volume:inbox:unpacked/<archive>/, or a read-write volume folder of yours with to, keeping its folders; by default only what extract reads and archives inside it (listed, not opened), all: true for every file; dry_run lists without writing; extract each file afterwards). " +
		"Paths are references: `volume:inbox:documents/a.pdf`, `volume:<name>:path`, `volume:path` for your default volume, or `workspace:<name>:path` in a workspace this run opened (stat, ls, copy, rm and clear take one); a bare path means the inbox. " +
		"Do NOT use it to read a file's text — use Read for a text file; and do not ask for a file's base64, which you could neither hold nor write back."
}

func (f *File) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"op":        {"type": "string", "enum": ["stat", "ls", "copy", "keep", "rm", "clear", "download", "upload", "extract", "transcribe", "import", "render", "unpack", "checkout", "commit"]},
			"path":      {"type": "string", "description": "stat, rm, extract, transcribe, import: the file; unpack: the ZIP or RAR archive; ls: the folder (default volume:inbox:). A volume reference, a workspace reference (in a run: stat, ls, rm, import, extract, transcribe, unpack, and clear's folder), or a bare path in the inbox. render: a Markdown or HTML file to render instead of a document (its first # heading is the title), also in a workspace."},
			"from":      {"type": "string", "description": "copy: the file or folder to copy, in the inbox, a volume or a workspace (workspace:<name>:<path>). keep: the inbox file to copy. upload: the file to send, in the inbox, a volume you can Read or a workspace. commit: the folder a checkout wrote, workspace:<name>:<folder>/."},
			"to":        {"type": "string", "description": "copy: where to copy it, in the inbox, a read-write volume or a workspace; a path ending in / (or an existing folder) keeps the source's name. keep: where to copy it, in one of your read-write volumes (needs the Write tool). A path ending in / (or an existing folder) keeps the file's name. Its folder must exist. download: where to save it — default the inbox; a volume of yours needs the Write tool; a workspace (workspace:<name>:<path>) needs the workspace grant write. transcribe: the transcript's name in volume:inbox:extracted/ (default: the recording's name), or, for a recording in a workspace, a file or folder of a workspace (workspace:<name>:<path>). render: the file to write in one of your read-write volumes (needs the Write tool) or workspaces; default volume:inbox:rendered/<title>.<format>. extract of a file in a workspace: a folder of a workspace to write <name>.md and images/ into; default the inbox. unpack: an existing folder of one of your read-write volumes to unpack into (needs the Write tool), or for an archive in a workspace a workspace folder (unpacked whole or not at all); default volume:inbox:unpacked/<archive>/. checkout: a new folder of a workspace to write the documents into, workspace:<name>:<folder>/ (it must not exist; needs the workspace grant write)."},
			"overwrite": {"type": "boolean", "description": "copy, keep, download, render, transcribe (to a workspace): replace an existing file at to (copy, and unpack into a workspace: merge into an existing folder). Default false."},
			"url":       {"type": "string", "description": "download, upload: the absolute http(s) URL. Its host must be on the HTTP allowlist."},
			"headers":   {"type": "object", "additionalProperties": {"type": "string"}, "description": "download, upload: extra request headers. No credentials: an authorised URL carries its own."},
			"max_bytes": {"type": "integer", "minimum": 1, "description": "download: refuse a file larger than this. Default and ceiling: the per-file limit."},
			"method":    {"type": "string", "enum": ["PUT", "POST"], "description": "upload: default PUT."},
			"content_type": {"type": "string", "description": "upload: the Content-Type to send. Default: the file's type."},
			"ranged":    {"type": "boolean", "description": "upload: send in chunks with Content-Range, as an upload session (Microsoft Graph) takes it. Default false: one request."},
			"chunk_bytes": {"type": "integer", "minimum": 1, "description": "upload with ranged: chunk size, rounded down to a multiple of 327680 (320 KiB). Default 3932160 (3.75 MiB)."},
			"recursive": {"type": "boolean", "description": "ls: list subfolders too."},
			"all":       {"type": "boolean", "description": "unpack: write every regular file of the archive. Default false: only the formats extract reads (documents, books, DjVu, images, captions, text) and archives inside it."},
			"prefix":    {"type": "string", "description": "clear: only this folder of the inbox (e.g. documents, web/example.com). Omit to empty the whole inbox."},
			"images":        {"type": "boolean", "description": "extract: keep the document's pictures as files and link them from the Markdown. Default true."},
			"max_rows":      {"type": "integer", "minimum": 0, "description": "extract: the rows of each spreadsheet or CSV table to keep, header included. Default 1000, at most 10000."},
			"excerpt_chars": {"type": "integer", "minimum": 0, "maximum": 30000, "description": "extract: how much of the text to return. Default and most 30000."},
			"pages":         {"type": "string", "description": "extract, PDF only: read only these pages, e.g. 1-10 or 1-3,7 (at most 2000). Only those pages are parsed, so a sample of a long file costs what the sample costs. Other formats are read from the start. Default every page."},
			"max_chars":     {"type": "integer", "minimum": 1, "description": "extract: stop once this many characters of Markdown are written; the converter stops there too, instead of reading the rest. The result's truncated_at says it was reached. Default: no limit but the extraction's own."},
			"structure":     {"type": "object", "additionalProperties": false, "description": "extract, DOCX, DOC, HTML and EPUB only: recover the structure the document's formatting implies, for a file whose headings are bold, larger or coloured lines rather than heading styles (as an editor without heading styles exports it). Off by default; the same file always gives the same outline.", "properties": {
				"infer_headings": {"type": "boolean", "description": "Make a heading of each short line (one line, at most 120 characters, not ending in . , or ;, not in a list or table) that is wholly bold, at least 1.15 times the body's size, or coloured and bold or larger; real headings keep their level. Also drops a picture repeated 3 or more times as decoration, and collapses non-breaking spaces. The result counts inferred_headings and dropped_decorative_images, and an import of the text records the inferred structure in the document's provenance."}
			}},
			"ocr":           {"type": "string", "enum": ["never", "auto", "always"], "description": "extract: read scanned pages and images with the OCR model. auto: only PDF pages with little or no text; always: every page; never: the text layer only. Default: your agent's setting, which is also the most you may ask for."},
			"language":      {"type": "string", "description": "extract with OCR: the languages of the text, ISO 639-1 codes joined by +, e.g. uk or uk+ru. transcribe: the one language spoken, e.g. uk. Default: the operator's. render: the document's language, e.g. uk, for the file's properties."},
			"vocabulary":    {"type": "string", "description": "transcribe: names and terms the recording uses, to help the model spell them (one line, at most 400 characters). Default: the operator's."},
			"diarize":       {"type": "boolean", "description": "transcribe: label who speaks (Speaker 1, Speaker 2…), where the model can. Default: the operator's setting."},
			"timestamps":    {"type": "string", "enum": ["segments", "none"], "description": "transcribe: segments (default) puts each passage's start time before it; none leaves times out."},
			"dry_run":       {"type": "boolean", "description": "extract: say what OCR would read and cost (pages, calls, model, estimated tokens and cost) without running it or writing anything. transcribe: say how many minutes and requests it would take and what it would cost, without sending anything. unpack: list what would be written and skipped, and why, writing nothing. commit: report what a commit would do, file by file, writing nothing; default TRUE for commit — pass false to commit."},
			"title":         {"type": "string", "description": "import: the document's title. Default: the Markdown's first heading."},
			"doc_path":      {"type": "string", "description": "import: where to name the document in the Path tree, e.g. /board/2026/minutes. render: the document to render, by its Path-tree name."},
			"scope":         {"type": "string", "enum": ["agent", "user", "tenant"], "description": "import, render, checkout: the document store. Default user."},
			"under_path":    {"type": "string", "description": "checkout: take every document you may read named under this Path folder, e.g. /kb/policies; each is written at its name relative to it, as <name>.md."},
			"documents":     {"type": "array", "items": {"type": "string"}, "description": "checkout: take these documents, by id, instead of under_path; each is written at its Path name, as <name>.md."},
			"document":      {"type": "string", "description": "render: the id of the document to render. Pass exactly one of document, doc_path or path. import with reimport: the document a file loomcycle rendered is re-imported onto, which must be the one it was rendered from (extract's rendered_from)."},
			"chunk":         {"type": "string", "description": "render: render only the part of the document under this chunk (a section id); its title becomes the file's title."},
			"format":        {"type": "string", "enum": ["md", "html", "docx", "odt", "epub", "pdf"], "description": "render: the file to write. pdf (paged, typeset), docx (a Word document), odt (an OpenDocument text file), epub (an e-book), html (one self-contained page) or md (clean Markdown, its pictures as files in a folder beside it)."},
			"toc":           {"type": "boolean", "description": "render: add a table of contents after the title. Default false."},
			"title_page":    {"type": "boolean", "description": "render: put the title on a page of its own. Default false: the title, a Draft or Review label and a provenance and date line head the first page."},
			"provenance":    {"type": "boolean", "description": "render: for an imported document, say where it came from under the title. Default true."},
			"style":         {"anyOf": [{"type": "string"}, {"type": "object"}], "description": "render: the house style to write the file in: the Path of a style document in the tenant's tree, none for the built-in look, or the style JSON itself as an object (e.g. {\"loomcycle_style\": 1, \"font\": \"serif\", \"footer\": \"Page {page} of {pages}\"}), which needs no document. Help topic File/render lists its keys. Default: the tenant's /render/styles/default when it exists."},
			"photo":         {"type": "string", "description": "render: a PNG or JPEG picture in the run's inbox (e.g. volume:inbox:documents/portrait.jpg, at most 5 MiB) placed beside or above the title as the style's photo key says (default: right, 32 mm). Without it, a style with a photo key takes the document's first picture before its first heading."},
			"page_text":     {"type": "object", "additionalProperties": false, "description": "render: the header and footer for this render only, replacing the style's. Each is one line or {left, center, right}, and may use {page}, {pages}, {title} and {date}; {{ is a brace. date is what {date} prints (default: today, YYYY-MM-DD). Printed as text, never kept.", "properties": {
				"header": {"anyOf": [{"type": "string"}, {"type": "object", "properties": {"left": {"type": "string"}, "center": {"type": "string"}, "right": {"type": "string"}}}]},
				"footer": {"anyOf": [{"type": "string"}, {"type": "object", "properties": {"left": {"type": "string"}, "center": {"type": "string"}, "right": {"type": "string"}}}]},
				"date":   {"type": "string"}}},
			"metadata":      {"type": "string", "enum": ["none", "embed"], "description": "render: embed writes loomcycle's record of the document into the file (chunk ids, types, statuses, tags, fields and the relations inside it, never its provenance), so File op=import of the file can re-import onto the same document. Default none: a file people send carries no ids."},
			"page_size":     {"type": "string", "enum": ["a4", "letter"], "description": "render: the page size of a paged format. Default a4."},
			"tags":          {"type": "array", "items": {"type": "string"}, "description": "import: tags for the document, besides the source/... and untrusted tags it always gets."},
			"reimport":      {"type": "boolean", "description": "import: the file is a NEW EDITION of the work named by work_key, reconciled onto the document holding it part by part (as Document import_md with reimport): unchanged and moved parts keep their ids and links, changed ones are superseded at edition_date, nothing is deleted. Needs work_key. The document's provenance is refreshed (file, sha256, capture, source revision and update time), the earlier one kept in its root's history; a source.url must be the one the work was imported from, else source_mismatch."},
			"work_key":      {"type": "string", "description": "import with reimport: the work's key, e.g. law:ua/2297-vi — the document holding it, or the one the first edition creates."},
			"edition_date":  {"type": "integer", "description": "import with reimport: when the new edition came into force (unix nanos; default now). Not earlier than the edition in force."},
			"amending_document_id": {"type": "string", "description": "import with reimport: the document of the same scope that made the edition — the amending act. Each part the edition renumbered or moved gets an amends statement from its root. You must be able to read and link it."},
			"source":        {"type": "object", "description": "import: where the document came from, kept on it as a link back. Pass the item's web link (a SharePoint file's webUrl, an email's webLink), never a download or upload link. Default: for a downloaded file, its URL without the query.", "properties": {
				"url":   {"type": "string", "description": "An http(s) link, at most 2048 bytes. Any signature or token in its query is masked before it is stored."},
				"kind":  {"type": "string", "enum": ["sharepoint", "email", "attachment", "web", "skybits", "git", "other"], "description": "What kind of place it is. Default other (a reimport keeps the stored kind). The document is also tagged source/<kind>."},
				"title": {"type": "string", "description": "The source's own name, e.g. the email's subject. One line, at most 300 characters."},
				"revision": {"type": "string", "description": "The source's own name for this version, e.g. doc:r12, sheet:r3, file:v2. At most 64 characters."},
				"updated_at": {"type": "string", "description": "When the source itself was last updated, RFC 3339 (e.g. 2026-10-01T08:00:00Z)."}
			}},
			"headings":      {"type": "array", "maxItems": 10000, "description": "import: headings to add to a file whose structure is only in its numbering (a PDF export), so the document gets one section per heading. The file itself is not changed, so the document keeps the record of where the file came from. Give line numbers and titles, in increasing line order; the body text stays the file's own. To stop a PDF's page breaks splitting sections, drop its \"## Page N\" headings; to correct a heading's level, re-level it. Nothing is imported if any entry is refused.", "items": {"type": "object", "properties": {
				"line":  {"type": "integer", "minimum": 1, "description": "The line, counted from 1 in the file as it is."},
				"level": {"type": "integer", "minimum": 2, "maximum": 6, "description": "heading, marker, level: the heading level, 2 to 6 (1 is the document's title)."},
				"as":    {"type": "string", "enum": ["heading", "marker", "drop", "level"], "description": "heading: the line itself becomes the heading; it must not already be one (use level). marker: a heading with title is inserted before the line, which stays body text. drop: the line, which must already be a heading (such as a PDF's \"## Page 3\"), is removed, so the text either side reads on as one section; it takes no level, title or lines. level: the line, which must already be a heading of another level, gets level; its text stays as it is; it takes no title or lines."},
				"lines": {"type": "integer", "minimum": 1, "maximum": 10, "description": "heading: how many lines the title spans when it wraps; they are joined with a space. Default 1."},
				"title": {"type": "string", "description": "marker: the heading's text, one line, at most 300 characters."}
			}, "required": ["line", "as"]}}
		},
		"required": ["op"]
	}`)
}

type fileInput struct {
	Op        string `json:"op"`
	Path      string `json:"path"`
	From      string `json:"from"`
	To        string `json:"to"`
	Overwrite bool   `json:"overwrite"`
	Recursive bool   `json:"recursive"`
	Prefix    string `json:"prefix"`
	// All makes unpack write every regular file, not only readable ones.
	All bool `json:"all"`
	// extract
	Images       *bool `json:"images"`
	MaxRows      int   `json:"max_rows"`
	ExcerptChars int   `json:"excerpt_chars"`
	// Pages and MaxChars read a sample (RFC GP D17): only these PDF pages,
	// and no more than this much text.
	Pages    string `json:"pages"`
	MaxChars int    `json:"max_chars"`
	OCR      string `json:"ocr"`
	Language string `json:"language"`
	DryRun   bool   `json:"dry_run"`
	// Structure asks extract to recover structure the file's formatting
	// implies (RFC GB §6).
	Structure *ExtractStructure `json:"structure"`
	// transcribe
	Vocabulary string `json:"vocabulary"`
	Diarize    *bool  `json:"diarize"`
	Timestamps string `json:"timestamps"`
	// import
	Title   string       `json:"title"`
	DocPath string       `json:"doc_path"`
	Scope   string       `json:"scope"`
	Tags    []string     `json:"tags"`
	Source  ImportSource `json:"source"`
	// Headings is structure the runtime adds to the file on import.
	Headings []ImportHeading `json:"headings"`
	// A reimport: the file is a new edition of a held work, passed to
	// import_md's reimport as is.
	Reimport           bool   `json:"reimport"`
	WorkKey            string `json:"work_key"`
	EditionDate        *int64 `json:"edition_date"`
	AmendingDocumentID string `json:"amending_document_id"`
	// render (file_render.go)
	Document   string `json:"document"`
	Chunk      string `json:"chunk"`
	Format     string `json:"format"`
	TOC        bool   `json:"toc"`
	TitlePage  bool   `json:"title_page"`
	Provenance *bool  `json:"provenance"`
	PageSize   string `json:"page_size"`
	// Metadata: embed writes loomcycle's record of the document into the
	// file (RFC GR P4b, D21); "" or none writes none.
	Metadata string `json:"metadata"`
	// Style is the house style a render is written in: a Path of the
	// tenant's tree, or none (RFC GR P4c); "" is the tenant default. Or
	// the style JSON itself, passed on the call (RFC HB D5).
	Style renderStyleArg `json:"style"`
	// PageText replaces the style's header and footer for this render, and
	// gives {date} its text (RFC HB D3).
	PageText *renderPageText `json:"page_text"`
	// Photo is a picture in the run's inbox placed beside the title
	// (RFC HB D4).
	Photo string `json:"photo"`
	// checkout (file_checkout.go): the documents to take, by Path folder or
	// by id. commit reads its dry_run from the raw input (true unless
	// false is given).
	UnderPath string   `json:"under_path"`
	Documents []string `json:"documents"`
}

func (f *File) Execute(ctx context.Context, input json.RawMessage) (tools.Result, error) {
	var in fileInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errValidation("invalid input: "+err.Error(), "Pass a JSON object with an op."), nil
	}
	switch in.Op {
	case "stat":
		return f.stat(ctx, in)
	case "ls":
		return f.ls(ctx, in)
	case "keep":
		return f.keep(ctx, in)
	case "rm":
		return f.rm(ctx, in)
	case "clear":
		return f.clear(ctx, in)
	case "download":
		return f.download(ctx, input)
	case "upload":
		return f.upload(ctx, input)
	case "extract":
		return f.extract(ctx, in)
	case "transcribe":
		return f.transcribe(ctx, in)
	case "import":
		return f.importDoc(ctx, in)
	case "render":
		return f.renderOp(ctx, in)
	case "unpack":
		return f.unpack(ctx, in)
	case "copy":
		return f.copy(ctx, in)
	case "checkout":
		return f.checkout(ctx, in)
	case "commit":
		return f.commit(ctx, in, input)
	case "":
		return errValidation("missing required field: op", "One of stat, ls, copy, keep, rm, clear, download, upload, extract, transcribe, import, render, unpack, checkout, commit."), nil
	}
	return errValidation(fmt.Sprintf("unknown op %q", in.Op), "One of stat, ls, copy, keep, rm, clear, download, upload, extract, transcribe, import, render, unpack, checkout, commit."), nil
}

// fileRef parses a path argument: a volume or workspace reference, or a bare
// path that names a file in the inbox.
func fileRef(s string) (dataRef, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return dataRef{}, errors.New("no path given")
	}
	if !strings.HasPrefix(s, "volume:") && !strings.HasPrefix(s, "workspace:") {
		return dataRef{raw: inbox.Ref(s), kind: refVolume, volume: inbox.Name, path: s}, nil
	}
	r, err := parseDataRef(s)
	if err != nil {
		return dataRef{}, err
	}
	return r, nil
}

// openRef resolves a reference to its volume, checks it lies inside it, and
// opens the volume for the call. rel is the path relative to the volume root.
func openRef(ctx context.Context, r dataRef, write bool) (vfs *fsops.VolumeFS, rel string, res tools.Result, ok bool) {
	if r.kind != refVolume {
		return nil, "", notOnWorkspace(r), false
	}
	if inboxMissing(ctx, r) {
		if inbox.ReceivedElsewhere(ctx) {
			return nil, "", receivedElsewhere(), false
		}
		return nil, "", errNotFound("nothing has been kept in this run's inbox yet", "A file a tool returns lands there; until one does, the inbox does not exist."), false
	}
	// The inbox is this tool's own: the files in it are the run's tool
	// results. Any other volume is reached as Crypto's from/to reach one: the
	// run must hold Read (or Write) itself, and that tool's hooks judge it.
	if r.volume != inbox.Name {
		if res, ok := checkRefGrant(ctx, r, write, FileToolName, "Work in the inbox only"); !ok {
			return nil, "", res, false
		}
	}
	root, fence, err := effectiveRoot(ctx, r.volume, write)
	if err != nil {
		return nil, "", errPermission(err.Error(), "Name a volume you are bound to; Context op=self lists them."), false
	}
	resolved, err := fsops.ResolveInsideRoot(root, r.path)
	if err == nil {
		err = fsops.OutsideFence(fence, resolved)
	}
	if err != nil {
		if r.volume == inbox.Name && !write && errors.Is(err, fs.ErrNotExist) && inbox.ReceivedElsewhere(ctx) {
			// The chat kept files on another replica as well: a file of its
			// inbox that is not here may be one of those.
			return nil, "", receivedElsewhere(), false
		}
		return nil, "", errPermission(err.Error(), ""), false
	}
	vfs, err = fsops.OpenVolumeFS(root, fence)
	if err != nil {
		return nil, "", errPermission(err.Error(), ""), false
	}
	rel, err = vfs.Rel(resolved)
	if err != nil {
		vfs.Close()
		return nil, "", errPermission(err.Error(), ""), false
	}
	return vfs, rel, tools.Result{}, true
}

// inboxMissing reports a reference to the inbox of a run tree that has kept
// nothing yet: the volume is made on the first capture.
func inboxMissing(ctx context.Context, r dataRef) bool {
	return r.volume == inbox.Name && !tools.EphemeralVolumes(ctx).Has(inbox.Name)
}

// receivedElsewhere refuses a file of the chat's inbox that another replica
// received (RFC HE F2): the run can do nothing to reach it, the person can.
func receivedElsewhere() tools.Result {
	return errBusiness(inbox.ElsewhereMessage, "Tell the person the file needs to be sent again.")
}

// ---- stat ----

func (f *File) stat(ctx context.Context, in fileInput) (tools.Result, error) {
	r, err := fileRef(in.Path)
	if err != nil {
		return errValidation("stat: "+err.Error(), "Pass path, e.g. volume:inbox:documents/a.pdf."), nil
	}
	if r.kind == refWorkspace {
		return f.statWorkspace(ctx, r)
	}
	vfs, rel, res, ok := openRef(ctx, r, false)
	if !ok {
		return res, nil
	}
	defer vfs.Close()
	fh, err := vfs.Open(rel)
	if err != nil {
		return errNotFound(fmt.Sprintf("stat: no file at %s", r.raw), "List the folder with op=ls."), nil
	}
	defer fh.Close()
	info, err := fh.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errValidation(fmt.Sprintf("stat: %s is not a file", r.raw), "List a folder with op=ls."), nil
	}
	sum := sha256.New()
	head := make([]byte, 512)
	n, _ := io.ReadFull(fh, head)
	sum.Write(head[:n])
	if _, err := io.Copy(sum, fh); err != nil {
		return errTransient(fmt.Sprintf("stat: reading %s failed", r.raw), "Try again."), nil
	}
	digest := hex.EncodeToString(sum.Sum(nil))
	// The provenance row, like the record, describes the file only while it
	// still hashes to what the row was written for.
	prov := f.provenanceOf(ctx, r, rel, digest)
	// The record is what was kept; it describes this file only while the
	// bytes are still those bytes. A file changed since (the inbox is
	// writable to the run) is reported for what it is now, origin unknown.
	if rec, ok := recordFor(ctx, r, rel, digest); ok {
		return okJSON(struct {
			inbox.Record
			Provenance *fileProvenance `json:"provenance,omitempty"`
		}{rec, prov})
	}
	out := map[string]any{
		"ref":        r.raw,
		"path":       filepath.ToSlash(rel),
		"media_type": inbox.Sniff("", head[:n], info.Name()),
		"size":       info.Size(),
		"sha256":     digest,
		"origin":     "unknown",
		"modified":   info.ModTime().UTC().Format(time.RFC3339),
	}
	if prov != nil {
		out["provenance"] = prov
	}
	return okJSON(out)
}

// recordFor returns the capture record of an inbox file whose bytes still
// hash to what was recorded.
func recordFor(ctx context.Context, r dataRef, rel, digest string) (inbox.Record, bool) {
	if r.volume != inbox.Name {
		return inbox.Record{}, false
	}
	rec, ok := inbox.Lookup(ctx, rel)
	return rec, ok && rec.SHA256 == digest
}

// ---- ls ----

type fileEntry struct {
	Ref       string `json:"ref"`
	Size      int64  `json:"size,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Dir       bool   `json:"dir,omitempty"`
	Origin    string `json:"origin,omitempty"`
	// Type marks an entry of a workspace listing that is a link or another
	// non-regular file, which a copy skips.
	Type string `json:"type,omitempty"`
}

func (f *File) ls(ctx context.Context, in fileInput) (tools.Result, error) {
	p := in.Path
	if p == "" {
		p = inbox.Ref(".")
	}
	r, err := fileRef(p)
	if err != nil {
		return errValidation("ls: "+err.Error(), "Pass path, e.g. volume:inbox:documents."), nil
	}
	if r.kind == refWorkspace {
		return f.lsWorkspace(ctx, r, in.Recursive)
	}
	if inboxMissing(ctx, r) {
		note := "nothing has been kept in this run's inbox yet"
		if inbox.ReceivedElsewhere(ctx) {
			note = "the files this chat received earlier are on another server of this deployment; ask the person to send any you need again"
		}
		return okJSON(map[string]any{"path": r.raw, "entries": []fileEntry{}, "note": note})
	}
	vfs, rel, res, ok := openRef(ctx, r, false)
	if !ok {
		return res, nil
	}
	defer vfs.Close()

	prefix := refPrefix(r)
	entries := []fileEntry{}
	truncated := false
	add := func(relPath string, d fs.DirEntry, size int64) {
		if len(entries) >= fileMaxListed {
			truncated = true
			return
		}
		e := fileEntry{Ref: prefix + path.Join(filepath.ToSlash(rel), relPath), Dir: d.IsDir()}
		if !e.Dir {
			e.Size = size
			if r.volume == inbox.Name {
				if rec, ok := inbox.Lookup(ctx, path.Join(filepath.ToSlash(rel), relPath)); ok {
					e.MediaType, e.Origin = rec.MediaType, rec.Origin
				}
			}
		}
		entries = append(entries, e)
	}
	if in.Recursive {
		vfs.Walk(rel, func(dir *os.Root, p string, d fs.DirEntry) {
			if hiddenPath(p) {
				return
			}
			var size int64
			if fi, err := dir.Lstat(filepath.Base(p)); err == nil {
				size = fi.Size()
			}
			add(filepath.ToSlash(p), d, size)
		})
	} else {
		dir, err := vfs.OpenDir(rel)
		if err != nil {
			return errNotFound(fmt.Sprintf("ls: no folder at %s", r.raw), "List its parent."), nil
		}
		defer dir.Close()
		d, err := dir.Open(".")
		if err != nil {
			return errNotFound(fmt.Sprintf("ls: no folder at %s", r.raw), "List its parent."), nil
		}
		ents, _ := d.ReadDir(-1)
		d.Close()
		for _, e := range ents {
			if hiddenPath(e.Name()) {
				continue
			}
			var size int64
			if fi, err := e.Info(); err == nil {
				size = fi.Size()
			}
			add(e.Name(), e, size)
		}
	}
	return okJSON(map[string]any{"path": r.raw, "entries": entries, "truncated": truncated})
}

// refPrefix is the part of a reference before its path.
func refPrefix(r dataRef) string {
	if r.volume == "" {
		return "volume:"
	}
	return "volume:" + r.volume + ":"
}

// hiddenPath skips dotfiles: the inbox writes a file under a hidden
// temporary name before it is complete.
func hiddenPath(p string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if strings.HasPrefix(seg, ".") && seg != "." {
			return true
		}
	}
	return false
}

// ---- keep ----

func (f *File) keep(ctx context.Context, in fileInput) (tools.Result, error) {
	from, err := fileRef(in.From)
	if err != nil {
		return errValidation("keep: from: "+err.Error(), "Pass from, e.g. volume:inbox:documents/a.pdf."), nil
	}
	if from.volume != inbox.Name {
		return errValidation("keep: from must be a file in the inbox", "Copy between your own volumes with Read and Write."), nil
	}
	to, err := parseDataRef(strings.TrimSpace(in.To))
	if err != nil || to.kind != refVolume {
		return errValidation("keep: to must be a volume reference", "Pass to, e.g. volume:docs:board/2026/."), nil
	}
	if to.volume == inbox.Name {
		return errValidation("keep: to is in the inbox, which is deleted with the run", "Name one of your read-write volumes."), nil
	}

	src, srcRel, res, ok := openRef(ctx, from, false)
	if !ok {
		return res, nil
	}
	defer src.Close()
	in1, err := src.Open(srcRel)
	if err != nil {
		return errNotFound(fmt.Sprintf("keep: no file at %s", from.raw), "List the inbox with op=ls."), nil
	}
	defer in1.Close()
	info, err := in1.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errValidation(fmt.Sprintf("keep: %s is not a file", from.raw), ""), nil
	}

	root, fence, err := effectiveRoot(ctx, to.volume, true)
	if err != nil {
		return errPermission("keep: "+err.Error(), "Name a read-write volume you are bound to."), nil
	}
	toPath := to.path
	if strings.HasSuffix(toPath, "/") {
		toPath += filepath.Base(srcRel)
	}
	target, err := fsops.ResolveParentInsideRoot(root, toPath)
	if err == nil {
		err = fsops.OutsideFence(fence, target)
	}
	if err != nil {
		return errPermission("keep: "+err.Error(), "Create the folder first, or name one that exists."), nil
	}
	dst, err := fsops.OpenVolumeFS(root, fence)
	if err != nil {
		return errPermission("keep: "+err.Error(), ""), nil
	}
	defer dst.Close()
	rel, err := dst.Rel(target)
	if err != nil {
		return errPermission("keep: "+err.Error(), ""), nil
	}
	dir, err := dst.OpenDir(filepath.Dir(rel))
	if err != nil {
		return errNotFound("keep: the folder for "+in.To+" does not exist", "Create it first, or name one that exists."), nil
	}
	defer dir.Close()
	name := filepath.Base(rel)
	if fi, err := dir.Lstat(name); err == nil {
		if fi.IsDir() {
			// An existing folder: keep the file's own name inside it.
			sub, err := dst.Step(dir, name)
			if err != nil {
				return errPermission("keep: "+err.Error(), ""), nil
			}
			defer sub.Close()
			dir, name, rel = sub, filepath.Base(srcRel), filepath.Join(rel, filepath.Base(srcRel))
		}
	}
	// Judged on the file that will be written, after a folder target was
	// expanded to the name inside it: a Write hook allowing "board/" must
	// not be what decides a write to "board/minutes.pdf".
	final := dataRef{raw: refPrefix(to) + filepath.ToSlash(rel), kind: refVolume, volume: to.volume, path: filepath.ToSlash(rel)}
	if res, ok := checkRefGrant(ctx, final, true, FileToolName, "Leave it in the inbox"); !ok {
		return res, nil
	}
	if fi, err := dir.Lstat(name); err == nil {
		if !fi.Mode().IsRegular() || !in.Overwrite {
			return errBusiness(fmt.Sprintf("keep: %s already exists", refPrefix(to)+filepath.ToSlash(rel)), "Pass overwrite: true to replace it, or choose another name."), nil
		}
	}
	tmp, tmpName, err := fsops.CreateTemp(dir, ".loomcycle-keep-")
	if err != nil {
		return errTransient("keep: "+err.Error(), "Try again."), nil
	}
	defer dir.Remove(tmpName)
	sum := sha256.New()
	head := &headWriter{max: 512}
	n, err := io.Copy(io.MultiWriter(tmp, head), io.TeeReader(in1, sum))
	if err != nil {
		tmp.Close()
		return errTransient("keep: copying failed: "+err.Error(), "Try again."), nil
	}
	if err := tmp.Close(); err != nil {
		return errTransient("keep: copying failed: "+err.Error(), "Try again."), nil
	}
	if err := ctx.Err(); err != nil {
		return tools.Result{}, err
	}
	if err := dir.Rename(tmpName, name); err != nil {
		return errTransient("keep: "+err.Error(), "Try again."), nil
	}
	digest := hex.EncodeToString(sum.Sum(nil))
	out := map[string]any{"from": from.raw, "ref": refPrefix(to) + filepath.ToSlash(rel), "size": info.Size(), "sha256": digest}
	mediaType := inbox.Sniff("", head.b, name)
	if rec, ok := recordFor(ctx, from, srcRel, digest); ok {
		out["media_type"], out["origin"] = rec.MediaType, rec.Origin
		mediaType = rec.MediaType
	}
	f.recordWritten(ctx, to, rel, storedFile{op: "keep", digest: digest, mediaType: mediaType, size: n, fromRef: from.raw}, &provSource{r: from, rel: srcRel})
	return okJSON(out)
}

// ---- rm / clear ----

func (f *File) rm(ctx context.Context, in fileInput) (tools.Result, error) {
	r, err := fileRef(in.Path)
	if err != nil {
		return errValidation("rm: "+err.Error(), "Pass path, e.g. volume:inbox:documents/a.pdf."), nil
	}
	if r.kind == refWorkspace {
		return f.rmWorkspace(ctx, r)
	}
	if r.volume != inbox.Name {
		return errValidation("rm: only a file in the inbox can be removed here", "Remove a file of your own volumes with the tool that wrote it."), nil
	}
	vfs, rel, res, ok := openRef(ctx, r, true)
	if !ok {
		return res, nil
	}
	defer vfs.Close()
	dir, err := vfs.OpenDir(filepath.Dir(rel))
	if err != nil {
		return errNotFound(fmt.Sprintf("rm: no file at %s", r.raw), "List the inbox with op=ls."), nil
	}
	defer dir.Close()
	fi, err := dir.Lstat(filepath.Base(rel))
	if err != nil {
		return errNotFound(fmt.Sprintf("rm: no file at %s", r.raw), "List the inbox with op=ls."), nil
	}
	if fi.IsDir() {
		return errValidation(fmt.Sprintf("rm: %s is a folder", r.raw), "Empty a folder with op=clear and its prefix."), nil
	}
	if err := dir.Remove(filepath.Base(rel)); err != nil {
		return errTransient("rm: "+err.Error(), "Try again."), nil
	}
	inbox.Forget(ctx, rel)
	f.forgetProvenance(ctx, r, rel, false)
	return okJSON(map[string]any{"removed": r.raw, "bytes": fi.Size()})
}

func (f *File) clear(ctx context.Context, in fileInput) (tools.Result, error) {
	// A workspace folder is named by path, the inbox's by prefix. Any other
	// path is refused rather than ignored: ignored, it would empty the
	// whole inbox for a call that meant one folder of it.
	if p := strings.TrimSpace(in.Path); p != "" {
		if !strings.HasPrefix(p, "workspace:") || in.Prefix != "" {
			return errValidation("clear: path names a folder of a workspace", "Empty a folder of the inbox with prefix, e.g. prefix: images."), nil
		}
		r, err := parseDataRef(p)
		if err != nil {
			return errValidation("clear: "+err.Error(), "Pass path, e.g. workspace:build:out."), nil
		}
		return f.clearWorkspace(ctx, r)
	}
	prefix := strings.Trim(strings.TrimSpace(in.Prefix), "/")
	if prefix == "" {
		prefix = "."
	}
	r := dataRef{raw: inbox.Ref(prefix), kind: refVolume, volume: inbox.Name, path: prefix}
	vfs, rel, res, ok := openRef(ctx, r, true)
	if !ok {
		return res, nil
	}
	defer vfs.Close()
	var files, bytes int64
	vfs.Walk(rel, func(dir *os.Root, p string, d fs.DirEntry) {
		if fi, err := dir.Lstat(filepath.Base(p)); err == nil && fi.Mode().IsRegular() {
			files++
			bytes += fi.Size()
		}
	})
	if rel == "." || rel == "" {
		d, err := vfs.Root().Open(".")
		if err != nil {
			return errTransient("clear: "+err.Error(), "Try again."), nil
		}
		ents, _ := d.ReadDir(-1)
		d.Close()
		for _, e := range ents {
			if err := vfs.Root().RemoveAll(e.Name()); err != nil {
				return errTransient("clear: "+err.Error(), "Try again."), nil
			}
		}
	} else if err := vfs.Root().RemoveAll(rel); err != nil {
		return errTransient("clear: "+err.Error(), "Try again."), nil
	}
	inbox.Forget(ctx, rel)
	f.forgetProvenance(ctx, r, rel, true)
	return okJSON(map[string]any{"cleared": r.raw, "files": files, "bytes": bytes})
}
