package worker

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workerlink"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/kernel"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// RFC IO PR4: a workspace program's app address on the worker.

// apiRig is a personal host worker of acme's alice attached to one
// dispatcher per replica, each answering Api streams with answer (the host
// engine allowed: a personal worker serves one person), holding ws_a and
// ws_b of run-a and run-b.
type apiRig struct {
	w *worker
	// cores are the dispatchers by replica id.
	cores map[string]*dispatch.Dispatcher
	mu    sync.Mutex
	// seen are the calls each replica was asked, in order.
	seen   map[string][]dispatch.ApiCall
	rows   map[string][]string
	answer func(replica string, row store.WorkspaceRow, c dispatch.ApiCall) dispatch.ApiAnswer
}

func newApiRig(t *testing.T, replicas ...string) *apiRig {
	t.Helper()
	g := &apiRig{cores: map[string]*dispatch.Dispatcher{}, seen: map[string][]dispatch.ApiCall{}, rows: map[string][]string{}}
	g.answer = func(string, store.WorkspaceRow, dispatch.ApiCall) dispatch.ApiAnswer {
		return dispatch.ApiAnswer{Status: http.StatusOK, Body: []byte(`{"result":"ok","is_error":false}`)}
	}
	sum := sha256.Sum256([]byte("alice"))
	workerID := "user:acme/" + hex.EncodeToString(sum[:])[:16] + "/w1"
	rows := &rowStore{rows: []store.WorkspaceRow{
		{ID: "ws_a", TenantID: "acme", UserID: "alice", WorkerID: workerID, OwnerRunID: "run-a", State: store.WorkspaceReady},
		{ID: "ws_b", TenantID: "acme", UserID: "alice", WorkerID: workerID, OwnerRunID: "run-b", State: store.WorkspaceReady},
	}}
	root := t.TempDir()
	for _, id := range []string{"ws_a", "ws_b"} {
		if err := os.Mkdir(filepath.Join(root, id), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	w := &worker{opt: Options{Token: linkWorkerToken, ID: "w1", Root: root, Engine: workspace.EngineHost, Capacity: 4, IdleStreams: 1},
		log: slog.Default(), engine: &engine.Host{}}
	w.kernels = kernel.NewManager(kernel.Options{Engine: w.engine, DriverDir: filepath.Join(root, driversDir), MarkDir: root, EnvFor: w.kernelLinkEnv, PathFor: w.kernelLinkPath})
	g.w = w
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait(); w.servers.Close(); w.kernels.Close() })
	for _, replica := range replicas {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		d := dispatch.New(dispatch.Options{ReplicaID: replica, PersonalWorkers: func() bool { return true }})
		d.Activate(rows, func(_ context.Context, bearer string) (auth.Principal, bool) {
			if bearer != linkWorkerToken {
				return auth.Principal{}, false
			}
			return auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeWorkersAttach}, TokenDefID: "def-w",
				Restrictions: auth.Restrictions{WorkerPersonal: true}}, true
		})
		d.SetApi(func(_ context.Context, row store.WorkspaceRow, c dispatch.ApiCall) dispatch.ApiAnswer {
			g.mu.Lock()
			g.seen[replica] = append(g.seen[replica], c)
			g.rows[replica] = append(g.rows[replica], row.ID)
			answer := g.answer
			g.mu.Unlock()
			return answer(replica, row, c)
		}, func() bool { return true })
		go func() { _ = d.Serve(l) }()
		t.Cleanup(d.Stop)
		conn, err := grpc.NewClient(l.Addr().String(), append(workerlink.DialOptions(), grpc.WithTransportCredentials(insecure.NewCredentials()))...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		g.cores[replica] = d
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = w.session(ctx, conn, slog.Default())
		}()
		deadline := time.Now().Add(10 * time.Second)
		for w.links.onReplica(replica) == nil || len(d.Workers()) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("the worker did not attach to %s", replica)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	return g
}

func (g *apiRig) setAnswer(f func(replica string, row store.WorkspaceRow, c dispatch.ApiCall) dispatch.ApiAnswer) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.answer = f
}

