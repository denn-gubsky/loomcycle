// Package webhook implements the RFC H inbound-webhook RECEIVER — the
// security/trust boundary that turns an external HTTP POST into either
// an agent run (delivery=spawn) or a channel publish (delivery=channel).
//
// This package is deliberately self-contained: it re-declares the small
// credential-resolution shape rather than importing the scheduler (which
// would create a cycle, since the scheduler already imports the store +
// runner). The duplication mirrors the scheduler's own re-declaration of
// the ScheduleDef wire shape; parity is the operator's concern, not a
// compile-time one, because the surfaces are intentionally decoupled.
package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/sigv1"
)

// signatureTolerance is the ±window applied to the timestamp embedded in
// a Stripe-style signature header. A request whose `t=` is more than this
// far from the receiver's clock (in either direction) is rejected as
// stale-or-future — the standard replay-window guard. 5 minutes matches
// Stripe's documented default tolerance.
const signatureTolerance = 5 * time.Minute

// authError is a typed verification failure the server maps to an HTTP
// status. We do NOT leak the reason to the client for signature failures
// (no timing/oracle leak — Decision 9); the reason exists only for the
// structured log line and the verdict the server records internally.
type authError struct {
	// verdict is the internal-only classification (e.g. "rejected_sig",
	// "unresolvable_secret"). Used for logging + the server's status map.
	verdict string
	// msg is an operator-facing description for the log line only (it may
	// name the env var or "$cred:" reference that did not resolve). Never
	// returned in an HTTP body.
	msg string
}

func (e *authError) Error() string { return e.msg }

// Verdict classifications. These are the internal labels the server logs
// and maps to status codes; they are never echoed verbatim to the client
// for the signature-failure cases.
const (
	verdictAccepted = "accepted"
	// verdictAcceptedReplay is an idempotent re-delivery of an
	// already-accepted (already-signature-verified) request — a 200 ack, NOT
	// an error. Distinct from verdictAccepted so triage can tell a fresh
	// acceptance from a deduped re-send.
	verdictAcceptedReplay = "accepted_replay"
	verdictRejectedSig    = "rejected_sig"
	verdictUnresolved     = "unresolvable_secret"
)

// errSignatureMismatch is the catch-all for every "the request did not
// authenticate" case: bad MAC, tampered body, missing/garbled header,
// out-of-window timestamp, wrong bearer. They all collapse to one verdict
// so the client cannot distinguish them (no oracle). The server answers it
// with the same 404 as an unknown webhook name.
var errSignatureMismatch = errors.New("signature_mismatch")

// resolveSecret reads a VERIFICATION secret (HMAC signing key / bearer token)
// through the allowlist gate. Returns the unresolvable-secret authError when the
// var is not allowlisted, unset, or empty. The returned value is a secret —
// callers must never log it.
//
// The gate admits a name when EITHER it is in the explicit allowlist (the
// operator's LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST / LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST
// + every statically-declared webhook secret, seeded by BuildEnvAllowlist) OR it
// passes config.ExpandEnvAllowed (the LOOMCYCLE_* namespace + known third-party
// names — the same predicate that gates YAML ${...} expansion). The namespace
// auto-allow is safe HERE because a verification secret is consumed by the
// receiver for hmac.Equal / CompareBearer and never reaches the agent. The
// agent-reachable user_credentials_from_env path deliberately does NOT get this
// auto-allow (see buildRunInput) — it stays gated on the explicit allowlist.
//
// That is a yaml webhook's rule. Any other webhook is held to the narrower one
// of config.CheckRuntimeWebhookSecretEnv before this (verificationSecrets).
//
// getenv is injected (rather than calling os.Getenv directly) so tests can
// drive the allowlist/unset/empty branches deterministically without
// mutating process environment.
func resolveSecret(envName string, allowlist map[string]bool, getenv func(string) string) (string, error) {
	if envName == "" {
		return "", &authError{verdict: verdictUnresolved, msg: "auth: no secret env var configured"}
	}
	// loomcycle's own secrets (the operator bearer, the database DSN, the
	// credential key, ...) verify nothing: a definition naming one would make
	// whoever can sign or send it a webhook sender. The value is only ever
	// compared, but it must not be nameable. No allowlist entry admits one.
	if config.IsInfraSecretEnv(envName) {
		return "", &authError{verdict: verdictUnresolved, msg: fmt.Sprintf("auth: env var %q is one of loomcycle's own secrets and cannot verify a webhook", envName)}
	}
	if !allowlist[envName] && !config.ExpandEnvAllowed(envName) {
		return "", &authError{verdict: verdictUnresolved, msg: fmt.Sprintf("auth: env var %q not allowlisted (add it to LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST, or use a LOOMCYCLE_*-prefixed name)", envName)}
	}
	v := getenv(envName)
	if v == "" {
		return "", &authError{verdict: verdictUnresolved, msg: fmt.Sprintf("auth: env var %q unset or empty", envName)}
	}
	return v, nil
}

