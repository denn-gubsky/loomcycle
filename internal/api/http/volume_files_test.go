package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/dynvol"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HS S2: GET|HEAD /v1/volumes/{volume}/files/{path...}. The writer and
// operators may download; everyone else is told what a missing file tells
// them.

const (
	volTokAdmin       = "legacy-file-route" // the fixture's legacy operator token
	volTokEvilAlice   = "lct_vol_evil_alice"
	volTokRestricted  = "lct_vol_restricted"
	volTokVolumeFiles = "lct_vol_files"
)

// volumeFileFixture is the file route fixture with a static volume opened to
// downloads ("shared"), a dynamic volume of acme ("docs"), a member of
// another tenant whose subject is also alice, and two tokens of alice limited
// to one agent: one granted volume_files and one not.
type volumeFileFixture struct {
	*fileRouteFixture
	docs, shared string
	sink         *recordingSink
}

func newVolumeFileFixture(t *testing.T) *volumeFileFixture {
	t.Helper()
	f := newFileRouteFixture(t)
	shared, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.srv.cfg().Volumes["shared"] = config.Volume{Path: shared, Mode: "rw", Downloads: true}
	docs := f.mkVolume(t, "acme", "docs", "rw")
	for _, tok := range []struct{ bearer, def, tenant, subject, restrictions string }{
		{volTokEvilAlice, "def_evil_alice", "evil", "alice", ""},
		{volTokRestricted, "def_alice_restricted", "acme", "alice", `{"agents":["agent"]}`},
		{volTokVolumeFiles, "def_alice_volume_files", "acme", "alice", `{"agents":["agent"],"surfaces":["volume_files"]}`},
	} {
		if _, err := f.st.OperatorTokenDefCreate(context.Background(), store.OperatorTokenDefRow{
			DefID: tok.def, Name: tok.def, TenantID: tok.tenant, Subject: tok.subject,
			TokenHash:     auth.HashToken(testTokenPepper, tok.bearer),
			AllowedScopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, RestrictionsJSON: tok.restrictions,
		}); err != nil {
			t.Fatal(err)
		}
	}
	sink := &recordingSink{}
	f.srv.tokenAudit = sink
	return &volumeFileFixture{fileRouteFixture: f, docs: docs, shared: shared, sink: sink}
}

// write puts data at rel under dir, and when writer is not "" a provenance
// row for it in tenant naming writer, as a keep records it.
func (f *volumeFileFixture) write(t *testing.T, dir, volume, rel, tenant, writer string, data []byte) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if writer == "" {
		return
	}
	if err := f.st.FileProvenancePut(context.Background(), store.FileProvenanceRow{
		TenantID: tenant, Volume: volume, Path: rel, SHA256: sha(data), Source: store.FileProvenanceSourceRun,
		MediaType: "application/pdf", RunID: "run_w", WrittenBy: writer, WrittenByRun: "run_w", WrittenByAgent: "agent",
	}); err != nil {
		t.Fatal(err)
	}
}

func volURL(volume, rel string) string { return "/v1/volumes/" + volume + "/files/" + rel }

// wantNotFound asserts the opaque answer: 404 with the body a missing file
// gets, so a refusal and a miss cannot be told apart.
func wantNotFound(t *testing.T, what string, resp *httptest.ResponseRecorder) {
	t.Helper()
	if resp.Code != http.StatusNotFound || strings.TrimSpace(resp.Body.String()) != `{"code":"not_found","error":"not found"}` {
		t.Errorf("%s = %d %s, want the opaque 404", what, resp.Code, resp.Body.String())
	}
}

