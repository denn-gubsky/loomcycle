package reqmetrics

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/streamwrite"
)

// metrics installs an instrument set and returns what /metrics renders.
func metrics(t *testing.T) func() string {
	t.Helper()
	restore, err := lcotel.SetMetricsForTest(false, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	return func() string {
		var b bytes.Buffer
		if err := lcotel.WritePrometheus(context.Background(), &b, lcotel.PromOptions{}); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
}

func wantHTTP(t *testing.T, out, route, status string) {
	t.Helper()
	if want := fmt.Sprintf("loomcycle_http_requests_total{route=%q,status=%q} 1\n", route, status); !strings.Contains(out, want) {
		t.Errorf("no %s in:\n%s", want, out)
	}
}

func TestHTTP_CountsTheStatusTheCallerGot(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name, status string
		ctx          context.Context
		h            http.HandlerFunc
	}{
		{"a 500", "500", nil, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }},
		{"the first status wins", "404", nil, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404); w.WriteHeader(500) }},
		{"a body without a status", "200", nil, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }},
		{"nothing written", "200", nil, func(http.ResponseWriter, *http.Request) {}},
		{"an early hint first", "503", nil, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(103); w.WriteHeader(503) }},
		{"a number with no meaning", "other", nil, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(599) }},
		{"a caller that left", "499", gone, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }},
		{"a refusal to a caller that left", "403", gone, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			render := metrics(t)
			r := httptest.NewRequest("GET", "/v1/runs/r1", nil)
			if tc.ctx != nil {
				r = r.WithContext(tc.ctx)
			}
			HTTP(tc.h).ServeHTTP(httptest.NewRecorder(), r)
			wantHTTP(t, render(), RouteRuns, tc.status)
		})
	}
}

// The recovery middleware answers 500 after a body was begun: the caller's
// 200 was cut short, so it counts as the failure it is.
func TestHTTP_CountsABodyCutShortAsA500(t *testing.T) {
	render := metrics(t)
	HTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("half"))
		w.WriteHeader(500)
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/config", nil))
	wantHTTP(t, render(), RouteAPI, "500")
}

func TestHTTP_CountsAPanicAsA500AndLetsItThrough(t *testing.T) {
	render := metrics(t)
	defer func() {
		if recover() == nil {
			t.Error("the panic was swallowed")
		}
		wantHTTP(t, render(), RouteHealth, "500")
	}()
	HTTP(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
}

// A stream is flushed through the writer, and a writer that cannot flush does
// not claim to: the SSE routes choose by it.
func TestHTTP_KeepsWhetherTheWriterCanFlush(t *testing.T) {
	metrics(t)
	flushes := func(w http.ResponseWriter) (ok bool) {
		HTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			var f http.Flusher
			if f, ok = w.(http.Flusher); ok {
				f.Flush()
			}
		})).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		return ok
	}
	rec := httptest.NewRecorder()
	if !flushes(rec) || !rec.Flushed {
		t.Error("a flush did not reach the server's writer")
	}
	if flushes(struct{ http.ResponseWriter }{httptest.NewRecorder()}) {
		t.Error("a writer that cannot flush claims to")
	}
}

// failingFlusher is a client that stopped reading, as the server's own writer
// reports one.
type failingFlusher struct {
	http.ResponseWriter
	err error
}

func (f failingFlusher) Flush()            {}
func (f failingFlusher) FlushError() error { return f.err }

// streamwrite ends a stream whose client stopped reading by the error its
// flush returns.
func TestHTTP_AFailedFlushReachesTheHandler(t *testing.T) {
	metrics(t)
	stalled := errors.New("i/o timeout")
	HTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := http.NewResponseController(w).Flush(); !errors.Is(err, stalled) {
			t.Errorf("ResponseController.Flush = %v, want the writer's own error", err)
		}
		if err := streamwrite.New(w).Flush(); !errors.Is(err, stalled) {
			t.Errorf("streamwrite Flush = %v, want the writer's own error", err)
		}
	})).ServeHTTP(failingFlusher{httptest.NewRecorder(), stalled}, httptest.NewRequest("GET", "/v1/runs/r1/stream", nil))
}

