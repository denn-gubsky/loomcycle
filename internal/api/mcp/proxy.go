// proxy.go — RFC R thin-client MCP transport.
//
// `loomcycle mcp --upstream <url>` runs in CLIENT mode: a stdio ↔
// /v1/_mcp proxy that forwards every JSON-RPC frame to the ONE
// authoritative runtime and holds NO runtime of its own (no providers,
// scheduler, sweepers, Store, or bus). This enforces the single-runtime
// invariant — a second loomcycle process is a control client, never a
// second runtime — which dissolves the cross-process interruption-wake
// bug (F15), the listener contention (F9), and the rogue-runtime wedge
// (F16): every meta-tool call, including interruption_resolve, lands on
// the runtime that actually owns the run.
//
// The upstream's HTTP MCP transport (http_transport.go) already
// implements the full surface, including SSE streaming for
// spawn_run+runEvents, so the client only does framing, one HTTP/SSE
// connection per request, auth-header injection, and Mcp-Session-Id
// continuity.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// ProxyConfig configures the thin-client proxy.
type ProxyConfig struct {
	// Upstream is the authoritative runtime's base URL, e.g.
	// http://127.0.0.1:8788. The proxy POSTs to <Upstream>/v1/_mcp.
	Upstream string
	// Token is the bearer for the runtime's /v1/* auth. Empty in
	// open mode (no auth middleware) — then no Authorization header.
	Token string
	// Logger is the structured log sink. nil → slog.Default(), which writes
	// to stderr. It must never write to stdout — stdout is the wire.
	Logger *slog.Logger
	// Client overrides the HTTP client. nil → a default with no overall
	// timeout (a streaming spawn_run holds the response open for the
	// whole run; an overall timeout would truncate it) but WITH a
	// ResponseHeaderTimeout and a sub-server-idle IdleConnTimeout (see below).
	Client *http.Client
	// ReconnectDelays is the backoff schedule for re-establishing a dropped
	// upstream connection after a transport error (an idle-reaped keep-alive
	// socket, or a brief server restart). Each entry is slept before the next
	// reconnect attempt; the first (index 0) is normally 0 for an immediate
	// retry. nil → a sensible default; a non-nil empty slice disables retry
	// (one attempt only — used by tests asserting fast failure).
	ReconnectDelays []time.Duration
	// ResponseHeaderTimeout bounds the wait for the upstream's response
	// HEADERS (not the streaming body — safe for a long spawn_run, whose
	// headers arrive immediately). Applied only when Client is nil. 0 → a
	// 60s default; use a large value to effectively disable.
	ResponseHeaderTimeout time.Duration
	// IdleConnTimeout closes pooled idle connections after this long. Applied
	// only when Client is nil. 0 → a 90s default, deliberately below the
	// runtime HTTP server's 120s IdleTimeout so the client reopens BEFORE the
	// server closes an idle keep-alive socket (which otherwise surfaces as a
	// transport error on the next call — the "drops a few minutes after last
	// use" symptom).
	IdleConnTimeout time.Duration
}

// ProxyClient is the thin-client MCP transport. Construct via
// NewProxyClient; drive via Serve.
type ProxyClient struct {
	cfg    ProxyConfig
	mcpURL string
	// client carries the ResponseHeaderTimeout — used for fast frames whose
	// headers arrive promptly. streamClient has NO header timeout — used for
	// agent-run / LLM tools (see longRunTools) whose response headers can
	// legitimately arrive minutes late; a header-timeout retry there would
	// DOUBLE-EXECUTE the run. When ProxyConfig.Client is set both point at it.
	client       *http.Client
	streamClient *http.Client

	// reconnectDelays is the resolved transport-error backoff schedule (from
	// cfg.ReconnectDelays or the default). Its length bounds the number of
	// reconnect retries before a transport failure is surfaced to the client.
	reconnectDelays []time.Duration

	// writeMu serialises stdout writes so concurrent forwards (and the
	// SSE frames of a streaming spawn_run) can't interleave bytes.
	writeMu sync.Mutex
	// wg tracks in-flight forward goroutines for clean shutdown.
	wg sync.WaitGroup

	// session holds the Mcp-Session-Id the upstream assigns at
	// initialize; echoed on every subsequent request.
	sessMu  sync.RWMutex
	session string

	// initFrame caches the client's initialize request so the proxy can
	// transparently RE-HANDSHAKE when the upstream invalidates the session
	// (its 30-min inactivity TTL, or a restart): replaying it mints a fresh
	// Mcp-Session-Id without the client (e.g. Claude Code) noticing — no
	// /exit-relaunch. reinitMu single-flights concurrent re-handshakes.
	initMu    sync.RWMutex
	initFrame []byte
	reinitMu  sync.Mutex
}

