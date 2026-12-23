package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/credential"
)

// An outbound webhook (RFC HX) is the opposite direction of Webhook: a remote
// endpoint a run calls through the Webhook tool, or a channel delivers to.
// The definition holds everything about the request except the body and the
// values of the parameters it declares, so the caller never chooses where a
// credential goes and never holds it.
//
// This file is the definition's shape and the checks made when one is
// written. What it cannot check is the credential itself (that it exists, is
// restricted to URLs, and covers CoverURL): credentials live in the store,
// so the tool that writes a definition checks that, and the sender checks it
// again at every attempt.

// OutboundWebhook is one outbound webhook's definition.
type OutboundWebhook struct {
	// Description says what the endpoint is for. It is what an agent reads
	// in the Webhook tool's list to choose a webhook.
	Description string `json:"description,omitempty"`
	// URL is https on the default port, with no user, query or fragment. A
	// path segment may be a placeholder, "{name}", naming a path parameter.
	URL string `json:"url"`
	// URLCredential, "$cred:<name>", names a stored credential whose value
	// is the whole URL to call, query included: for an endpoint whose URL is
	// itself the secret (a Teams workflow, a Slack or Discord incoming
	// webhook). URL is then only the public part, and every attempt holds
	// the value to it (SecretURL). It leaves a caller no part of the URL to
	// fill: no params, no placeholders.
	URLCredential string `json:"url_credential,omitempty"`
	// Method is POST (the default), PUT, PATCH, GET or DELETE.
	Method string `json:"method,omitempty"`
	// Auth is the credential the request carries, if any.
	Auth OutboundWebhookAuth `json:"auth,omitzero"`
	// Headers are fixed request headers. A value is a literal, or one whole
	// "$cred:<name>" reference.
	Headers map[string]string `json:"headers,omitempty"`
	// SigningSecret, "$cred:<name>", signs each request's body
	// (X-Loomcycle-Signature). It is never sent, and must still be a
	// credential stored for this URL (see CredentialRefs).
	SigningSecret string `json:"signing_secret,omitempty"`
	// Params are the only parts of the URL a caller fills.
	Params map[string]OutboundWebhookParam `json:"params,omitempty"`
	// BodySchema, when set, is what a caller's JSON body must meet. A
	// subset of JSON Schema: see CheckBodySchema.
	BodySchema json.RawMessage `json:"body_schema,omitempty"`
	// Modes are the ways it may be used: call (send now, return the
	// response) and send (queue for delivery). Default both.
	Modes []string `json:"modes,omitempty"`
	// TimeoutMS bounds one attempt. Default 10 s, at most 60 s.
	TimeoutMS int `json:"timeout_ms,omitempty"`
	// MaxRequestBytes and MaxResponseBytes bound the body sent and the
	// part of the response kept. Default 256 KiB each, at most 1 MiB.
	MaxRequestBytes  int `json:"max_request_bytes,omitempty"`
	MaxResponseBytes int `json:"max_response_bytes,omitempty"`
	// Retries is how many more attempts a call makes after a network
	// error, 429, 502, 503 or 504, inside its timeout. Default 0, at most 5.
	Retries int `json:"retries,omitempty"`
	// Send bounds a queued delivery.
	Send OutboundWebhookSend `json:"send,omitzero"`
	// RateLimit bounds requests to this webhook. Unset, no limit of its own.
	RateLimit *WebhookRateLimit `json:"rate_limit,omitempty"`
	// Enabled false keeps the definition and refuses every use. Default true.
	Enabled *bool `json:"enabled,omitempty"`
}

// OutboundWebhookAuth is how the request authenticates.
type OutboundWebhookAuth struct {
	// Kind is none, bearer (the default with a credential), basic or header.
	Kind string `json:"kind,omitempty"`
	// Credential is a stored credential, "$cred:<name>". Never a literal.
	Credential string `json:"credential,omitempty"`
	// Header names the header the credential is sent in, with kind header.
	Header string `json:"header,omitempty"`
}

