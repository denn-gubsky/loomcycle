package http

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	lcgrpc "github.com/denn-gubsky/loomcycle/internal/api/grpc"
	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
)

// RFC HS P4: the gRPC twins of the two file downloads. The RPCs run behind
// the real interceptors with this package's Server as their connector, so
// every case below is decided by the code the HTTP routes run: the same
// writers, the same operators, the same opaque not-found, the same audit.

// grpcDownloads is a gRPC client of the fixture's server.
type grpcDownloads struct {
	t      *testing.T
	client loomcyclepb.LoomcycleClient
}

func newGRPCDownloads(t *testing.T, f *volumeFileFixture) *grpcDownloads {
	t.Helper()
	// Compat, as the HTTP fixture runs: the baseline answers until a rule
	// is bound, and a bound deny is enforced.
	f.srv.SetACLResolver(aclres.New(f.st, authz.ModeCompat, 0))
	cfg := f.srv.cfg()
	adapter := lcgrpc.New(lcgrpc.Config{
		Store: f.st, CancelReg: cancel.NewRegistry(), Connector: f.srv, Runner: f.srv,
		Limits: f.srv.LimitsTracker(), AuthToken: cfg.Env.AuthToken,
		PrincipalResolver: f.srv.ResolvePrincipal, AuthConfigured: f.srv.AuthConfigured,
		ACLMode: f.srv.ACLResolver().Mode(),
	})
	gs := googlegrpc.NewServer(
		googlegrpc.UnaryInterceptor(adapter.UnaryAuthInterceptor()),
		googlegrpc.StreamInterceptor(adapter.StreamAuthInterceptor()),
	)
	loomcyclepb.RegisterLoomcycleServer(gs, adapter)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := googlegrpc.NewClient(lis.Addr().String(), googlegrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &grpcDownloads{t: t, client: loomcyclepb.NewLoomcycleClient(conn)}
}

// downloaded is one download's reassembled stream: the info, the data and
// how many data messages carried it.
type downloaded struct {
	info   *loomcyclepb.FileDownloadInfo
	data   []byte
	chunks int
}

func (g *grpcDownloads) recv(stream googlegrpc.ServerStreamingClient[loomcyclepb.FileDownloadChunk], err error) (downloaded, error) {
	g.t.Helper()
	var out downloaded
	if err != nil {
		return out, err
	}
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		switch {
		case msg.GetInfo() != nil:
			if out.info != nil || out.chunks > 0 {
				g.t.Fatalf("info after the first message: %+v", msg)
			}
			out.info = msg.GetInfo()
		case out.info == nil:
			g.t.Fatalf("data before the info")
		default:
			out.data = append(out.data, msg.GetData()...)
			out.chunks++
		}
	}
}

func bearerCtx(token string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+token)
}

func (g *grpcDownloads) volume(token string, req *loomcyclepb.DownloadVolumeFileRequest) (downloaded, error) {
	g.t.Helper()
	stream, err := g.client.DownloadVolumeFile(bearerCtx(token), req)
	return g.recv(stream, err)
}

func (g *grpcDownloads) inbox(token string, req *loomcyclepb.DownloadRunInboxFileRequest) (downloaded, error) {
	g.t.Helper()
	stream, err := g.client.DownloadRunInboxFile(bearerCtx(token), req)
	return g.recv(stream, err)
}

func volReq(volume, rel string) *loomcyclepb.DownloadVolumeFileRequest {
	return &loomcyclepb.DownloadVolumeFileRequest{Volume: volume, Path: rel}
}

// wantGRPCNotFound asserts the opaque refusal: NotFound with the text a
// missing file gets, so a refusal and a miss cannot be told apart.
func wantGRPCNotFound(t *testing.T, what string, d downloaded, err error) {
	t.Helper()
	if st := status.Convert(err); st.Code() != codes.NotFound || st.Message() != opaqueNotFoundText || d.info != nil {
		t.Errorf("%s = %v (info %v), want the opaque NotFound", what, err, d.info)
	}
}

func wantReason(t *testing.T, what string, err error, code codes.Code, reason string) {
	t.Helper()
	st := status.Convert(err)
	got := ""
	for _, det := range st.Details() {
		if ei, ok := det.(*errdetails.ErrorInfo); ok {
			got = ei.GetReason()
		}
	}
	if st.Code() != code || got != reason {
		t.Errorf("%s = %v (reason %q), want %v %q", what, err, got, code, reason)
	}
}