// storedSecretTTL is how long a verification secret read from a credential is
// kept in memory: how long a rotated, expired or deleted secret can still be
// compared after the change, on each replica.
const storedSecretTTL = 5 * time.Second

// CredentialResolver reads a verification secret stored as a credential:
// the tenant-level credential name of tenantID, for an in-process comparison
// only. *credential.Engine satisfies it (ResolveToCompare).
type CredentialResolver interface {
	ResolveToCompare(ctx context.Context, tenantID, name string) (string, bool, error)
}

// envSecretName is the env var an auth block of kind hmac or bearer names its
// secret by, "" for any other kind.
func envSecretName(a config.WebhookAuth) string {
	switch strings.ToLower(strings.TrimSpace(a.Kind)) {
	case "", "hmac":
		return a.SigningSecretEnv
	case "bearer":
		return a.BearerTokenEnv
	}
	return ""
}

// verificationSecrets resolves what a delivery is checked against: the
// secret auth names, and while a stored secret is rotated, its previous one
// too. Each is a secret — never logged.
//
// The env form is read through the allowlist gate (resolveSecret), and unless
// static (the webhook is the yaml's own `webhooks:` entry) only from a
// LOOMCYCLE_* variable, whatever the allowlist holds: a definition stored
// before that rule does not verify either. The
// stored form is read on each delivery from creds, in tenant: the tenant of
// whoever wrote the definition, which the authoring check made sure holds
// it. A previous secret that does not resolve is left out: a rotation ends by
// deleting it, and leaving it out can only refuse more, never accept more.
func verificationSecrets(ctx context.Context, a config.WebhookAuth, static bool, tenant string, creds CredentialResolver, allowlist map[string]bool, getenv func(string) string, logger *slog.Logger) ([]string, error) {
	if a.Secret == "" {
		if !static {
			if err := config.CheckRuntimeWebhookSecretEnv(a); err != nil {
				return nil, &authError{verdict: verdictUnresolved, msg: err.Error()}
			}
		}
		v, err := resolveSecret(envSecretName(a), allowlist, getenv)
		if err != nil {
			return nil, err
		}
		return []string{v}, nil
	}
	current, err := storedSecret(ctx, a.Secret, tenant, creds)
	if err != nil {
		return nil, err
	}
	out := []string{current}
	if a.PreviousSecret != "" {
		previous, err := storedSecret(ctx, a.PreviousSecret, tenant, creds)
		if err != nil {
			logger.Warn("webhook: previous secret not used", "credential", a.PreviousSecret, "err", err)
		} else {
			out = append(out, previous)
		}
	}
	return out, nil
}

// storedSecret resolves one "$cred:<name>" reference for verification.
func storedSecret(ctx context.Context, ref, tenant string, creds CredentialResolver) (string, error) {
	unresolved := func(why string) error {
		return &authError{verdict: verdictUnresolved, msg: fmt.Sprintf("auth: secret %s: %s", ref, why)}
	}
	name, ok := credential.ParseRef(ref)
	if !ok {
		return "", unresolved("not a credential reference")
	}
	if creds == nil {
		return "", unresolved("this server does not read stored credentials")
	}
	v, found, err := creds.ResolveToCompare(ctx, tenant, name)
	switch {
	case err != nil:
		return "", unresolved(err.Error())
	case !found || v == "":
		return "", unresolved(fmt.Sprintf("no tenant-level credential %q in tenant %q", name, tenant))
	}
	return v, nil
}

