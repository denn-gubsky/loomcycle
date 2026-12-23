// Package webhookout sends one request to an outbound webhook (RFC HX): the
// part shared by the Webhook tool's call, a queued send's attempts, a channel
// delivery and an operator's test.
//
// A definition was checked when it was written and when it was promoted, but
// a version already active when a rule changed stays active. So nothing here
// trusts those checks: every attempt applies the operator's host list as it
// is now, resolves each credential for the exact URL (the credential store
// refuses one whose allowed_urls do not cover it), requires the credential to
// be restricted at all, and checks the body again (RFC HX §5.6).
//
// The caller never sees a credential. Values are resolved here, set on the
// request, and replaced in everything returned.
package webhookout

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/sigv1"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Headers every request carries. A definition cannot set them
// (config.ValidateOutboundWebhook refuses X-Loomcycle-*), and they are set
// after the definition's own headers. Only the body is signed: the two
// labels are unsigned copies for routing and de-duplication.
const (
	HeaderSignature = sigv1.Header
	HeaderWebhook   = "X-Loomcycle-Webhook"
	HeaderDelivery  = "X-Loomcycle-Delivery"
)

// Redacted replaces a credential's value wherever a response echoes it.
const Redacted = "[redacted]"

// Credentials is the one call a sender makes on the credential engine.
// *credential.Engine satisfies it.
type Credentials interface {
	ResolveFor(ctx context.Context, tenantID, agentName, userID, name, targetURL string) (credential.Resolved, bool, error)
}

// Sender sends requests to outbound webhooks.
type Sender struct {
	// Credentials resolves the definition's references. Nil refuses every
	// definition that names one.
	Credentials Credentials
	// Hosts returns the operator's outbound_webhooks.hosts as it is now. Nil
	// or an empty list: any public host.
	Hosts func() []string
	// Register is told each resolved secret, so the run's redactor masks it
	// in transcripts and logs. Nil registers nothing.
	Register func(ctx context.Context, tenantID, value string)
	// Now is the clock a signature is stamped with. Nil: time.Now.
	Now func() time.Time

	transport http.RoundTripper
}

// New returns a Sender whose requests go through the private-address guard,
// whoever wrote the definition. privateHostAllowlist names the hosts the
// operator allows to resolve to a private address.
func New(creds Credentials, hosts func() []string, privateHostAllowlist []string) *Sender {
	return &Sender{
		Credentials: creds,
		Hosts:       hosts,
		transport:   &http.Transport{DialContext: netguard.GuardedDialContext(false, privateHostAllowlist)},
	}
}

// NewWithTransport is New with the caller's transport in place of the guarded
// dialer: for a test, which answers requests itself, and for an embedder that
// applies its own network policy. Everything else an attempt checks still
// applies.
func NewWithTransport(creds Credentials, hosts func() []string, rt http.RoundTripper) *Sender {
	return &Sender{Credentials: creds, Hosts: hosts, transport: rt}
}

// Request is one attempt.
type Request struct {
	// Row is the definition version being used: its tenant and level decide
	// which credentials it may use, its Definition is the body to follow.
	Row store.OutboundWebhookDefRow
	// Params are the caller's values for the definition's declared params.
	Params map[string]json.RawMessage
	// Body is the JSON body, as it will be sent. Empty for none.
	Body json.RawMessage
	// DeliveryID is stable across the attempts of one delivery.
	DeliveryID string
}

// Response is what an attempt returned, already masked.
type Response struct {
	Status int `json:"status"`
	// Headers are the few a caller can act on: Content-Type, Retry-After,
	// Location (a redirect is returned, never followed).
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body"`
	Truncated  bool              `json:"truncated,omitempty"`
	DurationMS int64             `json:"duration_ms"`
	// Host is where the request went, for the audit record.
	Host string `json:"-"`
}

// Refusal is an attempt that was not made, or cannot succeed by being made
// again: the definition is disabled, the host is no longer allowed, a
// credential does not cover the URL, the body fails the schema. Its message
// is safe to return to a model: it names fields and credential names, never
// a value.
type Refusal struct{ Msg string }

