package builtin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/text/transform"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// HTTP performs a single outbound HTTP request and returns the response body
// as text. Two layers of SSRF defence:
//
//  1. **Hostname allowlist** (HostAllowlist). Suffix-matched: an entry
//     "example.com" matches "example.com" and "api.example.com" but not
//     "evil-example.com". Empty allowlist refuses every call. A single "*"
//     entry is the operator's explicit allow-all — any hostname passes the
//     name check (but layer 2 below still applies, so it means all PUBLIC
//     hosts, never private/loopback IPs).
//
//  2. **IP-level block at connect time** via Dialer.Control. Even if the
//     hostname is allowlisted, the resolved IP is rejected if it falls in
//     RFC1918 / loopback / link-local / multicast / unspecified ranges.
//     This defeats DNS rebinding: the allowlisted hostname can resolve to
//     anything but we only TCP-connect to public addresses.
//
// Redirects re-run the allowlist check on every hop. Bodies are bounded
// in both directions; ctx is honoured throughout via the standard request
// context propagation.
type HTTP struct {
	// HostAllowlist is the suffix-matched list of permitted hostnames.
	// Required: empty allowlist rejects every call. A single "*" entry means
	// allow-all (any hostname) — the operator's explicit opt-out of the name
	// floor; the IP-level dial guard still blocks private addresses.
	HostAllowlist []string
	// MaxRequestBytes caps the request body. Default 256 KiB.
	MaxRequestBytes int64
	// MaxResponseBytes caps the response body of a call that names no
	// max_bytes (truncated, not erroring). Default 256 KiB. WebFetch reads
	// this much raw when it is set (its own default is 2 MiB).
	MaxResponseBytes int64
	// MaxResponseCeiling is the operator's bound on a per-call max_bytes
	// (LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES), and lowers the default cap when it
	// is below it. It does not raise the default: only a call that asks reads
	// more (RFC HO D1). 0 = the default cap is the ceiling.
	MaxResponseCeiling int64
	// Timeout is the per-request timeout. Default 30s.
	Timeout time.Duration
	// AllowPrivateIPs disables the IP-level block. Default false. Tests
	// flip this to true so they can hit httptest.NewServer (loopback).
	// Production never sets this to true.
	AllowPrivateIPs bool
	// PrivateHostAllowlist is the suffix-matched list of hostnames
	// allowed to resolve to private IPs at dial time. Default empty
	// (no exception — every private resolution refused). Operator
	// opts specific hosts in via LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST.
	// Use case: agents calling back to a localhost-bound application
	// API. Hostname is checked BEFORE DNS so dial-time still validates
	// the resolved IP against this same list.
	//
	// A host-name entry is suffix-matched against the URL's literal
	// hostname, not against resolved IPs. Listing "localhost" does NOT
	// permit a URL written as "http://127.0.0.1/" — operators wanting both
	// must list both literally. Same applies to IPv4 vs IPv6 loopback:
	// "127.0.0.1" doesn't cover "::1". A CIDR entry ("100.64.0.0/10") is
	// the other way round: it matches resolved addresses, whatever the
	// URL's hostname.
	PrivateHostAllowlist []string
	// UserAgent is sent on every request this backend makes (HTTP, WebFetch,
	// File's transfers, WebFetch's assets) that does not carry its own: the
	// HTTP tool's caller may name one, WebFetch's model cannot. Boot sets it
	// from config.Env.ToolUserAgent; empty = config.DefaultToolUserAgent("").
	UserAgent string
}

func (h *HTTP) Name() string { return "HTTP" }
func (h *HTTP) Description() string {
	return "Make ONE outbound HTTP request with any method, to a host on the operator's allowlist. " +
		"Takes `method` (GET/POST/PUT/PATCH/DELETE/HEAD), `url` (absolute http(s)), optional `headers` and `body`. " +
		"Returns the status line, response headers and body as text, truncated at 256 KiB unless `max_bytes` asks for more (up to the operator's ceiling), with a 30s timeout; " +
		"a text body in another charset (declared by Content-Type, an XML prolog or an HTML <meta>) is decoded to UTF-8, and a head line `X-Loomcycle-Decoded-From` names it; " +
		"the values of credential-bearing response headers (cookies, tokens, API keys) read [redacted]. " +
		"A body that is a file (PDF, image, Office document, archive, audio, video) is not returned: it is kept in this run's inbox and a line `[file: volume:inbox:… ]` stands in for it (the File tool works with it). " +
		"Use this to CALL an API — post a payload, authenticate, PATCH a record. " +
		"Do NOT use it merely to read a web page: WebFetch does the same GET and strips HTML to readable text. " +
		"The host allowlist is enforced on every redirect hop, so a redirect off-list is refused mid-chain; " +
		"private and loopback addresses are blocked unless the operator opted the host in."
}