func (g *apiRig) calls(replica string) []dispatch.ApiCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]dispatch.ApiCall(nil), g.seen[replica]...)
}

// execOutput runs command in id as an op with OpStart.api set to api.
func (g *apiRig) execOutput(t *testing.T, id string, api bool, command string) string {
	t.Helper()
	raw, _ := json.Marshal(workspace.ExecArgs{Command: command, TimeoutMS: 10_000})
	a := g.w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: id, Op: workspace.OpExec, Args: raw, Api: api}, nil)
	if a.class != "" {
		t.Fatalf("exec: %s %s", a.class, a.detail)
	}
	var ans workspace.ExecAnswer
	if err := json.Unmarshal(a.output, &ans); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(ans.Output)
}

// apiURLOf is the address an api exec of id finds.
func (g *apiRig) apiURLOf(t *testing.T, id string) *url.URL {
	t.Helper()
	raw := g.execOutput(t, id, true, "printenv "+workspace.ApiURLEnv)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || len(strings.Trim(u.Path, "/")) < 64 {
		t.Fatalf("app url %q: want http://127.0.0.1:<port>/<256-bit secret>", raw)
	}
	return u
}

func apiDo(t *testing.T, method, u, host string, body []byte) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, u, bytes.NewReader(body))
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
	return resp.StatusCode, resp.Header, string(b)
}

// Only a process whose op carried OpStart.api finds LOOMCYCLE_API_URL: an
// exec without the flag finds none, and the link's address is never the
// app's.
func TestApi_OnlyAnApiOpsProcessFindsTheAddress(t *testing.T) {
	g := newApiRig(t, "r1")
	u := g.apiURLOf(t, "ws_a")
	if got := g.execOutput(t, "ws_a", false, "printenv "+workspace.ApiURLEnv+" || echo none"); got != "none" {
		t.Errorf("an exec without the flag found %q", got)
	}
	if again := g.apiURLOf(t, "ws_a"); again.String() != u.String() {
		t.Errorf("a second api exec found %s, want the same %s", again, u)
	}
	if other := g.apiURLOf(t, "ws_b"); other.String() == u.String() || other.Path == u.Path {
		t.Errorf("ws_b's address %s shares ws_a's", other)
	}
	if l, err := g.w.linkURL(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a")); err != nil || l == u.String() {
		t.Errorf("the link's address %q, %v is the app's", l, err)
	}
}

// The address answers only its own Host and secret: a wrong secret, a
// shortened one, none, and another Host (a rebound DNS name) are a bare 404
// that names nothing, and the core is never asked.
func TestApi_WrongSecretOrHostIsABare404(t *testing.T) {
	g := newApiRig(t, "r1")
	u := g.apiURLOf(t, "ws_a")
	secret := strings.Trim(u.Path, "/")
	for name, c := range map[string]struct{ url, host string }{
		"wrong secret": {"http://" + u.Host + "/" + strings.Repeat("0", len(secret)) + "/v1/self", ""},
		"short secret": {"http://" + u.Host + "/" + secret[:10] + "/v1/self", ""},
		"no secret":    {"http://" + u.Host + "/v1/self", ""},
		"another host": {u.String() + "/v1/self", "evil.example:" + u.Port()},
	} {
		if code, _, body := apiDo(t, http.MethodGet, c.url, c.host, nil); code != http.StatusNotFound || body != "" {
			t.Errorf("%s: %d %q, want a bare 404", name, code, body)
		}
	}
	if n := len(g.calls("r1")); n != 0 {
		t.Fatalf("the core was asked %d refused calls", n)
	}
	if code, _, body := apiDo(t, http.MethodGet, u.String()+"/v1/self", "", nil); code != http.StatusOK || !strings.Contains(body, `"ok"`) {
		t.Fatalf("self = %d %s", code, body)
	}
}

