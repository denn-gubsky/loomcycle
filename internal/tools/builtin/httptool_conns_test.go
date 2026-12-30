package builtin

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// connCountingSite serves a text file, a redirect to it, a page with two
// images and an upload target, and counts the connections that were opened and
// that are open now. It never closes a kept-alive connection itself, as a
// remote with a long keep-alive would not.
func connCountingSite(t *testing.T) (srv *httptest.Server, opened, open *atomic.Int64) {
	t.Helper()
	opened, open = new(atomic.Int64), new(atomic.Int64)
	mux := http.NewServeMux()
	mux.HandleFunc("/a.txt", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/a.txt", http.StatusFound)
	})
	mux.HandleFunc("/page", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<p><img src="/img/a.png" alt="a"><img src="/img/b.png" alt="b"></p>`))
	})
	mux.HandleFunc("/img/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(assetPNG)
	})
	mux.HandleFunc("/up", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	srv = httptest.NewUnstartedServer(mux)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			opened.Add(1)
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv, opened, open
}

// Every call builds its own transport, so a connection a call leaves idle is
// one no later call can use: it holds a file descriptor and two goroutines
// until the remote closes it, which may be never. No path may leave one.
func TestHTTPBackend_CallsLeaveNoConnectionOpen(t *testing.T) {
	const calls = 5
	_, ctx, docs := transferRun(t, inbox.Service{})
	if err := os.WriteFile(filepath.Join(docs, "up.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := newTransferFile(localHTTP())
	httpCall := func(method, path string) func(*testing.T, string) {
		return func(t *testing.T, base string) {
			raw, _ := json.Marshal(map[string]any{"method": method, "url": base + path})
			if res, err := localHTTP().Execute(ctx, raw); err != nil || res.IsError {
				t.Fatalf("%v %q", err, res.Text)
			}
		}
	}
	webFetch := func(in map[string]any) func(*testing.T, string) {
		return func(t *testing.T, base string) {
			args := map[string]any{"url": base + "/page"}
			for k, v := range in {
				args[k] = v
			}
			raw, _ := json.Marshal(args)
			if res, err := (&WebFetch{HTTP: localHTTP()}).Execute(ctx, raw); err != nil || res.IsError {
				t.Fatalf("%v %q", err, res.Text)
			}
		}
	}
	fileOp := func(in map[string]any, path string) func(*testing.T, string) {
		return func(t *testing.T, base string) {
			args := map[string]any{"url": base + path}
			for k, v := range in {
				args[k] = v
			}
			if _, res := file.exec(t, ctx, args); res.IsError {
				t.Fatal(res.Text)
			}
		}
	}

	for name, call := range map[string]func(*testing.T, string){
		"HTTP GET":        httpCall("GET", "/a.txt"),
		"HTTP HEAD":       httpCall("HEAD", "/a.txt"),
		"HTTP redirect":   httpCall("GET", "/moved"),
		"HTTP file body":  httpCall("GET", "/img/a.png"),
		"WebFetch":        webFetch(nil),
		"WebFetch assets": webFetch(map[string]any{"assets": true}),
		"File download":   fileOp(map[string]any{"op": "download"}, "/a.txt"),
		"File upload":     fileOp(map[string]any{"op": "upload", "from": "volume:docs:up.txt"}, "/up"),
	} {
		t.Run(name, func(t *testing.T) {
			srv, opened, open := connCountingSite(t)
			for range calls {
				call(t, srv.URL)
			}
			if opened.Load() == 0 {
				t.Fatal("the server saw no connection")
			}
			// The server learns of a close a moment after the client made it. A
			// leaked connection stays open however long this waits.
			for deadline := time.Now().Add(5 * time.Second); open.Load() > 0 && time.Now().Before(deadline); {
				time.Sleep(5 * time.Millisecond)
			}
			if n := open.Load(); n != 0 {
				t.Errorf("%d of %d connections still open after %d calls, want 0", n, opened.Load(), calls)
			}
		})
	}
}
