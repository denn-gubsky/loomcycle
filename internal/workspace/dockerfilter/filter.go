// Package dockerfilter is the docker filter (RFC HJ): a Docker Engine API
// proxy that holds the daemon's socket in place of a workspace worker on the
// container engine. It forwards only the requests that engine makes, in the
// shape it makes them, on the objects that worker owns, and refuses the
// rest. The worker then needs nothing but DOCKER_HOST=tcp://<filter>:2375.
//
// The filter speaks plain HTTP with no authentication: it is meant for an
// internal network that only it and the worker share. Whoever can reach its
// port can do what the worker's engine can, and nothing more.
package dockerfilter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
)

// Config is a filter's settings. Scope is derived from the worker's own
// options (engine.ContainerOptions.DockerFilterScope), never set by hand.
type Config struct {
	Scope engine.DockerFilterScope
	// DaemonSocket is the Docker daemon's Unix socket.
	DaemonSocket string
	// Logger takes the refusals; nil is slog.Default().
	Logger *slog.Logger
}

// MarkerHeader, set to MarkerValue on every answer the filter gives, tells a
// worker probing its DOCKER_HOST that it reached the filter and not the
// daemon's own socket, so the worker does not warn of a raw socket. A Docker
// client ignores it. It is a hint for a log line, not an authentication.
const (
	MarkerHeader = "X-Loomcycle-Docker-Filter"
	MarkerValue  = "1"
)

// Filter is the proxy, an http.Handler. It keeps the Ids of the containers
// and networks made through it since it started (RFC HJ §2.3).
type Filter struct {
	scope     engine.DockerFilterScope
	socket    string
	bindRoots []string
	prefix    string // "/v" + the pinned API version
	daemon    *http.Client
	log       *slog.Logger

	mu         sync.Mutex
	containers map[string]bool
	networks   map[string]bool
}

// maxBody bounds a request body the filter reads, and an answer it reads
// whole (a create's Id).
const maxBody = 1 << 20

// lookupTimeout bounds one of the filter's own questions to the daemon.
const lookupTimeout = 30 * time.Second

// New checks cfg and resolves the bind roots: each must exist here, at the
// path the daemon sees it at (mounted read-only into the filter's container
// at the same path), or no bind could be checked.
func New(cfg Config) (*Filter, error) {
	s := cfg.Scope
	if s.WorkerKey == "" || strings.ContainsAny(s.WorkerKey, "/= \t") {
		return nil, fmt.Errorf("docker filter: the worker key %q is not one", s.WorkerKey)
	}
	if len(s.Images) == 0 || slices.Contains(s.Images, "") {
		return nil, errors.New("docker filter: no session image (LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE)")
	}
	uid, _, ok := strings.Cut(s.User, ":")
	if !ok || uid == "0" || uid == "" {
		return nil, fmt.Errorf("docker filter: the session user %q is not a uid:gid other than root", s.User)
	}
	if cfg.DaemonSocket == "" {
		return nil, errors.New("docker filter: no daemon socket")
	}
	f := &Filter{
		scope: s, socket: cfg.DaemonSocket, prefix: "/v" + engine.DockerAPIVersion, log: cfg.Logger,
		containers: map[string]bool{}, networks: map[string]bool{},
	}
	if f.log == nil {
		f.log = slog.Default()
	}
	for _, r := range s.BindRoots {
		if !filepath.IsAbs(r) {
			return nil, fmt.Errorf("docker filter: the bind root %q is not an absolute path", r)
		}
		// An egress root (<dir>/<key>) comes and goes with the worker's
		// sessions; its parent is the operator's and must be there.
		dir, base := r, ""
		if _, err := os.Lstat(r); errors.Is(err, os.ErrNotExist) {
			dir, base = filepath.Dir(r), filepath.Base(r)
		}
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, fmt.Errorf("docker filter: the bind root %q must be mounted here at the same path: %w", dir, err)
		}
		f.bindRoots = append(f.bindRoots, filepath.Join(real, base))
	}
	f.daemon = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", f.socket)
		},
		DisableCompression: true,
		MaxIdleConns:       16,
		IdleConnTimeout:    time.Minute,
	}}
	return f, nil
}