// A call reaches the core as the workspace it arrived on, with its body
// whole; the core's status, Retry-After and body come back as they are. A
// path or method the address does not take is refused on the worker.
func TestApi_ACallReachesTheCoreAndItsAnswerComesBack(t *testing.T) {
	g := newApiRig(t, "r1")
	u := g.apiURLOf(t, "ws_b")
	g.setAnswer(func(_ string, row store.WorkspaceRow, c dispatch.ApiCall) dispatch.ApiAnswer {
		return dispatch.ApiAnswer{Status: http.StatusTooManyRequests, RetryAfter: 1, Body: []byte(`{"error":"rate_limited","detail":"x"}`)}
	})
	body := []byte(`{"tool":"Path","input":{"op":"ls"}}`)
	code, h, got := apiDo(t, http.MethodPost, u.String()+"/v1/call", "", body)
	if code != http.StatusTooManyRequests || h.Get("Retry-After") != "1" || got != `{"error":"rate_limited","detail":"x"}` {
		t.Fatalf("a call = %d %v %s", code, h, got)
	}
	calls := g.calls("r1")
	if len(calls) != 1 || calls[0].Call != workspace.ApiCallCall || string(calls[0].Body) != string(body) || g.rows["r1"][0] != "ws_b" {
		t.Fatalf("the core was asked %+v for %v", calls, g.rows["r1"])
	}
	for name, c := range map[string]struct {
		method, path string
		want         int
	}{
		"unknown path":  {http.MethodGet, "/v1/runs", http.StatusNotFound},
		"get call":      {http.MethodGet, "/v1/call", http.StatusMethodNotAllowed},
		"post self":     {http.MethodPost, "/v1/self", http.StatusMethodNotAllowed},
		"traverse path": {http.MethodGet, "/v1/self/../call", http.StatusNotFound},
	} {
		if code, _, _ := apiDo(t, c.method, u.String()+c.path, "", nil); code != c.want {
			t.Errorf("%s: %d, want %d", name, code, c.want)
		}
	}
	if n := len(g.calls("r1")); n != 1 {
		t.Errorf("the core was asked %d calls, want only the one", n)
	}
	big := bytes.Repeat([]byte("x"), workspace.ApiMaxRequestBytes+1)
	if code, _, _ := apiDo(t, http.MethodPost, u.String()+"/v1/call", "", big); code != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversize request: %d, want 413", code)
	}
}

// A core that does not run the call's run names the replica that does, and
// the worker sends the call once more, on its connection to that replica
// (RFC IO Q-A). A second redirect, one naming the replica that sent it, or
// one naming a replica the worker is not attached to, is answered
// run_not_live: the worker never sends a call a third time.
func TestApi_WrongReplicaIsRedirectedOnce(t *testing.T) {
	g := newApiRig(t, "r1", "r2")
	u := g.apiURLOf(t, "ws_a")
	_, first := g.w.links.pickWithReplica()
	second := map[string]string{"r1": "r2", "r2": "r1"}[first]

	g.setAnswer(func(replica string, _ store.WorkspaceRow, _ dispatch.ApiCall) dispatch.ApiAnswer {
		if replica == first {
			return dispatch.ApiAnswer{WrongReplica: second}
		}
		return dispatch.ApiAnswer{Status: http.StatusOK, Body: []byte(`{"from":"` + replica + `"}`)}
	})
	code, _, body := apiDo(t, http.MethodPost, u.String()+"/v1/call", "", []byte(`{"tool":"Path","input":{}}`))
	if code != http.StatusOK || body != `{"from":"`+second+`"}` {
		t.Fatalf("a redirected call = %d %s, want 200 from %s", code, body, second)
	}
	if a, b := len(g.calls(first)), len(g.calls(second)); a != 1 || b != 1 {
		t.Fatalf("calls: %s %d, %s %d; want one each", first, a, second, b)
	}
	if got := string(g.calls(second)[0].Body); got != `{"tool":"Path","input":{}}` {
		t.Errorf("the redirected call carried %q", got)
	}

	for name, redirect := range map[string]func(replica string) string{
		"ping-pong":       otherReplica,
		"names itself":    func(replica string) string { return replica },
		"unknown replica": func(string) string { return "r9" },
	} {
		before := len(g.calls("r1")) + len(g.calls("r2"))
		g.setAnswer(func(replica string, _ store.WorkspaceRow, _ dispatch.ApiCall) dispatch.ApiAnswer {
			return dispatch.ApiAnswer{WrongReplica: redirect(replica)}
		})
		code, _, body := apiDo(t, http.MethodGet, u.String()+"/v1/self", "", nil)
		if code != http.StatusServiceUnavailable || !strings.Contains(body, "run_not_live") {
			t.Errorf("%s: %d %s, want 503 run_not_live", name, code, body)
		}
		if n := len(g.calls("r1")) + len(g.calls("r2")) - before; n > 2 {
			t.Errorf("%s: the call was sent %d times, at most twice", name, n)
		}
	}
}

