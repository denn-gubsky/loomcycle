package dockerfilter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDaemon is a Docker daemon of a few objects on a Unix socket, resolving
// a reference as Docker does: full Id, then name, then a unique Id prefix.
// It records every request that reached it from a test client (marked by
// the X-Test-Client header, which the filter passes on and never sets on its
// own lookups), and every byte that reached it on a connection it did not
// upgrade.
type fakeDaemon struct {
	socket string
	mu     sync.Mutex
	seq    int
	cs     []*fakeObj
	ns     []*fakeObj
	es     []*fakeObj
	seen   []string
}

type fakeObj struct {
	ID        string
	Names     []string
	Labels    map[string]string
	Binds     []string
	Internal  bool
	Container string // an exec's container
}

func hexID(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func newFakeDaemon(t *testing.T) *fakeDaemon {
	t.Helper()
	// Short: a socket's path is limited to about 100 bytes.
	dir, err := os.MkdirTemp("/tmp", "dfd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	d := &fakeDaemon{socket: filepath.Join(dir, "d.sock")}
	l, err := net.Listen("unix", d.socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(d.serve), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return d
}

func (d *fakeDaemon) add(list *[]*fakeObj, key string, o fakeObj) *fakeObj {
	d.mu.Lock()
	defer d.mu.Unlock()
	o.ID = hexID(key)
	*list = append(*list, &o)
	return &o
}

func (d *fakeDaemon) resolve(lp *[]*fakeObj, ref string) *fakeObj {
	d.mu.Lock()
	defer d.mu.Unlock()
	list := *lp
	for _, o := range list {
		if o.ID == ref {
			return o
		}
	}
	for _, o := range list {
		for _, n := range o.Names {
			if n == ref || "/"+n == ref {
				return o
			}
		}
	}
	var hit *fakeObj
	for _, o := range list {
		if strings.HasPrefix(o.ID, ref) {
			if hit != nil {
				return nil
			}
			hit = o
		}
	}
	return hit
}

func (d *fakeDaemon) remove(list *[]*fakeObj, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := (*list)[:0]
	for _, o := range *list {
		if o.ID != id {
			out = append(out, o)
		}
	}
	*list = out
}

func (d *fakeDaemon) record(s string) {
	d.mu.Lock()
	d.seen = append(d.seen, s)
	d.mu.Unlock()
}

// reached reports what reached the daemon from a client since mark.
func (d *fakeDaemon) since(mark int) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.seen[mark:]...)
}

func (d *fakeDaemon) mark() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.seen)
}

var versionRE = regexp.MustCompile(`^/v[0-9.]+`)