// refusal is why a request is not forwarded.
type refusal struct {
	status int
	why    string
	// plain answers why as the message itself: the daemon's own not-found
	// text, which the CLI and the engine match.
	plain bool
	// quiet logs at Debug: not an attempt, the CLI asking after an object
	// that is not there yet.
	quiet bool
}

// deny refuses: 404 for a read (the CLI takes it as "no such object"), 403
// otherwise.
func deny(method, format string, a ...any) *refusal {
	st := http.StatusForbidden
	if method == http.MethodGet || method == http.MethodHead {
		st = http.StatusNotFound
	}
	return &refusal{status: st, why: fmt.Sprintf(format, a...)}
}

// missing is the daemon's own answer for an object it does not know.
func missing(what, ref string) *refusal {
	return &refusal{status: http.StatusNotFound, why: "No such " + what + ": " + ref, plain: true, quiet: true}
}

// forward is a request the filter lets through, as it goes to the daemon.
type forward struct {
	path  string     // the path, the version prefix included
	query url.Values // the query, rebuilt
	body  []byte     // the body: the rebuilt one for a checked body
	json  bool       // body is a rebuilt JSON body
	// hijack joins the connections once the daemon answers 101.
	hijack bool
	// after sees a successful answer's body (read whole): a create records
	// the Id, a delete drops it.
	after func(body []byte)
}