// otherReplica is the other of the rig's two replicas.
func otherReplica(replica string) string {
	if replica == "r1" {
		return "r2"
	}
	return "r1"
}

// A durable workspace parked and reopened gets a new address: the old one
// answers nothing, and a process of the reopened workspace finds the new
// one. A removal closes it too.
func TestApi_ReopenedDurableWorkspaceGetsANewAddressAndTheOldIsDead(t *testing.T) {
	g := newApiRig(t, "r1")
	old := g.apiURLOf(t, "ws_a")
	if a := g.w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: "ws_a", Op: workspace.OpPark}, nil); a.class != "" {
		t.Fatalf("park: %s %s", a.class, a.detail)
	}
	cl := &http.Client{Timeout: 3 * time.Second}
	if resp, err := cl.Get(old.String() + "/v1/self"); err == nil {
		resp.Body.Close()
		t.Fatalf("the parked workspace's old address answered %d", resp.StatusCode)
	}
	reopened := g.apiURLOf(t, "ws_a")
	if reopened.Path == old.Path {
		t.Fatalf("the reopened workspace kept its secret %s", old.Path)
	}
	if resp, err := cl.Get(old.String() + "/v1/self"); err == nil {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("the old address answered %d after the reopen", resp.StatusCode)
		}
	}
	if code, _, _ := apiDo(t, http.MethodGet, reopened.String()+"/v1/self", "", nil); code != http.StatusOK {
		t.Fatalf("the new address = %d", code)
	}
	g.w.servers.Drop("ws_a")
	if resp, err := cl.Get(reopened.String() + "/v1/self"); err == nil {
		resp.Body.Close()
		t.Errorf("an address after removal answered %d", resp.StatusCode)
	}
}

// A kernel started by a cell whose op carried the flag finds the address.
func TestApi_AnApiCellsKernelFindsTheAddress(t *testing.T) {
	requirePython(t)
	g := newApiRig(t, "r1")
	u := g.apiURLOf(t, "ws_a")
	raw, _ := json.Marshal(workspace.RunCellArgs{Kernel: kernel.Python, Code: "import os\nos.environ.get('" + workspace.ApiURLEnv + "')", TimeoutMS: 10_000, GraceMS: 2_000})
	a := g.w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: "ws_a", Op: workspace.OpRunCell, Args: raw, Api: true}, nil)
	if a.class != "" {
		t.Fatalf("run_cell: %s %s", a.class, a.detail)
	}
	if !strings.Contains(string(a.output), u.String()) {
		t.Fatalf("the kernel's variable: %s, want %s", a.output, u)
	}
}

// The round trip of a small call, program to core and back, on the host
// engine: p50 over 100 calls (within the address's per-second bound),
// reported, and held under 20 ms unless
// LOOMCYCLE_TEST_SKIP_TIMING is set.
func TestApi_RoundTripP50(t *testing.T) {
	g := newApiRig(t, "r1")
	u := g.apiURLOf(t, "ws_a").String() + "/v1/call"
	body := []byte(`{"tool":"Path","input":{"op":"ls"}}`)
	cl := &http.Client{Timeout: 5 * time.Second}
	var took []time.Duration
	for range 100 {
		start := time.Now()
		resp, err := cl.Post(u, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("a call = %d", resp.StatusCode)
		}
		took = append(took, time.Since(start))
	}
	sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
	p50, p99 := took[len(took)/2], took[len(took)*99/100]
	t.Logf("app address round trip: p50 %v, p99 %v", p50, p99)
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && p50 > 20*time.Millisecond {
		t.Errorf("p50 %v, want under 20ms", p50)
	}
}