// OutboundWebhookParam declares one value a caller supplies.
type OutboundWebhookParam struct {
	// In is path (fills the "{name}" segment of the URL) or query.
	In string `json:"in"`
	// Type is string (the default), integer, number or boolean.
	Type string `json:"type,omitempty"`
	// Enum, when set, lists the only values allowed, as written.
	Enum []string `json:"enum,omitempty"`
	// Pattern, when set, is an RE2 expression the written value must match.
	Pattern string `json:"pattern,omitempty"`
	// MaxLength bounds the written value. Default and ceiling 128 for a
	// path parameter, 1024 for a query parameter.
	MaxLength int `json:"max_length,omitempty"`
	// Required false makes a query parameter optional. A path parameter is
	// always required. Default true.
	Required *bool `json:"required,omitempty"`
	// Description is shown to the caller.
	Description string `json:"description,omitempty"`
}

// OutboundWebhookSend bounds a queued delivery.
type OutboundWebhookSend struct {
	// MaxAttempts: default 8, at most 20.
	MaxAttempts int `json:"max_attempts,omitempty"`
	// MaxAgeSeconds: default 86400 (a day), at most 604800 (a week).
	MaxAgeSeconds int `json:"max_age_seconds,omitempty"`
}

// The modes of an outbound webhook.
const (
	OutboundModeCall = "call"
	OutboundModeSend = "send"
)

// How an outbound webhook's credential is sent.
const (
	OutboundAuthNone   = "none"
	OutboundAuthBearer = "bearer"
	OutboundAuthBasic  = "basic"
	OutboundAuthHeader = "header"
)

// Defaults and ceilings of a definition.
const (
	DefaultOutboundTimeoutMS     = 10_000
	MaxOutboundTimeoutMS         = 60_000
	DefaultOutboundBodyBytes     = 256 << 10
	MaxOutboundBodyBytes         = 1 << 20
	MaxOutboundRetries           = 5
	DefaultOutboundSendAttempts  = 8
	MaxOutboundSendAttempts      = 20
	DefaultOutboundSendMaxAgeSec = 86_400
	MaxOutboundSendMaxAgeSec     = 604_800

	maxOutboundHeaders        = 16
	maxOutboundHeaderValue    = 1024
	maxOutboundParams         = 16
	maxOutboundPathParamLen   = 128
	maxOutboundQueryParamLen  = 1024
	maxOutboundPatternLen     = 256
	maxOutboundDescriptionLen = 1024
	maxOutboundEnumValues     = 64
	maxOutboundSecretURLLen   = 2048
)

var outboundMethods = []string{"POST", "PUT", "PATCH", "GET", "DELETE"}

// outboundWebhookNameRe is a webhook name: the key an agent's grant lists and
// a person reads in a listing. The same rule as an egress route's.
var outboundWebhookNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// ValidOutboundWebhookName reports whether name may name an outbound webhook.
func ValidOutboundWebhookName(name string) bool { return outboundWebhookNameRe.MatchString(name) }

// MaxAgentWebhooks is the most outbound webhooks one agent definition may
// name in `webhooks:`.
const MaxAgentWebhooks = 64

// ValidateAgentWebhooks refuses an agent's `webhooks:` grant (RFC HX D7) that
// names something no webhook could be called, lists a name twice, or names
// more than MaxAgentWebhooks. No wildcard: "*" is not a webhook name. One
// function for every place a definition is authored — operator yaml, the
// agent MD loader, the AgentDef overlay — so a grant refused at boot is not
// quietly kept by a runtime write.
func ValidateAgentWebhooks(names []string) error {
	if len(names) > MaxAgentWebhooks {
		return fmt.Errorf("webhooks: %d names, at most %d", len(names), MaxAgentWebhooks)
	}
	seen := make(map[string]bool, len(names))
	for i, n := range names {
		if !ValidOutboundWebhookName(n) {
			return fmt.Errorf("webhooks[%d]: %q is not a webhook name (lowercase letters, digits and '-', starting with a letter, at most 63; exact names only, no patterns)", i, n)
		}
		if seen[n] {
			return fmt.Errorf("webhooks[%d]: %q is listed twice", i, n)
		}
		seen[n] = true
	}
	return nil
}