var (
	refRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,254}$`)
	fullIDRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	nameRest  = `[A-Za-z0-9][A-Za-z0-9_.-]{0,200}$`
	probePath = regexp.MustCompile(`^/(images|volumes|plugins|services|tasks|nodes|secrets|configs|distribution)/loomws-[A-Za-z0-9_.-]+(/json)?$`)
)

// ServeHTTP decides one request and forwards it or refuses it.
func (f *Filter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(MarkerHeader, MarkerValue)
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		f.refuse(w, r, &refusal{status: http.StatusRequestEntityTooLarge, why: "the body is too large or unreadable"})
		return
	}
	fw, ref, err := f.decide(r, body)
	if err != nil {
		f.log.Warn("docker filter: a check could not ask the daemon", "method", r.Method, "path", r.URL.Path, "err", err)
		f.refuse(w, r, &refusal{status: http.StatusBadGateway, why: "the daemon did not answer the filter's check"})
		return
	}
	if ref != nil {
		f.refuse(w, r, ref)
		return
	}
	if fw.hijack {
		f.hijack(w, r, fw)
		return
	}
	f.forward(w, r, fw)
}

func (f *Filter) refuse(w http.ResponseWriter, r *http.Request, ref *refusal) {
	attrs := []any{"method", r.Method, "path", r.URL.Path, "why", ref.why}
	if ref.quiet || probePath.MatchString(strings.TrimPrefix(r.URL.Path, f.prefix)) {
		f.log.Debug("docker filter: no such object", attrs...)
	} else {
		f.log.Warn("docker filter: refused", attrs...)
	}
	if r.Header.Get("Upgrade") != "" {
		// A refused hijack ends its connection: the client was about to
		// stream.
		w.Header().Set("Connection", "close")
	}
	msg := ref.why
	if !ref.plain {
		msg = "docker-filter: " + ref.why
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(ref.status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

// decide is the whole policy: RFC HJ §2.1's table.
func (f *Filter) decide(r *http.Request, body []byte) (*forward, *refusal, error) {
	m, raw := r.Method, r.URL.Path
	if raw == "/_ping" && (m == http.MethodGet || m == http.MethodHead) && len(body) == 0 {
		return &forward{path: "/_ping"}, nil, nil
	}
	if !strings.HasPrefix(raw, f.prefix+"/") {
		return nil, deny(m, "%s %s: only API %s (DOCKER_API_VERSION)", m, raw, engine.DockerAPIVersion), nil
	}
	p := strings.TrimPrefix(raw, f.prefix)
	if p != pathClean(p) || strings.Contains(r.URL.RawPath, "%2") {
		return nil, deny(m, "%s %s: not a clean path", m, raw), nil
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, deny(m, "the query: %v", err), nil
	}
	for k, v := range q {
		if len(v) > 1 {
			return nil, deny(m, "query %s given twice", k), nil
		}
	}
	upgrade := r.Header.Get("Upgrade") != ""
	seg := strings.Split(strings.TrimPrefix(p, "/"), "/")
	ctx, cancel := context.WithTimeout(r.Context(), lookupTimeout)
	defer cancel()

	fw, ref, err := f.route(ctx, m, p, seg, q, body)
	if err != nil || ref != nil {
		return nil, ref, err
	}
	// Only attach and exec start hijack, and they always do.
	if upgrade != fw.hijack {
		return nil, deny(m, "%s %s: an upgrade only for attach and exec start, and always for them", m, p), nil
	}
	return fw, nil, nil
}

// route matches the path against the allowed surface.
func (f *Filter) route(ctx context.Context, m, p string, seg []string, q url.Values, body []byte) (*forward, *refusal, error) {
	fw := func(path string, keys ...string) *forward {
		return &forward{path: f.prefix + path, query: pick(q, keys...)}
	}
	if r := onlyQuery(m, q, queryKeys(m, p, seg)); r != nil {
		return nil, r, nil
	}
	switch {
	case (m == http.MethodGet || m == http.MethodHead) && (p == "/_ping" || p == "/version" || p == "/info"):
		if len(body) != 0 {
			return nil, deny(m, "a body on %s", p), nil
		}
		return fw(p), nil, nil

	case m == http.MethodGet && (p == "/containers/json" || p == "/networks"):
		if r := f.listFilter(m, q); r != nil {
			return nil, r, nil
		}
		return fw(p, "all", "filters", "limit", "size"), nil, nil

	case m == http.MethodPost && p == "/containers/create":
		return f.create(ctx, q, body)

	case len(seg) == 3 && seg[0] == "containers" && seg[2] == "exec" && m == http.MethodPost:
		return f.execCreate(ctx, seg[1], body)

	case seg[0] == "containers" && (len(seg) == 2 || len(seg) == 3):
		return f.containerOp(ctx, m, seg, q, body)

	case len(seg) == 3 && seg[0] == "exec" && (seg[2] == "start" || seg[2] == "json" || seg[2] == "resize"):
		return f.execOp(ctx, m, seg, q, body)

	case m == http.MethodPost && p == "/networks/create":
		return f.networkCreate(body)

	case len(seg) == 2 && seg[0] == "networks" && (m == http.MethodGet || m == http.MethodDelete):
		return f.networkOp(ctx, m, seg[1], q, body)

	case m == http.MethodGet && len(seg) >= 3 && seg[0] == "images" && seg[len(seg)-1] == "json":
		name := strings.Join(seg[1:len(seg)-1], "/")
		if !f.allowedImage(name) || len(body) != 0 {
			return nil, deny(m, "image %s: only the session image", name), nil
		}
		return fw("/images/" + name + "/json"), nil, nil

	case m == http.MethodPost && p == "/images/create":
		img := q.Get("fromImage")
		if t := q.Get("tag"); t != "" {
			sep := ":"
			if strings.HasPrefix(t, "sha256:") {
				sep = "@"
			}
			img += sep + t
		}
		if !f.allowedImage(img) || len(body) != 0 {
			return nil, deny(m, "pull %s: only the session image", img), nil
		}
		return fw(p, "fromImage", "tag", "platform"), nil, nil
	}
	return nil, deny(m, "%s %s", m, p), nil
}

// queryKeys are the query parameters each request may carry; any other is
// refused, and only these are forwarded.
func queryKeys(m, p string, seg []string) []string {
	switch {
	case p == "/containers/json":
		return []string{"all", "filters", "limit", "size"}
	case p == "/networks":
		return []string{"filters"}
	case p == "/containers/create":
		return []string{"name"}
	case p == "/images/create":
		return []string{"fromImage", "tag", "platform"}
	case seg[0] == "containers" && len(seg) == 2 && m == http.MethodDelete:
		return []string{"force", "v"}
	case seg[0] == "containers" && len(seg) == 3:
		switch seg[2] {
		case "json":
			return []string{"size"}
		case "wait":
			return []string{"condition"}
		case "kill":
			return []string{"signal"}
		case "stop":
			return []string{"t", "signal"}
		case "attach":
			return []string{"stream", "stdin", "stdout", "stderr", "logs", "detachKeys"}
		case "resize":
			return []string{"h", "w"}
		case "logs":
			return []string{"stdout", "stderr", "follow", "since", "until", "timestamps", "tail"}
		}
	case seg[0] == "exec" && len(seg) == 3 && seg[2] == "resize":
		return []string{"h", "w"}
	case seg[0] == "networks" && len(seg) == 2 && m == http.MethodGet:
		return []string{"verbose", "scope"}
	}
	return nil
}

func onlyQuery(m string, q url.Values, keys []string) *refusal {
	for k := range q {
		if !slices.Contains(keys, k) {
			return deny(m, "query parameter %s", k)
		}
	}
	return nil
}

func pick(q url.Values, keys ...string) url.Values {
	out := url.Values{}
	for _, k := range keys {
		if v, ok := q[k]; ok {
			out[k] = v
		}
	}
	return out
}

// pathClean is path.Clean without importing path for one call's sake, and
// without turning "" into ".".
func pathClean(p string) string {
	if strings.Contains(p, "//") || strings.Contains(p, "/./") || strings.Contains(p, "/../") ||
		strings.HasSuffix(p, "/.") || strings.HasSuffix(p, "/..") || (len(p) > 1 && strings.HasSuffix(p, "/")) {
		return ""
	}
	return p
}

// listFilter lets a listing through only with this worker's label filter.
func (f *Filter) listFilter(m string, q url.Values) *refusal {
	want := engine.LabelWorker + "=" + f.scope.WorkerKey
	raw := q.Get("filters")
	if raw == "" {
		return deny(m, "a listing only with the %s label filter", engine.LabelWorker)
	}
	v, err := parseStrict([]byte(raw))
	if err != nil {
		return deny(m, "filters: %v", err)
	}
	fl, ok := v.(map[string]any)
	if !ok {
		return deny(m, "filters: not an object")
	}
	found := false
	for k, val := range fl {
		if k != "label" {
			return deny(m, "filter %s: only label", k)
		}
		switch l := val.(type) {
		case map[string]any:
			for lk, lv := range l {
				if lk == want && lv == true {
					found = true
				}
			}
		case []any:
			found = slices.Contains(l, any(want))
		}
	}
	if !found {
		return deny(m, "a listing only with the %s label filter", want)
	}
	return nil
}

// allowedImage reports whether ref names one of the scope's images,
// reading the shorthands the CLI and the daemon read alike (docker.io/,
// library/, an implied :latest).
func (f *Filter) allowedImage(ref string) bool {
	n := normImage(ref)
	return n != "" && slices.ContainsFunc(f.scope.Images, func(i string) bool { return normImage(i) == n })
}

func normImage(ref string) string {
	if ref == "" || strings.ContainsAny(ref, " \t\n") {
		return ""
	}
	ref = strings.TrimPrefix(ref, "docker.io/")
	ref = strings.TrimPrefix(ref, "index.docker.io/")
	if !strings.Contains(ref, "/") {
		ref = "library/" + ref
	}
	last := ref[strings.LastIndex(ref, "/")+1:]
	if !strings.Contains(last, ":") && !strings.Contains(ref, "@") {
		ref += ":latest"
	}
	return ref
}

// ── ownership (RFC HJ §2.3, §3.6) ──────────────────────────────────────────

// inspected is what the filter reads of a container's inspect.
type inspected struct {
	ID     string `json:"Id"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		Binds []string `json:"Binds"`
	} `json:"HostConfig"`
}