// In a container session a process whose op carried the flag reaches the
// app address through the session's own relay (its own instance and secret,
// not the link's); the address from the worker's host reaches nothing.
func TestApi_AContainerSessionReachesTheAddressThroughItsRelay(t *testing.T) {
	cli, image := requireRelayImage(t)
	g := newApiRig(t, "r1")
	c, err := engine.NewContainer(engine.ContainerOptions{
		CLI: cli, Image: image, User: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), WorkerKey: engine.WorkerKey(t.Name(), g.w.opt.Root),
		MemoryMB: 256, Pids: 128, TmpMB: 16,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	g.w.engine, g.w.opt.Engine = c, workspace.EngineContainer
	script := `import json, os, urllib.request
u = os.environ["` + workspace.ApiURLEnv + `"]
r = urllib.request.urlopen(urllib.request.Request(u + "/v1/call", data=json.dumps({"tool": "Path", "input": {}}).encode(), method="POST"), timeout=10)
print(r.status, r.read().decode())`
	got := g.execOutput(t, "ws_a", true, "python3 -c '"+script+"'")
	if !strings.HasPrefix(got, "200 ") || !strings.Contains(got, `"result":"ok"`) {
		t.Fatalf("a call from the session: %q", got)
	}
	if calls := g.calls("r1"); len(calls) != 1 || string(calls[0].Body) != `{"tool": "Path", "input": {}}` {
		t.Fatalf("the core was asked %+v", calls)
	}
	raw, err := g.w.apiURL(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a"))
	if err != nil {
		t.Fatal(err)
	}
	link, err := g.w.linkURL(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a"))
	if err == nil && link == raw {
		t.Errorf("the session's app address is its link's")
	}
	cl := &http.Client{Timeout: 3 * time.Second}
	if resp, err := cl.Get(raw + "/v1/self"); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("the worker's host reached the session's app address (%d)", resp.StatusCode)
		}
	}
}

// A workspace whose flag goes off (its next cell's op carried no api: the
// run lost its grant, or the switch went off) loses its address at once: a
// kernel started with it holds only a dead URL, and the next process given
// an address finds a new secret.
func TestApi_FlagGoingOffDropsTheAddressAKernelHeld(t *testing.T) {
	g := newApiRig(t, "r1")
	g.w.servers.setAPI("ws_a", true)
	old := g.apiURLOf(t, "ws_a")
	if code, _, _ := apiDo(t, http.MethodGet, old.String()+"/v1/self", "", nil); code != http.StatusOK {
		t.Fatalf("the address before = %d", code)
	}
	g.w.servers.setAPI("ws_a", false)
	cl := &http.Client{Timeout: 3 * time.Second}
	if resp, err := cl.Get(old.String() + "/v1/self"); err == nil {
		resp.Body.Close()
		t.Fatalf("the address after the flag went off answered %d", resp.StatusCode)
	}
	if n := len(g.calls("r1")); n != 1 {
		t.Errorf("the core was asked %d calls, want only the one before", n)
	}
	if again := g.apiURLOf(t, "ws_a"); again.Path == old.Path {
		t.Fatalf("a new address kept the old secret %s", old.Path)
	}
	// Turning it on again keeps the address a live process holds.
	cur := g.apiURLOf(t, "ws_a")
	g.w.servers.setAPI("ws_a", true)
	if code, _, _ := apiDo(t, http.MethodGet, cur.String()+"/v1/self", "", nil); code != http.StatusOK {
		t.Errorf("the flag staying on cut the address: %d", code)
	}
}

// End to end through a kernel: a cell with the flag gives the kernel the
// address; a later cell without it leaves the kernel's URL dead.
func TestApi_AKernelsAddressDiesWhenItsCellDropsTheFlag(t *testing.T) {
	requirePython(t)
	g := newApiRig(t, "r1")
	cell := func(api bool, code string) string {
		raw, _ := json.Marshal(workspace.RunCellArgs{Kernel: kernel.Python, Code: code, TimeoutMS: 10_000, GraceMS: 2_000})
		a := g.w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: "ws_a", Op: workspace.OpRunCell, Args: raw, Api: api}, nil)
		if a.class != "" {
			t.Fatalf("run_cell: %s %s", a.class, a.detail)
		}
		return string(a.output)
	}
	call := "import os, urllib.request\ntry:\n    r = urllib.request.urlopen(os.environ['" + workspace.ApiURLEnv + "'] + '/v1/self', timeout=3).status\nexcept Exception as e:\n    r = 'dead'\nr"
	if out := cell(true, call); !strings.Contains(out, "200") {
		t.Fatalf("the kernel's call with the flag: %s", out)
	}
	if out := cell(false, call); !strings.Contains(out, "dead") {
		t.Fatalf("the kernel's call after a cell without the flag: %s, want its address dead", out)
	}
}