// outboundParamNameRe is a parameter name, as it is written in "{name}" and
// as a query key.
var outboundParamNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// outboundPathValueRe is what a path parameter's value may be: one segment
// of unreserved characters (RFC 3986), so it needs no escaping. An escaped
// segment could not be compared against a credential's allowed_urls, which
// refuse percent-encoding so that one destination is never written two ways.
var outboundPathValueRe = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

// Resolved is the definition with its defaults filled in, in new values.
func (w OutboundWebhook) Resolved() OutboundWebhook {
	if w.Method == "" {
		w.Method = "POST"
	}
	if w.Auth.Credential != "" && w.Auth.Kind == "" {
		w.Auth.Kind = OutboundAuthBearer
	}
	if w.Auth.Kind == "" {
		w.Auth.Kind = OutboundAuthNone
	}
	if len(w.Modes) == 0 {
		w.Modes = []string{OutboundModeCall, OutboundModeSend}
	} else {
		w.Modes = slices.Clone(w.Modes)
	}
	if w.TimeoutMS == 0 {
		w.TimeoutMS = DefaultOutboundTimeoutMS
	}
	if w.MaxRequestBytes == 0 {
		w.MaxRequestBytes = DefaultOutboundBodyBytes
	}
	if w.MaxResponseBytes == 0 {
		w.MaxResponseBytes = DefaultOutboundBodyBytes
	}
	if w.Send.MaxAttempts == 0 {
		w.Send.MaxAttempts = DefaultOutboundSendAttempts
	}
	if w.Send.MaxAgeSeconds == 0 {
		w.Send.MaxAgeSeconds = DefaultOutboundSendMaxAgeSec
	}
	return w
}

// IsEnabled reports whether the definition may be used.
func (w OutboundWebhook) IsEnabled() bool { return w.Enabled == nil || *w.Enabled }

// Allows reports whether the resolved definition allows mode.
func (w OutboundWebhook) Allows(mode string) bool {
	return slices.Contains(w.Resolved().Modes, mode)
}

// TakesBody reports whether the method carries a request body.
func (w OutboundWebhook) TakesBody() bool {
	m := w.Resolved().Method
	return m != "GET" && m != "DELETE"
}

// IsRequired reports whether a caller must supply the parameter.
func (p OutboundWebhookParam) IsRequired() bool {
	return p.In == "path" || p.Required == nil || *p.Required
}