func (d *fakeDaemon) serve(w http.ResponseWriter, r *http.Request) {
	p := versionRE.ReplaceAllString(r.URL.Path, "")
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("X-Test-Client") != "" {
		d.record(r.Method + " " + p)
	}
	j := func(st int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_ = json.NewEncoder(w).Encode(v)
	}
	if r.Header.Get("Upgrade") != "" {
		// The request's own body was read above, by its Content-Length:
		// what follows the request is the stream.
		d.record("UPGRADE-BODY " + string(body))
		d.upgrade(w, r, p)
		return
	}
	var m []string
	match := func(re string) bool {
		m = regexp.MustCompile(re).FindStringSubmatch(p)
		return m != nil
	}
	switch {
	case p == "/_ping":
		w.Header().Set("Api-Version", "1.47")
		_, _ = io.WriteString(w, "OK")
	case match(`^/containers/[^/]+/wait$`):
		// Headers at once, the body when the container exits.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(3 * time.Second)
		_, _ = io.WriteString(w, `{"StatusCode":0}`)
	case p == "/containers/create":
		var b struct {
			Labels     map[string]string
			HostConfig struct{ Binds []string }
		}
		_ = json.Unmarshal(body, &b)
		d.mu.Lock()
		d.seq++
		n := d.seq
		d.mu.Unlock()
		o := d.add(&d.cs, "c-new-"+itoa(n), fakeObj{Names: []string{r.URL.Query().Get("name")}, Labels: b.Labels, Binds: b.HostConfig.Binds})
		j(http.StatusCreated, map[string]string{"Id": o.ID})
	case match(`^/containers/([^/]+)/json$`):
		o := d.resolve(&d.cs, m[1])
		if o == nil {
			j(http.StatusNotFound, map[string]string{"message": "No such container: " + m[1]})
			return
		}
		j(http.StatusOK, map[string]any{"Id": o.ID, "Name": "/" + o.Names[0], "Config": map[string]any{"Labels": o.Labels}, "HostConfig": map[string]any{"Binds": o.Binds}})
	case match(`^/containers/([^/]+)/exec$`):
		o := d.resolve(&d.cs, m[1])
		if o == nil {
			j(http.StatusNotFound, map[string]string{"message": "No such container: " + m[1]})
			return
		}
		d.mu.Lock()
		d.seq++
		n := d.seq
		d.mu.Unlock()
		e := d.add(&d.es, "e-"+itoa(n), fakeObj{Names: []string{"e-" + itoa(n)}, Container: o.ID})
		j(http.StatusCreated, map[string]string{"Id": e.ID})
	case match(`^/containers/([^/]+)$`) && r.Method == http.MethodDelete:
		o := d.resolve(&d.cs, m[1])
		if o == nil {
			j(http.StatusNotFound, map[string]string{"message": "No such container: " + m[1]})
			return
		}
		d.remove(&d.cs, o.ID)
		w.WriteHeader(http.StatusNoContent)
	case match(`^/exec/([^/]+)/json$`):
		o := d.resolve(&d.es, m[1])
		if o == nil {
			j(http.StatusNotFound, map[string]string{"message": "No such exec instance: " + m[1]})
			return
		}
		j(http.StatusOK, map[string]string{"ID": o.ID, "ContainerID": o.Container})
	case p == "/networks/create":
		var b struct {
			Name   string
			Labels map[string]string
		}
		_ = json.Unmarshal(body, &b)
		o := d.add(&d.ns, "n-"+b.Name, fakeObj{Names: []string{b.Name}, Internal: true, Labels: b.Labels})
		j(http.StatusCreated, map[string]string{"Id": o.ID})
	case match(`^/networks/([^/]+)$`):
		o := d.resolve(&d.ns, m[1])
		if o == nil {
			j(http.StatusNotFound, map[string]string{"message": "network " + m[1] + " not found"})
			return
		}
		if r.Method == http.MethodDelete {
			d.remove(&d.ns, o.ID)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		j(http.StatusOK, map[string]any{"Id": o.ID, "Name": o.Names[0], "Internal": o.Internal, "Labels": o.Labels})
	default:
		j(http.StatusOK, map[string]any{"ok": true, "path": p})
	}
}

// upgrade answers attach and exec start: 101 and an echo, except for the
// execs named e-no101 (and e-no101-html, whose 409 says it is HTML), which
// are answered 409 with the connection left plain,
// recording anything more that arrives on it.
func (d *fakeDaemon) upgrade(w http.ResponseWriter, r *http.Request, p string) {
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	if m := regexp.MustCompile(`^/exec/([^/]+)/`).FindStringSubmatch(p); m != nil {
		if o := d.resolve(&d.es, m[1]); o != nil && strings.HasPrefix(o.Names[0], "e-no101") {
			d.record("UPGRADE no101")
			if o.Names[0] == "e-no101-html" {
				_, _ = io.WriteString(conn, "HTTP/1.1 409 Conflict\r\nContent-Type: text/html\r\nContent-Length: 13\r\n\r\n<b>no</b>!!!!")
			} else {
				_, _ = io.WriteString(conn, "HTTP/1.1 409 Conflict\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")
			}
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			buf := make([]byte, 4096)
			for {
				n, err := brw.Read(buf)
				if n > 0 {
					d.record("SMUGGLED " + strings.SplitN(string(buf[:n]), "\r\n", 2)[0])
				}
				if err != nil {
					return
				}
			}
		}
	}
	d.record("UPGRADE " + p)
	_, _ = io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	buf := make([]byte, 4096)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		n, err := brw.Read(buf)
		if n > 0 {
			_, _ = conn.Write(append([]byte("echo:"), buf[:n]...))
		}
		if err != nil {
			return
		}
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
