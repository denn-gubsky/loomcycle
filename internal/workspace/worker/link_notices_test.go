package worker

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// notices is what workspace id's _runtime channel holds, oldest first.
func (g *linkRig) notices(t *testing.T, id string) []map[string]any {
	t.Helper()
	msgs, err := g.st.ChannelPeek(context.Background(), "acme", wsspec.StoredName(id, wsspec.RuntimeChannel), store.MemoryScopeTenant, "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		if m.PublishedByUserID != wsspec.PublisherRuntime {
			t.Errorf("a notice published by %q", m.PublishedByUserID)
		}
		var v map[string]any
		if err := json.Unmarshal(m.Payload, &v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	return out
}

func (g *linkRig) startServer(t *testing.T, id string, link bool, command string) string {
	t.Helper()
	a := g.op(t, id, workspace.OpServerStart, link, workspace.ServerStartArgs{Command: command})
	if a.class != "" {
		t.Fatalf("start: %s %s", a.class, a.detail)
	}
	var info workspace.ServerInfo
	if err := json.Unmarshal(a.output, &info); err != nil {
		t.Fatal(err)
	}
	return info.Server
}

// waitEnded waits until workspace id's server says it is no longer running.
func (g *linkRig) waitEnded(t *testing.T, id, server string) {
	t.Helper()
	waitFor(t, server+"'s end", func() bool {
		o := g.w.servers.get(id, server)
		return o != nil && o.isEnded()
	})
}

func (g *linkRig) marked(id string) bool {
	_, err := os.Lstat(g.w.linkMarkerPath(id))
	return err == nil
}

// A linked server that ends by itself is reported exited with its code and
// the end of its output; its marker goes.
func TestLinkNotices_ALinkedServersOwnEndIsReportedExited(t *testing.T) {
	g := newLinkRig(t)
	sid := g.startServer(t, "ws_a", true, "sleep 1; echo bye; exit 3")
	if !g.marked("ws_a") {
		t.Error("no marker while a linked server runs")
	}
	var got []map[string]any
	waitFor(t, "an exited notice", func() bool { got = g.notices(t, "ws_a"); return len(got) > 0 })
	if len(got) != 1 || got[0]["notice"] != wsspec.NoticeExited || got[0]["server"] != sid || got[0]["exit_code"] != float64(3) || got[0]["output_tail"] != "bye\n" {
		t.Fatalf("_runtime = %v, want one exited of %s, code 3, tail bye", got, sid)
	}
	waitFor(t, "the marker's removal", func() bool { return !g.marked("ws_a") })
}

// RFC HL acceptance 4 on the worker: a linked server killed by another
// command, not by stop, is reported exited with code 137 (128 plus SIGKILL).
func TestLinkNotices_AServerKilledOutsideStopIsReportedExited(t *testing.T) {
	g := newLinkRig(t)
	sid := g.startServer(t, "ws_a", true, "echo $$ > pid; exec sleep 600")
	var pid string
	waitFor(t, "the server's pid", func() bool {
		b, err := os.ReadFile(filepath.Join(g.w.opt.Root, "ws_a", "pid"))
		pid = strings.TrimSpace(string(b))
		return err == nil && pid != ""
	})
	if _, err := strconv.Atoi(pid); err != nil {
		t.Fatalf("pid %q", pid)
	}
	g.execOutput(t, "ws_a", false, "kill -9 "+pid)
	var got []map[string]any
	waitFor(t, "an exited notice", func() bool { got = g.notices(t, "ws_a"); return len(got) > 0 })
	if len(got) != 1 || got[0]["notice"] != wsspec.NoticeExited || got[0]["server"] != sid || got[0]["exit_code"] != float64(128+9) {
		t.Fatalf("_runtime = %v, want one exited of %s, code 137", got, sid)
	}
}

// A server stopped with stop, and one an unlinked op started, are reported
// by nobody; nor is a server the worker's own close kills, whose marker
// stays for the next run to report lost.
func TestLinkNotices_StopUnlinkedAndCloseSendNothing(t *testing.T) {
	g := newLinkRig(t)
	stopped := g.startServer(t, "ws_a", true, "sleep 600")
	if a := g.op(t, "ws_a", workspace.OpServerStop, false, workspace.ServerStopArgs{Server: stopped}); a.class != "" {
		t.Fatalf("stop: %s %s", a.class, a.detail)
	}
	g.waitEnded(t, "ws_a", stopped)
	waitFor(t, "the marker's removal after stop", func() bool { return !g.marked("ws_a") })
	unlinked := g.startServer(t, "ws_a", false, "exit 1")
	g.waitEnded(t, "ws_a", unlinked)
	if g.marked("ws_a") {
		t.Error("an unlinked server left a marker")
	}
	g.startServer(t, "ws_a", true, "sleep 600")
	g.w.servers.Close()
	// Every notice would have been sent by now: the link is local.
	time.Sleep(time.Second)
	if got := g.notices(t, "ws_a"); len(got) != 0 {
		t.Fatalf("_runtime = %v, want nothing", got)
	}
	if !g.marked("ws_a") {
		t.Fatal("the worker's close took the marker: a restart would not report lost")
	}
}

// A worker that starts with markers its last run left reports each linked
// workspace lost once, at its first attach, and takes the markers away; a
// workspace the core does not link (no declaration) is refused and its
// marker goes all the same.
func TestLinkNotices_ARestartWithAMarkerSendsLostOnce(t *testing.T) {
	var root string
	g := newLinkRigBefore(t, func(w *worker) {
		root = w.opt.Root
		for _, id := range []string{"ws_a", "ws_b"} {
			if err := os.WriteFile(w.linkMarkerPath(id), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// Not a marker: a folder, and a name that is not a workspace id.
		_ = os.Mkdir(filepath.Join(w.opt.Root, "ws_c"+linkMarkerSuffix), 0o700)
		_ = os.WriteFile(filepath.Join(w.opt.Root, "..bad"+linkMarkerSuffix), nil, 0o600)
		w.loadLinkMarkers()
	})
	var got []map[string]any
	waitFor(t, "a lost notice", func() bool { got = g.notices(t, "ws_a"); return len(got) > 0 })
	waitFor(t, "the markers' removal", func() bool { return !g.marked("ws_a") && !g.marked("ws_b") })
	if len(got) != 1 || len(got[0]) != 1 || got[0]["notice"] != wsspec.NoticeLost {
		t.Fatalf("_runtime = %v, want one lost", got)
	}
	if n := g.notices(t, "ws_b"); len(n) != 0 {
		t.Errorf("a workspace without channels got %v", n)
	}
	// A second attach finds nothing left to send.
	client := g.w.links.pick()
	g.w.sendLostNotices(g.w.outgoing(context.Background()), client, slog.Default())
	if got := g.notices(t, "ws_a"); len(got) != 1 {
		t.Fatalf("after a second attach _runtime = %v, want still one lost", got)
	}
	if _, err := os.Stat(filepath.Join(root, "ws_c"+linkMarkerSuffix)); err != nil {
		t.Errorf("a folder named like a marker was touched: %v", err)
	}
}

// A lost notice that does not get through waits for the next attach.
func TestLinkNotices_ALostThatFailsWaitsForTheNextAttach(t *testing.T) {
	g := newLinkRig(t)
	g.w.lost.mu.Lock()
	g.w.lost.ids = map[string]bool{"ws_a": true}
	g.w.lost.mu.Unlock()
	// A connection that reaches no core: the claimed notice is put back.
	dead, err := grpc.NewClient("127.0.0.1:1", grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer dead.Close()
	g.w.sendLostNotices(g.w.outgoing(context.Background()), workspacepb.NewWorkspaceServiceClient(dead), slog.Default())
	g.w.lost.mu.Lock()
	pending := g.w.lost.ids["ws_a"]
	g.w.lost.mu.Unlock()
	if !pending {
		t.Fatal("a lost that was never sent is forgotten")
	}
	g.w.sendLostNotices(g.w.outgoing(context.Background()), g.w.links.pick(), slog.Default())
	if got := g.notices(t, "ws_a"); len(got) != 1 || got[0]["notice"] != wsspec.NoticeLost {
		t.Fatalf("_runtime = %v, want one lost", got)
	}
}

// An application cannot send a notice: its address takes only its own
// calls.
func TestLinkNotices_TheApplicationsAddressRefusesANotice(t *testing.T) {
	g := newLinkRig(t)
	u := g.linkURLOf(t, "ws_a")
	resp, err := http.Post(u.String()+"/"+wsspec.LinkCallNotice, "application/json", strings.NewReader(`{"notice":"lost"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a notice on the application's address: %d, want 404", resp.StatusCode)
	}
	if got := g.notices(t, "ws_a"); len(got) != 0 {
		t.Fatalf("_runtime = %v", got)
	}
}

// The tail a notice carries is valid UTF-8 within its bound: a rune the cut
// split is dropped, not replaced.
func TestNoticeTail_IsValidUTF8WithinTheBound(t *testing.T) {
	r := &ring{max: workspace.ServerLogBytes}
	_, _ = r.Write([]byte(strings.Repeat("é", wsspec.MaxNoticeTail)))
	b, _ := r.tail(wsspec.MaxNoticeTail)
	got := noticeTail(b)
	if !utf8.ValidString(got) || len(got) > wsspec.MaxNoticeTail || len(got) < wsspec.MaxNoticeTail-1 {
		t.Fatalf("tail of %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	if got := noticeTail([]byte("ok\xffend")); got != "okend" {
		t.Errorf("noticeTail dropped %q", got)
	}
}

// A worker attached to several replicas runs one session per replica, and
// each sends the restart's lost: the notice is claimed before it is sent, so
// a marker is reported once, not once per replica.
func TestLinkNotices_SessionsToSeveralReplicasSendLostOnce(t *testing.T) {
	g := newLinkRig(t)
	g.w.lost.mu.Lock()
	g.w.lost.ids = map[string]bool{"ws_a": true}
	g.w.lost.mu.Unlock()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			g.w.sendLostNotices(g.w.outgoing(context.Background()), g.w.links.pick(), slog.Default())
		}()
	}
	close(start)
	wg.Wait()
	if got := g.notices(t, "ws_a"); len(got) != 1 {
		t.Fatalf("four sessions sent %d lost notices, want one: %v", len(got), got)
	}
}

// A marker is written without following a link at its name: a symlink a
// workspace's process planted there is replaced by the marker, and the file
// it pointed to is left as it was. An existing marker is kept.
func TestWriteMarker_DoesNotFollowALinkAtItsName(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "precious")
	if err := os.WriteFile(target, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "ws_a"+linkMarkerSuffix)
	if err := os.Symlink(target, marker); err != nil {
		t.Skipf("cannot make a symlink here: %v", err)
	}
	if err := writeMarker(marker); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "keep me" {
		t.Fatalf("the link's target after the write: %q, %v", b, err)
	}
	st, err := os.Lstat(marker)
	if err != nil || !st.Mode().IsRegular() {
		t.Fatalf("the marker: %v, %v; want a plain file", st, err)
	}
	if err := writeMarker(marker); err != nil {
		t.Fatalf("writing an existing marker again: %v", err)
	}
	// A dangling link is not followed to make a file elsewhere either.
	elsewhere := filepath.Join(dir, "made-elsewhere")
	other := filepath.Join(dir, "ws_b"+linkMarkerSuffix)
	if err := os.Symlink(elsewhere, other); err != nil {
		t.Fatal(err)
	}
	if err := writeMarker(other); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(elsewhere); !os.IsNotExist(err) {
		t.Fatalf("a dangling link's target was made: %v", err)
	}
}

// failFirstLink is a live connection whose first Link call fails with an
// error that is not the connection's (Internal), and whose later ones go
// through.
type failFirstLink struct {
	workspacepb.WorkspaceServiceClient
	mu    sync.Mutex
	calls int
}

func (c *failFirstLink) Link(ctx context.Context, opts ...grpc.CallOption) (grpc.BidiStreamingClient[workspacepb.LinkStart, workspacepb.LinkAnswer], error) {
	c.mu.Lock()
	c.calls++
	first := c.calls == 1
	c.mu.Unlock()
	if first {
		return nil, status.Error(codes.Internal, "the handler failed")
	}
	return c.WorkspaceServiceClient.Link(ctx, opts...)
}

// One notice failing on a live connection (not a refusal, not the
// connection's own failure) is put back for the next attach, and the pass
// goes on to the rest: no other session may come to send them.
func TestLinkNotices_AFailedNoticeDoesNotStrandTheOthers(t *testing.T) {
	g := newLinkRig(t)
	g.w.lost.mu.Lock()
	g.w.lost.ids = map[string]bool{"ws_a": true, "ws_b": true}
	g.w.lost.mu.Unlock()
	c := &failFirstLink{WorkspaceServiceClient: g.w.links.pick()}
	g.w.sendLostNotices(g.w.outgoing(context.Background()), c, slog.Default())
	c.mu.Lock()
	calls := c.calls
	c.mu.Unlock()
	if calls != 2 {
		t.Fatalf("the pass made %d notice calls, want 2: the failed one must not end it", calls)
	}
	g.w.lost.mu.Lock()
	pending := len(g.w.lost.ids)
	g.w.lost.mu.Unlock()
	if pending != 1 {
		t.Fatalf("%d ids pending after the pass, want the failed one alone", pending)
	}
}
