package http

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// The File twin over HTTP, and the download of one inbox file:
//
//	POST /v1/runs/{run_id}/file              the twin (connector.File) on the run the path names
//	GET  /v1/runs/{run_id}/inbox/{path...}   one inbox file's bytes (HEAD for the headers alone)
//
// Both read the run through the twin's gate (fileTwinReadableRun), so a run
// the caller may not read is the missing run's not-found, and both hold the
// tree while they work. The route scope is runs:read for both; the twin
// refuses its writing ops to anyone but the run's owner or an admin itself.

// handleRunFile serves POST /v1/runs/{run_id}/file. The body is the twin's
// input; the run is the path's. A body may repeat run_id, but only with the
// path's value: two ids that disagree would leave which run was meant to the
// reader, so that is a 400. The response is the other tool routes': the
// tool's JSON on success, a 422 tool_refused envelope when it refuses.
func (s *Server) handleRunFile(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("run_id")
	guard := func(_ context.Context, body []byte) ([]byte, *guardError) {
		return fileRouteInput(body, runID)
	}
	s.dispatchSubstrateCtxGuarded(w, r, "File", s.File, fileRouteCtx, guard)
}

// fileRouteCtx is the context the twin runs in over HTTP, the MCP session's
// (mcpPrincipalCtx) on this transport: the caller's own subject and tenant
// with its isolated bit, the HTTP admin plane's agent identity (so an
// agent-scope import lands where /v1/_document reads it), and the Memory and
// SQL Memory scopes import's Document call needs. The twin itself narrows the
// tools and volumes to the op's own.
//
// Deliberately not substrateAdminCtx: its wildcard tools ceiling names no
// tool, under which the File tool refuses import, and it grants def-family
// authority the twin never uses. A twin call is a principal's, as over MCP.
func fileRouteCtx(ctx context.Context) context.Context {
	p, ok := auth.PrincipalFromContext(ctx)
	ident := tools.RunIdentityValue{UserID: substrateAdminUserID, AgentID: substrateAdminAgentID}
	if !ok {
		// Open mode: no bearer is configured, so the caller is the operator.
		ctx = tools.WithUnauthenticatedOperator(ctx)
	} else {
		ident.TenantID = p.TenantID
		if p.Subject != "" {
			ident.UserID = p.Subject
		}
		ident.Isolated = auth.IsIsolated(p, ok)
	}
	ctx = tools.WithRunIdentity(ctx, ident)
	ctx = tools.WithAgentName(ctx, substrateAdminAgentName)
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"agent", "user", "tenant"}}
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"agent", "user", "tenant"}}
	})
}

// fileRouteInput puts the path's run_id into a body that has none, and
// refuses one whose run_id differs. The body's own keys are left for the
// twin's strict decoder to judge, so a case variant or a repeated key is
// refused there as on every other transport.
func fileRouteInput(body []byte, runID string) ([]byte, *guardError) {
	bad := func(msg string) ([]byte, *guardError) {
		return nil, &guardError{status: http.StatusBadRequest, code: "bad_request", msg: msg}
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return bad("body must be a JSON object: the File tool's input, without run_id")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	_, _ = dec.Token() // '{', checked above
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return bad("body: " + err.Error())
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return bad("body: " + err.Error())
		}
		if key, _ := tok.(string); key == "run_id" {
			var got string
			if json.Unmarshal(v, &got) != nil || got != runID {
				return bad("body run_id differs from the path's; leave it out")
			}
			return body, nil
		}
	}
	id, err := json.Marshal(runID)
	if err != nil {
		return bad("run_id: " + err.Error())
	}
	rest := bytes.TrimSpace(trimmed[1:])
	out := append([]byte(`{"run_id":`), id...)
	if len(rest) > 0 && rest[0] != '}' {
		out = append(out, ',')
	}
	return append(out, rest...), nil
}

