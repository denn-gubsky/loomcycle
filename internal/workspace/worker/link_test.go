package worker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/workerlink"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/kernel"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

const linkWorkerToken = "tok-link-worker"

// linkRig is a dispatcher answering Link streams with the real handler over
// a SQLite channel store, and a host worker attached to it holding ws_a, a
// workspace that declares channels (an update channel among them), ws_b,
// one that does not, and ws_c, one that declares channels but no update.
type linkRig struct {
	d    *dispatch.Dispatcher
	w    *worker
	st   teststore.Store
	pub  *channels.StorePublisher
	rows *rowStore
}

// newLinkRig returns once the session's own attach-time lost pass is over.
// That pass runs on a goroutine of its own and claims whatever w.lost holds
// when it gets to run, which can be after the attach is seen: a test that
// then seeds w.lost and drives sendLostNotices itself found its ids taken by
// the session's pass, in flight on the live connection. So the rig gives
// that pass one id to send, ws_b's (a workspace the core refuses, so nothing
// is published), and waits for its marker to go, the pass's last step.
func newLinkRig(t *testing.T) *linkRig {
	t.Helper()
	g := newLinkRigBefore(t, func(w *worker) {
		if err := os.WriteFile(w.linkMarkerPath("ws_b"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		w.loadLinkMarkers()
	})
	waitFor(t, "the session's lost pass", func() bool { return !g.marked("ws_b") })
	return g
}

// newLinkRigBefore is newLinkRig with before run on the worker after its
// root is made and before it attaches: what a worker's start does there.
func newLinkRigBefore(t *testing.T, before func(w *worker)) *linkRig {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	bus := channels.NewBus()
	pub := &channels.StorePublisher{Store: st, Bus: bus}
	decl, err := workspacelink.ParseDeclaration(json.RawMessage(`{"done":{"from":"app","wake":true},"control":{"from":"agent"},"update":{"from":"app"}}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	declC, err := workspacelink.ParseDeclaration(json.RawMessage(`{"done":{"from":"app"}}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	rows := &rowStore{rows: []store.WorkspaceRow{
		{ID: "ws_a", TenantID: "acme", UserID: "alice", WorkerID: "tenant:acme/w1", OwnerRunID: "run-a", State: store.WorkspaceReady, Channels: &decl},
		{ID: "ws_b", TenantID: "acme", UserID: "alice", WorkerID: "tenant:acme/w1", OwnerRunID: "run-b", State: store.WorkspaceReady},
		{ID: "ws_c", TenantID: "acme", UserID: "alice", WorkerID: "tenant:acme/w1", OwnerRunID: "run-c", State: store.WorkspaceReady, Channels: &declC},
	}}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := dispatch.New(dispatch.Options{})
	d.Activate(rows, func(_ context.Context, bearer string) (auth.Principal, bool) {
		if bearer != linkWorkerToken {
			return auth.Principal{}, false
		}
		return auth.Principal{TenantID: "acme", Subject: "worker", Scopes: []string{auth.ScopeWorkersAttach}, TokenDefID: "def-w"}, true
	})
	h := workspacelink.NewHandler(st, pub, bus, 20)
	d.SetLink(func(ctx context.Context, row store.WorkspaceRow, c dispatch.LinkCall) dispatch.LinkAnswer {
		a := h.Serve(ctx, row, workspacelink.Call{Name: c.Call, Channel: c.Channel, Body: c.Body, Wait: c.Wait, Limit: c.Limit, Cursor: c.Cursor})
		return dispatch.LinkAnswer{Status: a.Status, Body: a.Body, RetryAfter: a.RetryAfter}
	})
	go func() { _ = d.Serve(l) }()
	t.Cleanup(d.Stop)
	conn, err := grpc.NewClient(l.Addr().String(), append(workerlink.DialOptions(), grpc.WithTransportCredentials(insecure.NewCredentials()))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	root := t.TempDir()
	for _, id := range []string{"ws_a", "ws_b", "ws_c"} {
		if err := os.Mkdir(filepath.Join(root, id), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	w := &worker{opt: Options{Token: linkWorkerToken, ID: "w1", Root: root, Engine: workspace.EngineHost, Capacity: 4, IdleStreams: 1},
		log: slog.Default(), engine: &engine.Host{}}
	w.kernels = kernel.NewManager(kernel.Options{Engine: w.engine, DriverDir: filepath.Join(root, driversDir), MarkDir: root, EnvFor: w.kernelLinkEnv, PathFor: w.kernelLinkPath})
	if before != nil {
		before(w)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.session(ctx, conn, slog.Default())
	}()
	t.Cleanup(func() { cancel(); <-done; w.servers.Close(); w.kernels.Close() })
	deadline := time.Now().Add(10 * time.Second)
	for w.links.pick() == nil || len(d.Workers()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the worker did not attach")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return &linkRig{d: d, w: w, st: st, pub: pub, rows: rows}
}

// op runs one op on the worker as the core would send it.
func (g *linkRig) op(t *testing.T, id, op string, link bool, args any) answer {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return g.w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: id, Op: op, Args: raw, Link: link}, nil)
}

func (g *linkRig) execOutput(t *testing.T, id string, link bool, command string) string {
	t.Helper()
	a := g.op(t, id, workspace.OpExec, link, workspace.ExecArgs{Command: command, TimeoutMS: 10_000})
	if a.class != "" {
		t.Fatalf("exec: %s %s", a.class, a.detail)
	}
	var ans workspace.ExecAnswer
	if err := json.Unmarshal(a.output, &ans); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(ans.Output)
}

// linkURLOf is the address a linked exec of id finds.
func (g *linkRig) linkURLOf(t *testing.T, id string) *url.URL {
	t.Helper()
	raw := g.execOutput(t, id, true, "printenv "+workspace.LinkURLEnv)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || len(strings.Trim(u.Path, "/")) < 64 {
		t.Fatalf("link url %q: want http://127.0.0.1:<port>/<256-bit secret>", raw)
	}
	return u
}

// Only a process an op marked linked finds the address: an exec without
// the flag, in the same workspace, finds none, and a later linked one finds
// the same address again (plan B8).
func TestLink_OnlyALinkedOpsProcessFindsTheAddress(t *testing.T) {
	g := newLinkRig(t)
	u := g.linkURLOf(t, "ws_a")
	if got := g.execOutput(t, "ws_a", false, "printenv "+workspace.LinkURLEnv+" || echo none"); got != "none" {
		t.Errorf("an unlinked exec found %q", got)
	}
	if got := g.execOutput(t, "ws_b", false, "printenv "+workspace.LinkURLEnv+" || echo none"); got != "none" {
		t.Errorf("an unlinked workspace's exec found %q", got)
	}
	if again := g.linkURLOf(t, "ws_a"); again.String() != u.String() {
		t.Errorf("a second linked exec found %s, want the same %s", again, u)
	}
	// A server started by a linked op finds it too; one started unlinked
	// does not.
	for _, link := range []bool{true, false} {
		a := g.op(t, "ws_a", workspace.OpServerStart, link, workspace.ServerStartArgs{Command: "printenv " + workspace.LinkURLEnv + " || echo none; sleep 60"})
		if a.class != "" {
			t.Fatalf("start: %s %s", a.class, a.detail)
		}
		var info workspace.ServerInfo
		_ = json.Unmarshal(a.output, &info)
		want := "none"
		if link {
			want = u.String()
		}
		waitFor(t, "the server's output", func() bool {
			logs := serverLogsOf(t, g, "ws_a", info.Server)
			return strings.Contains(logs, want)
		})
		if logs := serverLogsOf(t, g, "ws_a", info.Server); link == strings.Contains(logs, "none") {
			t.Errorf("a server started with link %v logged %q", link, logs)
		}
	}
}

func serverLogsOf(t *testing.T, g *linkRig, id, server string) string {
	t.Helper()
	a := g.op(t, id, workspace.OpServerLogs, false, workspace.ServerLogsArgs{Server: server})
	if a.class != "" {
		t.Fatalf("logs: %s %s", a.class, a.detail)
	}
	var ans workspace.ServerLogsAnswer
	_ = json.Unmarshal(a.output, &ans)
	if len(ans.Servers) != 1 || ans.Servers[0].Output == nil {
		return ""
	}
	return *ans.Servers[0].Output
}

// A kernel started by a linked cell finds the address.
func TestLink_ALinkedCellsKernelFindsTheAddress(t *testing.T) {
	requirePython(t)
	g := newLinkRig(t)
	u := g.linkURLOf(t, "ws_a")
	a := g.op(t, "ws_a", workspace.OpRunCell, true, workspace.RunCellArgs{Kernel: kernel.Python, Code: "import os\nos.environ.get('" + workspace.LinkURLEnv + "')", TimeoutMS: 10_000, GraceMS: 2_000})
	if a.class != "" {
		t.Fatalf("run_cell: %s %s", a.class, a.detail)
	}
	if !strings.Contains(string(a.output), u.String()) {
		t.Fatalf("the kernel's variable: %s, want %s", a.output, u)
	}
}

func linkGet(t *testing.T, u, host string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The address answers only its own Host and secret: a wrong secret, a
// shortened one and another Host (a rebound DNS name) are a bare 404 that
// names nothing.
func TestLink_AWrongSecretOrHostIsRefused(t *testing.T) {
	g := newLinkRig(t)
	u := g.linkURLOf(t, "ws_a")
	secret := strings.Trim(u.Path, "/")
	for name, c := range map[string]struct{ url, host string }{
		"wrong secret": {"http://" + u.Host + "/" + strings.Repeat("0", len(secret)) + "/channels", ""},
		"short secret": {"http://" + u.Host + "/" + secret[:10] + "/channels", ""},
		"no secret":    {"http://" + u.Host + "/channels", ""},
		"another host": {u.String() + "/channels", "evil.example:" + u.Port()},
	} {
		if code, body := linkGet(t, c.url, c.host); code != http.StatusNotFound || body != "" {
			t.Errorf("%s: %d %q, want a bare 404", name, code, body)
		}
	}
	code, body := linkGet(t, u.String()+"/channels", "")
	if code != http.StatusOK || !strings.Contains(body, `"done"`) || !strings.Contains(body, `"control"`) {
		t.Fatalf("channels = %d %s", code, body)
	}
}

// End to end on the host engine: a server's HTTP publish to its link
// address lands on _ws/<id>/<name> in the workspace's tenant, published as
// the application; the agent's message on a from: agent channel reaches the
// server's read, which an ack then moves past.
func TestLink_AServersPublishLandsOnTheWorkspacesChannel(t *testing.T) {
	requirePython(t)
	g := newLinkRig(t)
	ctx := context.Background()
	if _, err := g.pub.Write(ctx, channels.WriteRequest{Channel: wsspec.StoredName("ws_a", "control"), TenantID: "acme", Scope: store.MemoryScopeTenant,
		Payload: json.RawMessage(`{"stop":true}`), PublishedBy: "alice"}); err != nil {
		t.Fatal(err)
	}
	src := `import os, json, urllib.request
u = os.environ["` + workspace.LinkURLEnv + `"]
def call(method, path, body=None):
    req = urllib.request.Request(u + path, data=body, method=method)
    try:
        with urllib.request.urlopen(req) as r:
            return r.status, r.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()
print("publish", *call("POST", "/publish/done", b'{"ok":true}'), flush=True)
print("refused", *call("POST", "/publish/control", b'{}'), flush=True)
code, body = call("GET", "/read/control?wait_s=5")
print("read", code, body, flush=True)
cursor = json.loads(body)["cursor"]
print("ack", *call("POST", "/ack/control", json.dumps({"cursor": cursor}).encode()), flush=True)
print("again", *call("GET", "/read/control"), flush=True)
`
	if err := os.WriteFile(filepath.Join(g.w.opt.Root, "ws_a", "app.py"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	a := g.op(t, "ws_a", workspace.OpServerStart, true, workspace.ServerStartArgs{Command: "python3 app.py; sleep 60"})
	if a.class != "" {
		t.Fatalf("start: %s %s", a.class, a.detail)
	}
	var info workspace.ServerInfo
	_ = json.Unmarshal(a.output, &info)
	var logs string
	waitFor(t, "the application's calls", func() bool {
		logs = serverLogsOf(t, g, "ws_a", info.Server)
		return strings.Contains(logs, "again ")
	})
	for _, want := range []string{"publish 202 {\"id\":", "refused 403 {\"detail\"", "wrong_direction", `read 200 {"cursor"`, `{"stop":true}`, "ack 200", `again 200 {"cursor"`, `"messages":[]`} {
		if !strings.Contains(logs, want) {
			t.Errorf("the application's log lacks %q:\n%s", want, logs)
		}
	}
	msgs, err := g.st.ChannelPeek(ctx, "acme", "_ws/ws_a/done", store.MemoryScopeTenant, "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || teststore.CanonicalJSON(msgs[0].Payload) != `{"ok":true}` || msgs[0].PublishedByUserID != wsspec.PublisherApp {
		t.Fatalf("_ws/ws_a/done holds %+v, want the application's one message", msgs)
	}
}

// Removing the workspace closes its link address, as it closes its update
// address.
func TestLink_RemovalClosesTheAddress(t *testing.T) {
	g := newLinkRig(t)
	u := g.linkURLOf(t, "ws_a")
	g.w.servers.Drop("ws_a")
	if resp, err := http.Get(u.String() + "/channels"); err == nil {
		resp.Body.Close()
		t.Errorf("a call after removal = %d, want the address closed", resp.StatusCode)
	}
	// A later unlinked exec finds nothing: the flag went with it.
	if got := g.execOutput(t, "ws_a", false, "printenv "+workspace.LinkURLEnv+" || echo none"); got != "none" {
		t.Errorf("after removal an exec found %q", got)
	}
}

// A command or a server goes by its own op's flag, never the workspace's as
// another op last set it: two ops built on either side of a declaration
// change each get what their own row said.
func TestLink_AProcessGoesByItsOwnOpsFlag(t *testing.T) {
	g := newLinkRig(t)
	g.w.servers.setLinked("ws_a", true)
	if got := g.w.linkEnv(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a"), false); got != nil {
		t.Errorf("an unlinked op in a workspace a cell marked linked got %v", got)
	}
	g.w.servers.setLinked("ws_a", false)
	if got := g.w.linkEnv(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a"), true); len(got) != 1 || !strings.HasPrefix(got[0], workspace.LinkURLEnv+"=http://127.0.0.1:") {
		t.Errorf("a linked op in a workspace no cell marked got %v", got)
	}
}

// A linked op on a workspace that is not on the worker is refused and
// leaves nothing behind: no flag, no address.
func TestLink_AnOpOnAMissingWorkspaceRecordsNothing(t *testing.T) {
	g := newLinkRig(t)
	for _, op := range []string{workspace.OpExec, workspace.OpServerStart, workspace.OpRunCell} {
		var args any = workspace.ExecArgs{Command: "true", TimeoutMS: 1000}
		switch op {
		case workspace.OpServerStart:
			args = workspace.ServerStartArgs{Command: "sleep 1"}
		case workspace.OpRunCell:
			args = workspace.RunCellArgs{Kernel: kernel.Python, Code: "1", TimeoutMS: 1000, GraceMS: 1000}
		}
		if a := g.op(t, "ws_gone", op, true, args); a.class != workspace.ClassNotFound {
			t.Errorf("%s on a missing workspace: %q %s", op, a.class, a.detail)
		}
	}
	g.w.servers.mu.Lock()
	defer g.w.servers.mu.Unlock()
	if g.w.servers.linked["ws_gone"] || g.w.servers.links["ws_gone"] != nil {
		t.Fatal("an op on a missing workspace left a link flag or address")
	}
}

// Once the worker's servers are closed no link address is made, and no flag
// is recorded: a late op opens no listener after shutdown.
func TestLink_NoAddressAfterClose(t *testing.T) {
	g := newLinkRig(t)
	g.w.servers.Close()
	g.w.servers.setLinked("ws_a", true)
	if _, err := g.w.linkURL(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a")); err == nil {
		t.Fatal("linkURL made an address after Close")
	}
	if got := g.w.linkEnv(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a"), true); got != nil {
		t.Fatalf("a linked process after Close got %v", got)
	}
	g.w.servers.mu.Lock()
	defer g.w.servers.mu.Unlock()
	if g.w.servers.linked != nil || g.w.servers.links != nil {
		t.Fatalf("Close's maps were made again: linked %v links %v", g.w.servers.linked, g.w.servers.links)
	}
}

// TestLink_AReadQueryValueIsBoundedBeforeItIsNarrowed pins the read query's
// parse: a value past its bound, past 32 bits, negative or not a number is
// refused, so nothing reaches the link start's uint32 fields truncated.
func TestLink_AReadQueryValueIsBoundedBeforeItIsNarrowed(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want uint32
		ok   bool
	}{
		{"", 0, true},
		{"0", 0, true},
		{"16", 16, true},
		{"17", 0, false},
		{"4294967297", 0, false}, // 2^32+1 would narrow to 1
		{"18446744073709551617", 0, false},
		{"-1", 0, false},
		{"x", 0, false},
	} {
		got, ok := queryInt(tc.in, 16)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("queryInt(%q, 16) = %d, %v; want %d, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

// updatePostTo starts a server in id, linked or not as its op says, and
// posts body to the update address the workspace's servers find.
func (g *linkRig) updatePostTo(t *testing.T, id string, linked bool, body string) (int, string) {
	t.Helper()
	if a := g.op(t, id, workspace.OpServerStart, linked, workspace.ServerStartArgs{Command: "sleep 60"}); a.class != "" {
		t.Fatalf("start: %s %s", a.class, a.detail)
	}
	u, err := g.w.updateURL(context.Background(), id, filepath.Join(g.w.opt.Root, id))
	if err != nil {
		t.Fatal(err)
	}
	return post(t, u, []byte(body))
}

func (g *linkRig) channelHolds(t *testing.T, id, name string) []string {
	t.Helper()
	msgs, err := g.st.ChannelPeek(context.Background(), "acme", wsspec.StoredName(id, name), store.MemoryScopeTenant, "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range msgs {
		if m.PublishedByUserID != wsspec.PublisherApp {
			t.Errorf("%s/%s holds a message published by %q", id, name, m.PublishedByUserID)
		}
		out = append(out, teststore.CanonicalJSON(m.Payload))
	}
	return out
}

// In a linked workspace a post to the update address is a publish on its
// declared update channel (RFC HL D9, plan B12), as the application, under
// the channel's checks; await gets nothing of it.
func TestLinkUpdate_ALinkedPostPublishesOnTheUpdateChannel(t *testing.T) {
	g := newLinkRig(t)
	code, body := g.updatePostTo(t, "ws_a", true, `{"clicked":"ok"}`)
	if code != http.StatusAccepted || !strings.Contains(body, `"id"`) {
		t.Fatalf("a linked post = %d %q, want 202 with the message id", code, body)
	}
	if got := g.channelHolds(t, "ws_a", wsspec.UpdateChannel); len(got) != 1 || got[0] != `{"clicked":"ok"}` {
		t.Fatalf("_ws/ws_a/update holds %q, want the post", got)
	}
	if a := awaitUpdate(t, g.w, "ws_a", 200*time.Millisecond); !a.TimedOut {
		t.Errorf("await took a post the channel took: %+v", a)
	}
	// The channel's checks hold, and the refusal is the core's.
	u, err := g.w.updateURL(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a"))
	if err != nil {
		t.Fatal(err)
	}
	if code, body := post(t, u, []byte("not json")); code != http.StatusUnprocessableEntity || !strings.Contains(body, "invalid_message") {
		t.Errorf("a non-JSON linked post = %d %q, want 422 invalid_message", code, body)
	}
	if got := g.channelHolds(t, "ws_a", wsspec.UpdateChannel); len(got) != 1 {
		t.Errorf("a refused post was published: %q", got)
	}
}

// Where the core says the workspace has no update channel to publish on, a
// post is queued for await as before the link: a workspace that declares
// channels but not update, one that declares none, and a workspace whose
// latest server start was not linked.
func TestLinkUpdate_WithoutAnUpdateChannelAPostGoesToAwait(t *testing.T) {
	for _, c := range []struct {
		name, id string
		linked   bool
	}{
		{"declares no update channel", "ws_c", true},
		{"declares no channels", "ws_b", true},
		{"the latest start was unlinked", "ws_a", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newLinkRig(t)
			if code, body := g.updatePostTo(t, c.id, c.linked, "as before"); code != http.StatusAccepted || body != "" {
				t.Fatalf("post = %d %q, want a bare 202", code, body)
			}
			if a := awaitUpdate(t, g.w, c.id, 5*time.Second); updateText(a) != "as before" {
				t.Fatalf("await = %+v, want the post", a)
			}
			if got := g.channelHolds(t, c.id, wsspec.UpdateChannel); len(got) != 0 {
				t.Errorf("the update channel holds %q", got)
			}
		})
	}
}

// Whenever the core does not take a linked post it is queued for await as
// before the link (owner ruling, 2026-12-03): here the core cannot be
// reached at all. The inbox keeps its own bound: once full, 429.
func TestLinkUpdate_ALinkedPostTheCoreCannotReachIsQueued(t *testing.T) {
	w, _ := newTestWorker(t)
	t.Cleanup(w.servers.Close)
	b := w.servers.inboxFor("ws1")
	b.setLinked(true)
	if rep := w.deliverUpdate(context.Background(), "ws1", b, []byte(`{"n":0}`)); rep.code != http.StatusAccepted {
		t.Fatalf("a linked post with no runtime = %+v, want 202", rep)
	}
	if a := awaitUpdate(t, w, "ws1", time.Second); updateText(a) != `{"n":0}` {
		t.Fatalf("await = %+v, want the post", a)
	}
	for i := range workspace.MaxUpdates {
		if rep := w.deliverUpdate(context.Background(), "ws1", b, []byte("u")); rep.code != http.StatusAccepted {
			t.Fatalf("post %d = %+v", i, rep)
		}
	}
	if rep := w.deliverUpdate(context.Background(), "ws1", b, []byte("over")); rep.code != http.StatusTooManyRequests {
		t.Errorf("past the inbox's bound = %+v, want 429", rep)
	}
}

// A parked durable workspace's posts reach no channel (the core holds no
// ready row a run owns for it) and are queued for await.
func TestLinkUpdate_AParkedWorkspacesPostIsQueued(t *testing.T) {
	g := newLinkRig(t)
	if a := g.op(t, "ws_a", workspace.OpServerStart, true, workspace.ServerStartArgs{Command: "sleep 60"}); a.class != "" {
		t.Fatalf("start: %s %s", a.class, a.detail)
	}
	g.rows.mu.Lock()
	for i := range g.rows.rows {
		if g.rows.rows[i].ID == "ws_a" {
			g.rows.rows[i].OwnerKind = store.WorkspaceOwnerParked
			g.rows.rows[i].OwnerRunID = store.WorkspaceParkedKey("ws_a")
		}
	}
	g.rows.mu.Unlock()
	u, err := g.w.updateURL(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a"))
	if err != nil {
		t.Fatal(err)
	}
	if code, body := post(t, u, []byte(`{"parked":true}`)); code != http.StatusAccepted || body != "" {
		t.Fatalf("a parked workspace's post = %d %q, want a bare 202", code, body)
	}
	if a := awaitUpdate(t, g.w, "ws_a", 5*time.Second); updateText(a) != `{"parked":true}` {
		t.Fatalf("await = %+v, want the post", a)
	}
	if got := g.channelHolds(t, "ws_a", wsspec.UpdateChannel); len(got) != 0 {
		t.Errorf("the update channel holds %q", got)
	}
}

// Through the container engine's update relay (run here as a host process)
// a linked post publishes too; a refusal reaches the application as 429,
// the only refusal the relay can say.
func TestLinkUpdate_TheContainerRelayCarriesALinkedPost(t *testing.T) {
	requirePython(t)
	g := newLinkRig(t)
	g.w.opt.Engine = workspace.EngineContainer
	if code, _ := g.updatePostTo(t, "ws_a", true, `{"n":1}`); code != http.StatusAccepted {
		t.Fatalf("a linked post through the relay = %d, want 202", code)
	}
	if got := g.channelHolds(t, "ws_a", wsspec.UpdateChannel); len(got) != 1 || got[0] != `{"n":1}` {
		t.Fatalf("_ws/ws_a/update holds %q, want the post", got)
	}
	u, err := g.w.updateURL(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a"))
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := post(t, u, []byte("not json")); code != http.StatusTooManyRequests {
		t.Errorf("a refused linked post through the relay = %d, want 429", code)
	}
	if a := awaitUpdate(t, g.w, "ws_a", 200*time.Millisecond); !a.TimedOut {
		t.Errorf("await took a linked post: %+v", a)
	}
}

// On the host engine a linked process finds loomlink first on its PATH and
// reaches its workspace's channels with it; an unlinked one finds no
// loomlink of the worker's.
func TestLink_ALinkedProcessRunsLoomlinkFromItsPath(t *testing.T) {
	requirePython(t)
	g := newLinkRig(t)
	if got := g.execOutput(t, "ws_a", true, `loomlink publish done '{"via":"loomlink"}' && echo ok`); !strings.HasSuffix(got, "ok") {
		t.Fatalf("loomlink publish: %q", got)
	}
	if got := g.channelHolds(t, "ws_a", "done"); len(got) != 1 || got[0] != `{"via":"loomlink"}` {
		t.Fatalf("_ws/ws_a/done holds %q", got)
	}
	if got := g.execOutput(t, "ws_a", true, "loomlink channels"); !strings.Contains(got, `"control"`) {
		t.Errorf("loomlink channels: %q", got)
	}
	// A kernel started by a linked cell finds it too.
	a := g.op(t, "ws_a", workspace.OpRunCell, true, workspace.RunCellArgs{Kernel: kernel.Python, Code: "import shutil\nshutil.which('loomlink') is not None", TimeoutMS: 10_000, GraceMS: 2_000})
	if a.class != "" || !strings.Contains(string(a.output), "True") {
		t.Errorf("a linked kernel's PATH: %s %s %s", a.class, a.detail, a.output)
	}
	got := g.execOutput(t, "ws_b", false, `command -v loomlink || echo none`)
	if strings.HasPrefix(got, g.w.opt.Root) {
		t.Errorf("an unlinked exec found the worker's loomlink at %q", got)
	}
}