func (h *HTTP) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"method":  {"type": "string", "enum": ["GET","POST","PUT","PATCH","DELETE","HEAD"], "description": "HTTP method."},
			"url":     {"type": "string", "description": "Absolute URL (scheme http/https). Host must be allowlisted."},
			"headers": {"type": "object", "additionalProperties": {"type": "string"}},
			"body":    {"type": "string", "description": "Request body. Required for POST/PUT/PATCH; ignored otherwise."},
			"max_bytes": {"type": "integer", "minimum": 1, "description": "Most response-body bytes to return (after decoding to UTF-8). Default 262144 (256 KiB). Above the operator's ceiling it is lowered to the ceiling, and a cut there is marked [truncated at N bytes; ceiling]. A large body costs context: ask only when you need the whole of it."}
		},
		"required": ["method", "url"]
	}`)
}

func (h *HTTP) Execute(ctx context.Context, input json.RawMessage) (tools.Result, error) {
	var args struct {
		Method   string            `json:"method"`
		URL      string            `json:"url"`
		Headers  map[string]string `json:"headers"`
		Body     string            `json:"body"`
		MaxBytes *int64            `json:"max_bytes"`
	}
	if err := json.Unmarshal(input, &args); err != nil {
		return tools.Result{Text: "invalid input: " + err.Error(), IsError: true}, nil
	}
	var limit responseLimit
	if args.MaxBytes != nil {
		if *args.MaxBytes <= 0 {
			return tools.Result{Text: "max_bytes must be a positive number of bytes", IsError: true}, nil
		}
		limit = clampToCeiling(*args.MaxBytes, h.responseCeiling())
	}
	return h.do(ctx, args.Method, args.URL, args.Headers, args.Body, limit, "http", nil)
}

// httpDefaultMaxResponseBytes is the response cap of an HTTP call that names
// no max_bytes, unless the operator set MaxResponseBytes.
const httpDefaultMaxResponseBytes = 256 << 10

// responseLimit is one call's cap on the response body. bytes 0 takes the
// tool's default; atCeiling says the caller asked for more and the operator's
// ceiling lowered it, so a cut there says why.
type responseLimit struct {
	bytes     int64
	atCeiling bool
}

// clampToCeiling is the limit for a call that asked for want bytes.
func clampToCeiling(want, ceiling int64) responseLimit {
	if want > ceiling {
		return responseLimit{bytes: ceiling, atCeiling: true}
	}
	return responseLimit{bytes: want}
}

// defaultResponseBytes is the cap of a call that names none: MaxResponseBytes,
// else 256 KiB, lowered to an operator ceiling below it. A ceiling above it
// changes nothing, so raising it costs no agent context it did not ask for.
func (h *HTTP) defaultResponseBytes() int64 {
	n := h.MaxResponseBytes
	if n <= 0 {
		n = httpDefaultMaxResponseBytes
	}
	if h.MaxResponseCeiling > 0 && h.MaxResponseCeiling < n {
		n = h.MaxResponseCeiling
	}
	return n
}

// responseCeiling is the most a per-call max_bytes may read: the operator's
// ceiling, else the default cap.
func (h *HTTP) responseCeiling() int64 {
	if h.MaxResponseCeiling > 0 {
		return h.MaxResponseCeiling
	}
	return h.defaultResponseBytes()
}

// do is split out so WebFetch can call it directly with GET defaults.
//
// limit.bytes > 0 overrides the response-body cap for this one call; 0 keeps
// the HTTP tool's default (defaultResponseBytes). WebFetch needs a larger raw
// read than the text it returns, because it strips the page AFTER reading it.
// The cap governs a text body only: a body that is a file is kept in the run's
// inbox under the file caps, recorded as from origin, and its stub stands in
// for it. out, when not nil, receives that capture, the final URL and the
// status.
func (h *HTTP) do(ctx context.Context, method, rawURL string, headers map[string]string, body string, limit responseLimit, origin string, out *httpOutcome) (tools.Result, error) {
	// Refuse only when the operator floor is empty AND no permitted Pre-hook
	// contributed a per-call host grant. A permitted host-widen grant
	// (ExtraAllowedHosts — populated ONLY by operator-opted-in hooks via the
	// dispatcher's IsHostWidenPermitted gate, never by the model or the
	// runtime caller) must be able to satisfy a call even with no static
	// allowlist; otherwise hooks.permit_host_widen is dead for any deployment
	// that drives all hosts dynamically through a hook (an empty floor used to
	// short-circuit here before the per-host extras check below ever ran). The
	// per-host check below still enforces the grant, and the dial-time
	// private-IP guard still applies — so this widens nothing the operator
	// did not explicitly opt in to.
	if len(h.HostAllowlist) == 0 && len(tools.ExtraAllowedHosts(ctx)) == 0 {
		return tools.Result{Text: "HTTP tool has empty host allowlist; refusing all calls", IsError: true}, nil
	}
	if method == "" {
		method = "GET"
	}
	method = strings.ToUpper(method)
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD":
	default:
		return tools.Result{Text: "unsupported method: " + method, IsError: true}, nil
	}

	parsed, err := url.Parse(rawURL)
	if err != nil {
		return tools.Result{Text: "invalid url: " + err.Error(), IsError: true}, nil
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return tools.Result{Text: "url scheme must be http or https", IsError: true}, nil
	}
	if !h.hostPermitted(ctx, parsed.Hostname()) {
		// Operator floor + caller-narrowed list rejected, and no
		// permitted Pre-hook contributed a per-call grant covering
		// this hostname either. (Trust-boundary reminder: the
		// extras list comes ONLY from operator-opted-in hooks via
		// the dispatcher; the model and the runtime caller cannot
		// inject into it.)
		return tools.Result{Text: fmt.Sprintf("host %q not in allowlist", parsed.Hostname()), IsError: true}, nil
	}

	maxReq := h.MaxRequestBytes
	if maxReq == 0 {
		maxReq = 256 * 1024
	}
	if int64(len(body)) > maxReq {
		return tools.Result{Text: fmt.Sprintf("request body exceeds %d bytes", maxReq), IsError: true}, nil
	}
	maxResp := limit.bytes
	if maxResp <= 0 {
		maxResp = h.defaultResponseBytes()
	}
	timeout := h.timeout()

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, method, rawURL, strings.NewReader(body))
	if err != nil {
		return tools.Result{Text: "build request: " + err.Error(), IsError: true}, nil
	}
	for k, v := range headers {
		httpReq.Header.Set(k, v)
	}

	client := &http.Client{
		Timeout: timeout,
		Transport: h.withUserAgent(&http.Transport{
			DialContext:     h.dialContext,
			IdleConnTimeout: callIdleConnTimeout,
		}),
		// Re-validate the destination on each redirect hop. Without
		// this, an allowlisted host could 302 to an internal URL and
		// the second TCP connect would happen to a non-allowlisted
		// destination — only blocked by the IP-level guard.
		//
		// Per-call host-widening (v0.8.17) ALSO applies here: the
		// extras list attached to ctx pre-dispatch covers the entire
		// tool call including any redirects within it. KNOWN
		// LIMITATION: the hook is not re-invoked mid-redirect, so a
		// redirect to a brand-new hostname not approved up front
		// will fail. Document loudly in TOOLS.md.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if !h.hostPermitted(ctx, req.URL.Hostname()) {
				return fmt.Errorf("redirect host %q not in allowlist", req.URL.Hostname())
			}
			return nil
		},
	}

	// The transport is this call's own: a connection left idle in it can serve
	// no other call, and would stay open until the remote closed it.
	defer client.CloseIdleConnections()

	resp, err := client.Do(httpReq)
	if err != nil {
		return tools.Result{Text: "request: " + err.Error(), IsError: true}, nil
	}
	defer resp.Body.Close()

	// Whether the body is a file is decided before the text path reads it.
	// Peek waits for the first bytes, as the read below would have; the
	// reader then hands them on, so a text body reads byte for byte as
	// before.
	br := bufio.NewReaderSize(resp.Body, charsetSniffBytes)
	head, _ := br.Peek(512)
	name := responseFileName(resp)
	if out != nil {
		out.finalURL = resp.Request.URL.String()
		out.status = resp.StatusCode
	}
	if mt, ok := binaryResponse(method, resp, head, name); ok {
		captured := inbox.CaptureReader(ctx, inbox.Item{Name: name, MediaType: mt, Origin: origin}, br, resp.ContentLength)
		if out != nil {
			out.captured = &captured
		}
		var b bytes.Buffer
		writeResponseHead(&b, method, rawURL, resp, "")
		b.WriteString(captured.Stub)
		return tools.Result{Text: b.String()}, nil
	}

	// A text body in a declared non-UTF-8 charset is decoded as it is read, so
	// the cap counts the bytes the model gets; left as it was, it turns into
	// U+FFFD when the result is serialised and the text is lost (RFC HO D2).
	var text io.Reader = br
	sniff, _ := br.Peek(charsetSniffBytes)
	enc, decodedFrom := textEncoding(resp.Header.Get("Content-Type"), sniff)
	if enc != nil {
		text = transform.NewReader(br, enc.NewDecoder())
	}
	limited := io.LimitReader(text, maxResp+1)
	respBody, err := io.ReadAll(limited)
	if err != nil {
		return tools.Result{Text: "read response: " + err.Error(), IsError: true}, nil
	}
	truncated := false
	if int64(len(respBody)) > maxResp {
		n := maxResp
		// Decoded text is valid UTF-8; the cut must keep it so. An undecoded
		// body is cut where it always was.
		for enc != nil && n > 0 && !utf8.RuneStart(respBody[n]) {
			n--
		}
		respBody = respBody[:n]
		truncated = true
	}

	var b bytes.Buffer
	writeResponseHead(&b, method, rawURL, resp, decodedFrom)
	b.Write(respBody)
	if truncated {
		b.WriteString(responseTruncatedMarker(maxResp, limit.atCeiling))
	}
	return tools.Result{Text: b.String()}, nil
}

// hostPermitted is the HTTP tool's name-layer check: the operator's list (as
// narrowed for this run) or a permitted Pre-hook's grant for this one call.
// Every tool that sends a request on the HTTP tool's policy asks it, so the
// floor cannot differ between them.
func (h *HTTP) hostPermitted(ctx context.Context, host string) bool {
	return hostAllowed(host, h.HostAllowlist) || hostAllowedExtras(host, tools.ExtraAllowedHosts(ctx))
}

// timeout is the per-request timeout, 30s unless the operator set one.
func (h *HTTP) timeout() time.Duration {
	if h.Timeout > 0 {
		return h.Timeout
	}
	return 30 * time.Second
}

// writeResponseHead writes the status line, the response headers (credential
// values redacted) and the blank line that ends them. decodedFrom, when set,
// adds a last line naming the charset the body was decoded from: it is the
// tool's own, not the server's, so it follows the server's headers.
func writeResponseHead(b *bytes.Buffer, method, rawURL string, resp *http.Response, decodedFrom string) {
	fmt.Fprintf(b, "HTTP %s %s -> %d\n", method, rawURL, resp.StatusCode)
	for _, k := range slices.Sorted(maps.Keys(resp.Header)) {
		v := strings.Join(resp.Header[k], ", ")
		if credentialHeader(k) {
			v = "[redacted]"
		}
		fmt.Fprintf(b, "%s: %s\n", k, v)
	}
	if decodedFrom != "" {
		fmt.Fprintf(b, "X-Loomcycle-Decoded-From: %s\n", decodedFrom)
	}
	b.WriteString("\n")
}

// credentialWords are the parts of a response header name that mark a value
// that may be a credential, besides "token": a minted secret, an API key or
// any name ending in "key" (Ocp-Apim-Subscription-Key, X-Access-Key), a
// session id, a cookie, a JWT or bearer, an Authorization-style value
// (matched anywhere in the name, so X-Authorization and X-AuthToken count).
const credentialWords = `secret|api[-_]?key|key$|session|cookie|credential|password|jwt|bearer|auth`

var (
	// credentialHeaderName matches a name whose value is redacted, unless an
	// exception below applies. Its values are kept from the model, which
	// could repeat them into a transcript, a memory or a request to another
	// host; the name stays so the model still sees the header was set.
	credentialHeaderName = regexp.MustCompile(`(?i)(token|` + credentialWords + `)`)
	// otherCredentialWord is credentialHeaderName without "token": a
	// pagination name is readable only when "token" is its sole match.
	otherCredentialWord = regexp.MustCompile(`(?i)(` + credentialWords + `)`)
	// paginationTokenName is a whole header name that is a cursor an agent
	// paging an API needs: x-ms-continuationtoken, Next-Page-Token,
	// X-Next-Page-Token. Anchored at both ends, so a credential name with a
	// pagination word in it (X-Access-Page-Token) is not lifted. A cursor
	// whose name holds no credential word is never redacted to begin with.
	paginationTokenName = regexp.MustCompile(`(?i)^(x[-_])?(ms[-_])?(next[-_]?)?(page|continuation)[-_]?token$`)
)

// readableHeaders match the pattern but carry no credential, by exact
// (canonical) name: the authentication challenges an agent needs to learn the
// auth scheme, the OAuth scope listings, CORS, and an author.
var readableHeaders = map[string]bool{
	"Www-Authenticate":                 true,
	"Proxy-Authenticate":               true,
	"X-Oauth-Scopes":                   true,
	"X-Accepted-Oauth-Scopes":          true,
	"Access-Control-Allow-Credentials": true,
	"X-Author":                         true,
}

// credentialHeader reports whether a response header's value is redacted.
func credentialHeader(name string) bool {
	if readableHeaders[http.CanonicalHeaderKey(name)] || !credentialHeaderName.MatchString(name) {
		return false
	}
	return !paginationTokenName.MatchString(name) || otherCredentialWord.MatchString(name)
}

// responseTruncatedMarker is the line do appends when it cut the response body.
// One formatter so WebFetch can recognise its own raw cut. atCeiling marks a
// cut at the operator's ceiling after the call asked for more.
func responseTruncatedMarker(maxResp int64, atCeiling bool) string {
	if atCeiling {
		return fmt.Sprintf("\n[truncated at %d bytes; ceiling]", maxResp)
	}
	return fmt.Sprintf("\n[truncated at %d bytes]", maxResp)
}

// callIdleConnTimeout closes a connection idle in a per-call transport. The
// call closes its transport when it ends; this bounds the leak should a caller
// not do so, as Go's default is no limit.
const callIdleConnTimeout = 30 * time.Second

// withUserAgent wraps a transport of this backend so that a request carrying
// no User-Agent goes out with h.UserAgent. It sits on the transport, not on
// each request, so redirect hops and every caller of the backend (HTTP,
// WebFetch, File's transfers, WebFetch's assets) get it alike.
func (h *HTTP) withUserAgent(base http.RoundTripper) http.RoundTripper {
	ua := h.UserAgent
	if ua == "" {
		ua = config.DefaultToolUserAgent("")
	}
	return userAgentTransport{base: base, ua: ua}
}

type userAgentTransport struct {
	base http.RoundTripper
	ua   string
}

func (t userAgentTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("User-Agent") != "" {
		return t.base.RoundTrip(r)
	}
	// A RoundTripper must not modify the request it is given.
	r = r.Clone(r.Context())
	r.Header.Set("User-Agent", t.ua)
	return t.base.RoundTrip(r)
}

// CloseIdleConnections forwards to the wrapped transport.
// http.Client.CloseIdleConnections does nothing on a transport without it.
func (t userAgentTransport) CloseIdleConnections() {
	if c, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// dialContext is the connection-level SSRF guard. By the time we reach
// it, the hostname has been DNS-resolved to a concrete address set —
// we filter out private addresses, refuse if NONE remain, and try each
// public address in turn until one connects (mirrors stdlib Dialer's
// happy-eyeballs-like behaviour for dual-stack hosts).
//
// This shape catches two real-world cases the naive "ips[0]" approach
// misses:
//
//   - Dual-stack host returns [v6, v4]; v6 unreachable on this network.
//     Iterating across the slice lets us fall back to v4.
//   - Public host with a misconfigured DNS record that includes a
//     private IP alongside the real one (corp-DNS leak). We dial the
//     public IPs and ignore the leak rather than refusing the host.
//
// The Control hook is a belt-and-braces re-check at the syscall layer
// in case the kernel ends up dialing a different address than the IP
// we passed (rare but possible if the address gets transformed).
// dialContext is the HTTP/WebFetch tool's SSRF-blocking dialer. It delegates to
// the shared guardedDialContext (see ssrf.go) so the identical dial-time
// private-IP guard backs the MCP-HTTP client too — one implementation, no
// weak-copy drift. AllowPrivateIPs is the tests-only global lift;
// PrivateHostAllowlist is the operator's per-host opt-in.
func (h *HTTP) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return guardedDialContext(h.AllowPrivateIPs, h.PrivateHostAllowlist)(ctx, network, addr)
}

// hostAllowed reports whether host is permitted by the allowlist.
// Suffix match anchored on a dot boundary so "example.com" matches
// "example.com" and "api.example.com" but not "evilexample.com".
// Bare hostnames (no dots) match exactly only.
func hostAllowed(host string, allowlist []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return false
	}
	for _, entry := range allowlist {
		entry = strings.ToLower(strings.TrimSuffix(entry, "."))
		if entry == "" {
			continue
		}
		// "*" is the operator's explicit allow-all sentinel: an operator that
		// sets LOOMCYCLE_HTTP_HOST_ALLOWLIST=* accepts any hostname. This is
		// the name-layer ONLY — the IP-level dial guard (layer 2) still
		// rejects private/loopback/link-local/metadata IPs, so "*" means "all
		// PUBLIC websites", not "all addresses". A caller cannot use "*" to
		// widen a narrower operator floor: NarrowHosts intersects the caller's
		// list against the operator's via this same matcher, so a caller "*"
		// only survives when the operator floor already contains "*".
		if entry == "*" {
			return true
		}
		if host == entry {
			return true
		}
		if strings.HasSuffix(host, "."+entry) {
			return true
		}
	}
	return false
}

// hostAllowedExtras is the matcher for per-call host-widening grants
// from permitted Pre-hooks (v0.8.17). Intentionally stricter than
// hostAllowed:
//
//   - A bare entry "acme.com" matches "acme.com" ONLY (NOT
//     "careers.acme.com"). Useful for hooks that want to approve
//     exactly the URL the model asked about, no broader.
//   - A leading-dot entry ".acme.com" suffix-matches: "acme.com" AND
//     any subdomain. The leading dot is an explicit opt-in to the
//     "operator-list-style" suffix semantics, so cautious hook
//     authors get exact-match by default.
//
// Returns false on nil / empty extras (the common path) without
// allocating.
func hostAllowedExtras(host string, extras []string) bool {
	if len(extras) == 0 {
		return false
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return false
	}
	for _, entry := range extras {
		entry = strings.ToLower(strings.TrimSuffix(entry, "."))
		if entry == "" {
			continue
		}
		if strings.HasPrefix(entry, ".") {
			// Leading-dot: suffix-match (operator-style).
			anchor := entry[1:]
			if anchor == "" {
				continue // ".  alone" isn't meaningful
			}
			if host == anchor || strings.HasSuffix(host, "."+anchor) {
				return true
			}
			continue
		}
		// Bare entry: exact match only.
		if host == entry {
			return true
		}
	}
	return false
}

// isPrivateIP returns true for any IP an SSRF attacker would want to reach:
// loopback (127.0.0.0/8, ::1), RFC1918 private (10/8, 172.16/12, 192.168/16),
// link-local (169.254/16, fe80::/10) — including the AWS/GCP metadata service
// at 169.254.169.254 — multicast, and unspecified (0.0.0.0, ::).
// IPv6 ULAs (fc00::/7) too.
// isPrivateIP delegates to the shared netguard classifier (single source of
// truth used by the dial guard too). Kept as a package-local alias so its
// callers (dialContext, a2aagentdef.requireSafeGRPCEndpoint) are unchanged.
func isPrivateIP(ip net.IP) bool { return netguard.IsPrivateIP(ip) }
