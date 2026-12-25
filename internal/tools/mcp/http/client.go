// Package http implements an MCP transport over HTTP. v0.3 supports the
// "single POST → JSON response" path of the MCP streamable-HTTP spec —
// enough for tool dispatch but not for server-pushed notifications. SSE
// upgrade can be added later without changing the Caller surface.
//
// Per-session state is held in the Mcp-Session-Id header the server
// hands out on the initialize response. The Client stores it after the
// first successful Call and attaches it to subsequent requests
// (including notifications). If the server invalidates a session it
// returns 404 with a JSON-RPC error; the Client surfaces that and the
// pool's Healthy check evicts the entry.
package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

const (
	defaultTimeout = 5 * time.Minute
	// sessionHeader is the MCP streamable-HTTP session correlator.
	sessionHeader = "Mcp-Session-Id"
)

// Config configures an HTTP MCP client.
type Config struct {
	// URL is the absolute endpoint, e.g. "https://mcp.example.com/v1".
	URL string
	// Headers are added to every request. Useful for Authorization tokens
	// per-tenant when the operator deploys a multi-tenant MCP server.
	Headers map[string]string
	// HTTPClient overrides the default. Tests pass an httptest-driven
	// client; production passes nil to use the package default.
	HTTPClient *http.Client
	// BlockPrivateIPs, when true, makes the default client refuse to dial
	// private / loopback / metadata IPs at connect time (DNS-rebinding
	// protection). The caller decides: the MCP pool sets it for every server a
	// tenant registered at runtime, and for the operator's own servers (yaml,
	// or an operator-authored version, commonly on localhost or a private
	// network) only when LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS=0. Ignored when
	// HTTPClient is set.
	BlockPrivateIPs bool
	// PrivateHostAllowlist exempts specific hosts from BlockPrivateIPs (the
	// operator's vouch list, reusing LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST).
	PrivateHostAllowlist []string
	// CredSubstitute, when set, resolves RFC AR $cred:<name> tokens in a header
	// value against the tenant credential store using the request ctx's run
	// identity (so per-USER tokens bind per-request — the pooled client serves
	// many users, each getting their own credential). Returns (substituted,
	// unresolvedNames, error). targetURL is the server's URL: a credential
	// restricted by allowed_urls resolves only when it covers it, and then pins
	// ctx (netguard.Pin), which do() made pinnable. nil = $cred: binding
	// disabled. A func-typed field keeps this package free of an
	// internal/credential import.
	CredSubstitute func(ctx context.Context, s, targetURL string) (string, []string, error)
	// PropagateTraceContext sends the calling span as traceparent (W3C trace
	// context) so an operator's MCP server can join the run's trace. The
	// caller sets it only for the operator's own servers (yaml, or saved with
	// operator authority): a server a tenant registered names a host loomcycle
	// does not vouch for, and trace ids stay out of hosts a model or a tenant
	// chose.
	PropagateTraceContext bool
	// AnonymousDiscovery (the server's discovery: anonymous) leaves out, on a
	// discovery handshake (tools.IsMCPDiscovery), every header that names a
	// credential. A tool call sends them all.
	AnonymousDiscovery bool
	// MaxResponseBytes caps one response body (the operator's
	// LOOMCYCLE_MCP_MAX_FRAME_BYTES, which caps a stdio line too). Zero
	// takes DefaultMaxResponseBytes.
	MaxResponseBytes int64
	// CallTimeout is the server's call_timeout_seconds, 0 when it sets none.
	// The pool ends a call that passes it; here it only raises the client's
	// own limit on one request, which would otherwise end a longer call at
	// defaultTimeout. Ignored when HTTPClient is set.
	CallTimeout time.Duration
}

// DefaultMaxResponseBytes is the body cap when none is configured. The
// body was read unbounded before; a server could make the runtime hold
// whatever it chose to send.
const DefaultMaxResponseBytes = 16 << 20