// ask asks the daemon a question of its own. A 404 is (false, nil).
func (f *Filter) ask(ctx context.Context, path string, into any) (bool, error) {
	// #nosec G704 -- the host is the daemon's Unix socket; path holds a reference refRE checked
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+f.prefix+path, nil)
	if err != nil {
		return false, err
	}
	// #nosec G704 -- see above
	resp, err := f.daemon.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8*maxBody))
	if err != nil {
		return false, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return true, json.Unmarshal(b, into)
	case http.StatusNotFound:
		return false, nil
	}
	return false, fmt.Errorf("GET %s: %s", path, resp.Status)
}

// container resolves ref as the daemon does (full Id, name, unique Id
// prefix) and reports the full Id when the container is this worker's: made
// through the filter since it started, or carrying this worker's label,
// which only a checked create can set. found is false when the daemon knows
// no such container.
func (f *Filter) container(ctx context.Context, ref string) (in inspected, found, owned bool, err error) {
	if !refRE.MatchString(ref) {
		return in, false, false, nil
	}
	found, err = f.ask(ctx, "/containers/"+ref+"/json", &in)
	if err != nil || !found {
		return in, found, false, err
	}
	if !fullIDRE.MatchString(in.ID) {
		return in, true, false, nil
	}
	f.mu.Lock()
	rec := f.containers[in.ID]
	f.mu.Unlock()
	return in, true, rec || in.Config.Labels[engine.LabelWorker] == f.scope.WorkerKey, nil
}