// CredentialRefs are the names of the stored credentials the request uses:
// the ones it sends (the URL, auth and header values) and the signing secret,
// sorted and without duplicates. The signing secret is never sent, but it is held to
// the same rule as one that is (restricted to URLs covering the webhook's):
// a signature is a MAC under the key over a body the receiver knows, so a
// definition free to name any credential as its signing secret could collect
// MACs under a key stored for another destination.
func (w OutboundWebhook) CredentialRefs() []string {
	seen := map[string]bool{}
	if name, ok := credential.ParseRef(w.URLCredential); ok {
		seen[name] = true
	}
	if name, ok := credential.ParseRef(w.Auth.Credential); ok {
		seen[name] = true
	}
	if name, ok := credential.ParseRef(w.SigningSecret); ok {
		seen[name] = true
	}
	for _, v := range w.Headers {
		if name, ok := credential.ParseRef(v); ok {
			seen[name] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// ValidateOutboundWebhook checks a definition's fields. Its error starts with
// the field, so a caller can prefix the definition's place.
func ValidateOutboundWebhook(w OutboundWebhook) error {
	if len(w.Description) > maxOutboundDescriptionLen {
		return fmt.Errorf("description: longer than %d characters", maxOutboundDescriptionLen)
	}
	if w.URL == "" {
		return errors.New("url: required")
	}
	placeholders, err := outboundURLPlaceholders(w.URL)
	if err != nil {
		return fmt.Errorf("url: %w", err)
	}
	if err := validateOutboundURLCredential(w, placeholders); err != nil {
		return err
	}
	if w.Method != "" && !slices.Contains(outboundMethods, w.Method) {
		return fmt.Errorf("method: %q is not one of %s", w.Method, strings.Join(outboundMethods, ", "))
	}
	if err := validateOutboundAuth(w.Auth); err != nil {
		return err
	}
	if err := validateOutboundHeaders(w); err != nil {
		return err
	}
	if w.SigningSecret != "" {
		if _, ok := credential.ParseRef(w.SigningSecret); !ok {
			// Never quoted: a literal here is a secret.
			return errors.New(`signing_secret takes only a stored credential, written "$cred:<name>"`)
		}
		if !w.TakesBody() {
			return errors.New("signing_secret: the signature is over the body, and this method sends none")
		}
	}
	if err := validateOutboundParams(w.Params, placeholders); err != nil {
		return err
	}
	if len(w.BodySchema) > 0 {
		if !w.TakesBody() {
			return fmt.Errorf("body_schema: %s sends no body", w.Resolved().Method)
		}
		if err := CheckBodySchema(w.BodySchema); err != nil {
			return fmt.Errorf("body_schema: %w", err)
		}
	}
	if w.Modes != nil && len(w.Modes) == 0 {
		return errors.New("modes: an empty list allows nothing; remove the key for call and send")
	}
	seen := map[string]bool{}
	for i, m := range w.Modes {
		if m != OutboundModeCall && m != OutboundModeSend {
			return fmt.Errorf("modes[%d]: %q is not one of %s, %s", i, m, OutboundModeCall, OutboundModeSend)
		}
		if seen[m] {
			return fmt.Errorf("modes[%d]: %q is listed twice", i, m)
		}
		seen[m] = true
	}
	for _, b := range []struct {
		field    string
		got, max int
	}{
		{"timeout_ms", w.TimeoutMS, MaxOutboundTimeoutMS},
		{"max_request_bytes", w.MaxRequestBytes, MaxOutboundBodyBytes},
		{"max_response_bytes", w.MaxResponseBytes, MaxOutboundBodyBytes},
		{"retries", w.Retries, MaxOutboundRetries},
		{"send.max_attempts", w.Send.MaxAttempts, MaxOutboundSendAttempts},
		{"send.max_age_seconds", w.Send.MaxAgeSeconds, MaxOutboundSendMaxAgeSec},
	} {
		if b.got < 0 || b.got > b.max {
			return fmt.Errorf("%s: %d is outside 0..%d (0 takes the default)", b.field, b.got, b.max)
		}
	}
	if rl := w.RateLimit; rl != nil {
		if rl.RequestsPerMinute <= 0 {
			return errors.New("rate_limit.requests_per_minute: must be above 0; remove rate_limit for no limit")
		}
		if rl.Burst < 0 {
			return errors.New("rate_limit.burst: may not be negative")
		}
	}
	return nil
}

// validateOutboundURLCredential checks url_credential. Its value is not known
// here: SecretURL checks that at every attempt.
func validateOutboundURLCredential(w OutboundWebhook, placeholders []string) error {
	if w.URLCredential == "" {
		return nil
	}
	if _, ok := credential.ParseRef(w.URLCredential); !ok {
		// Never quoted: a literal here is a secret.
		return errors.New(`url_credential takes only a stored credential, written "$cred:<name>", whose value is the whole URL`)
	}
	if len(placeholders) > 0 {
		return errors.New("url_credential: the url may have no {placeholder}: the credential's value is the whole URL")
	}
	if len(w.Params) > 0 {
		return errors.New("url_credential: params are not allowed with it: the credential's value is the whole URL, query included")
	}
	return nil
}

func validateOutboundAuth(a OutboundWebhookAuth) error {
	switch a.Kind {
	case "", OutboundAuthNone, OutboundAuthBearer, OutboundAuthBasic, OutboundAuthHeader:
	default:
		return fmt.Errorf("auth.kind: %q is not one of %s, %s, %s, %s", a.Kind, OutboundAuthNone, OutboundAuthBearer, OutboundAuthBasic, OutboundAuthHeader)
	}
	if a.Credential != "" {
		if _, ok := credential.ParseRef(a.Credential); !ok {
			// Never quoted: a literal here is a secret.
			return errors.New(`auth.credential takes only a stored credential, written "$cred:<name>": a literal secret would be kept in the definition, readable at rest`)
		}
	}
	switch {
	case a.Kind == OutboundAuthNone && a.Credential != "":
		return errors.New("auth.credential: set, but auth.kind is none, which sends no credential")
	case a.Kind != "" && a.Kind != OutboundAuthNone && a.Credential == "":
		return fmt.Errorf("auth.credential: required with auth.kind %s", a.Kind)
	case a.Kind == OutboundAuthHeader && a.Header == "":
		return errors.New("auth.header: required with auth.kind header, naming the header the credential is sent in")
	case a.Kind != OutboundAuthHeader && a.Header != "":
		return errors.New("auth.header: set only with auth.kind header")
	}
	if a.Header != "" {
		if !validHeaderName(a.Header) {
			return fmt.Errorf("auth.header: %q is not an HTTP header name", a.Header)
		}
		if reservedOutboundHeader(a.Header) {
			return fmt.Errorf("auth.header: %q may not carry a credential: the sender sets it itself", a.Header)
		}
	}
	return nil
}

func validateOutboundHeaders(w OutboundWebhook) error {
	if len(w.Headers) > maxOutboundHeaders {
		return fmt.Errorf("headers: at most %d (got %d)", maxOutboundHeaders, len(w.Headers))
	}
	names := make([]string, 0, len(w.Headers))
	for name := range w.Headers {
		names = append(names, name)
	}
	sort.Strings(names)
	seen := map[string]string{}
	authHeader := ""
	switch w.Resolved().Auth.Kind {
	case OutboundAuthBearer, OutboundAuthBasic:
		authHeader = "authorization"
	case OutboundAuthHeader:
		authHeader = strings.ToLower(w.Auth.Header)
	}
	for _, name := range names {
		low := strings.ToLower(name)
		if !validHeaderName(name) {
			return fmt.Errorf("headers: %q is not an HTTP header name", name)
		}
		if prev, dup := seen[low]; dup {
			return fmt.Errorf("headers: %q and %q are the same header", prev, name)
		}
		seen[low] = name
		if reservedOutboundHeader(name) {
			return fmt.Errorf("headers.%s: the sender sets this header itself", name)
		}
		if low == authHeader {
			return fmt.Errorf("headers.%s: auth already sets this header", name)
		}
		v := w.Headers[name]
		if v == "" || len(v) > maxOutboundHeaderValue {
			return fmt.Errorf("headers.%s: the value must be 1..%d characters", name, maxOutboundHeaderValue)
		}
		// The value is not quoted in any refusal: it may be a secret the
		// author typed where a reference belongs.
		for _, r := range v {
			if r < 0x20 || r == 0x7f {
				return fmt.Errorf("headers.%s: the value has a control character", name)
			}
		}
		if credential.HasAnyRef(v) {
			if _, ok := credential.ParseRef(v); !ok {
				return fmt.Errorf(`headers.%s: a stored credential must be the whole value, written "$cred:<name>"`, name)
			}
		}
	}
	return nil
}

// reservedOutboundHeader reports whether a header is one the sender sets or
// that would change how the request is framed or routed.
func reservedOutboundHeader(name string) bool {
	n := strings.ToLower(name)
	if n == "content-type" || strings.HasPrefix(n, "x-loomcycle-") {
		return true
	}
	return reservedEgressHeader(name)
}

func validateOutboundParams(params map[string]OutboundWebhookParam, placeholders []string) error {
	if len(params) > maxOutboundParams {
		return fmt.Errorf("params: at most %d (got %d)", maxOutboundParams, len(params))
	}
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		p := params[name]
		place := "params." + name
		if !outboundParamNameRe.MatchString(name) {
			return fmt.Errorf("params: %q is not a parameter name (a lowercase letter, then up to 31 lowercase letters, digits or _)", name)
		}
		limit := maxOutboundQueryParamLen
		switch p.In {
		case "path":
			limit = maxOutboundPathParamLen
			if !slices.Contains(placeholders, name) {
				return fmt.Errorf("%s: a path parameter, but the url has no {%s} segment", place, name)
			}
			if p.Required != nil && !*p.Required {
				return fmt.Errorf("%s.required: a path parameter is always required", place)
			}
		case "query":
		default:
			return fmt.Errorf("%s.in: %q is not one of path, query", place, p.In)
		}
		switch p.Type {
		case "", "string", "integer", "number", "boolean":
		default:
			return fmt.Errorf("%s.type: %q is not one of string, integer, number, boolean", place, p.Type)
		}
		if p.MaxLength < 0 || p.MaxLength > limit {
			return fmt.Errorf("%s.max_length: %d is outside 0..%d (0 takes %d)", place, p.MaxLength, limit, limit)
		}
		if len(p.Description) > maxOutboundDescriptionLen {
			return fmt.Errorf("%s.description: longer than %d characters", place, maxOutboundDescriptionLen)
		}
		if len(p.Pattern) > maxOutboundPatternLen {
			return fmt.Errorf("%s.pattern: longer than %d characters", place, maxOutboundPatternLen)
		}
		var re *regexp.Regexp
		if p.Pattern != "" {
			var err error
			if re, err = regexp.Compile(p.Pattern); err != nil {
				return fmt.Errorf("%s.pattern: not a valid expression", place)
			}
		}
		if len(p.Enum) > maxOutboundEnumValues {
			return fmt.Errorf("%s.enum: at most %d values", place, maxOutboundEnumValues)
		}
		// Every enum value must itself be a value the parameter accepts, or
		// the definition would list a choice no call can make.
		for i, v := range p.Enum {
			q := p
			q.Enum = nil
			if _, err := q.format(v, re); err != nil {
				return fmt.Errorf("%s.enum[%d]: %w", place, i, err)
			}
		}
	}
	for _, ph := range placeholders {
		if p, ok := params[ph]; !ok || p.In != "path" {
			return fmt.Errorf("params: the url's {%s} needs a parameter %q with in: path", ph, ph)
		}
	}
	return nil
}

// outboundURLPlaceholders checks a definition's URL and returns the names of
// its placeholder segments in order. The URL is held to the rules a
// credential's allowed_urls entry is (credential.NormalizeAllowedURLs), with
// two additions: the default port only, and it must be written in its
// canonical form (one trailing "/" aside, which an endpoint may tell apart),
// so one endpoint is never written two ways.
func outboundURLPlaceholders(raw string) ([]string, error) {
	const stand = "x" // what a placeholder is replaced with for the check
	var names []string
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("must be an https URL")
	}
	if u.Port() != "" {
		return nil, errors.New("a port is not allowed: an outbound webhook is called on the default https port")
	}
	segs := strings.Split(raw, "/")
	// segs[0:3] are "https:", "" and the host.
	for i := 3; i < len(segs); i++ {
		seg := segs[i]
		if !strings.ContainsAny(seg, "{}") {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(seg, "{"), "}")
		if len(seg) != len(name)+2 || !outboundParamNameRe.MatchString(name) {
			return nil, fmt.Errorf("%q: a placeholder is a whole path segment, written {name}", seg)
		}
		if slices.Contains(names, name) {
			return nil, fmt.Errorf("{%s} appears twice", name)
		}
		names = append(names, name)
		segs[i] = stand
	}
	if strings.ContainsAny(segs[2], "{}") {
		return nil, errors.New("a placeholder is not allowed in the host")
	}
	plain := strings.Join(segs, "/")
	in := []string{plain}
	norm, err := credential.NormalizeAllowedURLs(&in)
	if err != nil {
		if inner := errors.Unwrap(err); inner != nil {
			err = inner // drop the allowed_urls[0] place
		}
		return nil, err
	}
	if want := (*norm)[0]; strings.TrimSuffix(plain, "/") != want {
		return nil, errors.New("not written in its canonical form (lowercase host, no doubled slash, no .git suffix)")
	}
	return names, nil
}

// CoverURL is the part of the URL before its first placeholder: every URL
// the definition can produce is under it. A credential whose allowed_urls
// cover CoverURL is therefore allowed for every request the webhook makes,
// which is what is checked when a definition is written; the sender checks
// the exact URL again at every attempt.
func (w OutboundWebhook) CoverURL() string {
	segs := strings.Split(strings.TrimSuffix(w.URL, "/"), "/")
	for i := 3; i < len(segs); i++ {
		if strings.HasPrefix(segs[i], "{") {
			segs = segs[:i]
			break
		}
	}
	return strings.Join(segs, "/")
}

// DropDefaultPort removes ":443" from an https URL's host, where a URL copied
// from another product often has it. Anything else is returned as it is, for
// the checks that follow to judge.
func DropDefaultPort(raw string) string {
	rest, ok := strings.CutPrefix(raw, "https://")
	if !ok {
		return raw
	}
	host, tail := rest, ""
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		host, tail = rest[:i], rest[i:]
	}
	return "https://" + strings.TrimSuffix(host, ":443") + tail
}

