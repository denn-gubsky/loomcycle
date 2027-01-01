// Package reqmetrics counts the requests the API answers, by what they were
// for and how they ended: loomcycle_http_requests_total and
// loomcycle_grpc_requests_total. A rise of server errors there is what tells
// an operator the API itself is failing; a failed run is counted elsewhere
// (loomcycle_runs_total) and most often answers 200 here.
package reqmetrics

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
)

// The route classes: a closed set, so a path a caller invents adds no series.
const (
	RouteRuns     = "runs"     // runs, sessions, agents, a user's agents, team walks
	RouteLLM      = "llm"      // the LLM gateway, its OpenAI-compatible routes, audio
	RouteMCP      = "mcp"      // loomcycle as an MCP server
	RouteA2A      = "a2a"      // A2A peers
	RouteWebhook  = "webhook"  // inbound webhook deliveries
	RouteExposure = "exposure" // a workspace program's own answers
	RouteAdmin    = "admin"    // the other /v1/_ routes
	RouteAPI      = "api"      // the other /v1/ routes
	RouteUI       = "ui"       // the Web UI
	RouteHealth   = "health"   // /healthz, /readyz, /metrics
	RouteOther    = "other"    // anything else: SCIM, OAuth, an unknown path
)

// statusCallerGone is the status label of a request whose caller left before
// it was answered (nginx's 499). What the handler then makes of the cancelled
// context, often a 500, reaches nobody and is no fault of the server.
const statusCallerGone = "499"

// HTTP counts every request next serves, when it ends: a stream counts when
// it closes, under the status it opened with.
func HTTP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		class := routeClass(r.URL.Path) // before next, which may rewrite it
		sw := &statusWriter{ResponseWriter: w, ctx: r.Context()}
		returned := false
		defer func() {
			if sw.status == "" {
				code := http.StatusOK // what net/http sends for a handler that wrote nothing
				if !returned {
					code = http.StatusInternalServerError // it panicked: the connection is cut
				}
				sw.note(code)
			}
			lcotel.RecordHTTPRequest(context.WithoutCancel(r.Context()), class, sw.status)
		}()
		if _, ok := w.(http.Flusher); ok {
			next.ServeHTTP(&flushWriter{sw}, r)
		} else {
			next.ServeHTTP(sw, r)
		}
		returned = true
	})
}

// routeClass is path's class.
func routeClass(path string) string {
	under := func(prefixes ...string) bool {
		for _, p := range prefixes {
			if rest, ok := strings.CutPrefix(path, p); ok && (rest == "" || rest[0] == '/' || rest[0] == ':') {
				return true
			}
		}
		return false
	}
	switch {
	case under("/healthz", "/readyz", "/metrics"):
		return RouteHealth
	case under("/ui"):
		return RouteUI
	case under("/a2a"):
		return RouteA2A
	case under("/v1/runs", "/v1/sessions", "/v1/agents", "/v1/users", "/v1/walks"):
		return RouteRuns
	case under("/v1/_llm", "/v1/chat/completions", "/v1/embeddings", "/v1/audio"):
		return RouteLLM
	case under("/v1/_mcp"):
		return RouteMCP
	case under("/v1/_webhooks"), under("/v1/_teams") && strings.Contains(path, "/webhooks/"):
		return RouteWebhook
	case under("/v1/workspaces/exposures"):
		// {id}/… is the program's own page; {id} alone is loomcycle's state
		// of it.
		if id, _, page := strings.Cut(strings.TrimPrefix(path, "/v1/workspaces/exposures/"), "/"); page && id != "" {
			return RouteExposure
		}
		return RouteAPI
	case strings.HasPrefix(path, "/v1/_"):
		return RouteAdmin
	case under("/v1"):
		return RouteAPI
	}
	return RouteOther
}

// statusWriter keeps the status an answer was sent with. As with every
// wrapped writer, http.MaxBytesReader does not see the server's own one
// through it: a body over the limit is refused, and net/http closes the
// connection only when much of that body is still unread.
//
// It has no Write of its own: a body sent without a status is counted 200 when
// the handler returns, and 500 if the handler panics instead, since the body
// was cut short.
type statusWriter struct {
	http.ResponseWriter
	ctx    context.Context
	status string
}

// note keeps the first final status. An informational one (103) comes before
// it; 101 is final, since the connection then leaves HTTP.
func (w *statusWriter) note(code int) {
	if w.status != "" || code < 200 && code != http.StatusSwitchingProtocols {
		return
	}
	switch {
	case code >= 500 && errors.Is(w.ctx.Err(), context.Canceled):
		w.status = statusCallerGone
	case http.StatusText(code) == "":
		// A workspace program may answer with any number.
		w.status = "other"
	default:
		w.status = strconv.Itoa(code)
	}
}

func (w *statusWriter) WriteHeader(code int) {
	w.note(code)
	w.ResponseWriter.WriteHeader(code)
}

// Unwrap gives http.ResponseController the server's own writer: deadlines,
// and a WebSocket's Hijack.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// flushWriter is a statusWriter over a writer that can flush. The SSE routes
// ask for http.Flusher and answer JSON without it, so a writer that cannot
// flush must not claim to.
type flushWriter struct{ *statusWriter }

// Flush drops the error, as http.Flusher must.
func (w *flushWriter) Flush() { _ = w.FlushError() }

// FlushError is what http.ResponseController calls. Without it the controller
// stops at Flush and reports success, and package streamwrite never learns
// that a client stopped reading.
func (w *flushWriter) FlushError() error {
	w.note(http.StatusOK)
	return http.NewResponseController(w.ResponseWriter).Flush()
}