// A call the core has not answered within the worker's wait is cancelled on
// the core and answered 504, on the host address and through a relay alike:
// nobody waits for it, so it does not run on.
func TestApi_ACallPastTheWaitIsCancelledOnTheCore(t *testing.T) {
	for _, relay := range []bool{false, true} {
		g := newApiRig(t, "r1")
		if relay {
			requirePython(t)
			// The relay script on the host engine, as the link's relay tests
			// run it.
			g.w.opt.Engine = workspace.EngineContainer
		}
		g.w.apiWaitForTest = 300 * time.Millisecond
		cancelled := make(chan struct{}, 1)
		u, err := g.w.apiURL(context.Background(), "ws_a", filepath.Join(g.w.opt.Root, "ws_a"))
		if err != nil {
			t.Fatal(err)
		}
		g.cores["r1"].SetApi(func(ctx context.Context, _ store.WorkspaceRow, _ dispatch.ApiCall) dispatch.ApiAnswer {
			<-ctx.Done()
			cancelled <- struct{}{}
			return dispatch.ApiAnswer{Status: http.StatusOK}
		}, func() bool { return true })
		start := time.Now()
		code, _, body := apiDo(t, http.MethodPost, u+"/v1/call", "", []byte(`{"tool":"Path","input":{}}`))
		if code != http.StatusGatewayTimeout || !strings.Contains(body, "cancelled") {
			t.Fatalf("relay %v: a call past the wait = %d %s", relay, code, body)
		}
		select {
		case <-cancelled:
		case <-time.After(5 * time.Second):
			t.Fatalf("relay %v: the core's call was not cancelled", relay)
		}
		if took := time.Since(start); os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && took > 5*time.Second {
			t.Errorf("relay %v: answered after %v", relay, took)
		}
	}
}