// SecretURL splits the value of the definition's url_credential into the URL
// without its query, in the form allowed_urls are checked against, and the
// query with its "?" ("" when there is none), exactly as stored: a signed
// query decoded and encoded again is a different query.
//
// The value must be under the definition's url on a segment boundary, so
// replacing the credential cannot move the request to a host or a path the
// definition does not name. No error quotes the value: it is a secret.
func (w OutboundWebhook) SecretURL(value string) (base, query string, err error) {
	if value == "" || len(value) > maxOutboundSecretURLLen {
		return "", "", fmt.Errorf("must be a URL of 1..%d characters", maxOutboundSecretURLLen)
	}
	for i := 0; i < len(value); i++ {
		if value[i] <= 0x20 || value[i] >= 0x7f {
			return "", "", errors.New("has a space, a line break or a character outside ASCII")
		}
	}
	if strings.Contains(value, "#") {
		return "", "", errors.New("has a fragment, which is not allowed")
	}
	base = DropDefaultPort(value)
	if i := strings.IndexByte(base, '?'); i >= 0 {
		base, query = base[:i], base[i:]
	}
	if rest, ok := strings.CutPrefix(base, "https://"); ok {
		host, path, slash := strings.Cut(rest, "/")
		base = "https://" + strings.ToLower(host)
		if slash {
			base += "/" + path
		}
	}
	in := []string{base}
	norm, nerr := credential.NormalizeAllowedURLs(&in)
	if nerr != nil || strings.TrimSuffix(base, "/") != (*norm)[0] {
		return "", "", errors.New("is not a plain https URL (no user, no percent-encoding, dot segment or doubled slash in the path)")
	}
	if !credential.URLAllowed(&[]string{w.CoverURL()}, base) {
		return "", "", errors.New("is not under the definition's url")
	}
	return base, query, nil
}

