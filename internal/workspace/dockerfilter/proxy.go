package dockerfilter

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// hopHeaders are never passed on, either way.
var hopHeaders = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func copyHeaders(dst, src http.Header) {
	for k, v := range src {
		dst[k] = append([]string(nil), v...)
	}
	for _, h := range hopHeaders {
		dst.Del(h)
	}
}

func (fw *forward) target() string {
	if len(fw.query) == 0 {
		return fw.path
	}
	return fw.path + "?" + fw.query.Encode()
}

// forward sends a request the filter let through and streams the answer.
// The headers go to the client at once (RFC HJ §3.4): /wait answers its
// headers when called and its body when the container exits, and the CLI
// waits for those headers before it starts the container, so a proxy that
// held them back would deadlock `docker run --rm`.
func (f *Filter) forward(w http.ResponseWriter, r *http.Request, fw *forward) {
	// #nosec G704 -- the host is the daemon's Unix socket (the transport dials nothing else); the path and query are rebuilt from checked parts by decide
	req, err := http.NewRequestWithContext(r.Context(), r.Method, "http://docker"+fw.target(), bytes.NewReader(fw.body))
	if err != nil {
		f.refuse(w, r, &refusal{status: http.StatusBadGateway, why: "building the request"})
		return
	}
	copyHeaders(req.Header, r.Header)
	req.Header.Del("Content-Length")
	if fw.json {
		req.Header.Set("Content-Type", "application/json")
	}
	req.ContentLength = int64(len(fw.body))
	if len(fw.body) == 0 {
		req.Body = http.NoBody
	}
	// #nosec G704 -- see above: the daemon's socket, a checked request
	resp, err := f.daemon.Do(req)
	if err != nil {
		if r.Context().Err() == nil {
			f.log.Warn("docker filter: the daemon did not answer", "method", r.Method, "path", r.URL.Path, "err", err)
			f.refuse(w, r, &refusal{status: http.StatusBadGateway, why: "the daemon did not answer"})
		}
		return
	}
	defer resp.Body.Close()
	if fw.after != nil {
		// A create's or a delete's answer is small: read it whole, note
		// what it made or removed, then answer.
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		if err != nil {
			f.refuse(w, r, &refusal{status: http.StatusBadGateway, why: "reading the daemon's answer"})
			return
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			fw.after(b)
		}
		copyHeaders(w.Header(), resp.Header)
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(b)
		return
	}
	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	_ = rc.Flush()
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if err != nil {
			return
		}
	}
}

// headTimeout bounds how long the daemon may take to answer a hijack.
const headTimeout = 60 * time.Second

// hijack forwards attach or exec start (RFC HJ §3.3). The request, its body
// included, goes to the daemon first; the client's connection is joined to
// the daemon's only once the daemon answers 101 Switching Protocols. On any
// other answer nothing more of the client reaches the daemon: the answer is
// relayed and both connections close, or the client's next bytes would be
// read by the daemon as requests the filter never saw.
func (f *Filter) hijack(w http.ResponseWriter, r *http.Request, fw *forward) {
	up, err := (&net.Dialer{}).DialContext(r.Context(), "unix", f.socket)
	if err != nil {
		f.refuse(w, r, &refusal{status: http.StatusBadGateway, why: "the daemon did not answer"})
		return
	}
	upgraded := false
	defer func() {
		if !upgraded {
			_ = up.Close()
		}
	}()
	h := http.Header{}
	copyHeaders(h, r.Header)
	h.Del("Content-Length")
	h.Del("Host")
	h.Set("Connection", "Upgrade")
	h.Set("Upgrade", r.Header.Get("Upgrade"))
	if fw.json {
		h.Set("Content-Type", "application/json")
	}
	var head bytes.Buffer
	fmt.Fprintf(&head, "%s %s HTTP/1.1\r\nHost: docker\r\nContent-Length: %d\r\n", r.Method, fw.target(), len(fw.body))
	_ = h.Write(&head)
	head.WriteString("\r\n")
	head.Write(fw.body)
	_ = up.SetDeadline(time.Now().Add(headTimeout))
	if _, err := up.Write(head.Bytes()); err != nil {
		f.refuse(w, r, &refusal{status: http.StatusBadGateway, why: "writing to the daemon"})
		return
	}
	ubr := bufio.NewReader(up)
	resp, err := http.ReadResponse(ubr, nil)
	if err != nil {
		f.refuse(w, r, &refusal{status: http.StatusBadGateway, why: "reading the daemon's answer"})
		return
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		f.log.Warn("docker filter: a hijack was not upgraded", "path", r.URL.Path, "status", resp.StatusCode)
		copyHeaders(w.Header(), resp.Header)
		// The daemon's refusal is JSON; anything else goes as plain text
		// and is never sniffed, so no answer can render as a page.
		ct := "text/plain; charset=utf-8"
		if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
			ct = "application/json"
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Connection", "close")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, maxBody))
		_ = resp.Body.Close()
		return
	}
	_ = up.SetDeadline(time.Time{})
	conn, cbr, err := http.NewResponseController(w).Hijack()
	if err != nil {
		f.log.Warn("docker filter: cannot take over the client's connection", "err", err)
		return
	}
	upgraded = true
	var out bytes.Buffer
	fmt.Fprintf(&out, "HTTP/1.1 101 UPGRADED\r\n")
	_ = resp.Header.Write(&out)
	out.WriteString("\r\n")
	if _, err := conn.Write(out.Bytes()); err != nil {
		_ = conn.Close()
		_ = up.Close()
		return
	}
	join(r.Context(), conn, cbr.Reader, up, ubr)
}

// join copies both ways until both directions end, passing each end-of-file
// on as a half close, and then closes both connections. Bytes either side
// sent ahead (held in its reader) go first.
func join(ctx context.Context, client net.Conn, clientR io.Reader, daemon net.Conn, daemonR io.Reader) {
	var wg sync.WaitGroup
	wg.Add(2)
	pipe := func(name string, dst net.Conn, src io.Reader) {
		safego.Go(context.WithoutCancel(ctx), name, func() {
			defer wg.Done()
			_, _ = io.Copy(dst, src)
			if cw, ok := dst.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			} else {
				_ = dst.Close()
			}
		})
	}
	pipe("dockerfilter.hijack.up", daemon, clientR)
	pipe("dockerfilter.hijack.down", client, daemonR)
	wg.Wait()
	_ = client.Close()
	_ = daemon.Close()
}

// Listen opens the filter's listener: host:port, or unix:///path for a
// socket made 0600 (a filter sharing another service's network namespace,
// where any port would be that service's too). A socket a previous run left
// is replaced.
func Listen(addr string) (net.Listener, error) {
	if path, ok := strings.CutPrefix(addr, "unix://"); ok {
		if path == "" || path[0] != '/' {
			return nil, fmt.Errorf("docker filter: %q is not unix:///absolute/path", addr)
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("docker filter: removing a stale socket: %w", err)
		}
		// Made 0600 from the start, never briefly wider.
		old := syscall.Umask(0o177)
		l, err := net.Listen("unix", path)
		syscall.Umask(old)
		return l, err
	}
	return net.Listen("tcp", addr)
}

// Serve serves f on l until ctx ends.
func Serve(ctx context.Context, l net.Listener, f *Filter) error {
	srv := &http.Server{
		Handler:           f,
		ReadHeaderTimeout: 30 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	safego.Go(ctx, "dockerfilter.shutdown", func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	})
	if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