// inboxDownloadTypes are the media types a download is served as. Each is one
// a browser saves, shows as an image, or plays — none it runs. Any other type
// (text/html, image/svg+xml, XML, scripts) is served as
// application/octet-stream, so a file a tool fetched can never execute in
// the origin that serves this API.
var inboxDownloadTypes = map[string]bool{
	"application/pdf":          true,
	"image/png":                true,
	"image/jpeg":               true,
	"image/gif":                true,
	"image/webp":               true,
	"video/mp4":                true,
	"text/plain":               true,
	"text/markdown":            true,
	"text/csv":                 true,
	"application/octet-stream": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
}

// inboxDownloadType is the Content-Type a file of media type mt is served
// as: mt without its parameters when it is safe, else application/octet-stream.
func inboxDownloadType(mt string) string {
	base, _, err := mime.ParseMediaType(mt)
	base = strings.ToLower(base)
	if err == nil && (inboxDownloadTypes[base] || strings.HasPrefix(base, "audio/")) {
		return base
	}
	return "application/octet-stream"
}

// inboxRelPath checks the {path...} of a download: a relative,
// slash-separated path of plain segments. "..", ".", empty segments, a
// leading "/", a backslash or a NUL are refused, and so is a hidden segment:
// the inbox writes a file under a hidden name until it is complete, and ls
// does not show those either. The os.Root the file is opened through is the
// fence; this is the clear refusal in front of it.
func inboxRelPath(p string) (string, bool) {
	if p == "" || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") {
		return "", false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return "", false
		}
	}
	return p, true
}

// handleRunInboxFile serves GET (and HEAD) /v1/runs/{run_id}/inbox/{path...}:
// the bytes of one file in the run tree's inbox, to any caller who may read
// the run. The response never lets a browser render what it serves: it is an
// attachment, nosniff, under a sandboxing CSP, and typed only from
// inboxDownloadTypes. X-Loomcycle-SHA256 is the hash of the served bytes, and
// X-Loomcycle-Origin the producer the runtime recorded — or "unknown" when the
// bytes no longer hash to the record (the run may write to its inbox).
func (s *Server) handleRunInboxFile(w http.ResponseWriter, r *http.Request) {
	d, err := s.openInboxDownload(r.Context(), connector.FileDownloadRequest{
		RunID: r.PathValue("run_id"), Path: r.PathValue("path"), HeadOnly: r.Method == http.MethodHead,
	})
	if err != nil {
		writeFileDownloadError(w, err)
		return
	}
	defer d.Body.Close()
	serveDownload(w, r, d)
}

// openInboxDownload opens one file of the inbox of req.RunID's tree for a
// caller who may read the run (fileTwinReadableRun), holding the tree until
// the download's Body is closed. Every transport's inbox download.
func (s *Server) openInboxDownload(ctx context.Context, req connector.FileDownloadRequest) (*connector.FileDownload, error) {
	runID := req.RunID
	rel, ok := inboxRelPath(req.Path)
	if !ok {
		return nil, fileDownloadRefused(connector.FileDownloadBadRequest, "bad_request", "the path must name a file inside the run's inbox: documents/a.pdf, with no \"..\", leading \"/\" or hidden segment")
	}
	if !validIdent(runID) {
		return nil, fileDownloadRefused(connector.FileDownloadNotFound, "not_found", fileTwinNotFound(runID).Text)
	}
	run, res, ok, err := s.fileTwinReadableRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fileDownloadRefused(connector.FileDownloadNotFound, "not_found", res.Text)
	}
	box, res, ok := s.fileTwinHoldInbox(ctx, run)
	if !ok {
		if box.elsewhere {
			// The chat's files are on another replica's disk (RFC HE F2):
			// said so, under its own code, rather than as a bare not-found.
			return nil, fileDownloadRefused(connector.FileDownloadNotFound, "received_elsewhere", res.Text)
		}
		if res.ErrorInfo != nil && res.ErrorInfo.Category == tools.CategoryTransient {
			return nil, fileDownloadRefused(connector.FileDownloadUnavailable, "unavailable", res.Text)
		}
		return nil, fileDownloadRefused(connector.FileDownloadNotFound, "not_found", res.Text)
	}
	// Held until the download is closed; released here on any refusal.
	held := true
	defer func() {
		if held {
			box.release()
		}
	}()

	// Asked only when there is no file: the session lookup is a store read.
	noFile := func() *connector.FileDownloadError {
		if box.session != "" && s.sessionInboxElsewhere(ctx, box.session) {
			// The chat kept files on another replica too; this may be one.
			return fileDownloadRefused(connector.FileDownloadNotFound, "received_elsewhere", "file: "+inbox.ElsewhereMessage)
		}
		return fileDownloadRefused(connector.FileDownloadNotFound, "not_found", "file: no file at "+inbox.Ref(rel)+" in run "+run.ID+"'s inbox")
	}
	root, err := os.OpenRoot(box.dir)
	if err != nil {
		return nil, noFile()
	}
	defer root.Close()
	hf, herr := openHashed(root, rel)
	switch herr {
	case nil:
	case errHashedNoFile:
		return nil, noFile()
	case errHashedChanged:
		return nil, fileDownloadRefused(connector.FileDownloadUnavailable, "unavailable", "file: "+inbox.Ref(rel)+" changed while it was read; try again")
	default:
		return nil, fileDownloadRefused(connector.FileDownloadUnavailable, "unavailable", "file: reading "+inbox.Ref(rel)+" failed; try again")
	}

	mediaType, origin := inbox.Sniff("", hf.head, path.Base(rel)), "unknown"
	if tree, live := s.treeSets.liveInbox(box.root); live {
		if rec, ok := inbox.Lookup(inbox.With(ctx, s.inboxService(), tree), rel); ok && rec.SHA256 == hf.digest {
			mediaType, origin = rec.MediaType, rec.Origin
		}
	}
	held = false
	return newFileDownload(hf, path.Base(rel), mediaType, origin, box.release), nil
}