// verifySignature authenticates a raw request body against a WebhookDef's
// auth config. It MUST be called with the RAW bytes read off the wire —
// never a re-serialized body — because the HMAC integrity guarantee is
// over exactly those bytes.
//
// Three shapes are supported, dispatched by auth.kind + header:
//
//   - hmac, Stripe envelope (default): header value `t=<unix>, v1=<hexmac>`
//     where the MAC is HMAC-SHA256 of `<t> + "." + <rawbody>`, keyed by the
//     signing secret. The `t` is checked against ±signatureTolerance.
//   - hmac, GitHub envelope: header `X-Hub-Signature-256: sha256=<hexmac>`
//     where the MAC is HMAC-SHA256 of the raw body ONLY (no timestamp). The
//     shape is detected from the `sha256=` prefix.
//   - bearer: the request's Authorization bearer is compared (constant-time)
//     against the configured bearer_token_env value.
//
// The constant-time primitive is crypto/hmac.Equal for the HMAC cases
// (compares the freshly-computed MAC bytes against the decoded header MAC)
// and auth.CompareBearer (sha256-then-subtle.ConstantTimeCompare) for the
// bearer case. We never compare hex strings with == and never use
// bytes.Equal on the MAC.
//
// secrets are the resolved secrets (verificationSecrets): the request passes
// when it matches any of them. Every one is compared, whichever matches, so
// the time taken does not say which did.
//
// now is injected so the timestamp-window check is deterministic in tests.
func verifySignature(a config.WebhookAuth, secrets []string, body []byte, headerGet func(string) string, now func() time.Time) error {
	_, err := verifySignatureCounted(a, secrets, body, headerGet, now)
	return err
}

// verifySignatureCounted is verifySignature that also reports how many MAC
// passes over the body it made: one per secret for HMAC auth, whatever the
// request's headers hold, and none for bearer auth. The receiver tops every
// refused delivery up to refusalMACPasses with it (RFC EU, Part C).
func verifySignatureCounted(a config.WebhookAuth, secrets []string, body []byte, headerGet func(string) string, now func() time.Time) (int, error) {
	kind := strings.ToLower(strings.TrimSpace(a.Kind))
	if kind == "" {
		kind = "hmac"
	}
	if len(secrets) == 0 && (kind == "hmac" || kind == "bearer") {
		return 0, &authError{verdict: verdictUnresolved, msg: "auth: no secret resolved"}
	}

	switch kind {
	case "bearer":
		// Two shapes. Default (no auth.header): the standard
		// `Authorization: Bearer <token>`. When auth.header is set, the
		// shared secret is carried RAW in that header instead — e.g.
		// GitLab's `X-Gitlab-Token: <token>` — so compare the raw value.
		// CompareBearer hashes both sides to a fixed length before the
		// constant-time compare, so neither the "Bearer " prefix nor the
		// token length leaks via timing.
		got, prefix := presentedBearer(a, headerGet)
		if got == "" {
			return 0, errSignatureMismatch
		}
		matched := false
		for _, want := range secrets {
			if auth.CompareBearer(got, prefix+want) {
				matched = true
			}
		}
		if !matched {
			return 0, errSignatureMismatch
		}
		return 0, nil

	case "hmac":
		return verifyHMAC(a, secrets, body, headerGet, now)

	default:
		// Unknown auth kind is a config error, not a request error. Treat
		// as unresolvable so the operator sees a 503 rather than silently
		// accepting or returning a misleading 401.
		return 0, &authError{verdict: verdictUnresolved, msg: fmt.Sprintf("auth: unknown kind %q", a.Kind)}
	}
}

// presentedBearer is what a sender of a bearer webhook presents, and what
// precedes the token in it.
func presentedBearer(a config.WebhookAuth, headerGet func(string) string) (got, prefix string) {
	if a.Header != "" {
		return strings.TrimSpace(headerGet(a.Header)), ""
	}
	return headerGet("Authorization"), "Bearer "
}

// verifyHMAC handles the three HMAC envelope shapes. The header name comes
// from a.Header (operator-addressable); when empty we default to the
// Stripe header. The envelope shape (Stripe `t=,v1=` vs GitHub `sha256=`
// vs bare hex) is detected from the header VALUE, not just its name, so an
// operator who points a.Header at a custom name still gets correct parsing.
//
// It computes every secret's MAC before it looks at whether the header can
// match, and returns how many it computed (one per secret). A missing or
// malformed header, a stale Stripe `t` or bad hex used to return before any
// MAC was computed, so the time to answer told such a request apart from a
// well-formed one, and both from an unknown name (RFC EU, Part C).
func verifyHMAC(a config.WebhookAuth, secrets []string, body []byte, headerGet func(string) string, now func() time.Time) (int, error) {
	payload, wantHex, usable := hmacEnvelope(hmacSignatureHeader(a, headerGet), body, now())
	want, err := hex.DecodeString(strings.TrimSpace(wantHex))
	usable = usable && err == nil
	// Every secret is compared, whichever matches, so the comparison count
	// does not depend on which secret is current.
	matched := false
	for _, secret := range secrets {
		m := hmac.New(sha256.New, []byte(secret))
		m.Write(payload)
		if hmac.Equal(m.Sum(nil), want) && usable {
			matched = true
		}
	}
	if !matched {
		return len(secrets), errSignatureMismatch
	}
	return len(secrets), nil
}