// Host is the URL's host name.
func (w OutboundWebhook) Host() string {
	u, err := url.Parse(w.URL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// BuildURL fills the definition's URL with a caller's parameter values. It
// returns the URL without its query, which is the form a credential's
// allowed_urls are checked against (they refuse a query), and the encoded
// query to append to it ("" when there is none).
//
// values holds each parameter as the caller wrote it in JSON: a string,
// number or boolean. A value of another type, an undeclared name, a missing
// required parameter and a value its declaration refuses are errors that
// name the parameter and never echo a long value back.
func (w OutboundWebhook) BuildURL(values map[string]json.RawMessage) (base, query string, err error) {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, ok := w.Params[name]; !ok {
			return "", "", fmt.Errorf("params: %q is not a parameter of this webhook", name)
		}
	}
	written := map[string]string{}
	declared := make([]string, 0, len(w.Params))
	for name := range w.Params {
		declared = append(declared, name)
	}
	sort.Strings(declared)
	for _, name := range declared {
		p := w.Params[name]
		raw, ok := values[name]
		if !ok || string(raw) == "null" {
			if p.IsRequired() {
				return "", "", fmt.Errorf("params.%s: required", name)
			}
			continue
		}
		var re *regexp.Regexp
		if p.Pattern != "" {
			// Compiled when the definition was written; a stored pattern
			// that no longer compiles refuses the call rather than passing.
			if re, err = regexp.Compile(p.Pattern); err != nil {
				return "", "", fmt.Errorf("params.%s: the definition's pattern is not valid", name)
			}
		}
		s, err := p.formatJSON(raw, re)
		if err != nil {
			return "", "", fmt.Errorf("params.%s: %w", name, err)
		}
		written[name] = s
	}
	segs := strings.Split(w.URL, "/")
	q := url.Values{}
	for _, name := range declared {
		v, ok := written[name]
		if !ok {
			continue
		}
		if w.Params[name].In == "query" {
			q.Set(name, v)
			continue
		}
		// format already refused any other path value. The check is
		// restated here, beside the write into the URL, so that what may
		// enter a path segment is decided where the segment is filled.
		if !outboundPathValueRe.MatchString(v) {
			return "", "", fmt.Errorf("params.%s: not a path value", name)
		}
		if v == "." || v == ".." {
			return "", "", fmt.Errorf("params.%s: not a path value", name)
		}
		for i := 3; i < len(segs); i++ {
			if segs[i] == "{"+name+"}" {
				segs[i] = v
			}
		}
	}
	return strings.Join(segs, "/"), q.Encode(), nil
}

// formatJSON turns a caller's JSON value into the text sent, checking its
// type against the declaration.
func (p OutboundWebhookParam) formatJSON(raw json.RawMessage, re *regexp.Regexp) (string, error) {
	var v any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return "", errors.New("not a JSON value")
	}
	var s string
	switch t := v.(type) {
	case string:
		s = t
	case json.Number:
		s = t.String()
	case bool:
		s = strconv.FormatBool(t)
	default:
		return "", errors.New("must be a string, a number or a boolean")
	}
	kind := p.Type
	if kind == "" {
		kind = "string"
	}
	// A string is accepted for any type and checked as that type below, so
	// "3" and 3 both fill an integer parameter; a JSON number or boolean
	// fills only a parameter of its own kind.
	switch v.(type) {
	case json.Number:
		if kind != "integer" && kind != "number" {
			return "", fmt.Errorf("must be a %s", kind)
		}
	case bool:
		if kind != "boolean" {
			return "", fmt.Errorf("must be a %s", kind)
		}
	}
	return p.format(s, re)
}