// Client speaks MCP over HTTP. Implements mcp.Caller.
type Client struct {
	url     string
	headers map[string]string
	http    *http.Client

	ids  mcp.IDGenerator
	dead atomic.Bool // set to true on session invalidation; Healthy returns false

	sessMu    sync.Mutex
	sessionID string // populated after first response that carries one
	// initParams are the params of the last initialize this client sent,
	// so it can open a new session after a token refresh.
	initParams any

	// usesOAuth: a header names an $oauth: credential, so a request the
	// server refuses as invalid_token is refreshed and retried once.
	usesOAuth bool
	// reinitMu lets one call re-open a session after a refresh; the calls
	// refused beside it wait and use the new one.
	reinitMu sync.Mutex

	maxBody int64

	// credSubstitute resolves $cred:<name> header tokens per-request (RFC AR).
	credSubstitute func(ctx context.Context, s, targetURL string) (string, []string, error)

	propagateTrace     bool
	anonymousDiscovery bool
}

// New constructs a Client. URL must be absolute.
func New(cfg Config) (*Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("mcp http: URL is required")
	}
	timeout := max(defaultTimeout, cfg.CallTimeout)
	hc := cfg.HTTPClient
	if hc == nil {
		if cfg.BlockPrivateIPs {
			// Opt-in DNS-rebinding guard: an allowlisted MCP host that rebinds to
			// a private/metadata IP is refused at dial time. Default path stays a
			// plain client (unchanged) so internal/localhost MCP servers work.
			hc = netguard.NewGuardedClient(timeout, cfg.PrivateHostAllowlist)
		} else {
			hc = &http.Client{Timeout: timeout}
		}
	}
	maxBody := cfg.MaxResponseBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxResponseBytes
	}
	return &Client{
		url:     cfg.URL,
		headers: cfg.Headers,
		// A request carrying a credential restricted to this URL is pinned
		// (do) and follows no redirect, whichever client was chosen.
		// GuardCleartext: a credential restricted to an http URL on the
		// operator's private hosts (RFC IG) is never sent through a proxy,
		// and do's WithCleartextPinnable lets it resolve here.
		http:           netguard.GuardCleartext(netguard.HonorPins(hc)),
		credSubstitute: cfg.CredSubstitute,
		maxBody:        maxBody,
		usesOAuth:      headersUseOAuth(cfg.Headers),
		propagateTrace: cfg.PropagateTraceContext,

		anonymousDiscovery: cfg.AnonymousDiscovery,
	}, nil
}

// NamesCredential reports whether a header value names a credential resolved
// per request: $cred:, $oauth:, $ghapp:, ${run.user_bearer} or
// ${run.credentials.<name>}, with or without a fallback.
func NamesCredential(headerValue string) bool {
	return credentialKinds(headerValue) != mcp.CredentialKinds{}
}

// credentialNote is what the requests of one call did with the credentials the
// server's headers name.
type credentialNote struct {
	sent    mcp.CredentialKinds
	dropped mcp.CredentialKinds // the header was left out: it did not resolve
}

type credentialNoteKey struct{}

// withCredentialNote returns a ctx on which do keeps the note (see mark).
func withCredentialNote(ctx context.Context) (context.Context, *credentialNote) {
	n := &credentialNote{}
	return context.WithValue(ctx, credentialNoteKey{}, n), n
}

func credentialNoteOf(ctx context.Context) *credentialNote {
	if n, ok := ctx.Value(credentialNoteKey{}).(*credentialNote); ok {
		return n
	}
	return &credentialNote{}
}

// mark records the note on err when it is the server's refusal.
func (n *credentialNote) mark(err error) error {
	var se *mcp.HTTPStatusError
	if errors.As(err, &se) {
		se.Sent, se.Dropped = n.sent, n.dropped
	}
	return err
}

// credentialKinds are the kinds of credential a header value names.
func credentialKinds(headerValue string) mcp.CredentialKinds {
	return mcp.CredentialKinds{
		Stored: credential.HasAnyRef(headerValue),
		PerRun: runBearerRe.MatchString(headerValue) || runCredRe.MatchString(headerValue),
	}
}

func headersUseOAuth(h map[string]string) bool {
	for _, v := range h {
		if credential.HasOAuthRef(v) {
			return true
		}
	}
	return false
}