// The deadlines streamwrite and bodydeadline set reach the connection.
func TestHTTP_DeadlinesReachTheServersWriter(t *testing.T) {
	metrics(t)
	srv := httptest.NewServer(HTTP(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rc := http.NewResponseController(w)
		if err := errors.Join(rc.SetReadDeadline(time.Now().Add(time.Minute)), rc.SetWriteDeadline(time.Now().Add(time.Minute))); err != nil {
			t.Error(err)
		}
	})))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func TestHTTP_AWebSocketStillUpgrades(t *testing.T) {
	render := metrics(t)
	done := make(chan struct{})
	h := HTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		_ = c.Write(r.Context(), websocket.MessageText, []byte("hi"))
		_ = c.CloseNow()
	}))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()
	c, _, err := websocket.Dial(t.Context(), srv.URL+"/v1/client-tools", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	if _, b, err := c.Read(t.Context()); err != nil || string(b) != "hi" {
		t.Fatalf("read %q, %v", b, err)
	}
	<-done
	wantHTTP(t, render(), RouteAPI, "101")
}

func TestRouteClass_ByPath(t *testing.T) {
	for path, want := range map[string]string{
		"/healthz":                          RouteHealth,
		"/readyz":                           RouteHealth,
		"/metrics":                          RouteHealth,
		"/ui/assets/x.js":                   RouteUI,
		"/uix":                              RouteOther,
		"/a2a/v1/message:send":              RouteA2A,
		"/v1/runs":                          RouteRuns,
		"/v1/runs:batch":                    RouteRuns,
		"/v1/runs/r1/input":                 RouteRuns,
		"/v1/walks/stream":                  RouteRuns,
		"/v1/_llm/chat":                     RouteLLM,
		"/v1/chat/completions":              RouteLLM,
		"/v1/_mcp":                          RouteMCP,
		"/v1/_mcpserverdef":                 RouteAdmin,
		"/v1/_webhooks/gh":                  RouteWebhook,
		"/v1/_teams/t/webhooks/gh":          RouteWebhook,
		"/v1/_teams/t":                      RouteAdmin,
		"/v1/_webhookdef":                   RouteAdmin,
		"/v1/workspaces/exposures":          RouteAPI,
		"/v1/workspaces/exposures/e1":       RouteAPI,
		"/v1/workspaces/exposures/e1/":      RouteExposure,
		"/v1/workspaces/exposures/e1/api/x": RouteExposure,
		"/v1/workspaces/exposure-leases/e1": RouteAPI,
		"/v1/config":                        RouteAPI,
		"/scim/v2/Users":                    RouteOther,
		"/wp-login.php":                     RouteOther,
	} {
		if got := routeClass(path); got != want {
			t.Errorf("routeClass(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestGRPC_CountsTheCodeTheCallerGot(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want codes.Code
	}{
		{"ok", context.Background(), nil, codes.OK},
		{"a status", context.Background(), status.Error(codes.Internal, "x"), codes.Internal},
		{"a plain error", context.Background(), errors.New("x"), codes.Unknown},
		{"a bare deadline", context.Background(), context.DeadlineExceeded, codes.DeadlineExceeded},
		{"a caller that left", gone, status.Error(codes.Internal, "x"), codes.Canceled},
		{"a refusal to a caller that left", gone, status.Error(codes.PermissionDenied, "x"), codes.PermissionDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			render := metrics(t)
			_, err := UnaryInterceptor()(tc.ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/s/U"},
				func(context.Context, any) (any, error) { return nil, tc.err })
			if !errors.Is(err, tc.err) {
				t.Errorf("err = %v, want it unchanged", err)
			}
			_ = StreamInterceptor()(nil, stream{ctx: tc.ctx}, &grpc.StreamServerInfo{FullMethod: "/s/S"},
				func(any, grpc.ServerStream) error { return tc.err })
			out := render()
			for _, m := range []string{"/s/U", "/s/S"} {
				if want := fmt.Sprintf("loomcycle_grpc_requests_total{code=%q,method=%q} 1\n", tc.want.String(), m); !strings.Contains(out, want) {
					t.Errorf("no %s in:\n%s", want, out)
				}
			}
		})
	}
}

type stream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s stream) Context() context.Context { return s.ctx }