// mcpSessionExpiredCode is the JSON-RPC error code the upstream HTTP transport
// returns (with HTTP 404) for an unknown/expired Mcp-Session-Id — the signal to
// re-handshake. Mirrors internal/api/mcp/http_transport.go.
const mcpSessionExpiredCode = -32001

// initializedNotification is the parameterless post-initialize notification,
// replayed after a re-handshake to mark the fresh session initialized.
var initializedNotification = []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)

// defaultReconnectDelays is the transport-error backoff schedule when the
// caller supplies none: an immediate retry (handles an idle-reaped socket
// while the server is up), then growing waits that ride out a brief server
// restart. Capped so a truly-dead upstream still surfaces an error in ~7.5s.
var defaultReconnectDelays = []time.Duration{0, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second}

const (
	defaultResponseHeaderTimeout = 60 * time.Second
	// Below the runtime HTTP server's 120s IdleTimeout — reopen before it closes.
	defaultIdleConnTimeout = 90 * time.Second
)

// longRunTools are MCP tools whose upstream response can legitimately take
// minutes — an agent run or an LLM call — so the thin client MUST NOT impose a
// ResponseHeaderTimeout on them: a spawn_run without runEvents is single-shot
// JSON whose headers arrive only after the WHOLE run completes, and even a
// runEvents stream's first frame waits on the model. A header-timeout error
// triggers a reconnect retry (forward), and re-POSTing an in-flight spawn_run /
// compaction / evaluation would DOUBLE-EXECUTE it. Extend this set when adding
// an MCP tool that runs an agent or calls a model.
var longRunTools = map[string]bool{
	"spawn_run":   true,
	"spawn_runs":  true,
	"compact_run": true,
	"evaluation":  true,
	// configured_run op=start blocks for the whole run, like spawn_run; a
	// retry would start it twice (the second fails, but only after the first
	// was cut off mid-run).
	"configured_run": true,
	// teamdef op=run walks a team's graph, spawning each state's agent in
	// sequence — a single-shot response held open for minutes. Without this a
	// header timeout would reconnect-retry and re-execute the whole team.
	"teamdef": true,
	// file op=extract may take its whole extraction timeout (60s, the
	// default header timeout) and op=import builds a Document. A retry would
	// extract twice (a second .md) or import a second copy of the document.
	"file": true,
	// document op=copy_documents / move_documents re-embed every part they
	// write and can run for many minutes (a 318-document move took ~20), and
	// import_md builds a whole document. Under the header timeout the client
	// gave up at 60 s, the server cancelled the move with the request, and the
	// reconnect retry started it over. Every other document op is a quick
	// read or write, which a hung upstream now leaves waiting rather than
	// failing at 60 s — the price of not cutting a move off.
	"document": true,
	// modelconfig op=test calls a model, and may wait for a free slot first. A
	// retry would be another charged call.
	"modelconfig": true,
}

// newProxyTransport builds the thin client's HTTP transport. headerTimeout=0
// disables the ResponseHeaderTimeout (for the long-run client). idleTimeout
// closes pooled idle connections before the server severs them.
func newProxyTransport(idleTimeout, headerTimeout time.Duration) *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       idleTimeout,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: headerTimeout, // 0 → none (long-run tools)
	}
}

// NewProxyClient builds a thin-client proxy targeting Upstream.
func NewProxyClient(cfg ProxyConfig) *ProxyClient {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	client, streamClient := cfg.Client, cfg.Client
	if cfg.Client == nil {
		hdrTimeout := cfg.ResponseHeaderTimeout
		if hdrTimeout == 0 {
			hdrTimeout = defaultResponseHeaderTimeout
		}
		idleTimeout := cfg.IdleConnTimeout
		if idleTimeout == 0 {
			idleTimeout = defaultIdleConnTimeout
		}
		// Neither client has an overall timeout: a streaming spawn_run holds
		// the response BODY open for the whole run. ResponseHeaderTimeout (on
		// `client` only) bounds the wait for response HEADERS on FAST frames, so
		// a stalled upstream can't hang such a frame forever — Claude Code's own
		// tool-idle timeout does NOT apply to stdio servers, so nothing else
		// bounds it. Per-request cancellation rides the request context.
		client = &http.Client{Transport: newProxyTransport(idleTimeout, hdrTimeout)}
		streamClient = &http.Client{Transport: newProxyTransport(idleTimeout, 0)}
	}
	delays := cfg.ReconnectDelays
	if delays == nil {
		delays = defaultReconnectDelays
	}
	return &ProxyClient{
		cfg:             cfg,
		mcpURL:          strings.TrimRight(cfg.Upstream, "/") + "/v1/_mcp",
		client:          client,
		streamClient:    streamClient,
		reconnectDelays: delays,
	}
}