// A call the relay stops waiting for is cancelled on the worker: the
// relay's "C" frame names it, and the handler's ctx ends.
func TestServeRelay_ACancelFrameCancelsItsCall(t *testing.T) {
	toWorker, relayOut := io.Pipe()
	workerOut, fromWorker := io.Pipe()
	go func() { _, _ = io.Copy(io.Discard, workerOut) }()
	started, cancelled := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveRelay(toWorker, fromWorker, relayBounds{frame: 1 << 20, answer: 1 << 20, inFlight: 4, busy: apiBusy()},
			func(ctx context.Context, _ linkRelayCall) linkReply {
				close(started)
				<-ctx.Done()
				close(cancelled)
				return linkText(http.StatusGatewayTimeout, "unavailable", "cancelled")
			})
	}()
	frame := func(kind byte, id uint32, body []byte) []byte {
		h := []byte{kind, 0, 0, 0, 0, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(h[1:5], id)
		binary.BigEndian.PutUint32(h[5:9], uint32(len(body)))
		return append(h, body...)
	}
	q, _ := json.Marshal(linkRelayCall{Method: http.MethodPost, Path: "v1/call"})
	if _, err := relayOut.Write(frame('Q', 7, q)); err != nil {
		t.Fatal(err)
	}
	<-started
	// A cancel for another id cancels nothing.
	if _, err := relayOut.Write(frame('C', 8, nil)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
		t.Fatal("a cancel for another call cancelled this one")
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := relayOut.Write(frame('C', 7, nil)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay's cancel did not reach the call")
	}
	_ = relayOut.Close()
	<-done
}

// The relay script waits the seconds its argv names, then answers 504 and
// tells the worker the call it gave up on.
func TestRelayScript_GivesUpAtItsWaitAndSendsACancel(t *testing.T) {
	requirePython(t)
	cmd := exec.Command("python3", "-I", "-c", linkRelaySource, "1024", "2", "1024", "app address", "1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	r := bufio.NewReader(stdout)
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	port, secret, ok := parseLinkRelayReady(line)
	if !ok {
		t.Fatalf("ready line %q", line)
	}
	type reply struct {
		code int
		body string
	}
	got := make(chan reply, 1)
	go func() {
		resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/%s/v1/call", port, secret), "application/json", strings.NewReader(`{}`))
		if err != nil {
			got <- reply{}
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		got <- reply{resp.StatusCode, string(b)}
	}()
	var head [9]byte
	if _, err := io.ReadFull(r, head[:]); err != nil || head[0] != 'Q' {
		t.Fatalf("first frame %q, %v", head[:1], err)
	}
	id := binary.BigEndian.Uint32(head[1:5])
	if _, err := io.CopyN(io.Discard, r, int64(binary.BigEndian.Uint32(head[5:9]))); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := io.ReadFull(r, head[:]); err != nil || head[0] != 'C' || binary.BigEndian.Uint32(head[1:5]) != id || binary.BigEndian.Uint32(head[5:9]) != 0 {
		t.Fatalf("second frame %v, %v; want C for call %d", head, err, id)
	}
	if took := time.Since(start); os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && (took < 500*time.Millisecond || took > 3*time.Second) {
		t.Errorf("gave up after %v, want about the 1s its argv names", took)
	}
	if rep := <-got; rep.code != http.StatusGatewayTimeout {
		t.Fatalf("the program's answer = %d %s, want 504", rep.code, rep.body)
	}
}

// One address carries at most workspace.ApiMaxCallsPerS calls a second to
// the core, refused or not; the bucket refills at that rate.
func TestApi_AnAddressCarriesABoundedRateToTheCore(t *testing.T) {
	t0 := time.Unix(1000, 0)
	b := &apiBucket{tokens: workspace.ApiMaxCallsPerS, last: t0}
	for i := range workspace.ApiMaxCallsPerS {
		if !b.take(t0) {
			t.Fatalf("call %d refused within the bucket", i)
		}
	}
	if b.take(t0) {
		t.Fatal("a call past the bucket was carried")
	}
	if !b.take(t0.Add(2 * time.Second / workspace.ApiMaxCallsPerS)) {
		t.Fatal("the bucket did not refill")
	}
	g := newApiRig(t, "r1")
	u := g.apiURLOf(t, "ws_a")
	refused := 0
	for range workspace.ApiMaxCallsPerS + 40 {
		code, h, _ := apiDo(t, http.MethodGet, u.String()+"/v1/self", "", nil)
		if code == http.StatusTooManyRequests {
			refused++
			if h.Get("Retry-After") != "1" {
				t.Fatalf("a refusal without Retry-After: %v", h)
			}
		}
	}
	if n := len(g.calls("r1")); n+refused != workspace.ApiMaxCallsPerS+40 {
		t.Errorf("the core saw %d, refused %d", n, refused)
	}
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && refused == 0 {
		t.Error("a burst past the bucket was all carried")
	}
}

// pastDeadlineCtx is a context whose deadline has passed but which has not
// yet marked itself done, as gRPC's own timer can see it first.
type pastDeadlineCtx struct{ context.Context }

func (pastDeadlineCtx) Deadline() (time.Time, bool) { return time.Now().Add(-time.Millisecond), true }
func (pastDeadlineCtx) Err() error                  { return nil }

// A call failed by gRPC's deadline timer a moment before its context marks
// itself done still reads as a wait that ran out (504 cancelled, not 502).
func TestApiWaitRanOut_ReadsThePassedDeadlineBeforeTheContextIsDone(t *testing.T) {
	lost := status.Error(codes.Unavailable, "connection reset")
	if !apiWaitRanOut(pastDeadlineCtx{context.Background()}, lost) {
		t.Error("a passed deadline with ctx.Err() still nil did not read as run out")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if apiWaitRanOut(ctx, lost) {
		t.Error("a deadline an hour away read as run out")
	}
	if apiWaitRanOut(context.Background(), lost) {
		t.Error("a context with no deadline read as run out")
	}
}

// apiCutStream is an Api stream that answers a head, one body chunk, then
// fails, as a stream the deadline cuts after the core ran the call.
type apiCutStream struct {
	grpc.ClientStream
	sent int
	err  error
}

func (s *apiCutStream) Send(*workspacepb.ApiFromWorker) error { return nil }
func (s *apiCutStream) CloseSend() error                      { return nil }
func (s *apiCutStream) Recv() (*workspacepb.ApiToWorker, error) {
	s.sent++
	switch s.sent {
	case 1:
		return &workspacepb.ApiToWorker{Msg: &workspacepb.ApiToWorker_Head{Head: &workspacepb.ApiHead{Status: http.StatusOK}}}, nil
	case 2:
		return &workspacepb.ApiToWorker{Msg: &workspacepb.ApiToWorker_Body{Body: &workspacepb.Chunk{Data: []byte(`{"ok"`)}}}, nil
	}
	return nil, s.err
}

type apiCutClient struct {
	workspacepb.WorkspaceServiceClient
	err error
}

func (c apiCutClient) Api(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[workspacepb.ApiFromWorker, workspacepb.ApiToWorker], error) {
	return &apiCutStream{err: c.err}, nil
}

// An answer the deadline cuts after its head is a 502 "cut", not a failed
// call: the core already ran it, so apiCall must never read it as a 504
// "cancelled" that invites a retried write.
func TestApiOnce_AnAnswerCutAfterItsHeadIsNotAFailedCall(t *testing.T) {
	w := &worker{}
	ans, err := w.apiOnce(context.Background(), apiCutClient{err: status.Error(codes.DeadlineExceeded, "context deadline exceeded")}, "ws_a", workspace.ApiCallCall, []byte(`{}`))
	if err != nil {
		t.Fatalf("a cut answer came back as a failed call: %v", err)
	}
	if ans.reply.code != http.StatusBadGateway || !strings.Contains(string(ans.reply.body), "cut") {
		t.Fatalf("a cut answer = %d %s, want 502 cut", ans.reply.code, ans.reply.body)
	}
}

// brokenApiClient is a core whose Api streams all end with err.
type brokenApiClient struct {
	workspacepb.WorkspaceServiceClient
	err error
}

func (c brokenApiClient) Api(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[workspacepb.ApiFromWorker, workspacepb.ApiToWorker], error) {
	return nil, c.err
}

// A core whose clock runs a little fast ends the call at its own copy of the
// deadline while this worker has time left: that call ran out of time (504).
// The same cancel with much time left, or a lost connection just before the
// deadline, is a runtime that did not answer (502).
func TestApi_ACancelFromAFastCoreClockIsATimeout(t *testing.T) {
	reset := status.Error(codes.Canceled, "stream terminated by RST_STREAM with error code: CANCEL")
	near := apiDeadlineSlack - 100*time.Millisecond
	for name, c := range map[string]struct {
		err  error
		wait time.Duration
		want int
	}{
		"cancelled near the deadline": {reset, near, http.StatusGatewayTimeout},
		"deadline status near it":     {status.Error(codes.DeadlineExceeded, "context deadline exceeded"), near, http.StatusGatewayTimeout},
		"cancelled with time left":    {reset, apiAnswerWait, http.StatusBadGateway},
		"lost near the deadline":      {status.Error(codes.Unavailable, "connection reset"), near, http.StatusBadGateway},
	} {
		w := &worker{opt: Options{Token: linkWorkerToken, ID: "w1"}, log: slog.Default(), apiWaitForTest: c.wait}
		w.links.add(brokenApiClient{err: c.err}, "r1")
		if rep := w.apiCall(context.Background(), "ws_a", workspace.ApiCallSelf, nil); rep.code != c.want {
			t.Errorf("%s = %d %s, want %d", name, rep.code, rep.body, c.want)
		}
	}
}