// hashedFile is one regular file opened through an os.Root and hashed in
// full, positioned at its start: what both downloads (the inbox's and a
// volume's, RFC HS S2) serve. The caller closes f.
type hashedFile struct {
	f      *os.File
	mod    time.Time
	size   int64
	head   []byte // the first 512 bytes, for sniffing a type
	digest string // hex sha256 of the whole file
}

var (
	// errHashedNoFile: nothing to serve at the name — missing, a symlink, a
	// directory or anything else that is not a regular file.
	errHashedNoFile = errors.New("no regular file")
	// errHashedChanged: the file's size or time moved while it was hashed.
	errHashedChanged = errors.New("changed while read")
	// errHashedRead: reading failed part way.
	errHashedRead = errors.New("read failed")
	// errHashedTooLarge: copyHashed's file is over its cap. The hashedFile
	// still carries the digest (and no f), so the caller can decide who is
	// asking before it answers.
	errHashedTooLarge = errors.New("over the copy cap")
)

// openHashed opens rel (slash-separated, already checked by inboxRelPath)
// under root. No segment of rel may be a symlink: a symlink is not a file the
// runtime kept, the os.Root keeps one from leading out, and this keeps one
// from being served at all, or from leading to another part of the root.
//
// The hash is computed over the open file before it is served, and the file
// must not change while it is hashed. A writer rewriting the file in place
// while it streams is not detected; the runtime replaces a file by renaming a
// new one in, which the open handle does not see. Where what may be served
// depends on the hash, use copyHashed.
func openHashed(root *os.Root, rel string) (*hashedFile, error) {
	return readHashed(root, rel, nil)
}

// copyHashed is openHashed that serves a private copy: the bytes are copied
// into an unlinked temporary file as they are hashed, and that copy is what
// f reads, so the bytes served are exactly the bytes hashed whatever happens
// to the file afterwards. For a download whose permission rests on the hash
// (RFC HS S2: a writer's right is bound to the file's sha256), serving the
// file itself would let an in-place write between the decision and the
// serve hand over bytes the caller was never allowed. A file over maxBytes
// is hashed in full but not kept: errHashedTooLarge, with the digest.
func copyHashed(root *os.Root, rel string, maxBytes int64) (*hashedFile, error) {
	tmp, err := os.CreateTemp("", "loomcycle-download-*")
	if err != nil {
		return nil, errHashedRead
	}
	// Unlinked at once: the open handle is the copy's only name, so nothing
	// else can open it and it goes when it is closed.
	_ = os.Remove(tmp.Name())
	cw := &cappedWriter{w: tmp, left: maxBytes}
	hf, err := readHashed(root, rel, cw)
	switch {
	case err != nil:
		_ = tmp.Close()
		return nil, err
	case cw.over:
		_ = tmp.Close()
		return &hashedFile{size: hf.size, head: hf.head, digest: hf.digest}, errHashedTooLarge
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		return nil, errHashedRead
	}
	hf.f = tmp
	return hf, nil
}