// Serve runs the read-forward-write loop until stdin closes or ctx is
// done. initialize is forwarded INLINE so the Mcp-Session-Id is captured
// before any later frame needs it; every other frame is forwarded on its
// own goroutine so a long streaming spawn_run can't head-of-line-block
// the frames behind it (the RFC O property, preserved across the proxy).
func (p *ProxyClient) Serve(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), maxHTTPRequestBodyBytes)

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		if len(line) == 0 {
			continue
		}
		if ctx.Err() != nil {
			break
		}

		var probe struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(line, &probe)

		if probe.Method == "initialize" {
			// Cache the handshake so we can replay it on a server-side session
			// expiry (re-handshake). Inline: capture the session before
			// forwarding anything that will need it (the upstream requires
			// Mcp-Session-Id on every non-initialize request).
			p.setInitFrame(line)
			p.forward(reqCtx, line, stdout)
			continue
		}

		p.wg.Add(1)
		safego.Go(reqCtx, "mcp.proxy_forward", func() {
			defer p.wg.Done()
			// A forward that panicked still answers its request, so the
			// client does not wait out its own timeout.
			answered := false
			defer func() {
				if !answered {
					p.replyError(stdout, line, "internal error")
				}
			}()
			p.forward(reqCtx, line, stdout)
			answered = true
		})
	}

	scanErr := scanner.Err()
	p.wg.Wait() // flush in-flight responses before returning
	if scanErr != nil {
		return fmt.Errorf("mcp proxy: read stdin: %w", scanErr)
	}
	return ctx.Err()
}

// forward POSTs one JSON-RPC frame to the upstream /v1/_mcp and relays the
// response, transparently recovering from a dropped upstream connection. It
// owns the transport-error reconnect loop: a connection refused/reset/EOF —
// an idle-reaped keep-alive socket (the "drops a few minutes after last use"
// symptom) or a brief server restart — is retried on a fresh connection with
// bounded backoff, rather than dead-ending as an error the MCP client can't
// recover from (Claude Code never auto-reconnects a stdio server, so the proxy
// must not surface a recoverable fault). A server-side session expiry
// (404/-32001) is handled one level down in forwardOnce via the re-handshake;
// a restart that BOTH drops the connection and invalidates the session
// composes: reconnect here, then re-handshake there.
func (p *ProxyClient) forward(ctx context.Context, frame []byte, stdout io.Writer) {
	isInit := frameMethod(frame) == "initialize"
	for attempt := 0; ; attempt++ {
		transportErr := p.forwardOnce(ctx, frame, stdout, !isInit)
		if transportErr == nil {
			return // response relayed — success, or a definitive error already sent
		}
		// A transport-level failure. initialize is never retried here (it IS the
		// handshake, driven inline by Serve). Otherwise retry on a fresh
		// connection until the backoff schedule is exhausted.
		if isInit || attempt >= len(p.reconnectDelays) {
			p.replyError(stdout, frame, "upstream unreachable: "+transportErr.Error())
			return
		}
		p.cfg.Logger.Warn("mcp proxy: upstream connection error — reconnecting", "attempt", attempt+1, "max_attempts", len(p.reconnectDelays), "err", transportErr)
		if !p.backoff(ctx, p.reconnectDelays[attempt]) {
			return // ctx cancelled during backoff — shutting down
		}
	}
}

