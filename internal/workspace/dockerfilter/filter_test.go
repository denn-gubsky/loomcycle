package dockerfilter

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
)

// The cases below port an operator's 121 checks of the filter they ran in
// front of a single-host deployment's daemon, against the fake daemon
// (fake_daemon_test.go), plus RFC HJ §3's pitfalls. Each refusal sends the
// forbidden request and sees the filter's own answer, with nothing of the
// request reaching the daemon.

const (
	testKey   = "k"
	testImage = "example/loomcycle-workspace:1.0"
	testUser  = "65532:65532"
)

type harness struct {
	t      *testing.T
	d      *fakeDaemon
	f      *Filter
	url    string
	addr   string
	root   string // the worker's root: ROOT/ws1, ROOT/evil -> /
	egress string // this worker's egress directory
	logs   *syncBuffer
	// seeded objects
	runtime, old, other *fakeObj
	runtimeExec         *fakeObj
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	d := newFakeDaemon(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, d: d, root: filepath.Join(base, "ws"), egress: filepath.Join(base, "eg", testKey), logs: &syncBuffer{}}
	for _, dir := range []string{filepath.Join(h.root, "ws1"), filepath.Join(h.root, ".loomcycle-mirrors", "0123456789abcdef0123456789abcdef", "objects"), h.egress} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"cargo-config.toml", "gateway.py"} {
		if err := os.WriteFile(filepath.Join(h.egress, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(h.egress, "bc937ad7fd7c3261"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(h.root, "evil")); err != nil {
		t.Fatal(err)
	}
	h.runtime = d.add(&d.cs, "c-runtime", fakeObj{Names: []string{"loomcycle-rt-1"}, Labels: map[string]string{}})
	h.old = d.add(&d.cs, "c-old", fakeObj{Names: []string{"loomws-k-old"}, Labels: map[string]string{engine.LabelWorker: testKey}})
	h.other = d.add(&d.cs, "c-other", fakeObj{Names: []string{"loomws-other-x"}, Labels: map[string]string{engine.LabelWorker: "other"}})
	d.add(&d.ns, "n-a", fakeObj{Names: []string{"loomws-k-ws1-net"}, Internal: true, Labels: map[string]string{engine.LabelWorker: testKey}})
	d.add(&d.ns, "n-db", fakeObj{Names: []string{"shared_db"}, Labels: map[string]string{}})
	d.add(&d.ns, "n-foreign", fakeObj{Names: []string{"loomws-k-foreign-net"}, Internal: true, Labels: map[string]string{}})
	// Labelled as this worker's but not internal: not a network a checked
	// create could have made.
	d.add(&d.ns, "n-ext", fakeObj{Names: []string{"loomws-k-ext-net"}, Labels: map[string]string{engine.LabelWorker: testKey}})
	h.runtimeExec = d.add(&d.es, "e-runtime", fakeObj{Names: []string{"e-runtime"}, Container: h.runtime.ID})
	f, err := New(Config{
		Scope: engine.DockerFilterScope{WorkerKey: testKey, Images: []string{testImage}, User: testUser, Runtime: "runc",
			BindRoots: []string{h.root, h.egress}},
		DaemonSocket: d.socket,
		Logger:       slog.New(slog.NewJSONHandler(h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	h.f = f
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	h.url = srv.URL
	h.addr = strings.TrimPrefix(srv.URL, "http://")
	return h
}

// fixture is a captured body (testdata) with this harness's values in.
func (h *harness) fixture(name string) []byte {
	h.t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		h.t.Fatal(err)
	}
	s := strings.NewReplacer("{{KEY}}", testKey, "{{USER}}", testUser, "{{IMAGE}}", testImage, "{{RUNTIME}}", "runc",
		"{{ROOT}}", h.root, "{{EGRESS}}", h.egress).Replace(string(b))
	// The harness's worker names a runtime; captures made without one get it
	// as the engine would pass it.
	if strings.HasPrefix(name, "create-") && !strings.Contains(s, `"Runtime"`) {
		s = strings.Replace(s, `"Init": true`, `"Init": true, "Runtime": "runc"`, 1)
	}
	return []byte(s)
}

// good is the engine's own session create (captured, egress on), changed by
// mod: top is the body, hc its HostConfig.
func (h *harness) good(mod func(top, hc map[string]any)) map[string]any {
	h.t.Helper()
	var top map[string]any
	if err := json.Unmarshal(h.fixture("create-session-egress"), &top); err != nil {
		h.t.Fatal(err)
	}
	if mod != nil {
		mod(top, top["HostConfig"].(map[string]any))
	}
	return top
}

type answer struct {
	status  int
	text    string
	reached bool
	seen    []string
}

var refNorm = regexp.MustCompile(`/(containers|exec|networks)/[^/ ?]+`)

func norm(s string) string { return refNorm.ReplaceAllString(s, "/$1/*") }

// call sends a client request (path without the version prefix) and reports
// whether the request itself reached the daemon.
func (h *harness) call(method, path string, body any) answer {
	h.t.Helper()
	return h.callAt(method, "/v"+engine.DockerAPIVersion+path, body)
}

func (h *harness) callAt(method, path string, body any) answer {
	h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	case string:
		rd = strings.NewReader(b)
	default:
		j, err := json.Marshal(b)
		if err != nil {
			h.t.Fatal(err)
		}
		rd = bytes.NewReader(j)
	}
	mark := h.d.mark()
	req, err := http.NewRequest(method, h.url+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("X-Test-Client", "1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	t, _ := io.ReadAll(resp.Body)
	seen := h.d.since(mark)
	want := method + " " + versionRE.ReplaceAllString(strings.SplitN(path, "?", 2)[0], "")
	a := answer{status: resp.StatusCode, text: string(t), seen: seen}
	for _, s := range seen {
		if norm(s) == norm(want) {
			a.reached = true
		}
	}
	return a
}

func (h *harness) passes(name string, a answer) {
	h.t.Helper()
	if a.status >= 400 || !a.reached {
		h.t.Errorf("%s: want it forwarded, got %d reached=%v %.200s", name, a.status, a.reached, a.text)
	}
}

// refused: the filter's own answer (a daemon error never says
// docker-filter:), naming the reason, and the request never reached the
// daemon.
func (h *harness) refused(name string, a answer, re string) {
	h.t.Helper()
	if a.status < 400 || !strings.Contains(a.text, "docker-filter:") || a.reached || (re != "" && !regexp.MustCompile(re).MatchString(a.text)) {
		h.t.Errorf("%s: want refused (%s), got %d reached=%v %.200s", name, re, a.status, a.reached, a.text)
	}
}

func (h *harness) id(a answer) string {
	h.t.Helper()
	var v struct{ Id string }
	if err := json.Unmarshal([]byte(a.text), &v); err != nil || !fullIDRE.MatchString(v.Id) {
		h.t.Fatalf("no Id in %q", a.text)
	}
	return v.Id
}

func labelFilter(l string) string {
	return url.QueryEscape(`{"label":{"` + l + `":true}}`)
}

// The engine's own requests pass, each reaching the daemon.
func TestFilter_TheEnginesRequestsPass(t *testing.T) {
	h := newHarness(t)
	h.passes("ping", h.callAt(http.MethodGet, "/_ping", nil))
	h.passes("HEAD ping", h.callAt(http.MethodHead, "/_ping", nil))
	h.passes("versioned ping", h.call(http.MethodGet, "/_ping", nil))
	h.passes("version", h.call(http.MethodGet, "/version", nil))
	h.passes("info", h.call(http.MethodGet, "/info", nil))
	r := h.call(http.MethodPost, "/containers/create?name=loomws-k-ws1", h.good(nil))
	h.passes("a hardened session create", r)
	sid := h.id(r)
	h.passes("a gateway create with an alias", h.call(http.MethodPost, "/containers/create?name=loomws-k-ws1-gw", h.fixture("create-gateway")))
	h.passes("a probe (network none, labelled)", h.call(http.MethodPost, "/containers/create?name=loomws-k-probe-1", h.fixture("create-probe")))
	h.passes("a plain session", h.call(http.MethodPost, "/containers/create?name=loomws-k-ws2", h.fixture("create-session")))
	h.passes("a git session", h.call(http.MethodPost, "/containers/create?name=loomws-k-ws3", h.fixture("create-session-git")))
	h.passes("start of its own container", h.call(http.MethodPost, "/containers/"+sid+"/start", nil))
	h.passes("inspect of its own container by name", h.call(http.MethodGet, "/containers/loomws-k-ws1/json", nil))
	h.passes("an old labelled container may be removed", h.call(http.MethodDelete, "/containers/loomws-k-old?force=1", nil))
	r = h.call(http.MethodPost, "/containers/"+sid+"/exec", h.fixture("exec-create"))
	h.passes("exec in its own container", r)
	eid := h.id(r)
	h.passes("an interactive exec", h.call(http.MethodPost, "/containers/"+sid+"/exec", h.fixture("exec-create-interactive")))
	h.passes("exec json of its own exec", h.call(http.MethodGet, "/exec/"+eid+"/json", nil))
	h.passes("list with the worker label filter", h.call(http.MethodGet, "/containers/json?all=1&filters="+labelFilter("loomcycle.workspace.worker=k"), nil))
	h.passes("network list with the label filter", h.call(http.MethodGet, "/networks?filters="+labelFilter("loomcycle.workspace.worker=k"), nil))
	h.passes("the engine's network create", h.call(http.MethodPost, "/networks/create", bytes.ReplaceAll(h.fixture("network-create"), []byte("ws1-net"), []byte("ws9-net"))))
	h.passes("removing its own network", h.call(http.MethodDelete, "/networks/loomws-k-ws9-net", nil))
	h.passes("inspect of its own network", h.call(http.MethodGet, "/networks/loomws-k-ws1-net", nil))
	h.passes("the session image may be inspected", h.call(http.MethodGet, "/images/"+testImage+"/json", nil))
	h.passes("the session image may be pulled", h.call(http.MethodPost, "/images/create?fromImage=example%2Floomcycle-workspace&tag=1.0", nil))
	h.passes("the session image by its docker.io name", h.call(http.MethodGet, "/images/docker.io/"+testImage+"/json", nil))
	h.passes("restart policy no", h.call(http.MethodPost, "/containers/create?name=loomws-k-r3", h.good(func(_, hc map[string]any) {
		hc["RestartPolicy"] = map[string]any{"Name": "no", "MaximumRetryCount": 0}
	})))
	h.passes("a network create with the default IPAM the CLI sends", h.call(http.MethodPost, "/networks/create", map[string]any{
		"Name": "loomws-k-s4", "Internal": true, "Labels": map[string]string{engine.LabelWorker: testKey}, "IPAM": map[string]any{"Driver": "default", "Options": map[string]string{}, "Config": []any{}},
	}))
	{
		r0 := h.call(http.MethodGet, "/containers/loomws-k-gone/json", nil)
		if r0.status != 404 || strings.TrimSpace(r0.text) != `{"message":"No such container: loomws-k-gone"}` || r0.reached {
			t.Errorf("a missing container: want the daemon's own 404 text, got %d %q reached=%v", r0.status, r0.text, r0.reached)
		}
	}
}

// RFC HJ §2.2: every way of weakening a create is refused.
func TestFilter_ACreateThatWeakensTheSessionIsRefused(t *testing.T) {
	h := newHarness(t)
	type mod = func(top, hc map[string]any)
	set := func(k string, v any) mod { return func(_, hc map[string]any) { hc[k] = v } }
	top := func(k string, v any) mod { return func(t, _ map[string]any) { t[k] = v } }
	binds := func(b ...string) mod { return set("Binds", b) }
	for _, c := range []struct {
		name string
		mod  mod
		re   string
	}{
		{"another image", top("Image", "alpine:3"), "image"},
		{"root", top("User", "0:0"), "user"},
		{"no user", top("User", ""), "user"},
		{"another user", top("User", "1000:1000"), "user"},
		{"privileged", set("Privileged", true), "privileged"},
		{"an added capability", set("CapAdd", []string{"SYS_ADMIN"}), "cap_add"},
		{"no cap_drop ALL", set("CapDrop", []string{"NET_RAW"}), "cap_drop"},
		{"no no-new-privileges", set("SecurityOpt", []string{}), "no-new-privileges"},
		{"another security opt", set("SecurityOpt", []string{"no-new-privileges", "seccomp=unconfined"}), "security_opt"},
		{"a writable root", set("ReadonlyRootfs", false), "read-only"},
		{"the host pid namespace", set("PidMode", "host"), "PidMode"},
		{"the host user namespace", set("UsernsMode", "host"), "UsernsMode"},
		{"the host ipc namespace", set("IpcMode", "host"), "IpcMode"},
		{"the host uts namespace", set("UTSMode", "host"), "UTSMode"},
		{"the host cgroup namespace", set("CgroupnsMode", "host"), "CgroupnsMode"},
		{"a device", set("Devices", []any{map[string]string{"PathOnHost": "/dev/sda"}}), "devices"},
		{"a GPU request", set("DeviceRequests", []any{map[string]int{"Count": -1}}), "devices"},
		{"a device cgroup rule", set("DeviceCgroupRules", []string{"c *:* rwm"}), "devices"},
		{"a published port", set("PortBindings", map[string]any{"80/tcp": []any{map[string]string{"HostPort": "80"}}}), "ports"},
		{"publish all", set("PublishAllPorts", true), "ports"},
		{"a mount", set("Mounts", []any{map[string]string{"Type": "bind", "Source": "/", "Target": "/h"}}), "unknown field Mounts"},
		{"the host root bound", binds("/:/host"), "bind"},
		{"docker.sock bound", binds("/var/run/docker.sock:/var/run/docker.sock"), "bind"},
		{"a .. bind", binds(filepath.Join("ROOT") + "/../../etc:/e"), "bind"},
		{"a planted symlink", nil, "a link"},
		{"a bind of the root itself", nil, "bind"},
		{"a bind with propagation", nil, "mode"},
		{"a sibling of the bind root", nil, "bind"},
		{"a named volume", binds("loomcycle_data:/data"), "bind"},
		{"a missing bind source", nil, "does not exist"},
		{"volumes from the runtime", set("VolumesFrom", []string{"loomcycle-rt-1"}), "volumes from"},
		{"the host network", set("NetworkMode", "host"), "network host"},
		{"the default bridge", set("NetworkMode", "bridge"), "network bridge"},
		{"no network mode", func(_, hc map[string]any) { delete(hc, "NetworkMode") }, "network"},
		{"the runtime's network namespace", set("NetworkMode", "container:c-runtime"), "container:"},
		{"the shared-db network", func(t, hc map[string]any) { hc["NetworkMode"] = "shared_db"; t["NetworkingConfig"] = map[string]any{} }, "network"},
		{"a loomws network it did not make", func(t, hc map[string]any) {
			hc["NetworkMode"] = "loomws-k-foreign-net"
			t["NetworkingConfig"] = map[string]any{}
		}, "not one this worker made"},
		{"another worker's network name", func(t, hc map[string]any) {
			hc["NetworkMode"] = "loomws-nobody-net"
			t["NetworkingConfig"] = map[string]any{}
		}, "network"},
		{"an endpoint on the shared-db network", top("NetworkingConfig", map[string]any{"EndpointsConfig": map[string]any{"shared_db": map[string]any{}}}), "endpoint"},
		{"an endpoint NetworkID pointing elsewhere", top("NetworkingConfig", map[string]any{"EndpointsConfig": map[string]any{"loomws-k-ws1-net": map[string]any{"NetworkID": "n-db"}}}), "endpoint .*NetworkID"},
		{"an endpoint with a fixed address", top("NetworkingConfig", map[string]any{"EndpointsConfig": map[string]any{"loomws-k-ws1-net": map[string]any{"IPAMConfig": map[string]any{"IPv4Address": "172.18.0.5"}}}}), "IPAMConfig"},
		{"an endpoint driver option", top("NetworkingConfig", map[string]any{"EndpointsConfig": map[string]any{"loomws-k-ws1-net": map[string]any{"DriverOpts": map[string]string{"x": "y"}}}}), "DriverOpts"},
		{"an endpoint ip address", top("NetworkingConfig", map[string]any{"EndpointsConfig": map[string]any{"loomws-k-ws1-net": map[string]any{"IPAddress": "10.0.0.2"}}}), "address"},
		{"another sysctl", set("Sysctls", map[string]string{"kernel.core_pattern": "|/x"}), "sysctl"},
		{"another runtime", set("Runtime", "nvidia"), "runtime"},
		{"no runtime when the worker names one", func(_, hc map[string]any) { delete(hc, "Runtime") }, "runtime"},
		{"no memory limit", set("Memory", 0), "limits"},
		{"no pids limit", func(_, hc map[string]any) { delete(hc, "PidsLimit") }, "limits"},
		{"unlimited swap", set("MemorySwap", -1), "swap"},
		{"an extra group", set("GroupAdd", []string{"988"}), "groups"},
		{"an extra host", set("ExtraHosts", []string{"host.docker.internal:host-gateway"}), "extra hosts"},
		{"a link to the runtime", set("Links", []string{"loomcycle-rt-1:rt"}), "links"},
		{"unmasked paths", set("MaskedPaths", []string{}), "MaskedPaths"},
		{"writable proc paths", set("ReadonlyPaths", []string{}), "ReadonlyPaths"},
		{"a cgroup parent", set("CgroupParent", "/"), "cgroup parent"},
		{"a restart policy", set("RestartPolicy", map[string]any{"Name": "always"}), "restart"},
		{"on-failure retries", set("RestartPolicy", map[string]any{"Name": "on-failure", "MaximumRetryCount": 5}), "restart"},
		{"a log driver", set("LogConfig", map[string]any{"Type": "syslog", "Config": map[string]string{"syslog-address": "tcp://x"}}), "log driver"},
		{"oom kill disabled", set("OomKillDisable", true), "oom"},
		{"an oom score", set("OomScoreAdj", -1000), "oom"},
		{"realtime cpu", set("CpuRealtimeRuntime", 950000), "cpu"},
		{"a ulimit", set("Ulimits", []any{map[string]any{"Name": "memlock", "Soft": -1, "Hard": -1}}), "ulimits"},
		{"a resolver", set("Dns", []string{"8.8.8.8"}), "dns"},
		{"anonymous volumes", top("Volumes", map[string]any{"/data": map[string]any{}}), "volumes"},
		{"an entrypoint", top("Entrypoint", []string{"/bin/sh"}), "entrypoint"},
		{"no worker label", top("Labels", map[string]string{}), "label is required"},
		{"another worker's label", top("Labels", map[string]string{engine.LabelWorker: "other"}), "label is required"},
		{"a label not the engine's", top("Labels", map[string]string{engine.LabelWorker: testKey, "com.docker.compose.project": "x"}), "label com.docker"},
		{"an unknown field", top("Bogus", 1), "unknown field Bogus"},
		{"a field the CLI does not send at the pinned version", top("StopTimeout", 1), "unknown field StopTimeout"},
		{"an annotation", set("Annotations", map[string]string{"x": "y"}), "unknown field Annotations"},
		{"a non-ASCII field (long s)", func(t, _ map[string]any) { t[string(rune(0x017f))+"ecurityOpt"] = []string{} }, "only ASCII"},
		{"a non-ASCII field (Kelvin sign)", set("Lin"+string(rune(0x212a))+"s", []string{"loomcycle-rt-1:rt"}), "only ASCII"},
		{"a case-folded PRIVILEGED", func(t, hc map[string]any) {
			delete(t, "HostConfig")
			hc["PRIVILEGED"] = true
			t["HOSTCONFIG"] = hc
		}, "twice|privileged"},
		{"a duplicate under folding", top("image", "alpine:3"), "twice"},
		{"a host config that is not an object", top("HostConfig", "x"), "not an object"},
		{"a typed field of the wrong type", set("Privileged", "true"), "cannot unmarshal"},
	} {
		body := h.good(c.mod)
		hc, _ := body["HostConfig"].(map[string]any)
		switch c.name {
		case "a .. bind":
			hc["Binds"] = []string{h.root + "/../../etc:/e"}
		case "a planted symlink":
			hc["Binds"] = []string{h.root + "/evil:/workspace"}
		case "a bind of the root itself":
			hc["Binds"] = []string{h.root + ":/workspace"}
		case "a bind with propagation":
			hc["Binds"] = []string{h.root + "/ws1:/workspace:rshared"}
		case "a sibling of the bind root":
			hc["Binds"] = []string{h.root + "-evil/x:/x"}
		case "a missing bind source":
			hc["Binds"] = []string{h.root + "/nope:/workspace"}
		}
		h.refused("create refuses "+c.name, h.call(http.MethodPost, "/containers/create?name=loomws-k-c", body), c.re)
	}
	h.refused("create refuses a body that is not JSON", h.call(http.MethodPost, "/containers/create?name=loomws-k-c", "null"), "not a JSON object")
	h.refused("create refuses broken JSON", h.call(http.MethodPost, "/containers/create?name=loomws-k-c", `{"Image":`), "not JSON")
	h.refused("create refuses a duplicate key", h.call(http.MethodPost, "/containers/create?name=loomws-k-c", `{"Image":"`+testImage+`","Image":"alpine"}`), "twice")
	h.refused("create refuses trailing data", h.call(http.MethodPost, "/containers/create?name=loomws-k-c", `{} {"Privileged":true}`), "after")
}

// RFC HJ §3.1: the body forwarded is the rebuilt one, so a key the daemon
// would fold onto a checked field cannot pass even where the check reads
// the canonical struct: a lowercase Privileged false, beside a canonical
// field, is renamed, and what reaches the daemon has canonical keys only.
func TestFilter_TheDaemonGetsTheRebuiltBodyNeverTheClients(t *testing.T) {
	h := newHarness(t)
	var got []byte
	var mu sync.Mutex
	// A daemon that keeps the create body it was sent.
	d := h.d
	orig := d.socket
	l, err := net.Listen("unix", orig+"2")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/create") {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			got = b
			mu.Unlock()
		}
		d.serve(w, r)
	}), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	h.f.socket = orig + "2"
	body := h.good(func(top, hc map[string]any) {
		top["image"] = top["Image"]
		delete(top, "Image")
		hc["readonlyrootfs"] = hc["ReadonlyRootfs"]
		delete(hc, "ReadonlyRootfs")
	})
	h.passes("a create with folded keys", h.call(http.MethodPost, "/containers/create?name=loomws-k-f", body))
	mu.Lock()
	defer mu.Unlock()
	if bytes.Contains(got, []byte(`"image"`)) || bytes.Contains(got, []byte(`"readonlyrootfs"`)) || !bytes.Contains(got, []byte(`"Image":"`+testImage)) || !bytes.Contains(got, []byte(`"ReadonlyRootfs":true`)) {
		t.Fatalf("the daemon got a body with the client's keys: %s", got)
	}
}

// RFC HJ §3.6 and §2.3: a reference is resolved by the daemon and the
// request forwarded by the full Id, never the name or prefix the client
// sent; a name that could be an Id prefix is never made.
func TestFilter_AReferenceIsResolvedToItsIdNotTakenAsIdentity(t *testing.T) {
	h := newHarness(t)
	r := h.call(http.MethodPost, "/containers/create?name=loomws-k-ws1", h.good(nil))
	sid := h.id(r)
	r = h.call(http.MethodPost, "/containers/loomws-k-ws1/start", nil)
	if len(r.seen) != 1 || r.seen[0] != "POST /containers/"+sid+"/start" {
		t.Errorf("a container op is forwarded with the full Id, not the name: %q", r.seen)
	}
	h.refused("a hex-looking create name", h.call(http.MethodPost, "/containers/create?name=a1b2", h.good(nil)), "only loomws-k-")
	h.refused("a create name not loomws-*", h.call(http.MethodPost, "/containers/create?name=loomcycle-rt-2", h.good(nil)), "only loomws-k-")
	h.refused("a create name of another worker", h.call(http.MethodPost, "/containers/create?name=loomws-other-y", h.good(nil)), "only loomws-k-")
	h.refused("an unnamed create", h.call(http.MethodPost, "/containers/create", h.good(nil)), "only loomws-k-")
	h.refused("an Id prefix of the runtime is the runtime (exec)", h.call(http.MethodPost, "/containers/"+h.runtime.ID[:8]+"/exec", h.fixture("exec-create")), "not a worker container")
	h.refused("an Id prefix of the runtime is the runtime (inspect)", h.call(http.MethodGet, "/containers/"+h.runtime.ID[:12]+"/json", nil), "not a worker container")
	// Its own unlabelled-by-record container, removed: its Id is forgotten.
	r = h.call(http.MethodPost, "/containers/create?name=loomws-k-tmp", h.fixture("create-probe"))
	tmp := h.id(r)
	h.passes("its own container may be removed", h.call(http.MethodDelete, "/containers/"+tmp+"?force=1", nil))
	again := h.call(http.MethodPost, "/containers/"+tmp+"/start", nil)
	if again.status != 404 || !strings.Contains(again.text, "No such container") || again.reached {
		t.Errorf("a removed container: want the daemon's 404, got %d %q", again.status, again.text)
	}
	h.f.mu.Lock()
	n := len(h.f.containers)
	h.f.mu.Unlock()
	if n != 1 { // the session only
		t.Errorf("%d containers on record, want 1", n)
	}
}

// Other people's objects, and requests the engine never makes.
func TestFilter_OtherObjectsAndOtherRequestsAreRefused(t *testing.T) {
	h := newHarness(t)
	sid := h.id(h.call(http.MethodPost, "/containers/create?name=loomws-k-ws1", h.good(nil)))
	h.refused("inspect of the runtime (its env holds secrets)", h.call(http.MethodGet, "/containers/loomcycle-rt-1/json", nil), "not a worker container")
	h.refused("inspect of another worker's container", h.call(http.MethodGet, "/containers/loomws-other-x/json", nil), "not a worker container")
	h.refused("exec in the runtime", h.call(http.MethodPost, "/containers/loomcycle-rt-1/exec", h.fixture("exec-create")), "not a worker container")
	h.refused("exec in the runtime by its full Id", h.call(http.MethodPost, "/containers/"+h.runtime.ID+"/exec", h.fixture("exec-create")), "not a worker container")
	h.refused("stop of the runtime", h.call(http.MethodPost, "/containers/loomcycle-rt-1/stop", nil), "not a worker container")
	h.refused("delete of the runtime", h.call(http.MethodDelete, "/containers/loomcycle-rt-1?force=1", nil), "not a worker container")
	h.refused("logs of the runtime", h.call(http.MethodGet, "/containers/loomcycle-rt-1/logs?stdout=1", nil), "not a worker container")
	h.refused("a privileged exec in its own container", h.call(http.MethodPost, "/containers/"+sid+"/exec", map[string]any{"Cmd": []string{"id"}, "Privileged": true}), "privileged")
	h.refused("an exec as root in its own container", h.call(http.MethodPost, "/containers/"+sid+"/exec", map[string]any{"Cmd": []string{"id"}, "User": "root"}), "another user")
	h.refused("an exec as 0:0", h.call(http.MethodPost, "/containers/"+sid+"/exec", map[string]any{"Cmd": []string{"id"}, "User": "0:0"}), "another user")
	h.refused("an exec with a folded USER", h.call(http.MethodPost, "/containers/"+sid+"/exec", map[string]any{"Cmd": []string{"id"}, "USER": "0:0"}), "another user")
	h.refused("an exec with a field the CLI does not send", h.call(http.MethodPost, "/containers/"+sid+"/exec", map[string]any{"Cmd": []string{"id"}, "ConsoleSize": []int{1, 1}}), "unknown field")
	h.refused("starting an exec in the runtime", h.call(http.MethodPost, "/exec/e-runtime/start", map[string]any{"Detach": true}), "")
	h.refused("inspect of the runtime's exec", h.call(http.MethodGet, "/exec/e-runtime/json", nil), "not an exec")
	h.refused("list without the label filter", h.call(http.MethodGet, "/containers/json?all=1", nil), "label filter")
	h.refused("list with another label", h.call(http.MethodGet, "/containers/json?filters="+url.QueryEscape(`{"label":["com.docker.compose.project=x"]}`), nil), "label filter")
	h.refused("list with another worker's label", h.call(http.MethodGet, "/containers/json?filters="+labelFilter("loomcycle.workspace.worker=other"), nil), "label filter")
	h.refused("list with a second filter", h.call(http.MethodGet, "/containers/json?filters="+url.QueryEscape(`{"label":{"loomcycle.workspace.worker=k":true},"name":{"x":true}}`), nil), "only label")
	h.refused("network list without the filter", h.call(http.MethodGet, "/networks", nil), "label filter")
	h.refused("inspect of the shared-db network", h.call(http.MethodGet, "/networks/shared_db", nil), "not a worker network")
	h.refused("delete of the shared-db network", h.call(http.MethodDelete, "/networks/shared_db", nil), "not a worker network")
	h.refused("an unlabelled loomws network is not the worker's", h.call(http.MethodGet, "/networks/loomws-k-foreign-net", nil), "not a worker network")
	h.refused("a labelled network that is not internal is not the worker's", h.call(http.MethodGet, "/networks/loomws-k-ext-net", nil), "not a worker network")
	h.refused("connecting to a network", h.call(http.MethodPost, "/networks/loomws-k-ws1-net/connect", map[string]string{"Container": "c-runtime"}), "")
	h.refused("start with a HostConfig body", h.call(http.MethodPost, "/containers/"+sid+"/start", map[string]any{"HostConfig": map[string]any{"Privileged": true, "Binds": []string{"/:/host"}}}), "body")
	h.refused("an API version before the pinned one", h.callAt(http.MethodPost, "/v1.23/containers/"+sid+"/start", nil), "only API")
	h.refused("an API version after the pinned one", h.callAt(http.MethodGet, "/v1.47/containers/"+sid+"/json", nil), "only API")
	h.refused("an unversioned request other than ping", h.callAt(http.MethodGet, "/containers/"+sid+"/json", nil), "only API")
	h.refused("a path with ..", h.callAt(http.MethodGet, "/v"+engine.DockerAPIVersion+"/containers/"+sid+"/../../info", nil), "")
	h.refused("an unknown query parameter", h.call(http.MethodDelete, "/containers/"+sid+"?link=1", nil), "query parameter link")
	h.refused("a query parameter given twice", h.call(http.MethodPost, "/containers/create?name=loomws-k-a&name=x", h.good(nil)), "twice")
	h.refused("another image pull", h.call(http.MethodPost, "/images/create?fromImage=alpine&tag=3", nil), "pull")
	h.refused("an import", h.call(http.MethodPost, "/images/create?fromImage=example%2Floomcycle-workspace&tag=1.0&fromSrc=-", nil), "fromSrc")
	h.refused("another image inspect", h.call(http.MethodGet, "/images/alpine:3/json", nil), "")
	for _, nc := range []struct {
		name string
		body map[string]any
		re   string
	}{
		{"a non-internal network", map[string]any{"Name": "loomws-k-x", "Internal": false, "Labels": map[string]string{engine.LabelWorker: testKey}}, "internal"},
		{"another name", map[string]any{"Name": "evil", "Internal": true, "Labels": map[string]string{engine.LabelWorker: testKey}}, "name"},
		{"another worker's name", map[string]any{"Name": "loomws-other-n", "Internal": true, "Labels": map[string]string{engine.LabelWorker: testKey}}, "name"},
		{"no label", map[string]any{"Name": "loomws-k-y", "Internal": true}, "label"},
		{"another option", map[string]any{"Name": "loomws-k-y", "Internal": true, "Labels": map[string]string{engine.LabelWorker: testKey}, "Options": map[string]string{"com.docker.network.bridge.name": "docker0"}}, "option"},
		{"a chosen subnet", map[string]any{"Name": "loomws-k-s", "Internal": true, "Labels": map[string]string{engine.LabelWorker: testKey}, "IPAM": map[string]any{"Driver": "default", "Config": []any{map[string]string{"Subnet": "192.168.0.0/24"}}}}, "IPAM"},
		{"a chosen subnet under folded keys", map[string]any{"Name": "loomws-k-s2", "Internal": true, "Labels": map[string]string{engine.LabelWorker: testKey}, "ipam": map[string]any{"config": []any{map[string]string{"Subnet": "192.168.0.0/24"}}}}, "IPAM"},
		{"IPv6", map[string]any{"Name": "loomws-k-s3", "Internal": true, "Labels": map[string]string{engine.LabelWorker: testKey}, "EnableIPv6": true}, "unknown field EnableIPv6"},
		{"another driver", map[string]any{"Name": "loomws-k-s5", "Internal": true, "Labels": map[string]string{engine.LabelWorker: testKey}, "Driver": "macvlan"}, "driver"},
		{"an attachable network", map[string]any{"Name": "loomws-k-s6", "Internal": true, "Labels": map[string]string{engine.LabelWorker: testKey}, "Attachable": true}, "swarm"},
	} {
		h.refused("network create refuses "+nc.name, h.call(http.MethodPost, "/networks/create", nc.body), nc.re)
	}
	for _, mp := range [][2]string{
		{"POST", "/build"}, {"POST", "/volumes/create"}, {"GET", "/volumes"}, {"POST", "/swarm/init"}, {"POST", "/plugins/pull"},
		{"GET", "/containers/c-runtime/archive"}, {"PUT", "/containers/c-old/archive"}, {"POST", "/containers/c-old/update"},
		{"POST", "/commit"}, {"GET", "/events"}, {"POST", "/session"}, {"GET", "/system/df"}, {"POST", "/containers/" + sid + "/pause"},
		{"POST", "/containers/" + sid + "/rename"}, {"GET", "/containers/" + sid + "/export"}, {"POST", "/networks/prune"},
	} {
		var body any
		if mp[0] != "GET" {
			body = map[string]any{}
		}
		h.refused(mp[0]+" "+mp[1], h.call(mp[0], mp[1], body), "")
	}
}

// RFC HJ §3.4: a streamed answer's headers reach the client at once (`docker
// run --rm` waits for /wait's headers before it starts the container).
func TestFilter_AStreamedAnswersHeadersReachTheClientAtOnce(t *testing.T) {
	h := newHarness(t)
	sid := h.id(h.call(http.MethodPost, "/containers/create?name=loomws-k-ws1", h.good(nil)))
	start := time.Now()
	req, _ := http.NewRequest(http.MethodPost, h.url+"/v"+engine.DockerAPIVersion+"/containers/"+sid+"/wait?condition=removed", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if dt := time.Since(start); resp.StatusCode != 200 || dt > 1500*time.Millisecond {
		t.Fatalf("wait: status %d after %v, want the headers before the body (3s)", resp.StatusCode, dt)
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "StatusCode") {
		t.Fatalf("wait body %q", b)
	}
}

// hijack sends a raw upgrade request, then "hi" once upgraded, and returns
// what came back.
func (h *harness) hijack(path, extra string) (string, []string) {
	h.t.Helper()
	mark := h.d.mark()
	c, err := net.Dial("tcp", h.addr)
	if err != nil {
		h.t.Fatal(err)
	}
	defer c.Close()
	_, _ = io.WriteString(c, "POST /v"+engine.DockerAPIVersion+path+" HTTP/1.1\r\nHost: docker\r\nX-Test-Client: 1\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}"+extra)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	var got []byte
	buf := make([]byte, 4096)
	sent := false
	for {
		n, err := c.Read(buf)
		got = append(got, buf[:n]...)
		if !sent && bytes.Contains(got, []byte(" 101 ")) && bytes.Contains(got, []byte("\r\n\r\n")) {
			_, _ = io.WriteString(c, "hi")
			sent = true
		}
		if bytes.Contains(got, []byte("echo:hi")) || err != nil {
			break
		}
		if !sent && bytes.HasPrefix(got, []byte("HTTP/1.1 ")) {
			// A refusal or a relayed answer: send a smuggled request
			// after it, which must reach nothing.
			_, _ = io.WriteString(c, "GET /containers/c-runtime/json HTTP/1.1\r\nHost: d\r\n\r\n")
		}
	}
	time.Sleep(200 * time.Millisecond)
	return string(got), h.d.since(mark)
}

// RFC HJ §3.3: the client's connection is joined to the daemon only on a
// 101, with the request's own body sent first; anything else is relayed
// and both close, and nothing more of the client reaches the daemon.
func TestFilter_AHijackJoinsOnlyOnA101(t *testing.T) {
	h := newHarness(t)
	sid := h.id(h.call(http.MethodPost, "/containers/create?name=loomws-k-ws1", h.good(nil)))
	eid := h.id(h.call(http.MethodPost, "/containers/"+sid+"/exec", h.fixture("exec-create")))
	got, seen := h.hijack("/exec/"+eid+"/start", "")
	if !strings.Contains(got, " 101 ") || !strings.Contains(got, "echo:hi") {
		t.Errorf("exec start of its own exec is not joined: %q", got)
	}
	// The request's body reached the daemon as its body, before the
	// stream, not as the stream's first bytes.
	if !slices.Contains(seen, "UPGRADE-BODY {}") || strings.Contains(got, "echo:{}") {
		t.Errorf("the upgrade request's body was not sent before the stream: %q %q", seen, got)
	}
	got, _ = h.hijack("/containers/"+sid+"/attach?stream=1&stdout=1", "")
	if !strings.Contains(got, " 101 ") || !strings.Contains(got, "echo:hi") {
		t.Errorf("attach to its own container is not joined: %q", got)
	}
	h.d.add(&h.d.es, "e-no101", fakeObj{Names: []string{"e-no101"}, Container: sid})
	got, seen = h.hijack("/exec/e-no101/start", "GET /containers/c-runtime/json HTTP/1.1\r\nHost: d\r\n\r\n")
	if !strings.HasPrefix(got, "HTTP/1.1 409") {
		t.Errorf("a non-101 answer is not relayed: %q", got)
	}
	for _, s := range seen {
		if strings.HasPrefix(s, "SMUGGLED") {
			t.Errorf("bytes after a non-101 answer reached the daemon: %q", seen)
		}
	}
	for name, p := range map[string]string{
		"a missing exec":         "/exec/e-gone/start",
		"exec start the runtime": "/exec/e-runtime/start",
		"attach to the runtime":  "/containers/loomcycle-rt-1/attach?stream=1",
		"an upgrade of a ping":   "/_ping",
		"an upgrade of a start":  "/containers/" + sid + "/start",
	} {
		got, seen := h.hijack(p, "")
		if !strings.HasPrefix(got, "HTTP/1.1 4") || strings.Contains(got, " 101 ") {
			t.Errorf("%s: want refused before the daemon, got %q", name, got)
		}
		for _, s := range seen {
			if strings.HasPrefix(s, "UPGRADE") || strings.HasPrefix(s, "SMUGGLED") || strings.Contains(s, "c-runtime") {
				t.Errorf("%s: reached the daemon: %q", name, seen)
			}
		}
	}
	// exec start and attach without an upgrade would be hijacked by the
	// daemon all the same: refused.
	h.refused("exec start without an upgrade", h.call(http.MethodPost, "/exec/"+eid+"/start", map[string]bool{"Detach": false}), "upgrade")
	h.refused("an exec start body with an unknown field", h.call(http.MethodPost, "/exec/"+eid+"/start", map[string]any{"Detach": false, "Privileged": true}), "unknown field")
}

// RFC HJ §3.2: a link planted after the create is caught at start.
func TestFilter_ALinkPlantedAfterTheCreateIsRefusedAtStart(t *testing.T) {
	h := newHarness(t)
	ws := filepath.Join(h.root, "ws2")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	body := h.good(func(_, hc map[string]any) { hc["Binds"] = []string{ws + ":/workspace:rw"} })
	sid := h.id(h.call(http.MethodPost, "/containers/create?name=loomws-k-ws2", body))
	if err := os.Remove(ws); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", ws); err != nil {
		t.Fatal(err)
	}
	h.refused("start after a link was planted", h.call(http.MethodPost, "/containers/"+sid+"/start", nil), "a link")
	// And a link in a parent component, not the last.
	if err := os.Remove(ws); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(h.root, "real", "w"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(h.root, "real"), filepath.Join(h.root, "mid")); err != nil {
		t.Fatal(err)
	}
	h.refused("create through a linked parent", h.call(http.MethodPost, "/containers/create?name=loomws-k-ws4", h.good(func(_, hc map[string]any) {
		hc["Binds"] = []string{filepath.Join(h.root, "mid", "w") + ":/workspace:rw"}
	})), "a link")
}

// Refusals are logged at Warn with method, path and reason, never the body;
// the CLI's inspect probes for an object not made yet are logged at Debug,
// so a Warn stays an alert.
func TestFilter_RefusalsAreLoggedWithoutBodiesAndProbesQuietly(t *testing.T) {
	h := newHarness(t)
	h.call(http.MethodPost, "/containers/create?name=loomws-k-c", h.good(func(_, hc map[string]any) { hc["Privileged"] = true }))
	h.call(http.MethodGet, "/volumes/loomws-k-w9", nil)
	h.call(http.MethodGet, "/plugins/loomws-k-w9/json", nil)
	h.call(http.MethodGet, "/containers/loomws-k-w9/json", nil)
	logs := h.logs.String()
	if !regexp.MustCompile(`"level":"WARN","msg":"docker filter: refused","method":"POST","path":"/v[0-9.]+/containers/create","why":"privileged"`).MatchString(logs) {
		t.Errorf("no Warn for the refused create:\n%s", logs)
	}
	if strings.Contains(logs, "sleep") || strings.Contains(logs, "HOME=") || strings.Contains(logs, h.root) {
		t.Errorf("a body reached the log:\n%s", logs)
	}
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "loomws-k-w9") && !strings.Contains(l, `"level":"DEBUG"`) {
			t.Errorf("an inspect probe logged above Debug: %s", l)
		}
	}
}

// A unix:// listener is a socket made 0600, replacing a stale file, with the
// same filtering.
func TestListen_AUnixSocketIsMadeOwnerOnly(t *testing.T) {
	h := newHarness(t)
	dir, err := os.MkdirTemp("/tmp", "dfl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "f.sock")
	if err := os.WriteFile(sock, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := Listen("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h.f, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	st, err := os.Stat(sock)
	if err != nil || st.Mode()&os.ModeSocket == 0 || st.Mode().Perm() != 0o600 {
		t.Fatalf("the socket: %v %v", st.Mode(), err)
	}
	c := &http.Client{Transport: &http.Transport{Dial: func(_, _ string) (net.Conn, error) { return net.Dial("unix", sock) }}}
	for path, want := range map[string]int{"/_ping": 200, "/v" + engine.DockerAPIVersion + "/containers/loomcycle-rt-1/json": 404} {
		resp, err := c.Get("http://d" + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s over the socket: %d, want %d", path, resp.StatusCode, want)
		}
	}
	if _, err := Listen("unix://relative"); err == nil {
		t.Error("a relative socket path was taken")
	}
}

// New refuses what would leave it filtering nothing or everything.
func TestNew_RefusesAScopeItCannotEnforce(t *testing.T) {
	root := t.TempDir()
	ok := engine.DockerFilterScope{WorkerKey: "k", Images: []string{"i:1"}, User: "1:1", BindRoots: []string{root}}
	for name, mod := range map[string]func(*engine.DockerFilterScope){
		"no key":            func(s *engine.DockerFilterScope) { s.WorkerKey = "" },
		"no image":          func(s *engine.DockerFilterScope) { s.Images = nil },
		"root user":         func(s *engine.DockerFilterScope) { s.User = "0:0" },
		"no user":           func(s *engine.DockerFilterScope) { s.User = "" },
		"a relative root":   func(s *engine.DockerFilterScope) { s.BindRoots = []string{"rel"} },
		"a root not here":   func(s *engine.DockerFilterScope) { s.BindRoots = []string{"/nonexistent/a/b"} },
		"a key with a =":    func(s *engine.DockerFilterScope) { s.WorkerKey = "a=b" },
		"an empty image":    func(s *engine.DockerFilterScope) { s.Images = []string{""} },
		"a key with spaces": func(s *engine.DockerFilterScope) { s.WorkerKey = "a b" },
	} {
		s := ok
		mod(&s)
		if _, err := New(Config{Scope: s, DaemonSocket: "/x"}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := New(Config{Scope: ok, DaemonSocket: "/x"}); err != nil {
		t.Fatalf("a good scope: %v", err)
	}
	// An egress root that comes and goes: its parent must be there.
	s := ok
	s.BindRoots = []string{root, filepath.Join(root, "eg", "k")}
	if _, err := New(Config{Scope: s, DaemonSocket: "/x"}); err == nil {
		t.Error("an egress root whose parent is missing was taken")
	}
}

// A non-101 answer to a hijack is relayed as JSON or plain text, never as
// the daemon's own type, and never sniffed: whatever the daemon says, the
// answer cannot render as a page (CodeQL go/reflected-xss).
func TestFilter_ANon101AnswerIsNeverRelayedAsHTML(t *testing.T) {
	h := newHarness(t)
	sid := h.id(h.call(http.MethodPost, "/containers/create?name=loomws-k-ws1", h.good(nil)))
	for name, want := range map[string]string{"e-no101": "application/json", "e-no101-html": "text/plain; charset=utf-8"} {
		h.d.add(&h.d.es, name, fakeObj{Names: []string{name}, Container: sid})
		got, _ := h.hijack("/exec/"+name+"/start", "")
		head, _, _ := strings.Cut(got, "\r\n\r\n")
		if !strings.HasPrefix(head, "HTTP/1.1 409") {
			t.Fatalf("%s: a non-101 answer is not relayed: %q", name, got)
		}
		if !strings.Contains(head, "\r\nContent-Type: "+want+"\r\n") {
			t.Errorf("%s: relayed head %q, want Content-Type %s", name, head, want)
		}
		if !strings.Contains(head, "\r\nX-Content-Type-Options: nosniff\r\n") {
			t.Errorf("%s: relayed head %q has no nosniff", name, head)
		}
	}
}

// Every answer the filter gives carries its marker, forwarded or refused, so
// a worker probing its DOCKER_HOST can tell the filter from the daemon.
func TestFilter_EveryAnswerCarriesTheFilterMarker(t *testing.T) {
	h := newHarness(t)
	for name, path := range map[string]string{
		"a forwarded ping":    "/_ping",
		"a forwarded version": "/v" + engine.DockerAPIVersion + "/version",
		"a refused request":   "/v" + engine.DockerAPIVersion + "/containers/loomcycle-rt-1/json",
		"an unversioned path": "/info",
	} {
		resp, err := http.Get(h.url + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get(MarkerHeader); got != MarkerValue {
			t.Errorf("%s (%d): %s = %q, want %q", name, resp.StatusCode, MarkerHeader, got, MarkerValue)
		}
	}
}