// Call sends a JSON-RPC request and waits for the JSON response.
//
//   - 200 OK with JSON body → decode and return.
//   - 404 with JSON-RPC error → marks the client dead, surfaces the error.
//   - 401 invalid_token on a server whose headers name an $oauth:
//     credential → refresh it, re-open a session tied to the old token,
//     and send the request once more (refreshAndRetry).
//   - Other 4xx/5xx → transport error.
//   - Network failure → transport error.
func (c *Client) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if c.dead.Load() {
		return nil, errors.New("mcp http: session invalidated; create a new client")
	}
	if method == "initialize" {
		c.sessMu.Lock()
		c.initParams = params
		c.sessMu.Unlock()
	}
	var attempt *credential.OAuthAttempt
	if c.usesOAuth {
		attempt = credential.NewOAuthAttempt()
		ctx = credential.WithOAuthAttempt(ctx, attempt)
	}
	ctx, note := withCredentialNote(ctx)
	id, body, err := encodeRequest(c.ids.Next(), method, params)
	if err != nil {
		return nil, err
	}
	resp, respBody, sid, err := c.post(ctx, body, true)
	if err != nil {
		return nil, err
	}
	if attempt != nil && attempt.Sent() && refusedAsInvalidToken(resp) {
		if resp, respBody, err = c.refreshAndRetry(ctx, attempt, method, sid, body); err != nil {
			return nil, note.mark(err)
		}
	}
	out, err := c.decode(id, resp, respBody)
	return out, note.mark(err)
}

// refreshAndRetry answers a request refused as invalid_token: the server
// did not run it, so sending it again is safe. The token is refreshed (the
// substitution under attempt does it); a session the client holds is
// re-opened first, in case the server tied it to the refused token; and
// the request goes once more. A second refusal needs the credential's
// owner.
func (c *Client) refreshAndRetry(ctx context.Context, attempt *credential.OAuthAttempt, method, sid string, body []byte) (*http.Response, []byte, error) {
	slog.InfoContext(ctx, "mcp http: the server refused the OAuth access token; refreshing it and retrying once", "url", c.url, "method", method)
	if err := attempt.Rejected(ctx); err != nil {
		return nil, nil, oauthRefusedErr(err)
	}
	if method != "initialize" && sid != "" {
		if err := c.reinitialize(ctx, attempt, sid); err != nil {
			return nil, nil, err
		}
	}
	resp, respBody, _, err := c.post(ctx, body, true)
	if err != nil {
		return nil, nil, err
	}
	if refusedAsInvalidToken(resp) {
		return nil, nil, c.refusedAgain(ctx, attempt)
	}
	return resp, respBody, nil
}

// reinitialize opens a new session for the refreshed token, unless another
// call already replaced sid. Assumed rather than probed: a server that does
// not tie its session to the token just opens another, which costs one
// round trip, while one that does would answer the old session 404 and
// this client would be dropped.
func (c *Client) reinitialize(ctx context.Context, attempt *credential.OAuthAttempt, sid string) error {
	c.reinitMu.Lock()
	defer c.reinitMu.Unlock()
	c.sessMu.Lock()
	current, params := c.sessionID, c.initParams
	c.sessMu.Unlock()
	if current != sid || params == nil {
		return nil
	}
	id, body, err := encodeRequest(c.ids.Next(), "initialize", params)
	if err != nil {
		return err
	}
	// Without the old session: the new one comes back on the answer.
	resp, respBody, _, err := c.post(ctx, body, false)
	if err != nil {
		return err
	}
	if refusedAsInvalidToken(resp) {
		return c.refusedAgain(ctx, attempt)
	}
	if _, err := c.decode(id, resp, respBody); err != nil {
		return fmt.Errorf("mcp http: re-initialize after an OAuth token refresh: %w", err)
	}
	return c.Notify(ctx, "notifications/initialized", nil)
}

// refusedAgain is the server refusing the refreshed token too: no third
// try. The credential moves to needs_reauth.
func (c *Client) refusedAgain(ctx context.Context, attempt *credential.OAuthAttempt) error {
	err := attempt.Rejected(ctx)
	slog.WarnContext(ctx, "mcp http: the server refused a refreshed OAuth access token; the credential needs its owner to connect it again", "url", c.url)
	return oauthRefusedErr(err)
}