// forwardOnce performs a SINGLE POST + relay attempt. It returns a non-nil
// error ONLY for a transport-level failure (the request never got a response)
// that the caller should retry; a nil return means the response — a success,
// an SSE stream, or a surfaced HTTP/JSON-RPC error — was already written to
// stdout and the frame is done. allowReinit gates the one-shot transparent
// re-handshake on a session-expiry (404/-32001); it is false on the single
// retry after a re-handshake so a still-broken session can't loop.
func (p *ProxyClient) forwardOnce(ctx context.Context, frame []byte, stdout io.Writer, allowReinit bool) error {
	sentSID := p.sessionID()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.mcpURL, bytes.NewReader(frame))
	if err != nil {
		p.replyError(stdout, frame, "build request: "+err.Error())
		return nil // a malformed request won't be fixed by a retry
	}
	req.Header.Set("Content-Type", "application/json")
	// Advertise both per the Streamable HTTP spec — strict servers 406
	// without text/event-stream when SSE is a possible response.
	req.Header.Set("Accept", "application/json, text/event-stream")
	if p.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.Token)
	}
	if sentSID != "" {
		req.Header.Set("Mcp-Session-Id", sentSID)
	}

	// Route agent-run / LLM tools through the no-header-timeout client so a slow
	// run isn't mistaken for a stall and retried (which would double-execute it).
	client := p.client
	if frameIsLongRun(frame) {
		client = p.streamClient
	}
	resp, err := client.Do(req)
	if err != nil {
		// Transport-level failure (connection refused/reset, EOF on a reaped
		// keep-alive socket, or the header timeout firing): the request got no
		// response. Signal the caller to reconnect+retry rather than surfacing
		// a dead-end error the MCP client can't recover from.
		return err
	}
	defer resp.Body.Close()

	// Capture the session id the upstream assigned (initialize) or
	// echoed. set-if-present is idempotent for subsequent requests.
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		p.setSessionID(sid)
	}

	// An HTTP-level error (bad session, auth, body too large) arrives as
	// a non-2xx with a non-JSON-RPC body. Surface it as a JSON-RPC error
	// addressed to this frame so the client gets a usable response.
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		// Self-heal: the upstream invalidated our session (its 30-min
		// inactivity TTL, or a restart). Re-run the initialize handshake to
		// mint a fresh session, then retry this frame ONCE — so the client
		// never sees the expiry (no /exit-relaunch). Only on the real
		// session-expiry signal, never for initialize itself, at most one retry.
		if allowReinit && sessionExpired(resp.StatusCode, body) && frameMethod(frame) != "initialize" {
			if rerr := p.reinitialize(ctx, sentSID); rerr != nil {
				p.cfg.Logger.Warn("mcp proxy: re-initialize after session expiry failed", "err", rerr)
			} else {
				// Retry on the fresh session. A transport error on the retry
				// bubbles up so the outer forward loop can reconnect+backoff.
				return p.forwardOnce(ctx, frame, stdout, false)
			}
		}
		p.replyError(stdout, frame, fmt.Sprintf("upstream HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
		return nil
	}

	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		// If the stream ends without ever delivering a frame carrying the
		// request id (the final tools/call response), the upstream dropped
		// mid-run — surface an error so the client isn't left waiting on a
		// spawn_run that will never answer. NOT retried: a spawn_run may have
		// already partially executed server-side.
		if !p.relaySSE(resp.Body, stdout) {
			p.replyError(stdout, frame, "upstream SSE stream ended before the final response")
		}
		return nil
	}

	// Single application/json response. An empty body (a notification has
	// no response) writes nothing.
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		p.replyError(stdout, frame, "read upstream response: "+err.Error())
		return nil
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	p.writeLine(stdout, bytes.TrimRight(body, "\n"))
	return nil
}

// backoff sleeps for d, returning false if ctx is cancelled first (the proxy
// is shutting down) so the caller stops retrying. d<=0 sleeps not at all.
func (p *ProxyClient) backoff(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// relaySSE reads the upstream text/event-stream and writes each JSON-RPC
// frame (one per `data:` line — loomcycle's sseWriter emits single-line
// data) to stdout as a newline-delimited frame, in arrival order. It
// returns true once it has relayed a frame carrying a request id (the
// final tools/call response), so the caller can tell a complete run from
// a stream that dropped after only run_event notifications (which have no
// id).
func (p *ProxyClient) relaySSE(body io.Reader, stdout io.Writer) bool {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), maxHTTPRequestBodyBytes)
	sawFinal := false
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue // skip blank separators / other SSE fields
		}
		data := bytes.TrimSpace(line[len("data:"):])
		if len(data) == 0 {
			continue
		}
		var probe struct {
			ID *int64 `json:"id"`
		}
		if json.Unmarshal(data, &probe) == nil && probe.ID != nil {
			sawFinal = true
		}
		p.writeLine(stdout, data)
	}
	return sawFinal
}

// writeLine emits one newline-delimited JSON-RPC frame to stdout under
// the write mutex (the stdio MCP framing the client expects).
func (p *ProxyClient) writeLine(stdout io.Writer, frame []byte) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if _, err := stdout.Write(frame); err != nil {
		p.cfg.Logger.Warn("mcp proxy: write stdout failed", "err", err)
		return
	}
	if _, err := stdout.Write([]byte("\n")); err != nil {
		p.cfg.Logger.Warn("mcp proxy: write newline failed", "err", err)
	}
}