// The writer downloads its file with what the HTTP headers say as the info,
// the download is audited once without the file's path, and the same
// refusals as the route's answer everyone else.
func TestDownloadVolumeFileRPC_OnlyTheWriterAndOperatorsReadAWrittenFile(t *testing.T) {
	f := newVolumeFileFixture(t)
	g := newGRPCDownloads(t, f)
	data := []byte("%PDF-1.7 the minutes")
	f.write(t, f.docs, "docs", "board/minutes.pdf", "acme", "alice", data)

	d, err := g.volume(fileTokOwner, volReq("docs", "board/minutes.pdf"))
	if err != nil || !bytes.Equal(d.data, data) {
		t.Fatalf("the writer = %v %q", err, d.data)
	}
	i := d.info
	if i.GetName() != "minutes.pdf" || i.GetMediaType() != "application/pdf" || i.GetSize() != int64(len(data)) ||
		i.GetSha256() != sha(data) || i.GetOrigin() != "run" || i.GetOffset() != 0 || i.GetLength() != int64(len(data)) || i.GetModifiedAt() == 0 {
		t.Errorf("info = %+v", i)
	}
	if len(f.sink.events) != 1 || f.sink.events[0].Action != "volume_file_downloaded" || f.sink.events[0].ActorSubject != "alice" ||
		f.sink.events[0].VolumeFileSHA256 != sha(data) {
		t.Fatalf("audit = %+v, want one volume_file_downloaded by alice", f.sink.events)
	}

	for _, c := range []struct{ who, tok string }{
		{"another member", fileTokReader},
		{"alice of another tenant", volTokEvilAlice},
		{"another tenant's operator", fileTokOutsider},
	} {
		d, err := g.volume(c.tok, volReq("docs", "board/minutes.pdf"))
		wantGRPCNotFound(t, c.who, d, err)
	}
	d, err = g.volume(fileTokOwner, volReq("docs", "board/nope.pdf"))
	wantGRPCNotFound(t, "a missing file", d, err)
	d, err = g.volume(fileTokOwner, volReq("nope", "a.pdf"))
	wantGRPCNotFound(t, "a missing volume", d, err)
	if d, err := g.volume(fileTokOperator, volReq("docs", "board/minutes.pdf")); err != nil || !bytes.Equal(d.data, data) {
		t.Errorf("the tenant operator = %v", err)
	}
}

// A file with no writer is an operator's only (D6); a file changed after its
// row was written has no writer either.
func TestDownloadVolumeFileRPC_NoLiveWriterIsTheOperatorsOnly(t *testing.T) {
	f := newVolumeFileFixture(t)
	g := newGRPCDownloads(t, f)
	f.write(t, f.docs, "docs", "b.pdf", "acme", "", []byte("%PDF-1.7 b"))
	f.write(t, f.docs, "docs", "c.pdf", "acme", "alice", []byte("%PDF-1.7 c"))
	if err := os.WriteFile(filepath.Join(f.docs, "c.pdf"), []byte("%PDF-1.7 changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"b.pdf", "c.pdf"} {
		d, err := g.volume(fileTokOwner, volReq("docs", file))
		wantGRPCNotFound(t, "a member, "+file, d, err)
		d, err = g.volume(fileTokOperator, volReq("docs", file))
		if err != nil || d.info.GetOrigin() != "unknown" {
			t.Errorf("the tenant operator, %s = %v %+v", file, err, d.info)
		}
	}
}

// A static volume is served only with downloads: true; in one, a tenant
// operator reads only its own tenant's files and a file with no writer is
// the admin's alone.
func TestDownloadVolumeFileRPC_AStaticVolumeOpensOnlyWithDownloads(t *testing.T) {
	f := newVolumeFileFixture(t)
	g := newGRPCDownloads(t, f)
	f.write(t, f.srv.cfg().Volumes["work"].Path, "work", "w.pdf", "acme", "alice", []byte("%PDF-1.7 w"))
	for _, tok := range []string{fileTokOwner, fileTokOperator, volTokAdmin} {
		d, err := g.volume(tok, volReq("work", "w.pdf"))
		wantGRPCNotFound(t, "a static volume without downloads", d, err)
	}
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
		{"the tenant operator, a file with no writer", fileTokOperator, "nobody.pdf", false},
		{"the admin, a file with no writer", volTokAdmin, "nobody.pdf", true},
	} {
		d, err := g.volume(c.tok, volReq("shared", c.file))
		if c.ok && err != nil {
			t.Errorf("%s = %v, want the file", c.who, err)
		}
		if !c.ok {
			wantGRPCNotFound(t, c.who, d, err)
		}
	}
}