// oauthRefusedErr is what the model sees of a refused OAuth token: the fix,
// and the two sentinels, never the credential error's own text (operator
// detail) or a token.
func oauthRefusedErr(err error) error {
	if err == nil {
		err = credential.ErrOAuthReauthRequired
	}
	if !errors.Is(err, credential.ErrOAuthReauthRequired) {
		return statusErrorf(http.StatusUnauthorized, "the server refused the OAuth access token, which could not be refreshed: %w", tools.ErrRunCredentialUnavailable)
	}
	return statusErrorf(http.StatusUnauthorized, "the server refused the OAuth access token after a refresh; it needs an OAuth connection its owner must connect (again) with oauth_connect_start: %w (%w)",
		tools.ErrRunCredentialUnavailable, credential.ErrOAuthReauthRequired)
}

// statusErrorf is an error from a server's answer, carrying its HTTP status.
func statusErrorf(status int, format string, a ...any) error {
	return &mcp.HTTPStatusError{Status: status, Err: fmt.Errorf(format, a...)}
}

// invalidTokenRe finds error="invalid_token" in a challenge (RFC 6750 §3).
var invalidTokenRe = regexp.MustCompile(`(?i)(?:^|[\s,])error\s*=\s*"?invalid_token"?(?:$|[\s,])`)

// bearerSchemeRe finds the Bearer scheme in a challenge.
var bearerSchemeRe = regexp.MustCompile(`(?i)(?:^|[\s,])bearer(?:$|\s)`)

// refusedAsInvalidToken reports a 401 whose Bearer challenge says the token
// is not accepted. Any other 401 (no challenge, another error, another
// scheme) is answered as it always was.
func refusedAsInvalidToken(resp *http.Response) bool {
	if resp.StatusCode != http.StatusUnauthorized {
		return false
	}
	for _, v := range resp.Header.Values("WWW-Authenticate") {
		if bearerSchemeRe.MatchString(v) && invalidTokenRe.MatchString(v) {
			return true
		}
	}
	return false
}

func encodeRequest(id int64, method string, params any) (int64, []byte, error) {
	req, err := mcp.NewRequest(id, method, params)
	if err != nil {
		return 0, nil, err
	}
	body, err := json.Marshal(req)
	return id, body, err
}

// post sends body and reads the answer, bounded. withSession sends the
// session the client holds; sid is the one sent. A session the answer
// names is kept.
func (c *Client) post(ctx context.Context, body []byte, withSession bool) (*http.Response, []byte, string, error) {
	resp, sid, err := c.do(ctx, body, withSession)
	if err != nil {
		return nil, nil, "", err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		return nil, nil, "", fmt.Errorf("read body: %w", err)
	}
	if int64(len(respBody)) > c.maxBody {
		return nil, nil, "", fmt.Errorf("mcp http: the response passed the %d-byte limit (LOOMCYCLE_MCP_MAX_FRAME_BYTES); a large file is better fetched by URL", c.maxBody)
	}

	if newSID := resp.Header.Get(sessionHeader); newSID != "" {
		c.sessMu.Lock()
		c.sessionID = newSID
		c.sessMu.Unlock()
	}
	return resp, respBody, sid, nil
}

// decode turns the answer to request id into its result.
func (c *Client) decode(id int64, resp *http.Response, respBody []byte) (json.RawMessage, error) {
	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted:
		// Fall through to parse.
	case resp.StatusCode == http.StatusNotFound:
		// Session was invalidated server-side. Mark dead so the pool
		// evicts and respawns on next Get.
		c.dead.Store(true)
		return nil, statusErrorf(resp.StatusCode, "mcp http: session invalidated (404): %s", strings.TrimSpace(string(respBody)))
	default:
		return nil, statusErrorf(resp.StatusCode, "mcp http: %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	if len(bytes.TrimSpace(respBody)) == 0 {
		// Some servers return 202 + empty body for notifications-as-requests.
		// For a real Call we expect a JSON-RPC response.
		return nil, errors.New("mcp http: empty response body for request")
	}

	// MCP Streamable HTTP servers may reply with either application/json
	// (single-shot) or text/event-stream. Both are spec-compliant — we accept
	// whichever the server picked. A stream may carry notifications (progress,
	// a log line) and requests of the server's own before the answer.
	jsonBody := respBody
	if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "text/event-stream") {
		answer, err := sseAnswer(respBody)
		if err != nil {
			return nil, err
		}
		jsonBody = answer
	}

	var rpcResp mcp.Response
	if err := json.Unmarshal(jsonBody, &rpcResp); err != nil {
		return nil, fmt.Errorf("mcp http: decode response: %w (body: %s)", err, truncate(string(respBody), 200))
	}
	// JSON-RPC 2.0 requires the response id to match the request id. The
	// streamable-HTTP single-POST shape makes correlation implicit, but a
	// misbehaving server returning a stale id is a protocol violation we
	// surface rather than silently accept (and feed back to the model).
	if rpcResp.ID != id {
		return nil, fmt.Errorf("mcp http: response id %d does not match request id %d (server protocol violation)", rpcResp.ID, id)
	}
	if rpcResp.Error != nil {
		return nil, rpcResp.Error
	}
	return rpcResp.Result, nil
}