// format checks a written value against the declaration and returns it.
func (p OutboundWebhookParam) format(s string, re *regexp.Regexp) (string, error) {
	limit := maxOutboundQueryParamLen
	if p.In == "path" {
		limit = maxOutboundPathParamLen
	}
	if p.MaxLength > 0 {
		limit = p.MaxLength
	}
	if s == "" {
		return "", errors.New("may not be empty")
	}
	if len(s) > limit {
		return "", fmt.Errorf("longer than %d characters", limit)
	}
	switch p.Type {
	case "integer":
		if _, err := strconv.ParseInt(s, 10, 64); err != nil {
			return "", errors.New("must be an integer")
		}
	case "number":
		if _, err := strconv.ParseFloat(s, 64); err != nil {
			return "", errors.New("must be a number")
		}
	case "boolean":
		if s != "true" && s != "false" {
			return "", errors.New("must be true or false")
		}
	}
	if p.In == "path" {
		if !outboundPathValueRe.MatchString(s) || s == "." || s == ".." {
			return "", errors.New("a path value may hold only letters, digits and . _ ~ -, and may not be . or ..")
		}
	}
	if len(p.Enum) > 0 && !slices.Contains(p.Enum, s) {
		return "", fmt.Errorf("must be one of %s", strings.Join(p.Enum, ", "))
	}
	if re != nil && !re.MatchString(s) {
		return "", errors.New("does not match the parameter's pattern")
	}
	return s, nil
}