// A member whose access rules deny the volume gets the missing file's
// answer, not acl_denied: the request names the volume, so the connector
// asks the instance question the route's gate asks.
func TestDownloadVolumeFileRPC_AnACLDenyOnTheVolumeIsNotFound(t *testing.T) {
	f := newVolumeFileFixture(t)
	g := newGRPCDownloads(t, f)
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", []byte("%PDF-1.7 a"))
	if _, err := g.volume(fileTokOwner, volReq("docs", "a.pdf")); err != nil {
		t.Fatalf("before the deny = %v", err)
	}
	putACL(t, f.st, "no-docs", `[{"effect":"deny","actions":["read"],"resources":["volume:docs"]}]`)
	bind(t, f.st, "no-docs", "user", "alice")
	d, err := g.volume(fileTokOwner, volReq("docs", "a.pdf"))
	wantGRPCNotFound(t, "a denied volume", d, err)
	served, denied := 0, 0
	for _, ev := range f.sink.events {
		switch ev.Action {
		case "volume_file_downloaded":
			served++
		case "acl_denied":
			denied++
		}
	}
	if served != 1 || denied != 1 {
		t.Errorf("audit = %d downloads, %d acl_denied; want the first download and the deny", served, denied)
	}
}

// A token limited to certain agents needs the volume_files surface (D7);
// granted, it is still only the writer. Without runs:read the RPC refuses at
// its gate.
func TestDownloadVolumeFileRPC_TheGateAsksTheSurfaceAndRunsRead(t *testing.T) {
	f := newVolumeFileFixture(t)
	g := newGRPCDownloads(t, f)
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", []byte("%PDF-1.7 a"))
	f.write(t, f.docs, "docs", "b.pdf", "acme", "dave", []byte("%PDF-1.7 b"))
	if _, err := g.volume(volTokRestricted, volReq("docs", "a.pdf")); status.Code(err) != codes.PermissionDenied {
		t.Errorf("no grant = %v, want PermissionDenied", err)
	}
	if _, err := g.volume(volTokVolumeFiles, volReq("docs", "a.pdf")); err != nil {
		t.Errorf("granted = %v", err)
	}
	d, err := g.volume(volTokVolumeFiles, volReq("docs", "b.pdf"))
	wantGRPCNotFound(t, "granted, another's file", d, err)
	if _, err := g.volume(fileTokNoRead, volReq("docs", "a.pdf")); status.Code(err) != codes.PermissionDenied ||
		!strings.Contains(status.Convert(err).Message(), "insufficient scope") {
		t.Errorf("without runs:read = %v", err)
	}
}

// A writer is served the bytes that were hashed even when the file is
// rewritten in place between the decision and the stream.
func TestDownloadVolumeFileRPC_AWriterIsServedTheBytesItWasAllowed(t *testing.T) {
	f := newVolumeFileFixture(t)
	g := newGRPCDownloads(t, f)
	orig := []byte("%PDF-1.7 the writer's")
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", orig)
	f.srv.volumeFileDecidedHook = func() {
		fh, err := os.OpenFile(filepath.Join(f.docs, "a.pdf"), os.O_WRONLY|os.O_TRUNC, 0)
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = fh.Write([]byte("%PDF-1.7 someone else"))
		_ = fh.Close()
	}
	d, err := g.volume(fileTokOwner, volReq("docs", "a.pdf"))
	if err != nil || !bytes.Equal(d.data, orig) || d.info.GetSha256() != sha(orig) {
		t.Fatalf("writer after an in-place swap = %v %q, want the hashed bytes", err, d.data)
	}
}

// A download the audit cannot record is refused before any byte; a file
// over the copy cap is refused to its writer, served to an operator; a path
// outside the volume is refused as the route refuses it.
func TestDownloadVolumeFileRPC_RefusesAsTheRouteDoes(t *testing.T) {
	f := newVolumeFileFixture(t)
	g := newGRPCDownloads(t, f)
	f.write(t, f.docs, "docs", "a.pdf", "acme", "alice", []byte("%PDF-1.7 a"))
	for _, p := range []string{"../a.pdf", "/a.pdf", ".hidden", "a\\b", "a\x01b.pdf"} {
		if _, err := g.volume(volTokAdmin, volReq("docs", p)); status.Code(err) != codes.InvalidArgument {
			t.Errorf("path %q = %v, want InvalidArgument", p, err)
		}
	}
	f.srv.cfg().Env.FileMaxBytes = 4
	_, err := g.volume(fileTokOwner, volReq("docs", "a.pdf"))
	wantReason(t, "over the copy cap", err, codes.ResourceExhausted, "file_too_large")
	if _, err := g.volume(fileTokOperator, volReq("docs", "a.pdf")); err != nil {
		t.Errorf("the operator over the copy cap = %v", err)
	}
	f.srv.tokenAudit = failingSink{errAuditDown}
	d, err := g.volume(fileTokOperator, volReq("docs", "a.pdf"))
	wantReason(t, "audit down", err, codes.Unavailable, "audit_unavailable")
	if d.info != nil || len(d.data) > 0 {
		t.Errorf("audit down sent %+v %q", d.info, d.data)
	}
}