// cappedWriter writes up to left bytes to w, then drops the rest and marks
// over (still reporting every byte written, so the hash runs on).
type cappedWriter struct {
	w    io.Writer
	left int64
	over bool
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if c.over {
		return len(p), nil
	}
	if int64(len(p)) > c.left {
		c.over = true
		return len(p), nil
	}
	c.left -= int64(len(p))
	return c.w.Write(p)
}

// readHashed is openHashed and copyHashed: with copyTo nil it returns the
// file itself, positioned at its start; else it writes every byte it hashes
// to copyTo as well and returns with no f, the source closed.
func readHashed(root *os.Root, rel string, copyTo io.Writer) (*hashedFile, error) {
	segs := strings.Split(rel, "/")
	for i := range segs {
		fi, err := root.Lstat(filepath.Join(segs[:i+1]...))
		if err != nil || fi.Mode()&os.ModeSymlink != 0 {
			return nil, errHashedNoFile
		}
		if i == len(segs)-1 && !fi.Mode().IsRegular() {
			return nil, errHashedNoFile
		}
	}
	f, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, errHashedNoFile
	}
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() {
		_ = f.Close()
		return nil, errHashedNoFile
	}
	sum := sha256.New()
	var dst io.Writer = sum
	if copyTo != nil {
		dst = io.MultiWriter(sum, copyTo)
	}
	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if _, err := dst.Write(head); err != nil {
		_ = f.Close()
		return nil, errHashedRead
	}
	if _, err := io.Copy(dst, f); err != nil {
		_ = f.Close()
		return nil, errHashedRead
	}
	after, err := f.Stat()
	if err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		_ = f.Close()
		return nil, errHashedChanged
	}
	hf := &hashedFile{mod: before.ModTime(), size: before.Size(), head: head, digest: hex.EncodeToString(sum.Sum(nil))}
	if copyTo != nil {
		_ = f.Close()
		return hf, nil
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, errHashedRead
	}
	hf.f = f
	return hf, nil
}

// serveDownload serves d as an attachment named d.Name: typed only from
// inboxDownloadTypes (newFileDownload), nosniff, under a sandboxing CSP,
// never cached, with the hash of the bytes and their recorded origin. Both
// downloads answer through it, so their headers cannot drift apart.
func serveDownload(w http.ResponseWriter, r *http.Request, d *connector.FileDownload) {
	h := w.Header()
	h.Set("Content-Type", inboxDownloadType(d.MediaType))
	h.Set("Content-Disposition", attachmentDisposition(d.Name))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cache-Control", "private, no-store")
	h.Set("ETag", `"`+d.SHA256+`"`)
	h.Set("X-Loomcycle-SHA256", d.SHA256)
	h.Set("X-Loomcycle-Origin", d.Origin)
	// The name is "" so ServeContent never types the response from it: the
	// Content-Type above is the only one.
	http.ServeContent(w, r, "", d.ModTime, d.Body)
}

// attachmentDisposition is a Content-Disposition that saves the file as name,
// encoded per RFC 8187 so any name is carried exactly and none can break out
// of the header.
func attachmentDisposition(name string) string {
	var b strings.Builder
	b.WriteString("attachment; filename*=UTF-8''")
	const hexDigits = "0123456789ABCDEF"
	for i := 0; i < len(name); i++ {
		c := name[i]
		if isAttrChar(c) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0f])
	}
	return b.String()
}

// isAttrChar is RFC 8187's attr-char: the bytes a parameter value carries
// unencoded.
func isAttrChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("!#$&+-.^_`|~", c) >= 0
}