// hmacEnvelope reads a signature header: the payload its MAC covers, the
// hex MAC it carries, and whether it can match at all. An unusable header
// (absent, a Stripe envelope missing a field, an unparsable or stale `t`)
// still names a payload, the body, so the MACs are computed all the same.
//
//   - GitHub `sha256=<hexmac>`: the MAC of the raw body.
//   - Bare hex (Linear `Linear-Signature`, many custom sources): the whole
//     value is the hex MAC of the raw body. A Stripe envelope always holds
//     ',' and '=', so it is never all-hex; this is checked before Stripe.
//   - Stripe `t=<unix>, v1=<hexmac>`: the MAC of `<t>.<rawbody>`, with `t`
//     taken exactly as written and within ±signatureTolerance of now. A stale
//     or future `t` gets the same verdict as a bad MAC, so the client cannot
//     probe the tolerance.
func hmacEnvelope(raw string, body []byte, now time.Time) (payload []byte, wantHex string, usable bool) {
	switch {
	case raw == "":
		return body, "", false
	case strings.HasPrefix(raw, "sha256="):
		return body, strings.TrimPrefix(raw, "sha256="), true
	case isHexString(raw):
		return body, raw, true
	}
	ts, macHex := sigv1.Fields(raw)
	if ts == "" || macHex == "" {
		return body, macHex, false
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return body, macHex, false
	}
	skew := now.Sub(time.Unix(unix, 0))
	if skew < 0 {
		skew = -skew
	}
	p := make([]byte, 0, len(ts)+1+len(body))
	p = append(p, ts...)
	p = append(p, '.')
	p = append(p, body...)
	return p, macHex, skew <= signatureTolerance
}

// hmacSignatureHeader returns the signature header value verifyHMAC checks:
// the configured header (default X-Loomcycle-Signature), else the GitHub
// header by its canonical name.
func hmacSignatureHeader(a config.WebhookAuth, headerGet func(string) string) string {
	headerName := a.Header
	if headerName == "" {
		headerName = "X-Loomcycle-Signature"
	}
	raw := strings.TrimSpace(headerGet(headerName))
	if raw == "" {
		// Fall back to probing the GitHub header by its canonical name when
		// the configured header is absent — lets a Def declare GitHub auth
		// purely via header name without a separate envelope flag.
		raw = strings.TrimSpace(headerGet("X-Hub-Signature-256"))
	}
	return raw
}

// envelope is what the signature of a request that PASSED verifySignature
// covers, as dedup needs it (see newDeliveryKeys).
type envelope struct {
	// signsBody: an HMAC over the raw body authenticated the request. False
	// for bearer and none auth, which sign nothing.
	signsBody bool
	// timestamp is the signed `t=` of a Stripe-style envelope, whose MAC
	// covers `<t>.<body>`; "" for the GitHub `sha256=` and bare-hex
	// envelopes, whose MAC covers the body alone.
	timestamp string
}

// signedEnvelope reports what a verified request's signature covers. No
// envelope signs the delivery-id header. It reads the header verifyHMAC
// checked, so the two agree on the envelope.
func signedEnvelope(a config.WebhookAuth, headerGet func(string) string) envelope {
	kind := strings.ToLower(strings.TrimSpace(a.Kind))
	if kind != "" && kind != "hmac" {
		return envelope{}
	}
	raw := hmacSignatureHeader(a, headerGet)
	if strings.HasPrefix(raw, "sha256=") || isHexString(raw) {
		return envelope{signsBody: true}
	}
	ts, _ := sigv1.Fields(raw)
	return envelope{signsBody: true, timestamp: ts}
}

// isHexString reports whether s is a non-empty run of only hex digits — the
// bare-hex signature envelope (e.g. Linear's `Linear-Signature`). Used to
// disambiguate a raw hex MAC from a Stripe `t=,v1=` envelope (which always
// contains non-hex bytes).
func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}
