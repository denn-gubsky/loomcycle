package builtin

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// countConns counts the connections opened to srv and those open now. srv must
// not be started yet.
func countConns(srv *httptest.Server) (opened, open *atomic.Int64) {
	opened, open = new(atomic.Int64), new(atomic.Int64)
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			opened.Add(1)
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	return opened, open
}

// wantNoOpenConns fails unless connections were opened and all are closed. The
// server learns of a close a moment after the client made it; a leaked
// connection stays open however long this waits.
func wantNoOpenConns(t *testing.T, opened, open *atomic.Int64) {
	t.Helper()
	if opened.Load() == 0 {
		t.Fatal("the server saw no connection")
	}
	for deadline := time.Now().Add(5 * time.Second); open.Load() > 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if n := open.Load(); n != 0 {
		t.Errorf("%d of %d connections still open, want 0", n, opened.Load())
	}
}

// connCountingSite serves a text file, a redirect to it, a page with two
// images and an upload target, and counts the connections that were opened and
// that are open now. It never closes a kept-alive connection itself, as a
// remote with a long keep-alive would not.
func connCountingSite(t *testing.T) (srv *httptest.Server, opened, open *atomic.Int64) {
	t.Helper()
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
	opened, open = countConns(srv)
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
			wantNoOpenConns(t, opened, open)
		})
	}
}

// A remote memory backend is built anew for every memory operation, with a
// client and transport of its own.
func TestRemoteMemoryBackend_OperationsLeaveNoConnectionOpen(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"entry":{"key":"k","value":1}}`))
	}))
	opened, open := countConns(srv)
	srv.Start()
	t.Cleanup(srv.Close)
	cfg := &config.Config{Env: config.Env{HTTPPrivateHostAllowlist: []string{"localhost"}}}
	m, ctx := remoteMemoryFixture(t, cfg, localhostURL(t, srv.URL))
	for range 5 {
		if _, err := m.backend(ctx).Get(ctx, store.MemoryScopeUser, "u1", "k"); err != nil {
			t.Fatal(err)
		}
	}
	wantNoOpenConns(t, opened, open)
}

// A document sync or diff builds a peer client for that one operation, whether
// it goes on to reconcile or ends on the peer's first answer.
func TestDocumentSync_LeavesNoConnectionOpen(t *testing.T) {
	refusing := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"code":"tool_refused","error":"no"}`))
	})
	noDocument := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	for _, tc := range []struct {
		name, op string
		peer     http.Handler
		wantErr  bool
	}{
		{"sync", "sync", newStubDocPeer().handler(), false},
		{"diff_remote", "diff_remote", newStubDocPeer().handler(), false},
		{"peer refuses", "sync", refusing, true},
		{"peer has no such document", "sync", noDocument, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(tc.peer)
			opened, open := countConns(srv)
			srv.Start()
			t.Cleanup(srv.Close)
			d, ctx, _ := documentFixture(t)
			d.Cfg = &config.Config{DocumentSources: map[string]config.DocumentSource{
				"peerA": {Config: config.DocumentSourceConfig{BaseURL: srv.URL}},
			}}
			out, _ := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Local"}`)
			docID := out["document_id"].(string)
			docExec(t, d, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/remote"}`, docID))
			if _, res := docExec(t, d, ctx, fmt.Sprintf(`{"op":%q,"scope":"user","id":%q}`, tc.op, docID)); res.IsError != tc.wantErr {
				t.Fatalf("%s: error = %v, want %v: %s", tc.op, res.IsError, tc.wantErr, res.Text)
			}
			wantNoOpenConns(t, opened, open)
		})
	}
}