// Notify sends a JSON-RPC notification (no response expected). MCP servers
// respond 202 Accepted to notifications. ctx caps the request — callers
// pass the same ctx they used for surrounding Call invocations so a
// run-level cancellation tears down the whole chain consistently.
func (c *Client) Notify(ctx context.Context, method string, params any) error {
	if c.dead.Load() {
		return errors.New("mcp http: session invalidated")
	}
	n, err := mcp.NewNotification(method, params)
	if err != nil {
		return err
	}
	body, err := json.Marshal(n)
	if err != nil {
		return err
	}
	ctx, note := withCredentialNote(ctx)
	resp, _, err := c.do(ctx, body, true)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return note.mark(statusErrorf(resp.StatusCode, "mcp http notify: %d", resp.StatusCode))
	}
	return nil
}

// Healthy reports whether the client can still reach the server. Returns
// false once we've observed a session-invalidated 404; the pool will then
// evict + respawn on the next Get.
func (c *Client) Healthy() bool { return !c.dead.Load() }

// Close drops the client's idle connections: its transport is its own
// (netguard.GuardCleartext clones it) and may keep them for ever, and the pool
// closes clients as callers come and go. A request in flight finishes.
func (c *Client) Close() error {
	c.http.CloseIdleConnections()
	return nil
}