func (r *Refusal) Error() string { return r.Msg }

func refuse(format string, args ...any) error { return &Refusal{Msg: fmt.Sprintf(format, args...)} }

// TransportError is an attempt that was made and got no response. It may
// succeed if made again. Its message names the host and the kind of failure,
// never the URL (whose query a caller wrote) or a header.
type TransportError struct {
	Msg     string
	Timeout bool
}

func (e *TransportError) Error() string { return e.Msg }

// Attempt makes one request. It returns a Response for any HTTP status, a
// *Refusal when the request must not or cannot be made, and a
// *TransportError when it was made and no response came back.
func (s *Sender) Attempt(ctx context.Context, req Request) (Response, error) {
	p, err := s.prepare(req)
	if err != nil {
		return Response{}, err
	}
	def, host, body, base, query := p.def, p.host, p.body, p.base, p.query

	ctx, cancel := context.WithTimeout(ctx, time.Duration(def.TimeoutMS)*time.Millisecond)
	defer cancel()
	// A restricted credential resolves only on a context the request can be
	// pinned on. This client follows no redirect at all, pinned or not.
	ctx = netguard.WithPinnable(ctx)

	// Credentials are resolved for base, the URL without its query: an
	// allowed_urls entry never has a query, and the query cannot move the
	// request to another path.
	secrets := newSecrets(s, req.Row)
	target := base
	if query != "" {
		target += "?" + query
	}
	if ref, ok := credential.ParseRef(def.URLCredential); ok {
		// From here on base is the URL the credential holds, so every other
		// credential is checked against where the request really goes.
		if base, target, err = secrets.resolveURL(ctx, ref, def); err != nil {
			return Response{}, err
		}
	}
	method := def.Method
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	hreq, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return Response{}, refuse("the request for %q could not be built", req.Row.Name)
	}
	names := make([]string, 0, len(def.Headers))
	for name := range def.Headers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		v := def.Headers[name]
		if ref, ok := credential.ParseRef(v); ok {
			res, err := secrets.resolve(ctx, ref, base)
			if err != nil {
				return Response{}, err
			}
			v = res.Value
		}
		hreq.Header.Set(name, v)
	}
	if ref, ok := credential.ParseRef(def.Auth.Credential); ok {
		res, err := secrets.resolve(ctx, ref, base)
		if err != nil {
			return Response{}, err
		}
		switch def.Auth.Kind {
		case config.OutboundAuthBearer:
			hreq.Header.Set("Authorization", "Bearer "+res.Value)
		case config.OutboundAuthBasic:
			hreq.SetBasicAuth(res.Username, res.Value)
			secrets.add(res.Username + ":" + res.Value)
		case config.OutboundAuthHeader:
			hreq.Header.Set(def.Auth.Header, res.Value)
		}
	}
	if len(body) > 0 {
		hreq.Header.Set("Content-Type", "application/json")
	}
	hreq.Header.Set("Accept", "application/json, text/plain;q=0.9, */*;q=0.1")
	hreq.Header.Set(HeaderWebhook, req.Row.Name)
	if req.DeliveryID != "" {
		hreq.Header.Set(HeaderDelivery, req.DeliveryID)
	}
	if ref, ok := credential.ParseRef(def.SigningSecret); ok {
		res, err := secrets.resolve(ctx, ref, base)
		if err != nil {
			return Response{}, err
		}
		now := time.Now
		if s.Now != nil {
			now = s.Now
		}
		// Over exactly the bytes sent, at the moment the request is built.
		hreq.Header.Set(HeaderSignature, sigv1.Sign(res.Value, body, now()))
	}

	client := &http.Client{
		Transport: s.transport,
		// A redirect is returned to the caller, never followed: following
		// one would carry the credential, or the body, somewhere the
		// definition does not name.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	start := time.Now()
	resp, err := client.Do(hreq)
	if err != nil {
		return Response{}, transportError(host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	// Read past the limit by the longest masked form, so a secret that
	// straddles the cut is seen whole and replaced before anything is cut.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(def.MaxResponseBytes)+int64(secrets.longest())+1))
	if err != nil {
		return Response{}, transportError(host, err)
	}
	out := Response{Status: resp.StatusCode, Host: host, DurationMS: time.Since(start).Milliseconds()}
	// Masked first, cut second. Invalid UTF-8 is replaced: the text goes to
	// a model and through transports that refuse it.
	out.Body, out.Truncated = secrets.maskAndCut(strings.ToValidUTF8(string(raw), "\uFFFD"), def.MaxResponseBytes)
	for _, name := range []string{"Content-Type", "Retry-After", "Location"} {
		if v := resp.Header.Get(name); v != "" {
			if out.Headers == nil {
				out.Headers = map[string]string{}
			}
			out.Headers[name] = secrets.mask(v)
		}
	}
	return out, nil
}

// prepared is a request that passed every check made before the network.
type prepared struct {
	def         config.OutboundWebhook // resolved
	host        string
	body        []byte
	base, query string
}

// prepare makes every check an attempt makes before it resolves a credential
// or dials: the definition under today's rules, the operator's host list,
// the body and the parameters.
func (s *Sender) prepare(req Request) (prepared, error) {
	var stored config.OutboundWebhook
	if err := json.Unmarshal(req.Row.Definition, &stored); err != nil {
		return prepared{}, refuse("the stored definition of %q cannot be read", req.Row.Name)
	}
	// Held to today's authoring rules, not the ones it was written under.
	if err := config.ValidateOutboundWebhook(stored); err != nil {
		return prepared{}, refuse("the definition of %q is no longer valid: %s", req.Row.Name, err)
	}
	if req.Row.Retired {
		return prepared{}, refuse("outbound webhook %q is retired", req.Row.Name)
	}
	if !stored.IsEnabled() {
		return prepared{}, refuse("outbound webhook %q is disabled", req.Row.Name)
	}
	p := prepared{def: stored.Resolved()}
	p.host = p.def.Host()
	if s.Hosts != nil && !HostAllowed(s.Hosts(), p.host) {
		return prepared{}, refuse("host %q is not on the operator's outbound_webhooks.hosts", p.host)
	}
	var err error
	if p.body, err = checkBody(p.def, req.Body); err != nil {
		return prepared{}, err
	}
	if p.base, p.query, err = p.def.BuildURL(req.Params); err != nil {
		return prepared{}, &Refusal{Msg: err.Error()}
	}
	return p, nil
}

// Check reports whether req would be refused before the network: what a
// queued send is checked with when it is accepted, so a caller learns at once
// that a parameter is missing or the body fails the schema, not from a dead
// delivery later. It resolves no credential and sends nothing; the attempt
// makes every one of these checks again.
func (s *Sender) Check(req Request) error {
	_, err := s.prepare(req)
	return err
}

// checkBody applies the definition's rules to a caller's body and returns
// the bytes to send.
func checkBody(def config.OutboundWebhook, body json.RawMessage) ([]byte, error) {
	body = bytes.TrimSpace(body)
	if string(body) == "null" {
		body = nil
	}
	if !def.TakesBody() {
		if len(body) > 0 {
			return nil, refuse("body: %s sends no body", def.Method)
		}
		return nil, nil
	}
	if len(body) == 0 {
		if len(def.BodySchema) > 0 {
			return nil, refuse("body: required by this webhook's body_schema")
		}
		return nil, nil
	}
	if len(body) > def.MaxRequestBytes {
		return nil, refuse("body: %d bytes exceeds this webhook's limit of %d", len(body), def.MaxRequestBytes)
	}
	// Whether or not there is a schema: a body two parsers read differently
	// is not sent on a credentialed request.
	if err := config.CheckBodyUnambiguous(body); err != nil {
		return nil, &Refusal{Msg: err.Error()}
	}
	if err := config.ValidateBody(def.BodySchema, body); err != nil {
		return nil, &Refusal{Msg: err.Error()}
	}
	return body, nil
}

// HostAllowed applies an operator host list: empty allows every host; else a
// host matches an entry exactly or as a sub-domain of it.
func HostAllowed(hosts []string, host string) bool {
	if len(hosts) == 0 {
		return true
	}
	for _, h := range hosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

// secrets resolves a definition's credentials for one attempt and remembers
// every value, to mask them in what is returned.
type secrets struct {
	s      *Sender
	row    store.OutboundWebhookDefRow
	seen   map[string]credential.Resolved
	values []string
}

func newSecrets(s *Sender, row store.OutboundWebhookDefRow) *secrets {
	return &secrets{s: s, row: row, seen: map[string]credential.Resolved{}}
}

// resolve opens one credential for target. Where it is looked for follows
// the DEFINITION's level, as the check at authoring does, never the run's
// identity: a tenant-level definition uses a tenant credential only, so a
// user's or an agent's credential of the same name cannot take its place; a
// user-level one uses that user's, else the tenant's.
func (c *secrets) resolve(ctx context.Context, name, target string) (credential.Resolved, error) {
	if res, ok := c.seen[name]; ok {
		return res, nil
	}
	if c.s.Credentials == nil {
		return credential.Resolved{}, refuse("credential %q cannot be used: no credential store is configured", name)
	}
	userID := ""
	if c.row.Scope == store.OutboundWebhookScopeUser {
		userID = c.row.ScopeID
	}
	res, found, err := c.s.Credentials.ResolveFor(ctx, c.row.TenantID, "", userID, name, target)
	switch {
	case errors.Is(err, credential.ErrURLNotAllowed):
		return credential.Resolved{}, refuse("credential %q does not cover this webhook's URL (its allowed_urls must)", name)
	case err != nil:
		// The engine's errors name the credential, never its value.
		return credential.Resolved{}, refuse("credential %q cannot be used: %v", name, err)
	case !found:
		return credential.Resolved{}, refuse("credential %q is not found for this webhook", name)
	case res.AllowedURLs == nil:
		return credential.Resolved{}, refuse("credential %q is not restricted to URLs; an outbound webhook uses only a credential whose allowed_urls cover its url", name)
	}
	c.seen[name] = res
	c.add(res.Value)
	if c.s.Register != nil {
		c.s.Register(ctx, c.row.TenantID, res.Value)
	}
	return res, nil
}

// The shortest part of a secret URL that is masked when it appears without
// the rest. In the response a part masked for nothing costs little. A value
// registered with the redactor is masked in all of the tenant's transcripts,
// where a short one ("2016-06-01", "workflows") is ordinary text.
const (
	minMaskedURLPart     = 8
	minRegisteredURLPart = 16
)

// resolveURL opens a definition's url_credential, whose value is the whole
// URL to call. It returns the URL without its query and the URL to request.
//
// The credential is resolved for the definition's url, and its value then
// held both to that url and to the credential's own allowed_urls. The host is
// therefore the one prepare checked against the operator's list.
func (c *secrets) resolveURL(ctx context.Context, name string, def config.OutboundWebhook) (base, target string, err error) {
	res, err := c.resolve(ctx, name, def.CoverURL())
	if err != nil {
		return "", "", err
	}
	base, query, err := def.SecretURL(res.Value)
	if err != nil {
		return "", "", refuse("credential %q cannot be used as this webhook's URL: its value %s", name, err)
	}
	if !credential.URLAllowed(res.AllowedURLs, base) {
		return "", "", refuse("credential %q holds a URL its own allowed_urls do not cover", name)
	}
	target = base + query
	for _, part := range secretURLParts(def.CoverURL(), base, query) {
		if len(part) >= minMaskedURLPart {
			c.add(part)
		}
		if len(part) >= minRegisteredURLPart && c.s.Register != nil {
			c.s.Register(ctx, c.row.TenantID, part)
		}
	}
	if target != res.Value {
		c.add(target)
		if c.s.Register != nil {
			c.s.Register(ctx, c.row.TenantID, target)
		}
	}
	return base, target, nil
}

// secretURLParts are the parts of a secret URL an endpoint may echo without
// the rest: the path below the public url and each of its segments, the
// query, and each query value as written and decoded.
func secretURLParts(public, base, query string) []string {
	var parts []string
	if path := strings.Trim(strings.TrimPrefix(base, public), "/"); path != "" {
		parts = append(parts, path)
		parts = append(parts, strings.Split(path, "/")...)
	}
	if query = strings.TrimPrefix(query, "?"); query != "" {
		parts = append(parts, query)
		for _, pair := range strings.Split(query, "&") {
			_, v, ok := strings.Cut(pair, "=")
			if !ok {
				v = pair // "?<secret>", a key with no value
			}
			parts = append(parts, v)
			if d, err := url.QueryUnescape(v); err == nil && d != v {
				parts = append(parts, d)
			}
		}
	}
	slices.Sort(parts)
	return slices.Compact(parts)
}

// add remembers a value and the forms an endpoint is likely to echo it in:
// percent-encoded, JSON-escaped, and base64. An endpoint that set out to
// smuggle a credential back could still transform it some other way; no list
// of forms closes that, which is why a credential is only ever sent to a URL
// it was stored for.
func (c *secrets) add(v string) {
	if v == "" {
		return
	}
	forms := []string{
		v,
		url.QueryEscape(v),
		url.PathEscape(v),
		base64.StdEncoding.EncodeToString([]byte(v)),
		base64.RawStdEncoding.EncodeToString([]byte(v)),
		base64.URLEncoding.EncodeToString([]byte(v)),
		base64.RawURLEncoding.EncodeToString([]byte(v)),
	}
	for _, escapeHTML := range []bool{true, false} {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(escapeHTML)
		if enc.Encode(v) == nil {
			forms = append(forms, strings.Trim(strings.TrimSpace(b.String()), `"`))
		}
	}
	for _, f := range forms {
		if f != "" && !slices.Contains(c.values, f) {
			c.values = append(c.values, f)
		}
	}
}

// longest is the length of the longest form to mask.
func (c *secrets) longest() int {
	n := 0
	for _, v := range c.values {
		n = max(n, len(v))
	}
	return n
}

// mask replaces every remembered form in s. Longest first, so a form that
// contains another is not left half-replaced.
func (c *secrets) mask(s string) string {
	vals := append([]string(nil), c.values...)
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	for _, v := range vals {
		s = strings.ReplaceAll(s, v, Redacted)
	}
	return s
}

// minMaskedPrefix is the shortest start of a secret that is replaced at the
// cut: shorter, and ordinary text ending in the same few characters would be
// replaced for nothing.
const minMaskedPrefix = 4

// maskAndCut masks s, then cuts it to limit bytes. Masking first matters: a
// cut made first could split a secret, leaving a part of it that no longer
// matches. If the cut text still ends in the start of a secret (the text read
// ended inside one), that tail is replaced too.
func (c *secrets) maskAndCut(s string, limit int) (string, bool) {
	s = c.mask(s)
	if len(s) <= limit {
		return c.maskTail(s), false
	}
	s = strings.ToValidUTF8(s[:limit], "")
	return c.maskTail(s), true
}

func (c *secrets) maskTail(s string) string {
	for _, v := range c.values {
		for n := min(len(v)-1, len(s)); n >= minMaskedPrefix; n-- {
			if strings.HasSuffix(s, v[:n]) {
				return s[:len(s)-n] + Redacted
			}
		}
	}
	return s
}

func transportError(host string, err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return &TransportError{Msg: fmt.Sprintf("the request to %s timed out", host), Timeout: true}
	case errors.Is(err, context.Canceled):
		return &TransportError{Msg: fmt.Sprintf("the request to %s was cancelled", host)}
	}
	// err's text can hold the URL, and through it a query a caller wrote.
	return &TransportError{Msg: fmt.Sprintf("%s could not be reached", host)}
}

// RetryableStatus reports whether a status may succeed if the request is
// made again: a timeout the server reports, "too early", a rate limit, and
// the server's own failures.
func RetryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return status >= 500 && status <= 599
}

// RetryAfter reads a response's Retry-After as a delay: seconds, or an HTTP
// date. ok is false when there is none or it does not parse.
func RetryAfter(r Response, now time.Time) (time.Duration, bool) {
	v := r.Headers["Retry-After"]
	if v == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d, true
		}
		return 0, true
	}
	return 0, false
}