type networkInspect struct {
	ID       string            `json:"Id"`
	Name     string            `json:"Name"`
	Internal bool              `json:"Internal"`
	Labels   map[string]string `json:"Labels"`
}

// network is container's twin for networks: a labelled one must also be
// internal and named as this worker's.
func (f *Filter) network(ctx context.Context, ref string) (id string, found, owned bool, err error) {
	if !refRE.MatchString(ref) {
		return "", false, false, nil
	}
	var n networkInspect
	found, err = f.ask(ctx, "/networks/"+ref, &n)
	if err != nil || !found {
		return "", found, false, err
	}
	if !fullIDRE.MatchString(n.ID) {
		return "", true, false, nil
	}
	f.mu.Lock()
	rec := f.networks[n.ID]
	f.mu.Unlock()
	labelled := n.Internal && strings.HasPrefix(n.Name, engine.NamePrefix(f.scope.WorkerKey)) && n.Labels[engine.LabelWorker] == f.scope.WorkerKey
	return n.ID, true, rec || labelled, nil
}

// exec resolves an exec instance and reports whether its container is this
// worker's.
func (f *Filter) exec(ctx context.Context, ref string) (id string, found, owned bool, err error) {
	if !refRE.MatchString(ref) {
		return "", false, false, nil
	}
	var e struct {
		ID          string `json:"ID"`
		ContainerID string `json:"ContainerID"`
	}
	found, err = f.ask(ctx, "/exec/"+ref+"/json", &e)
	if err != nil || !found {
		return "", found, false, err
	}
	if !fullIDRE.MatchString(e.ID) || !fullIDRE.MatchString(e.ContainerID) {
		return "", true, false, nil
	}
	_, cfound, cowned, err := f.container(ctx, e.ContainerID)
	return e.ID, true, cfound && cowned, err
}

// recordID notes the Id a create answered with, in set.
func (f *Filter) recordID(set map[string]bool, body []byte) {
	var a struct {
		ID string `json:"Id"`
	}
	if json.Unmarshal(body, &a) == nil && fullIDRE.MatchString(a.ID) {
		f.mu.Lock()
		set[a.ID] = true
		f.mu.Unlock()
	}
}

func (f *Filter) forget(set map[string]bool, id string) {
	f.mu.Lock()
	delete(set, id)
	f.mu.Unlock()
}