// do performs one POST with the JSON-RPC body and returns the raw http
// response (caller closes Body) and the session it sent. Adds the operator
// headers, and the session header when withSession.
func (c *Client) do(ctx context.Context, body []byte, withSession bool) (*http.Response, string, error) {
	// Pinnable before the headers resolve: a credential restricted by
	// allowed_urls resolves for c.url and pins this request, so the client
	// will not follow a redirect that would carry it elsewhere. Cleartext-
	// pinnable (RFC IG): the request is sent with this ctx through a
	// GuardCleartext client, so one restricted to an http URL on the
	// operator's private hosts may resolve, and its connection must reach a
	// private address.
	ctx = netguard.WithCleartextPinnable(ctx)
	req, err := http.NewRequestWithContext(ctx, "POST", c.url, bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	// MCP Streamable HTTP spec (2024-11-05) requires the client to advertise
	// both content-types. Servers that conform strictly (e.g., the official
	// @modelcontextprotocol/sdk's WebStandardStreamableHTTPServerTransport)
	// reject anything else with HTTP 406 Not Acceptable. The server picks
	// per-request whether to reply JSON or SSE based on what the response
	// shape is; we must accept both.
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.propagateTrace {
		lcotel.InjectTraceContext(ctx, req.Header)
	}
	// v0.8.x per-run MCP bearer: substitute ${run.user_bearer} (and
	// the ${run.user_bearer:-FALLBACK} POSIX form) at request-build
	// time. The Client is shared across runs (see pool.go's contract),
	// so substitution MUST be per-request — never against c.headers
	// in-place.
	//
	// An unresolved reference REFUSES THE CALL (RFC DD Gap 6). It used to drop
	// the header and send the request anyway, on the theory that the peer's own
	// 401 was more debuggable than a loomcycle-side failure. That holds only
	// when the peer authenticates: one that does not simply serves the call as
	// anonymous — same request, different identity, no error anywhere. And a
	// 401 tells an agent it hit an auth problem it might retry past, not that
	// this run no longer carries the credential at all.
	//
	// A resumed run is where this actually bites: per-run secrets are never
	// written into a snapshot envelope (it is portable by design), so after a
	// restore they are genuinely gone.
	//
	// The operator's documented opt-out is the POSIX fallback form
	// (${run.user_bearer:-...}), which resolves and never reaches here.
	//
	// SCOPE: only when a RUN made the call. This same method also serves the
	// boot-time enumeration handshake, which runs on a bare context.Background()
	// — there is no run, so "this run does not carry the credential" is not a
	// statement about anything, and refusing would fail every static MCP server
	// whose headers use a per-run credential before any run exists. Those keep
	// the old drop-and-warn: nothing is authenticated yet, and the per-call
	// refusal below is what actually protects the request that carries data.
	// A discovery handshake (tools.WithMCPDiscovery) is the same kind of
	// request: it fetches only the tool list. What it lists is shown to the
	// whole tenant, so its stored credentials resolve at tenant scope whoever
	// is on ctx, and with discovery: anonymous it names none at all.
	runIdent := tools.RunIdentity(ctx)
	discovery := tools.IsMCPDiscovery(ctx)
	anonymous := discovery && c.anonymousDiscovery
	refuseUnresolved := tools.HasRunIdentity(ctx) && !discovery
	var bearer string
	var runCreds map[string]string
	if !anonymous {
		if bearer, runCreds, err = c.runBearer(ctx, runIdent); err != nil {
			return nil, "", err
		}
	}
	credCtx := ctx
	if discovery {
		credCtx = tenantScope(ctx, runIdent)
	}
	note := credentialNoteOf(ctx)
	ids := callerIDs(ctx)
	for k, v := range c.headers {
		if anonymous && NamesCredential(v) {
			continue
		}
		// Two-pass substitution: legacy ${run.user_bearer} first
		// (v0.8.x single-bearer form), then RFC F ${run.credentials.<n>}.
		// Both are no-ops when their token isn't present; ordering
		// preserves v0.8.x behaviour bit-for-bit when only the legacy
		// form is in play.
		subV, drop := substituteRunVars(v, bearer)
		if drop {
			// The log carries the operator's triage detail (which server, which
			// run); the returned error does not — that one is model-visible.
			slog.WarnContext(ctx, "mcp http: ${run.user_bearer} unresolved for header; "+unresolvedAction(ctx),
				"header", k, "url", c.url, "agent_id", runIdent.AgentID, "bearer", tokenPrefix(runIdent.UserBearer))
			if refuseUnresolved {
				return nil, "", fmt.Errorf("header %q needs ${run.user_bearer}, which this run does not carry: %w", k, tools.ErrRunCredentialUnavailable)
			}
			note.dropped.PerRun = true
			continue
		}
		subV, credDrop, missingCreds := substituteCredentialRefs(subV, runCreds)
		if credDrop {
			slog.WarnContext(ctx, "mcp http: ${run.credentials.<name>} unresolved for header; "+unresolvedAction(ctx),
				"header", k, "url", c.url, "agent_id", runIdent.AgentID, "missing", missingCreds)
			if refuseUnresolved {
				return nil, "", fmt.Errorf("header %q needs credential(s) %v, which this run does not carry: %w", k, missingCreds, tools.ErrRunCredentialUnavailable)
			}
			note.dropped.PerRun = true
			continue
		}
		// RFC AR $cred:<name> — durable tenant/user credential store, resolved
		// per-request from the run identity (so per-user tokens bind correctly on
		// this pooled client). Refuse on an unresolved ref or a resolve error,
		// rather than sending a literal "$cred:foo" downstream — or sending
		// nothing at all.
		if c.credSubstitute != nil {
			resolvedV, unresolved, cerr := c.credSubstitute(credCtx, subV, c.url)
			if cerr != nil {
				slog.WarnContext(ctx, "mcp http: $cred resolve failed for header; "+unresolvedAction(ctx),
					"header", k, "url", c.url, "agent_id", runIdent.AgentID, "err", cerr)
				if refuseUnresolved {
					// An OAuth credential that lost or never had its grant
					// needs a person, not a retry: say so.
					if errors.Is(cerr, credential.ErrOAuthReauthRequired) || errors.Is(cerr, credential.ErrOAuthNotConnected) {
						return nil, "", fmt.Errorf("header %q needs an OAuth connection its owner must connect (again) with oauth_connect_start: %w", k, tools.ErrRunCredentialUnavailable)
					}
					// The resolve error text is operator-side (it can name a
					// store or a scope), so the model sees only that it did not
					// resolve.
					return nil, "", fmt.Errorf("header %q needs a stored credential that could not be resolved: %w", k, tools.ErrRunCredentialUnavailable)
				}
				note.dropped.Stored = true
				continue
			}
			if len(unresolved) > 0 {
				slog.WarnContext(ctx, "mcp http: $cred unresolved for header; "+unresolvedAction(ctx),
					"header", k, "url", c.url, "agent_id", runIdent.AgentID, "credentials", unresolved)
				if refuseUnresolved {
					return nil, "", fmt.Errorf("header %q needs stored credential(s) %v, which are not available to this run: %w", k, unresolved, tools.ErrRunCredentialUnavailable)
				}
				note.dropped.Stored = true
				continue
			}
			subV = resolvedV
		}
		// RFC BI P2b — non-secret run identifiers (${run.root_run_id},
		// ${run.user_id}, …) an operator forwards to a downstream MCP server so
		// it knows who calls. Never drops (empty when the run carries none).
		subV = substituteRunIDs(subV, ids)
		req.Header.Set(k, subV)
		note.sent = note.sent.With(credentialKinds(v))
	}
	sid := ""
	if withSession {
		c.sessMu.Lock()
		sid = c.sessionID
		c.sessMu.Unlock()
	}
	if sid != "" {
		req.Header.Set(sessionHeader, sid)
	}
	resp, err := c.http.Do(req)
	return resp, sid, err
}

// runBearer returns the run's bearer as this request sends it, and its
// credentials map with the bearer's "default" copy to match.
//
// A webhook's or a schedule's user_bearer is a stored credential reference,
// "$cred:<name>", carried into the run unopened. It is resolved here, for
// this server's URL, and at TENANT level only: the definition's author named
// it, and the run's user and its calling agent are not the author — at the
// run's user scope a same-named personal credential would shadow the
// tenant's, so a schedule written with someone's user_id, or a webhook whose
// user_id comes from the delivery, would send that person's token. It is
// therefore resolved on its own, apart from any $cred: the operator wrote in
// the header, which keeps resolving for the run's full identity.
func (c *Client) runBearer(ctx context.Context, ident tools.RunIdentityValue) (string, map[string]string, error) {
	bearer, creds := ident.UserBearer, ident.UserCredentials
	// The bearer takes a $cred: reference or a literal. An $oauth: reference
	// in it would be resolved by the header's own pass below, for the run's
	// user rather than at tenant level where the bearer belongs.
	if credential.HasOAuthRef(bearer) && c.headersUseBearer() {
		slog.WarnContext(ctx, "mcp http: the run's bearer names an $oauth: credential, which a bearer cannot; refusing", "url", c.url, "agent_id", ident.AgentID)
		return "", nil, fmt.Errorf("this run's bearer names an $oauth: credential, which is refused: %w", tools.ErrRunCredentialUnavailable)
	}
	if _, isRef := credential.ParseRef(bearer); !isRef || !c.headersUseBearer() {
		// Not a reference, or no header sends it: a server the bearer is not
		// for must not have its calls refused over the bearer's URL list.
		return bearer, creds, nil
	}
	if c.credSubstitute == nil {
		slog.WarnContext(ctx, "mcp http: the run's bearer is a stored credential and this server resolves none; refusing", "url", c.url, "agent_id", ident.AgentID)
		return "", nil, fmt.Errorf("this run's bearer is a stored credential, which this server cannot resolve: %w", tools.ErrRunCredentialUnavailable)
	}
	v, unresolved, err := c.credSubstitute(tenantScope(ctx, ident), bearer, c.url)
	if err != nil || len(unresolved) > 0 {
		slog.WarnContext(ctx, "mcp http: the run's stored bearer did not resolve", "url", c.url, "agent_id", ident.AgentID, "err", err, "unresolved", unresolved)
		return "", nil, fmt.Errorf("this run's bearer is a stored credential that could not be resolved: %w", tools.ErrRunCredentialUnavailable)
	}
	// The header is resolved again for the operator's own $cred: tokens; a
	// value that itself spelled one would be resolved for the run's user.
	if credential.HasAnyRef(v) {
		return "", nil, fmt.Errorf("this run's stored bearer holds a credential reference, which is refused: %w", tools.ErrRunCredentialUnavailable)
	}
	if creds["default"] == bearer {
		out := make(map[string]string, len(creds))
		for k, cv := range creds {
			out[k] = cv
		}
		out["default"] = v
		creds = out
	}
	return v, creds, nil
}

// tenantScope is ctx with ident's user and agent removed, so a stored
// credential resolves at tenant scope only.
func tenantScope(ctx context.Context, ident tools.RunIdentityValue) context.Context {
	ident.UserID = ""
	// A tenant-scope lookup never resolves through a lend (RFC IK); the
	// engine already skips one with no agent, and this keeps it so.
	ident.CredentialLend = nil
	return tools.WithAgentName(tools.WithRunIdentity(ctx, ident), "")
}

// headersUseBearer reports whether a header of this server sends the run's
// bearer: ${run.user_bearer}, or ${run.credentials.default}, its copy.
func (c *Client) headersUseBearer() bool {
	for _, v := range c.headers {
		if runBearerRe.MatchString(v) {
			return true
		}
		for _, m := range runCredRe.FindAllStringSubmatch(v, -1) {
			if m[1] == "default" {
				return true
			}
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// sseAnswer returns the JSON-RPC response in a complete SSE body: the first
// message that is not the server's own notification or request. Those have a
// method, which a response never has; their id says nothing, since a server
// numbers its requests itself and may use the id we did. They are passed
// over: a client that does not answer them is allowed by the spec, and nothing
// here consumes progress yet.
func sseAnswer(body []byte) ([]byte, error) {
	seen := false
	for rest := body; ; {
		data, next, ok := nextSSEData(rest)
		if !ok {
			break
		}
		seen, rest = true, next
		var probe struct {
			Method string `json:"method"`
		}
		// Data that is not JSON is returned: decoding it reports the error.
		if json.Unmarshal(data, &probe) == nil && probe.Method != "" {
			continue
		}
		return data, nil
	}
	if !seen {
		return nil, fmt.Errorf("mcp http: SSE response has no data line (body: %s)", truncate(string(body), 200))
	}
	return nil, fmt.Errorf("mcp http: the SSE response ended without an answer to the request (body: %s)", truncate(string(body), 200))
}

// nextSSEData returns the payload of the first SSE frame in body that has one,
// joined from its `data:` lines, and what follows that frame. SSE format per
// HTML Living Standard: a blank line ends a frame, and several data lines in
// one frame are joined with `\n`. ok is false when no data line is left.
func nextSSEData(body []byte) (data, rest []byte, ok bool) {
	for len(body) > 0 {
		var line []byte
		line, body, _ = bytes.Cut(body, []byte("\n"))
		// Trim trailing CR (SSE permits CRLF).
		line = bytes.TrimRight(line, "\r")
		if len(line) == 0 {
			// Blank line ends the current frame.
			if ok {
				return data, body, true
			}
			continue
		}
		if payload, isData := bytes.CutPrefix(line, []byte("data:")); isData {
			// SSE permits a single optional space after the colon.
			payload = bytes.TrimPrefix(payload, []byte(" "))
			if ok {
				data = append(data, '\n')
			}
			data = append(data, payload...)
			ok = true
		}
		// `event:`, `id:`, `retry:` and unknown fields are ignored.
	}
	return data, nil, ok
}

// unresolvedAction names what happened for the operator log, so a run's refusal
// and a handshake's dropped header are never confused in triage. It follows
// the same rule as do's refuseUnresolved.
func unresolvedAction(ctx context.Context) string {
	switch {
	case tools.IsMCPDiscovery(ctx):
		return "dropping header (discovery handshake)"
	case tools.HasRunIdentity(ctx):
		return "refusing the call"
	}
	return "dropping header (no run on this request)"
}