// replyError writes a JSON-RPC error response addressed to the request's
// id, so a forward failure (dead upstream, HTTP error) doesn't leave the
// client waiting. Notifications (no id) get no response, by spec.
func (p *ProxyClient) replyError(stdout io.Writer, frame []byte, msg string) {
	id, ok := frameRequestID(frame)
	if !ok {
		p.cfg.Logger.Warn("mcp proxy: forward failed (notification dropped)", "err", msg)
		return
	}
	resp := loommcp.Response{
		JSONRPC: "2.0",
		ID:      id,
		Error:   &loommcp.Error{Code: -32603, Message: msg},
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		p.cfg.Logger.Error("mcp proxy: marshal error reply failed — reply dropped", "err", err)
		return
	}
	p.writeLine(stdout, raw)
}

func (p *ProxyClient) sessionID() string {
	p.sessMu.RLock()
	defer p.sessMu.RUnlock()
	return p.session
}

func (p *ProxyClient) setSessionID(id string) {
	p.sessMu.Lock()
	defer p.sessMu.Unlock()
	p.session = id
}

func (p *ProxyClient) setInitFrame(frame []byte) {
	cp := append([]byte(nil), frame...) // own the bytes; the scanner buffer is reused
	p.initMu.Lock()
	p.initFrame = cp
	p.initMu.Unlock()
}

func (p *ProxyClient) getInitFrame() []byte {
	p.initMu.RLock()
	defer p.initMu.RUnlock()
	return p.initFrame
}

// reinitialize re-runs the cached initialize handshake against the upstream to
// obtain a fresh Mcp-Session-Id after a server-side session expiry. staleSID is
// the session the failed request was sent with; if the live session already
// differs, another goroutine re-handshook concurrently and we reuse it
// (single-flight). The handshake POSTs are silent — their responses are NOT
// relayed to the client, which already completed its one initialize.
func (p *ProxyClient) reinitialize(ctx context.Context, staleSID string) error {
	p.reinitMu.Lock()
	defer p.reinitMu.Unlock()
	if cur := p.sessionID(); cur != "" && cur != staleSID {
		return nil // already refreshed by a concurrent forward
	}
	init := p.getInitFrame()
	if len(init) == 0 {
		return fmt.Errorf("no cached initialize to replay")
	}
	newSID, err := p.silentPost(ctx, init, "") // initialize ignores any session id; mints a fresh one
	if err != nil {
		return err
	}
	if newSID == "" {
		return fmt.Errorf("upstream returned no Mcp-Session-Id on re-initialize")
	}
	p.setSessionID(newSID)
	p.cfg.Logger.Info("mcp proxy: upstream session expired — re-initialized (fresh session, client uninterrupted)")
	// Mark the new session initialized (a notification; no response). The
	// upstream doesn't currently gate tools/call on it, but this keeps the
	// handshake spec-correct + future-proof.
	if _, nerr := p.silentPost(ctx, initializedNotification, newSID); nerr != nil {
		p.cfg.Logger.Warn("mcp proxy: notifications/initialized after re-init failed", "err", nerr)
	}
	return nil
}

// silentPost POSTs a frame to the upstream WITHOUT relaying the response to
// stdout — used for the re-handshake (replaying initialize + initialized). It
// returns the Mcp-Session-Id the upstream set, if any.
func (p *ProxyClient) silentPost(ctx context.Context, frame []byte, sid string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.mcpURL, bytes.NewReader(frame))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if p.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.Token)
	}
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("upstream HTTP %d", resp.StatusCode)
	}
	return resp.Header.Get("Mcp-Session-Id"), nil
}

// sessionExpired reports whether an upstream response is the "session not found
// or expired" signal: HTTP 404 carrying JSON-RPC error code -32001. Keying on
// the code (not any 404) avoids re-handshaking on unrelated errors.
func sessionExpired(status int, body []byte) bool {
	if status != http.StatusNotFound {
		return false
	}
	var e struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &e) == nil && e.Error != nil && e.Error.Code == mcpSessionExpiredCode
}

// frameMethod extracts the JSON-RPC method from a frame (best-effort).
func frameMethod(frame []byte) string {
	var probe struct {
		Method string `json:"method"`
	}
	_ = json.Unmarshal(frame, &probe)
	return probe.Method
}

// frameIsLongRun reports whether a frame is a tools/call for a long-running
// tool (an agent run or an LLM call — see longRunTools), which must bypass the
// ResponseHeaderTimeout to avoid a retry double-executing it.
func frameIsLongRun(frame []byte) bool {
	var probe struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(frame, &probe) != nil {
		return false
	}
	return probe.Method == "tools/call" && longRunTools[probe.Params.Name]
}