// The acceptance case: an agent's run keeps a file into a dynamic volume;
// after the run, its owner downloads the bytes with the inbox download's
// headers, and HEAD answers them alone. The download is audited without the
// file's path.
func TestVolumeFile_WriterDownloadsAKeptFileWithTheInboxHeaders(t *testing.T) {
	f := newVolumeFileFixture(t)
	runID := f.run(t, "acme", "alice", "")
	data := []byte("%PDF-1.7\nthe minutes")
	rec := f.capture(t, runID, "acme", "minutes.pdf", "http", data, true)
	if _, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "keep", "from": rec.Ref, "to": "volume:docs:minutes.pdf"}); isErr {
		t.Fatalf("keep: %s", text)
	}

	resp := f.do(t, "GET", volURL("docs", "minutes.pdf"), fileTokOwner, "", nil)
	if resp.Code != http.StatusOK || resp.Body.String() != string(data) {
		t.Fatalf("GET = %d %q", resp.Code, resp.Body.String())
	}
	h := resp.Header()
	for k, want := range map[string]string{
		"Content-Type":            "application/pdf",
		"Content-Disposition":     "attachment; filename*=UTF-8''minutes.pdf",
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "sandbox; default-src 'none'",
		"Cache-Control":           "private, no-store",
		"ETag":                    `"` + sha(data) + `"`,
		"X-Loomcycle-Sha256":      sha(data),
		"X-Loomcycle-Origin":      "run",
	} {
		if got := h.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if len(f.sink.events) != 1 {
		t.Fatalf("audit events = %+v, want one", f.sink.events)
	}
	ev := f.sink.events[0]
	if ev.Action != "volume_file_downloaded" || ev.TargetName != "volume:docs" || ev.TargetTenant != "acme" ||
		ev.ActorSubject != "alice" || ev.VolumeFileBytes != int64(len(data)) || ev.VolumeFileSHA256 != sha(data) {
		t.Errorf("audit event = %+v", ev)
	}
	if raw, _ := json.Marshal(ev); strings.Contains(string(raw), "minutes") {
		t.Errorf("the audit record names the file: %s", raw)
	}

	head := f.do(t, "HEAD", volURL("docs", "minutes.pdf"), fileTokOwner, "", nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("X-Loomcycle-SHA256") != sha(data) {
		t.Errorf("HEAD = %d %q %v", head.Code, head.Body.String(), head.Header())
	}
	if len(f.sink.events) != 1 {
		t.Errorf("HEAD was audited as a download: %+v", f.sink.events)
	}
	// Ranges, as the inbox download serves them.
	part := f.do(t, "GET", volURL("docs", "minutes.pdf"), fileTokOwner, "", map[string]string{"Range": "bytes=0-3"})
	if part.Code != http.StatusPartialContent || part.Body.String() != "%PDF" {
		t.Errorf("range = %d %q", part.Code, part.Body.String())
	}
}

// Another member of the tenant, a member of another tenant with the same
// subject, and another tenant's operator get the missing file's answer; the
// tenant's operator and the admin get the file.
func TestVolumeFile_OnlyTheWriterAndOperatorsReadAWrittenFile(t *testing.T) {
	f := newVolumeFileFixture(t)
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", []byte("%PDF-1.7 a"))
	for _, c := range []struct{ who, tok string }{
		{"another member", fileTokReader},
		{"alice of another tenant", volTokEvilAlice},
		{"another tenant's operator", fileTokOutsider},
	} {
		wantNotFound(t, c.who, f.do(t, "GET", volURL("docs", "a.pdf"), c.tok, "", nil))
		wantNotFound(t, c.who+" (HEAD)", f.do(t, "HEAD", volURL("docs", "a.pdf"), c.tok, "", nil))
	}
	wantNotFound(t, "a missing file", f.do(t, "GET", volURL("docs", "nope.pdf"), fileTokOwner, "", nil))
	wantNotFound(t, "a missing volume", f.do(t, "GET", volURL("nope", "a.pdf"), fileTokOwner, "", nil))
	for _, c := range []struct{ who, tok string }{{"the writer", fileTokOwner}, {"the tenant operator", fileTokOperator}} {
		if resp := f.do(t, "GET", volURL("docs", "a.pdf"), c.tok, "", nil); resp.Code != http.StatusOK {
			t.Errorf("%s = %d %s", c.who, resp.Code, resp.Body.String())
		}
	}
}

// A file with no writer on record (Write, Edit, an operator, before P1) is
// an operator's only (D6).
func TestVolumeFile_AFileWithNoWriterIsTheOperatorsOnly(t *testing.T) {
	f := newVolumeFileFixture(t)
	f.write(t, f.docs, "docs", "b.pdf", "acme", "", []byte("%PDF-1.7 b"))
	wantNotFound(t, "a member", f.do(t, "GET", volURL("docs", "b.pdf"), fileTokOwner, "", nil))
	resp := f.do(t, "GET", volURL("docs", "b.pdf"), fileTokOperator, "", nil)
	if resp.Code != http.StatusOK || resp.Header().Get("X-Loomcycle-Origin") != "unknown" {
		t.Errorf("the tenant operator = %d %s %v", resp.Code, resp.Body.String(), resp.Header())
	}
}

// A file changed after it was recorded no longer hashes to its row: the
// writer's right goes with it; an operator still reads it, origin unknown.
func TestVolumeFile_AChangedFileDropsTheWritersRight(t *testing.T) {
	f := newVolumeFileFixture(t)
	f.write(t, f.docs, "docs", "c.pdf", "acme", "alice", []byte("%PDF-1.7 c"))
	if err := os.WriteFile(filepath.Join(f.docs, "c.pdf"), []byte("%PDF-1.7 changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantNotFound(t, "the writer after a change", f.do(t, "GET", volURL("docs", "c.pdf"), fileTokOwner, "", nil))
	resp := f.do(t, "GET", volURL("docs", "c.pdf"), fileTokOperator, "", nil)
	if resp.Code != http.StatusOK || resp.Header().Get("X-Loomcycle-Origin") != "unknown" {
		t.Errorf("the tenant operator = %d %v", resp.Code, resp.Header())
	}
}

// A person's upload carried by an operator's keep names the person as its
// uploader: the bytes are theirs, so they read it back.
func TestVolumeFile_TheUploaderReadsItsUploadKeptByAnother(t *testing.T) {
	f := newVolumeFileFixture(t)
	data := []byte("%PDF-1.7 passport")
	if err := os.WriteFile(filepath.Join(f.docs, "p.pdf"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	if err := f.st.FileProvenancePut(context.Background(), store.FileProvenanceRow{
		TenantID: "acme", Volume: "docs", Path: "p.pdf", SHA256: sha(data), Source: store.FileProvenanceSourceClient,
		UploadedBy: "alice", UploadedAt: &at, WrittenBy: "bob",
	}); err != nil {
		t.Fatal(err)
	}
	if resp := f.do(t, "GET", volURL("docs", "p.pdf"), fileTokOwner, "", nil); resp.Code != http.StatusOK || resp.Header().Get("X-Loomcycle-Origin") != "client" {
		t.Errorf("the uploader = %d %s", resp.Code, resp.Body.String())
	}
	wantNotFound(t, "another member", f.do(t, "GET", volURL("docs", "p.pdf"), fileTokReader, "", nil))
}

// A dynamic volume is served only at the path the runtime derives for the
// caller's tenant and name: a row pointing at another tenant's directory is
// not followed.
func TestVolumeFile_ADynamicVolumeIsServedOnlyAtItsDerivedPath(t *testing.T) {
	f := newVolumeFileFixture(t)
	evilDir, _, err := dynvol.Provision(f.dynRoot, "evil", "loot")
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, evilDir, "stolen", "x.pdf", "acme", "", []byte("%PDF-1.7 evil's"))
	body, _ := json.Marshal(map[string]string{"path": evilDir, "mode": "rw"})
	if _, err := f.st.VolumeDefCreate(context.Background(), store.VolumeDefRow{TenantID: "acme", Name: "stolen", Definition: body}, store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	wantNotFound(t, "a row naming another tenant's directory", f.do(t, "GET", volURL("stolen", "x.pdf"), fileTokOperator, "", nil))
	// evil's own volume, asked by acme's operator, is not acme's.
	f.mkVolume(t, "evil", "vault", "rw")
	f.write(t, dynvol.DerivedPath(f.dynRoot, "evil", "vault"), "vault", "y.pdf", "evil", "", []byte("%PDF-1.7 y"))
	wantNotFound(t, "another tenant's volume", f.do(t, "GET", volURL("vault", "y.pdf"), fileTokOperator, "", nil))
	if resp := f.do(t, "GET", volURL("vault", "y.pdf"), fileTokOutsider, "", nil); resp.Code != http.StatusOK {
		t.Errorf("evil's own operator = %d %s", resp.Code, resp.Body.String())
	}
}

// A static volume is served only when its entry says downloads: true (D5);
// never the dynamic root. In one that is, a tenant operator reads only its
// own tenant's files, and a file with no writer is the admin's alone.
func TestVolumeFile_AStaticVolumeOpensOnlyWithDownloads(t *testing.T) {
	f := newVolumeFileFixture(t)
	work := f.srv.cfg().Volumes["work"].Path
	f.write(t, work, "work", "w.pdf", "acme", "alice", []byte("%PDF-1.7 w"))
	for _, tok := range []string{fileTokOwner, fileTokOperator, volTokAdmin} {
		wantNotFound(t, "a static volume without downloads", f.do(t, "GET", volURL("work", "w.pdf"), tok, "", nil))
	}
	f.write(t, f.dynRoot, "pool", "z.pdf", "", "", []byte("%PDF-1.7 z"))
	wantNotFound(t, "the dynamic root", f.do(t, "GET", volURL("pool", "z.pdf"), volTokAdmin, "", nil))

	f.write(t, f.shared, "shared", "acme.pdf", "acme", "alice", []byte("%PDF-1.7 acme's"))
	f.write(t, f.shared, "shared", "evil.pdf", "evil", "mallory", []byte("%PDF-1.7 evil's"))
	f.write(t, f.shared, "shared", "nobody.pdf", "", "", []byte("%PDF-1.7 nobody's"))
	for _, c := range []struct {
		who, tok, file string
		ok             bool
	}{
		{"the writer", fileTokOwner, "acme.pdf", true},
		{"the tenant operator, its tenant's file", fileTokOperator, "acme.pdf", true},
		{"the tenant operator, another tenant's file", fileTokOperator, "evil.pdf", false},
		{"another tenant's operator", fileTokOutsider, "acme.pdf", false},
		{"alice of another tenant", volTokEvilAlice, "acme.pdf", false},
		{"the tenant operator, a file with no writer", fileTokOperator, "nobody.pdf", false},
		{"the admin, a file with no writer", volTokAdmin, "nobody.pdf", true},
		{"the admin, a tenant's file", volTokAdmin, "evil.pdf", true},
	} {
		resp := f.do(t, "GET", volURL("shared", c.file), c.tok, "", nil)
		if c.ok && resp.Code != http.StatusOK {
			t.Errorf("%s = %d %s, want 200", c.who, resp.Code, resp.Body.String())
		}
		if !c.ok {
			wantNotFound(t, c.who, resp)
		}
	}
}

// Config validation refuses downloads on the dynamic root, on a volume
// holding it and on one inside it; the route refuses them again against the
// live config, so a config that skipped validation still serves no tenant's dynamic volume.
func TestVolumeFile_TheDynamicRootIsNeverServedEvenIfFlagged(t *testing.T) {
	f := newVolumeFileFixture(t)
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", []byte("%PDF-1.7 a"))
	vols := f.srv.cfg().Volumes
	pool := vols["pool"]
	pool.Downloads = true
	vols["pool"] = pool
	vols["outer"] = config.Volume{Path: f.dynRoot, Mode: "ro", Downloads: true}
	vols["inner"] = config.Volume{Path: f.docs, Mode: "ro", Downloads: true}
	wantNotFound(t, "the dynamic root, flagged", f.do(t, "GET", volURL("pool", "acme/docs/a.pdf"), volTokAdmin, "", nil))
	wantNotFound(t, "a volume holding the dynamic root, flagged", f.do(t, "GET", volURL("outer", "acme/docs/a.pdf"), volTokAdmin, "", nil))
	wantNotFound(t, "a tenant's dynamic volume mapped as a static one, flagged", f.do(t, "GET", volURL("inner", "a.pdf"), volTokAdmin, "", nil))
}

// VolumeDownloadsClosed is what the File tool asks before it puts a
// download_path on a file_stored event: it names closed exactly the static
// volumes the route answers 404 for even to an operator, and no volume the
// route serves.
func TestVolumeDownloadsClosed_AgreesWithWhatTheRouteServes(t *testing.T) {
	f := newVolumeFileFixture(t)
	closed, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.srv.cfg().Volumes["closed"] = config.Volume{Path: closed, Mode: "rw"}
	f.write(t, closed, "closed", "a.pdf", "", "", []byte("%PDF-1.7 a"))
	f.write(t, f.shared, "shared", "a.pdf", "", "", []byte("%PDF-1.7 a"))
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", []byte("%PDF-1.7 a"))
	if !f.srv.VolumeDownloadsClosed("closed") {
		t.Error("a static volume without downloads: true is not closed")
	}
	wantNotFound(t, "the closed volume", f.do(t, "GET", volURL("closed", "a.pdf"), volTokAdmin, "", nil))
	// The dynamic volume is acme's, so its writer asks for it.
	for name, tok := range map[string]string{"shared": volTokAdmin, "docs": fileTokOwner} {
		if f.srv.VolumeDownloadsClosed(name) {
			t.Errorf("%s is served by the route but reported closed", name)
		}
		if rec := f.do(t, "GET", volURL(name, "a.pdf"), tok, "", nil); rec.Code != http.StatusOK {
			t.Errorf("%s: route status %d, want 200", name, rec.Code)
		}
	}
}

// A path is relative, plain and visible: "..", a leading "/", a hidden
// segment, a backslash or a control character is a 400. A symlink, at the
// end or in the middle, is not a file the volume serves, even to the admin.
func TestVolumeFile_RefusesPathsOutsideTheVolume(t *testing.T) {
	f := newVolumeFileFixture(t)
	f.write(t, f.shared, "shared", "ok.pdf", "", "", []byte("%PDF-1.7 ok"))
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("host secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(f.shared, "out.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(secret), filepath.Join(f.shared, "outdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(f.shared, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(f.shared, "ok.pdf"), filepath.Join(f.shared, "sub", "in.pdf")); err != nil {
		t.Fatal(err)
	}
	// Relative, so the os.Root would follow it: only the segment check
	// refuses it.
	if err := os.Symlink("sub", filepath.Join(f.shared, "subdir")); err != nil {
		t.Fatal(err)
	}
	// A regular file reached through a symlinked folder: the folder is the
	// symlink, so it is refused too.
	f.write(t, f.shared, "shared", "sub/real.pdf", "", "", []byte("%PDF-1.7 real"))
	for _, p := range []string{"..%2Fsecret.txt", "a%2F..%2F..%2Fsecret.txt", "%2Fetc%2Fpasswd", ".hidden", "a%5Cb", "a%01b.pdf", "a%7Fb.pdf"} {
		if resp := f.do(t, "GET", volURL("shared", p), volTokAdmin, "", nil); resp.Code != http.StatusBadRequest {
			t.Errorf("path %q = %d %s, want 400", p, resp.Code, resp.Body.String())
		}
	}
	for _, p := range []string{"out.txt", "outdir/secret.txt", "sub/in.pdf", "subdir/in.pdf", "subdir/real.pdf", "sub"} {
		resp := f.do(t, "GET", volURL("shared", p), volTokAdmin, "", nil)
		wantNotFound(t, "a symlink or directory "+p, resp)
		if strings.Contains(resp.Body.String(), "host secret") {
			t.Fatalf("%s served the host file", p)
		}
	}
	for _, p := range []string{"ok.pdf", "sub/real.pdf"} {
		if resp := f.do(t, "GET", volURL("shared", p), volTokAdmin, "", nil); resp.Code != http.StatusOK {
			t.Errorf("a plain file %s = %d %s", p, resp.Code, resp.Body.String())
		}
	}
}

// A member whose access rules deny the volume gets the missing file's
// answer, not acl_denied: the route says nothing of what the volume holds.
func TestVolumeFile_AnACLDenyOnTheVolumeIsNotFound(t *testing.T) {
	f := newVolumeFileFixture(t)
	f.srv.SetACLResolver(aclres.New(f.st, authz.ModeCompat, 0))
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", []byte("%PDF-1.7 a"))
	if resp := f.do(t, "GET", volURL("docs", "a.pdf"), fileTokOwner, "", nil); resp.Code != http.StatusOK {
		t.Fatalf("before the deny = %d %s", resp.Code, resp.Body.String())
	}
	putACL(t, f.st, "no-docs", `[{"effect":"deny","actions":["read"],"resources":["volume:docs"]}]`)
	bind(t, f.st, "no-docs", "user", "alice")
	wantNotFound(t, "a denied volume", f.do(t, "GET", volURL("docs", "a.pdf"), fileTokOwner, "", nil))
	wantNotFound(t, "a denied volume (HEAD)", f.do(t, "HEAD", volURL("docs", "a.pdf"), fileTokOwner, "", nil))
}

// A token limited to certain agents is kept off the route unless it was
// granted volume_files (D7); granted, it is still only the writer.
func TestVolumeFile_ARestrictedTokenNeedsTheVolumeFilesSurface(t *testing.T) {
	f := newVolumeFileFixture(t)
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", []byte("%PDF-1.7 a"))
	f.write(t, f.docs, "docs", "b.pdf", "acme", "dave", []byte("%PDF-1.7 b"))
	if resp := f.do(t, "GET", volURL("docs", "a.pdf"), volTokRestricted, "", nil); resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), "restricted_token") {
		t.Errorf("no grant = %d %s", resp.Code, resp.Body.String())
	}
	if resp := f.do(t, "GET", volURL("docs", "a.pdf"), volTokVolumeFiles, "", nil); resp.Code != http.StatusOK {
		t.Errorf("granted = %d %s", resp.Code, resp.Body.String())
	}
	if resp := f.do(t, "HEAD", volURL("docs", "a.pdf"), volTokVolumeFiles, "", nil); resp.Code != http.StatusOK {
		t.Errorf("granted HEAD = %d", resp.Code)
	}
	wantNotFound(t, "granted, another's file", f.do(t, "GET", volURL("docs", "b.pdf"), volTokVolumeFiles, "", nil))
}

// A writer's right is bound to the bytes its row was written for: a file
// rewritten in place after the decision and before the serve must not reach
// the writer. The writer is served the bytes that were hashed, never the
// new ones.
func TestVolumeFile_AWriterIsServedTheBytesItWasAllowed(t *testing.T) {
	f := newVolumeFileFixture(t)
	orig, swapped := []byte("%PDF-1.7 the writer's"), []byte("%PDF-1.7 someone else")
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", orig)
	f.srv.volumeFileDecidedHook = func() {
		// In place: the same inode, truncated and rewritten, as Write or a
		// workspace would.
		fh, err := os.OpenFile(filepath.Join(f.docs, "a.pdf"), os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = fh.Write(swapped)
		_ = fh.Close()
	}
	resp := f.do(t, "GET", volURL("docs", "a.pdf"), fileTokOwner, "", nil)
	if resp.Code != http.StatusOK || resp.Body.String() != string(orig) || resp.Header().Get("X-Loomcycle-SHA256") != sha(orig) {
		t.Fatalf("writer after an in-place swap = %d %q (sha %s), want the hashed bytes", resp.Code, resp.Body.String(), resp.Header().Get("X-Loomcycle-SHA256"))
	}
}

// A file over the copy cap is not copied: its writer is told so (413), and
// anyone else still gets the opaque 404; an operator of the dynamic volume
// is served it directly.
func TestVolumeFile_AFileOverTheCopyCapIsTheOperatorsToServe(t *testing.T) {
	f := newVolumeFileFixture(t)
	f.srv.cfg().Env.FileMaxBytes = 8
	f.write(t, f.docs, "docs", "big.pdf", "acme", "alice", []byte("%PDF-1.7 more than eight bytes"))
	if resp := f.do(t, "GET", volURL("docs", "big.pdf"), fileTokOwner, "", nil); resp.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("the writer = %d %s, want 413", resp.Code, resp.Body.String())
	}
	wantNotFound(t, "another member", f.do(t, "GET", volURL("docs", "big.pdf"), fileTokReader, "", nil))
	if resp := f.do(t, "GET", volURL("docs", "big.pdf"), fileTokOperator, "", nil); resp.Code != http.StatusOK {
		t.Errorf("the tenant operator = %d %s", resp.Code, resp.Body.String())
	}
}

// A download the audit cannot record is not served.
func TestVolumeFile_ADownloadTheAuditCannotRecordIsRefused(t *testing.T) {
	f := newVolumeFileFixture(t)
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", []byte("%PDF-1.7 a"))
	f.srv.tokenAudit = failingSink{errAuditDown}
	resp := f.do(t, "GET", volURL("docs", "a.pdf"), fileTokOwner, "", nil)
	if resp.Code != http.StatusServiceUnavailable || strings.Contains(resp.Body.String(), "%PDF") {
		t.Errorf("audit down = %d %s", resp.Code, resp.Body.String())
	}
}

// The route reads, so it needs runs:read; HEAD is gated as GET.
func TestVolumeFile_NeedsRunsRead(t *testing.T) {
	for _, m := range []string{"GET", "HEAD"} {
		if got := requiredScopeFor(m, volURL("docs", "a.pdf")); got != auth.ScopeRunsRead {
			t.Errorf("requiredScopeFor(%s) = %q, want %q", m, got, auth.ScopeRunsRead)
		}
	}
	f := newVolumeFileFixture(t)
	if resp := f.do(t, "GET", volURL("docs", "a.pdf"), fileTokNoRead, "", nil); resp.Code != http.StatusForbidden {
		t.Errorf("without runs:read = %d", resp.Code)
	}
}