// A file larger than one message arrives in order, whole, in 64 KiB pieces;
// a range is the bytes asked for, the info still the whole file's.
func TestDownloadVolumeFileRPC_StreamsAFileInPiecesAndRanges(t *testing.T) {
	f := newVolumeFileFixture(t)
	g := newGRPCDownloads(t, f)
	data := make([]byte, 3*64<<10+5)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	f.write(t, f.docs, "docs", "big.bin", "acme", "alice", data)
	d, err := g.volume(fileTokOwner, volReq("docs", "big.bin"))
	if err != nil || !bytes.Equal(d.data, data) || d.chunks != 4 {
		t.Fatalf("whole = %v, %d bytes in %d pieces", err, len(d.data), d.chunks)
	}
	req := volReq("docs", "big.bin")
	req.Offset, req.Length = 64<<10-3, 10
	d, err = g.volume(fileTokOwner, req)
	if err != nil || !bytes.Equal(d.data, data[64<<10-3:64<<10+7]) || d.info.GetSize() != int64(len(data)) ||
		d.info.GetOffset() != 64<<10-3 || d.info.GetLength() != 10 || d.info.GetSha256() != sha(data) {
		t.Errorf("range = %v %d bytes, info %+v", err, len(d.data), d.info)
	}
	req.Offset, req.Length = int64(len(data))-2, 100
	if d, err = g.volume(fileTokOwner, req); err != nil || !bytes.Equal(d.data, data[len(data)-2:]) {
		t.Errorf("a range past the end = %v %d bytes", err, len(d.data))
	}
	req.Offset = int64(len(data))
	if _, err := g.volume(fileTokOwner, req); status.Code(err) != codes.OutOfRange {
		t.Errorf("offset at the end = %v, want OutOfRange", err)
	}
	req.Offset = -1
	if _, err := g.volume(fileTokOwner, req); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a negative offset = %v, want InvalidArgument", err)
	}
}

// The inbox download over gRPC: the run's reader gets the bytes with the
// recorded origin; another tenant and a missing run get the same NotFound
// text bar the id; a path outside the inbox is refused.
func TestDownloadRunInboxFileRPC_ServesTheRunsReaderAsTheRouteDoes(t *testing.T) {
	f := newVolumeFileFixture(t)
	g := newGRPCDownloads(t, f)
	runID := f.run(t, "acme", "alice", "")
	data := []byte("%PDF-1.7\nhello")
	rec := f.capture(t, runID, "acme", "report.pdf", "mcp:ms365/get-attachment", data, true)

	d, err := g.inbox(fileTokOwner, &loomcyclepb.DownloadRunInboxFileRequest{RunId: runID, Path: rec.Path})
	if err != nil || !bytes.Equal(d.data, data) {
		t.Fatalf("the owner = %v %q", err, d.data)
	}
	if i := d.info; i.GetName() != filepath.Base(rec.Path) || i.GetMediaType() != "application/pdf" ||
		i.GetSha256() != sha(data) || i.GetOrigin() != "mcp:ms365/get-attachment" || i.GetSize() != int64(len(data)) {
		t.Errorf("info = %+v", i)
	}
	_, cross := g.inbox(fileTokOutsider, &loomcyclepb.DownloadRunInboxFileRequest{RunId: runID, Path: rec.Path})
	_, missing := g.inbox(fileTokOutsider, &loomcyclepb.DownloadRunInboxFileRequest{RunId: "run_nosuch", Path: rec.Path})
	if status.Code(cross) != codes.NotFound ||
		strings.Replace(status.Convert(cross).Message(), runID, "X", 1) != strings.Replace(status.Convert(missing).Message(), "run_nosuch", "X", 1) {
		t.Errorf("another tenant = %v, a missing run = %v", cross, missing)
	}
	if _, err := g.inbox(fileTokOwner, &loomcyclepb.DownloadRunInboxFileRequest{RunId: runID, Path: "documents/nosuch.pdf"}); status.Code(err) != codes.NotFound {
		t.Errorf("a missing file = %v", err)
	}
	if _, err := g.inbox(fileTokOwner, &loomcyclepb.DownloadRunInboxFileRequest{RunId: runID, Path: "../x"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a path outside the inbox = %v", err)
	}
	if _, err := g.inbox(fileTokNoRead, &loomcyclepb.DownloadRunInboxFileRequest{RunId: runID, Path: rec.Path}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("without runs:read = %v", err)
	}
	// The download released the tree it held: the run's end purges the inbox
	// at once, and the file is then gone.
	f.srv.purgeEphemeralVolumesForRun(runID)
	if _, err := g.inbox(fileTokOwner, &loomcyclepb.DownloadRunInboxFileRequest{RunId: runID, Path: rec.Path}); status.Code(err) != codes.NotFound {
		t.Errorf("after the purge = %v", err)
	}
}
