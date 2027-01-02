package webhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/denn-gubsky/loomcycle/internal/api/bodydeadline"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// errRunPanicked is the outcome of a delivery's run whose goroutine panicked
// (safego logs and counts the panic): failed, like any run that errored.
var errRunPanicked = errors.New("the run ended on an internal error")

const defaultBodySizeLimitBytes = 1 << 20 // 1 MiB

// defaultBodyReadTimeout bounds how long a delivery's body may take to arrive,
// from the moment the receiver starts reading it: what every unauthenticated
// POST allows. GitHub gives up on a delivery after 10 s. The same for every
// name, so it tells nothing about which exist.
const defaultBodyReadTimeout = bodydeadline.Default

// defaultRequestCapBytes is the server's request limit when
// LOOMCYCLE_MAX_REQUEST_BYTES is unset; the HTTP server uses the same default.
const defaultRequestCapBytes = 16 << 20

// requestCap is the server's request limit (LOOMCYCLE_MAX_REQUEST_BYTES): the
// most of a delivery that is ever read, whatever the name.
func (rec *Receiver) requestCap() int64 {
	if rec.cfg != nil && rec.cfg.Env.MaxRequestBytes > 0 {
		return rec.cfg.Env.MaxRequestBytes
	}
	return defaultRequestCapBytes
}

// bodyLimit is how many bytes of a delivery a definition accepts: its
// body_size_limit_bytes (1 MiB when unset), never above the server's request
// limit, which a definition used to be able to exceed without bound. A stored
// definition with a larger value still loads; it is capped here.
func (rec *Receiver) bodyLimit(wd config.Webhook) int64 {
	limit := int64(wd.BodySizeLimitBytes)
	if limit <= 0 {
		limit = defaultBodySizeLimitBytes
	}
	if max := rec.requestCap(); limit > max {
		limit = max
	}
	return limit
}

// readDelivery reads a delivery's body the same way for every name, so how it
// is read (the interim 100 Continue of an Expect: 100-continue request, the
// connection closing on a body over the request limit) does not tell an
// unauthenticated caller whether the name exists (RFC ES #4), under the same
// read deadline (defaultBodyReadTimeout). keep is how
// much the resolved webhook accepts; 0 for a name that is unknown or inert.
// At most keep bytes are buffered: the rest of the body, or all of it when
// nothing is kept, is read into io.Discard, bounded by requestCap, so a large
// body to an unknown name costs no memory. ok is false when the body was not
// kept: unknown, unreadable, or over keep.
func (rec *Receiver) readDelivery(w http.ResponseWriter, r *http.Request, keep int64) (body []byte, ok bool) {
	// The same for every name.
	bodydeadline.Set(w, r, rec.bodyReadTimeout)
	rd := http.MaxBytesReader(w, r.Body, rec.requestCap())
	var read []byte
	if keep > 0 {
		b, err := io.ReadAll(io.LimitReader(rd, keep+1))
		if err == nil && int64(len(b)) <= keep {
			return b, true
		}
		read = b
	}
	// Refused unread: an unknown or inert name, or a body over keep. A live
	// webhook's refusal hashes the body (verifySignatureCounted), so this one
	// does the same work on the same bytes, streamed, or its 404 would come
	// back sooner and name the webhook as unknown (RFC EU, Part C). It still
	// does not buffer the body: a live webhook's refusal costs the copy into
	// its buffer on top, under a millisecond for a megabyte.
	burn := refusalMACs(refusalMACPasses)
	_, _ = burn.Write(read)
	_, _ = io.Copy(burn, rd)
	rec.noteRefusalMACs(refusalMACPasses)
	return nil, false
}

// refusalMACPasses is how many HMAC-SHA256 passes over the body every
// refused delivery makes: the most a live webhook's own check makes, one
// for its secret and one for a previous secret during a rotation. A refusal
// that made fewer is topped up to it, so the time to answer does not tell
// an unknown name from a live one with a wrong signature, a bearer webhook
// from an HMAC one, or a rotating webhook from one with a single secret.
const refusalMACPasses = 2

// refusalMACs returns a writer that computes n HMAC-SHA256 passes over what
// is written to it and discards them. The key does not matter: only the
// work does.
func refusalMACs(n int) io.Writer {
	ws := make([]io.Writer, n)
	for i := range ws {
		ws[i] = hmac.New(sha256.New, nil)
	}
	return io.MultiWriter(ws...)
}

// noteRefusalMACs tells a test how many MAC passes a refusal made.
func (rec *Receiver) noteRefusalMACs(passes int) {
	if rec.onRefusalMACs != nil {
		rec.onRefusalMACs(passes)
	}
}

// Receiver is the RFC H inbound-webhook HTTP handler. It is the
// security/trust boundary: it authenticates a raw external POST, guards
// against replay + overload, projects the payload through the Def's
// allowlisted mapping, then forks on delivery mode to spawn an agent run,
// publish to a channel, or start a team walk.
//
// The receiver does its OWN per-Def authentication (HMAC / bearer); it is
// therefore mounted WITHOUT the global bearer authMiddleware. Mounting it
// behind authMiddleware would force every external sender to also carry the
// operator's LOOMCYCLE_AUTH_TOKEN, defeating the per-webhook secret model.
type Receiver struct {
	store        lookup.WebhookStore
	cfg          *config.Config
	runner       runner.Runner
	teams        runner.TeamWalkStarter
	teamHooks    runner.TeamWebhookResolver
	docSync      runner.DocumentSyncer
	publisher    channels.SystemPublisher
	runStateBus  *runstate.Bus
	envAllowlist map[string]bool
	// creds reads a verification secret stored as a credential (auth.secret).
	// nil: such a webhook refuses every delivery as unresolvable. Otherwise
	// secrets, which keeps each read for storedSecretTTL.
	creds   CredentialResolver
	secrets *cachedCredentials

	// credentialEnvList is the operator's two lists: the env vars a runtime
	// definition may hand its run. envAllowlist verifies deliveries only.
	credentialEnvList map[string]bool
	// verificationEnvs is never handed to a run, a yaml webhook's included.
	verificationEnvs map[string]bool

	// allowUnauthenticated honors auth.kind="none" (skip verification). When
	// false (default) a none-auth webhook 503s rather than silently accepting
	// unsigned external POSTs. Set from LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED.
	allowUnauthenticated bool
	logger               *slog.Logger
	clientIP             func(*http.Request) net.IP
	userTierKnown        func(ctx context.Context, tenant, name string) bool
	userActive           func(ctx context.Context, tenant, subject string) (bool, error)
	authorRemoved        runner.TriggerAuthorCheck

	dedup   *dedupCache
	limiter *rateLimiter
	// failures limits deliveries that fail verification (verifylimit.go);
	// limiter counts only those that passed it. saw may be nil.
	failures *authguard.Deliveries
	saw      func(authguard.Sighting)
	// bodyReadTimeout bounds how long a delivery's body may take to arrive
	// (defaultBodyReadTimeout; a test seam).
	bodyReadTimeout time.Duration

	// recent is the per-webhook-def triage ring buffer (WH-5b), keyed by
	// webhookKey like the rate-limit buckets. Holds the last recentBufferCap
	// invocations per def for the admin-gated recent-deliveries endpoint.
	// recentMu guards the map + every ring.
	recentMu sync.Mutex
	recent   map[string]*recentRing

	// counts stores the delivery counters (counts.go); nil counts nothing.
	// pending is what this replica counted since its last flush, guarded by
	// countMu.
	counts  CountStore
	countMu sync.Mutex
	pending map[countKey]int64

	// now + getenv are injected so the timestamp-window, dedup-TTL,
	// rate-limit refill, and secret-resolution paths are deterministic in
	// tests. Production wiring uses time.Now + os.Getenv.
	now    func() time.Time
	getenv func(string) string

	// onRefusalMACs, when set (tests only), is told how many MAC passes
	// over the body each refused delivery made.
	onRefusalMACs func(passes int)
}

// Deps is the constructor input. runStateBus may be nil (disables ?sync);
// publisher may be nil (channel-delivery webhooks then 503). store may be
// nil (only yaml-defined webhooks resolve). TeamWalks may be nil
// (team-delivery webhooks then 503). TeamWebhooks may be nil (no route for a
// team's own webhooks is mounted).
type Deps struct {
	Store        lookup.WebhookStore
	Cfg          *config.Config
	Runner       runner.Runner
	TeamWalks    runner.TeamWalkStarter
	TeamWebhooks runner.TeamWebhookResolver
	// DocumentSyncs syncs a bound document for a delivery=sync webhook (RFC
	// IC P4). Nil: such a webhook answers 503.
	DocumentSyncs runner.DocumentSyncer
	Publisher     channels.SystemPublisher
	RunStateBus   *runstate.Bus
	// EnvAllowlist is the env-var names a verification secret may be read from
	// (BuildEnvAllowlist). What a run is handed is decided from Cfg instead.
	EnvAllowlist map[string]bool
	// Credentials reads a verification secret stored as a credential. May
	// be nil (a webhook whose auth.secret names one then 503s).
	Credentials CredentialResolver
	// AllowUnauthenticated enables auth.kind="none" webhooks. Default false.
	AllowUnauthenticated bool
	// ClientIP is a delivery's client address (the peer, or the client a
	// trusted proxy names), stamped for an access-control source_cidr
	// condition. Nil: the peer itself.
	ClientIP func(*http.Request) net.IP
	// UserTierKnown reports whether the runs of a tenant may name a user tier
	// (each tenant can have its own, RFC IU). Nil: any name is passed on.
	UserTierKnown func(ctx context.Context, tenant, name string) bool
	// UserActive reports whether subject is an active user of tenant, for a
	// webhook with require_known_user. Nil: such a webhook answers 503.
	UserActive func(ctx context.Context, tenant, subject string) (bool, error)
	// AuthorRemoved is asked, before each delivery, whether the account of
	// the definition's recorded author still stands. Nil: not asked.
	AuthorRemoved runner.TriggerAuthorCheck
	// Saw is told of each wrong bearer, for the server's search for guessing
	// spread over many addresses. Nil: nobody is.
	Saw func(authguard.Sighting)
	// Logger receives the receiver's log lines. Nil discards them.
	Logger *slog.Logger
	// Counts stores each definition's delivery counters (RFC EK §9). May be
	// nil (nothing is counted; RunCountFlusher returns at once).
	Counts CountStore

	// Now + Getenv are test seams. Nil falls back to time.Now / os.Getenv.
	Now    func() time.Time
	Getenv func(string) string
}

// New constructs a Receiver. The dedup cache + rate limiter share the
// injected clock so tests advance both with one fake now().
func New(d Deps) *Receiver {
	now := d.Now
	if now == nil {
		now = time.Now
	}
	getenv := d.Getenv
	if getenv == nil {
		getenv = osGetenv
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	// The creds field stays a nil interface without an engine: storedSecret
	// tells that apart from a credential that is missing.
	var creds CredentialResolver
	var secrets *cachedCredentials
	if d.Credentials != nil {
		secrets = newCachedCredentials(d.Credentials, now)
		creds = secrets
	}
	return &Receiver{
		store:                d.Store,
		cfg:                  d.Cfg,
		runner:               d.Runner,
		teams:                d.TeamWalks,
		docSync:              d.DocumentSyncs,
		teamHooks:            d.TeamWebhooks,
		publisher:            d.Publisher,
		runStateBus:          d.RunStateBus,
		envAllowlist:         d.EnvAllowlist,
		credentialEnvList:    d.Cfg.WebhookCredentialEnvAllowlist(),
		verificationEnvs:     d.Cfg.WebhookVerificationEnvs(),
		creds:                creds,
		secrets:              secrets,
		allowUnauthenticated: d.AllowUnauthenticated,
		clientIP:             d.ClientIP,
		userTierKnown:        d.UserTierKnown,
		userActive:           d.UserActive,
		authorRemoved:        d.AuthorRemoved,
		logger:               logger,
		dedup:                newDedupCache(now),
		limiter:              newRateLimiter(now),
		failures:             authguard.NewDeliveries(now),
		saw:                  d.Saw,
		bodyReadTimeout:      defaultBodyReadTimeout,
		counts:               d.Counts,
		pending:              map[countKey]int64{},
		now:                  now,
		getenv:               getenv,
	}
}

// Registrar is the minimal mux surface Mount needs. *http.ServeMux
// satisfies it directly; the HTTP server passes an adapter that wraps each
// handler in its recovery middleware. Declared as an interface so the
// receiver stays decoupled from the http package (no import cycle).
type Registrar interface {
	Handle(pattern string, handler http.Handler)
}

// Mount registers the receiver route. Mirrors a2a.Server.Mount. The route
// is NOT wrapped in admin/bearer auth — the receiver authenticates each
// request against the resolved Def's own secret.
func (rec *Receiver) Mount(reg Registrar) {
	// RFC N: two inbound routes. The bare-root route resolves the webhook
	// under the shared "" tenant (back-compat: existing single-tenant
	// webhooks, all tenant_id=""); the tenant-prefixed route resolves a
	// per-tenant webhook. Go's ServeMux distinguishes them by segment count.
	reg.Handle("POST /v1/_webhooks/{name}", http.HandlerFunc(rec.handle))
	reg.Handle("POST /v1/_webhooks/{tenant}/{name}", http.HandlerFunc(rec.handle))
	if rec.teamHooks != nil {
		// A team's own webhooks, the same two shapes: the shared "" tenant's
		// teams at the bare route, a tenant's at the prefixed one.
		reg.Handle("POST /v1/_teams/{team}/webhooks/{name}", http.HandlerFunc(rec.handleTeam))
		reg.Handle("POST /v1/_teams/{tenant}/{team}/webhooks/{name}", http.HandlerFunc(rec.handleTeam))
	}
}

// webhookInert reports whether a resolved def must refuse every delivery. A
// def a snapshot restored without its literal credentials is inert whatever
// its `enabled` says: it must not run without them. The receiver and the
// /test dry-run both gate on this, so the dry-run cannot promise a delivery
// the receiver would refuse.
func webhookInert(wd config.Webhook) bool {
	return !wd.Enabled || wd.CaptureDisabled != nil
}

// handle is the shared front-half + delivery fork. The webhook NAME (and
// optional tenant) come from the URL path (operator-addressable), never
// from the body — the body is fully attacker-controlled until the
// signature verifies.
func (rec *Receiver) handle(w http.ResponseWriter, r *http.Request) {
	ctx := rec.withClient(r)
	name := r.PathValue("name")
	// "" for the bare-root route (shared tenant); the named tenant for the
	// /{tenant}/{name} route. RFC N.
	tenant := r.PathValue("tenant")

	ctx, span := lcotel.Tracer().Start(ctx, "webhook.receive")
	defer span.End()
	span.SetAttributes(attribute.String("webhook.name", name), attribute.String("webhook.tenant", tenant))

	// 1. Resolve the active Def. Unknown name → 404, after the body is
	//    read (and discarded) as a live def's would be (readDelivery). owner,
	//    not the URL tenant, names the def for the per-webhook state below
	//    (webhookKey).
	wd, owner, ok := lookup.ResolveWebhook(ctx, rec.store, rec.cfg, tenant, name)
	if !ok {
		// No def, no ring: see recordDelivery.
		rec.readDelivery(w, r, 0)
		rec.refuseUnread(ctx, w, span, "", "rejected_unknown", deliveryFrom(ctx, r, ""))
		return
	}
	whKey := webhookKey(owner, name)
	if webhookInert(wd) {
		// A disabled Def is addressable but inert. 404 (not 403) so a
		// disabled webhook is indistinguishable from a never-registered one
		// to an external caller — no enumeration signal.
		rec.readDelivery(w, r, 0)
		rec.refuseUnread(ctx, w, span, whKey, "rejected_disabled", deliveryFrom(ctx, r, ""))
		return
	}
	// A provider preset fills the headers and auth kind the definition
	// leaves empty — here, when the delivery is handled, so the stored
	// definition keeps what its author wrote.
	wd = wd.WithProviderDefaults()
	from := deliveryFrom(ctx, r, whKey)

	// 2. Read the raw body under the Def's own size limit. Raw bytes are what
	//    the signature is verified against — we never re-serialize. A body it
	//    refuses is answered as an unknown name, unauthenticated as it is;
	//    the ring keeps rejected_body.
	body, bodyOK := rec.readDelivery(w, r, rec.bodyLimit(wd))
	if !bodyOK {
		rec.logger.Warn("webhook: body unreadable or over its byte limit", "webhook", name, "limit_bytes", rec.bodyLimit(wd))
		rec.refuseUnread(ctx, w, span, whKey, "rejected_body", from)
		return
	}

	// 3. AUTHENTICATE (VERIFY BEFORE PARSE — over the raw bytes).
	if !rec.authenticate(w, r, span, whKey, name, wd.Auth, owner.Static, owner.TenantID, body, from) {
		return
	}
	// The sender's trace context, read only once its signature verified: it
	// decides whether the run is sampled and which trace it joins. A
	// delivery accepted unauthenticated (auth.kind=none) gets none.
	if !strings.EqualFold(strings.TrimSpace(wd.Auth.Kind), "none") {
		ctx = lcotel.ExtractInbound(ctx, propagation.HeaderCarrier(r.Header))
	}

	// 3b. Events, when the definition lists them: a bad event header, the
	//     provider's ping, an event not listed and a body without the
	//     listed event's shape are answered here, before anything is
	//     claimed or started. Then the filters: a body that misses one is
	//     answered 202 filtered, also claiming nothing.
	dbody := &deliveryBody{raw: body}
	//     A delivery that proceeds keeps its event for the run (screened.event).
	screened := screenDelivery(wd, r.Header, dbody)
	if !screened.proceed {
		rec.answerEvent(w, span, whKey, name, deliveryID(wd.Auth, body, r.Header.Get), screened)
		return
	}

	// 4. Replay guard (Layer-1, per-replica). delivery id from the Def's
	//    header or a body hash. A hit inside the TTL is a re-delivery of an
	//    ALREADY-ACCEPTED, already-signature-verified request (this path is
	//    only reachable AFTER verifySignature passes), so it is NOT an auth
	//    failure — it is an idempotent re-send. Respond 200 with the original
	//    run_id when recoverable, matching the GitHub/Stripe redelivery
	//    contract. (Earlier revisions returned an opaque 401 here "same as a
	//    sig failure", which shielded no attacker — the signature already
	//    verified — and misled legitimate senders into rotating their secret
	//    on a dedup. Changed to an idempotent ack.)
	//    did is the sender's id and goes back in every response; dk scopes
	//    it to the resolved webhook def and is what BOTH dedup layers key on
	//    — plus what an HMAC signature covers (newDeliveryKeys).
	did := deliveryID(wd.Auth, body, r.Header.Get)
	env := signedEnvelope(wd.Auth, r.Header.Get)
	dk := newDeliveryKeys(whKey, did, body, env)
	// A dedup_key names the event by signed fields; its keys are held in the
	// store, which alone can tell that the run an event started failed
	// (dedupkey.go). Nil for a webhook without one.
	held, ok := rec.newHeldKeys(w, span, name, whKey, did, wd, body, dk, durableDeliveryKeys(dk, env))
	if !ok {
		return
	}
	if held == nil && rec.dedup.seenAny(dk) {
		rec.logger.Info("webhook: replayed delivery (delivery_id seen within TTL) — idempotent ack", "webhook", name)
		rec.replayAck(ctx, w, span, name, whKey, did, dk, wd)
		return
	}

	// 5. Project the payload through the allowlisted mapping. A malformed
	//    body or invalid mapping expression → 400.
	proj, perr := projectDecoded(wd.PayloadMapping, dbody)
	if perr != nil {
		rec.finish(span, whKey, did, "rejected_mapping", "")
		rec.logger.Warn("webhook: payload mapping failed", "webhook", name, "err", perr)
		writeError(w, http.StatusBadRequest, "bad_mapping", "")
		return
	}
	// A projected credential naming a stored one is a bad mapping value, as
	// a malformed body is: refused before anything is claimed or started.
	if key, bad := payloadCredentialRef(proj.Fields); bad {
		rec.finish(span, whKey, did, "rejected_mapping", "")
		rec.logger.Warn("webhook: payload_mapping credential holds a stored-credential reference, which only the definition may name", "webhook", name, "credential_key", key)
		writeError(w, http.StatusBadRequest, "bad_mapping", "")
		return
	}
	for _, mk := range proj.MissingKeys {
		// Missing optional fields are a tracing note, not a failure.
		rec.logger.Debug("webhook: payload_mapping target resolved to empty", "webhook", name, "target", mk)
	}

	// 5b. Claim a dedup_key's keys, before the rate limit so a duplicate
	//     costs no token. Every refusal from here on releases them.
	if held != nil && !rec.claimHeld(ctx, w, span, name, whKey, did, held) {
		return
	}

	// 6. Rate limit (per-Def token bucket). Exceeded → 429 + Retry-After.
	if okRate, retry := rec.limiter.allow(whKey, wd.RateLimit); !okRate {
		rec.releaseHeld(ctx, name, held)
		rec.finish(span, whKey, did, "rejected_rate", "")
		writeRetryAfter(w, retry)
		return
	}

	// 6b. The definition's author, whatever the delivery starts and whomever
	//     it runs as: whoever holds the signing secret must not keep starting
	//     work under an account that has been ended.
	if !rec.checkAuthor(ctx, w, span, name, whKey, did, held, wd) {
		return
	}

	// 7. The user the delivery names, for a webhook that asks. After the rate
	//    limit, which so bounds how fast a sender can try names.
	if wd.ChecksUser() && !rec.checkKnownUser(ctx, w, span, name, whKey, did, held, wd, proj.Fields["user_id"]) {
		return
	}

	// Accepted at the trust boundary — fork on delivery mode.
	switch wd.Delivery {
	case "channel":
		rec.deliverChannel(ctx, w, span, name, whKey, did, dk, durableDeliveryKeys(dk, env), held, wd, body)
	case "team":
		rec.deliverTeam(ctx, w, span, name, whKey, did, dk, held, wd, proj, body)
	case "sync":
		rec.deliverSync(ctx, w, span, name, whKey, did, dk, held, wd, owner.Static)
	case "spawn", "":
		rec.deliverSpawn(ctx, w, span, name, whKey, did, dk, held, wd, owner.Static, proj, screened.event, r)
	default:
		rec.releaseHeld(ctx, name, held)
		rec.finish(span, whKey, did, "rejected_delivery", "")
		rec.logger.Warn("webhook: unknown delivery mode", "webhook", name, "delivery_mode", wd.Delivery)
		writeError(w, http.StatusBadRequest, "bad_delivery", "")
	}
}

// The verdicts of a delivery refused for its definition's author: the account
// is disabled or gone, or could not be read.
const (
	verdictRejectedAuthorRemoved = "rejected_author_removed"
	verdictRejectedAuthorLookup  = "rejected_author_lookup"
)

// authorRefusal is the verdict a delivery of wd is refused with for its
// author's account, "" when it is not, and the reason for the log. The dry-run
// asks it too. A definition with no recorded author (the operator's yaml, open
// mode) is not asked about.
func (rec *Receiver) authorRefusal(ctx context.Context, wd config.Webhook) (verdict, reason string) {
	if rec.authorRemoved == nil || wd.ACLOwner == nil {
		return "", ""
	}
	removed, err := rec.authorRemoved(ctx, wd.ACLOwner, wd.DefCreatedAt)
	switch {
	case err != nil:
		return verdictRejectedAuthorLookup, err.Error()
	case removed != "":
		return verdictRejectedAuthorRemoved, removed
	}
	return "", ""
}

// checkAuthor answers a delivery whose definition's author can no longer start
// anything, and reports whether it may proceed. The sender is told only that
// the delivery will not work; an account that could not be read is worth a
// retry.
func (rec *Receiver) checkAuthor(ctx context.Context, w http.ResponseWriter, span trace.Span, name, whKey, did string, held *heldKeys, wd config.Webhook) bool {
	verdict, reason := rec.authorRefusal(ctx, wd)
	if verdict == "" {
		return true
	}
	rec.releaseHeld(ctx, name, held)
	rec.finish(span, whKey, did, verdict, "")
	rec.logger.Warn("webhook: delivery refused for the account of the webhook's author; an operator who takes the webhook over writes a new version of it",
		"webhook", name, "tenant", wd.TenantID, "verdict", verdict, "reason", reason)
	if verdict == verdictRejectedAuthorLookup {
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable", "")
	} else {
		writeError(w, http.StatusForbidden, "invalid_run", "")
	}
	return false
}

// The verdicts of a require_known_user webhook that starts nothing: the user
// is not an active one, or could not be looked up.
const (
	verdictRejectedUnknownUser = "rejected_unknown_user"
	verdictRejectedUserLookup  = "rejected_user_lookup"
)

// knownUser reports whether subject is a user a webhook that checks its users
// starts a run for: active, and one act_as_users lists when it lists any. The
// dry-run asks it too.
func (rec *Receiver) knownUser(ctx context.Context, wd config.Webhook, subject string) (bool, error) {
	if subject == "" || (len(wd.ActAsUsers) > 0 && !slices.Contains(wd.ActAsUsers, subject)) {
		return false, nil
	}
	// A row that did not pass the authoring check (a hand edit, a restore)
	// starts nothing as a user.
	if err := config.CheckWebhookActAsUser(wd); err != nil {
		return false, err
	}
	if rec.userActive == nil {
		return false, errors.New("this server cannot look users up")
	}
	return rec.userActive(ctx, wd.TenantID, subject)
}

// checkKnownUser answers a delivery whose user is not an active user of the
// tenant the run executes in, and reports whether it may proceed. The sender
// and the log are told the same for a missing, a disabled and an unnamed user;
// a failed lookup starts nothing either, and is worth a retry.
func (rec *Receiver) checkKnownUser(ctx context.Context, w http.ResponseWriter, span trace.Span, name, whKey, did string, held *heldKeys, wd config.Webhook, subject string) bool {
	active, err := rec.knownUser(ctx, wd, subject)
	if active && err == nil {
		return true
	}
	rec.releaseHeld(ctx, name, held)
	if err != nil {
		rec.finish(span, whKey, did, verdictRejectedUserLookup, "")
		rec.logger.Warn("webhook: could not look up the delivery's user", "webhook", name, "err", err)
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable", "")
		return false
	}
	rec.finish(span, whKey, did, verdictRejectedUnknownUser, "")
	rec.logger.Warn("webhook: the delivery's user_id is not a user this webhook accepts (require_known_user, act_as_user)", "webhook", name, "tenant", wd.TenantID)
	writeError(w, http.StatusBadRequest, "unknown_user", "")
	return false
}

// authenticate verifies a delivery's raw body against auth, before anything
// parses it, and answers the request itself when it does not pass: false
// means the response is written. whKey names the per-webhook state the
// verdict is recorded against ("" records nothing); name is for the log.
// static says the webhook is the yaml's own `webhooks:` entry. tenant is the
// tenant a secret stored as a credential is read from: that of whoever wrote
// the definition. from is what a failure is counted by.
//
// auth.kind="none" is the trusted-network escape hatch: skip verification
// entirely, but ONLY when the operator has explicitly opted in
// (LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED=1). Otherwise it 503s loudly —
// silently accepting unsigned external POSTs would be a footgun, so the
// default refuses even though the Def asked for no auth.
func (rec *Receiver) authenticate(w http.ResponseWriter, r *http.Request, span trace.Span, whKey, name string, a config.WebhookAuth, static bool, tenant string, body []byte, from authguard.Delivery) bool {
	if strings.EqualFold(strings.TrimSpace(a.Kind), "none") {
		if !rec.allowUnauthenticated {
			rec.finish(span, whKey, "", verdictUnresolved, "")
			rec.logger.Warn("webhook: auth.kind=none but LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED is not set — refusing", "webhook", name)
			writeUnavailable(w)
			return false
		}
		rec.logger.Warn("webhook: accepted UNAUTHENTICATED delivery (auth.kind=none)", "webhook", name)
	} else if passes, paused, verr := rec.verify(r.Context(), a, static, tenant, body, r.Header.Get, from); verr != nil {
		var ae *authError
		if errors.As(verr, &ae) && ae.verdict == verdictUnresolved {
			// Config-side failure (secret not allowlisted / unset / no such
			// credential). 503 so a sender retries once the operator fixes
			// it; the env var or reference goes to the log and the ring
			// only, never to the unauthenticated caller (RFC ES #4).
			rec.finish(span, whKey, "", verdictUnresolved, "")
			rec.logger.Warn("webhook: secret unresolvable", "webhook", name, "tenant", tenant, "reason", ae.msg)
			writeUnavailable(w)
			return false
		}
		// Signature mismatch / replay-window / bad header / wrong bearer:
		// the same 404 as an unknown or disabled name, so the answer does
		// not tell a caller that the name exists (RFC ES #4). The ring and
		// the log keep the real verdict for the operator. The same work, too:
		// topped up to refusalMACPasses over the body (RFC EU, Part C). From an
		// address paused for its failures, 429 for both.
		if extra := refusalMACPasses - passes; extra > 0 {
			_, _ = refusalMACs(extra).Write(body)
			passes += extra
		}
		rec.noteRefusalMACs(passes)
		verdict := verdictRejectedSig
		if errors.Is(verr, errPausedUnchecked) {
			verdict = verdictRejectedPaused
		}
		rec.finish(span, whKey, "", verdict, "")
		rec.logger.Warn("webhook: signature rejected", "webhook", name, "verdict", verdict)
		writeRefused(w, paused)
		return false
	}
	return true
}

// verify resolves auth's secrets and checks the request against them. It
// returns how many MAC passes over the body the check made, and how long the
// address was already paused for its failures. Every check of a presented secret
// goes through here, so that each is under the limit on failures.
func (rec *Receiver) verify(ctx context.Context, a config.WebhookAuth, static bool, tenant string, body []byte, headerGet func(string) string, from authguard.Delivery) (passes int, paused time.Duration, err error) {
	check := rec.failures.Begin(ctx, from)
	if check == nil {
		return 0, 0, errPausedUnchecked // the sender has gone
	}
	defer check.Done()
	secrets, err := verificationSecrets(ctx, a, static, tenant, rec.creds, rec.envAllowlist, rec.getenv, rec.logger)
	if err != nil {
		return 0, check.Paused, err
	}
	if check.Paused > 0 {
		if secrets = pausedSecrets(secrets); len(secrets) == 0 {
			return 0, check.Paused, errPausedUnchecked
		}
	}
	passes, err = verifySignatureCounted(a, secrets, body, headerGet, rec.now)
	if errors.Is(err, errSignatureMismatch) {
		rec.noteFailure(check.Failed(), from)
		if check.Paused == 0 { // a paused address is known already
			rec.sawWrongBearer(a, headerGet, from)
		}
	}
	return passes, check.Paused, err
}

// replayAck answers a delivery already accepted — the idempotent re-send
// GitHub and Stripe redeliveries expect — whichever guard recognised it.
func (rec *Receiver) replayAck(ctx context.Context, w http.ResponseWriter, span trace.Span, name, whKey, did string, dk deliveryKeys, wd config.Webhook) {
	rec.finish(span, whKey, did, verdictAcceptedReplay, "")
	resp := map[string]string{"webhook_name": name, "delivery_id": did, "deduped": "true"}
	// Best-effort: surface the original run for the spawn path, which set
	// idempotency_key = dk.key and delivery_alt_key = dk.alt (RFC H
	// Decision 10) — or, for a delivery an earlier release accepted, the
	// bare did. Channel-delivery has no run row, so run_id is simply
	// omitted.
	if rec.store != nil {
		if existing, ok := rec.priorDeliveryRun(ctx, dk, did, wd); ok {
			resp["run_id"] = existing.ID
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// deliverChannel publishes the RAW payload to the Def's channel. No
// RunInput, no credential resolution — channel delivery is a pure relay.
//
// No run row remembers a channel delivery, so the replay guard in front is
// this replica's alone. keys (durableDeliveryKeys: only what the signature
// covers) are claimed in the store just before the publish, so a delivery
// already accepted on any replica, or before a restart, publishes nothing.
//
// held is a dedup_key's claim, already taken (keys then are held's): the
// publish failing releases it like its own.
func (rec *Receiver) deliverChannel(ctx context.Context, w http.ResponseWriter, span trace.Span, name, whKey, did string, dk deliveryKeys, keys []string, held *heldKeys, wd config.Webhook, body []byte) {
	if rec.publisher == nil {
		rec.releaseHeld(ctx, name, held)
		rec.finish(span, whKey, did, "rejected_no_publisher", "")
		writeError(w, http.StatusServiceUnavailable, "channel_unavailable", "")
		return
	}
	// Claimed only now, after every check that can refuse the delivery, so a
	// refused one holds no key; the write below is all that is left to fail,
	// and it releases them. Of two replicas racing on one delivery the claim
	// (the insert itself) grants exactly one.
	claimed := false
	if held != nil {
		keys, claimed = held.keys, true
	} else if rec.store != nil && len(keys) > 0 {
		now := rec.now()
		ok, err := rec.store.WebhookDeliveryClaim(ctx, keys, now, now.Add(durableDedupTTL))
		if err != nil {
			rec.finish(span, whKey, did, "rejected_publish", "")
			rec.logger.Warn("webhook: claim the delivery's dedup keys", "webhook", name, "err", err)
			writeError(w, http.StatusServiceUnavailable, "channel_unavailable", "")
			return
		}
		if !ok {
			rec.dedup.recordDuplicate(dk)
			rec.logger.Info("webhook: delivery already accepted (held in the store) — idempotent ack", "webhook", name)
			rec.replayAck(ctx, w, span, name, whKey, did, dk, wd)
			return
		}
		claimed = true
	}
	// Publish under the global scope — a webhook is an operator-level
	// ingress, not bound to a user/agent keyspace. maxMessages/TTL default
	// to 0 (the channel's own config / store defaults govern retention).
	// RFC N: the owning tenant comes from the webhook def (wd.TenantID),
	// never from the request body.
	_, err := rec.publisher.PublishNow(ctx, wd.Channel, wd.TenantID, store.MemoryScopeGlobal, "",
		json.RawMessage(body), channels.SystemPublisherUserID, 0, 0)
	if err != nil {
		if claimed {
			// Released, so the sender's retry is processed, not acked as a
			// duplicate of a delivery that never landed.
			if rerr := rec.store.WebhookDeliveryRelease(context.WithoutCancel(ctx), keys); rerr != nil {
				rec.logger.Error("webhook: release the dedup keys of a delivery that did not publish", "webhook", name, "err", rerr)
			}
		}
		rec.finish(span, whKey, did, "rejected_publish", "")
		rec.logger.Warn("webhook: channel publish failed", "webhook", name, "channel", wd.Channel, "err", err)
		writeError(w, http.StatusServiceUnavailable, "channel_unavailable", "")
		return
	}
	// Accepted — record the delivery id now (not at the guard) so a publish
	// failure above stays retryable.
	rec.dedup.recordAccepted(dk)
	rec.finish(span, whKey, did, verdictAccepted, "")
	writeJSON(w, http.StatusAccepted, map[string]string{
		"webhook_name": name,
		"delivery_id":  did,
		"channel":      wd.Channel,
	})
}

// deliverSpawn builds a RunInput and drives runner.RunOnce. Default async
// (202 with the run id captured via OnRegistered). When ?sync=true AND the
// Def's sync_response is enabled, the request blocks on the run-state bus
// until this run reaches a terminal state or sync_response.timeout_ms.
//
// static says wd is the yaml's own entry, which may hand its run the env vars it
// declares (credentialEnv).
//
// held is a dedup_key's claim, already taken: the run is recorded on it once
// it registers, and a delivery that starts no run releases it.
func (rec *Receiver) deliverSpawn(ctx context.Context, w http.ResponseWriter, span trace.Span, name, whKey, did string, dk deliveryKeys, held *heldKeys, wd config.Webhook, static bool, proj projectResult, event string, r *http.Request) {
	if rec.runner == nil {
		rec.releaseHeld(ctx, name, held)
		rec.finish(span, whKey, did, "rejected_no_runner", "")
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable", "")
		return
	}
	in := buildRunInput(name, wd, proj, credentialEnv(wd, static, rec.credentialEnvList, rec.verificationEnvs), rec.getenv, rec.logger)
	// The delivery as the receiver saw it, beside the definition's own metadata
	// (a webhook that lists events only).
	in.Metadata = withWebhookMetadata(in.Metadata, wd, event, did)

	// user_tier is PINNED from the def (buildRunInput sets it from w.UserTier,
	// never the payload — a signed sender can't pick the cost tier). It still
	// bypasses the HTTP handler's tier validation, so an unknown DEF tier (an
	// operator typo) would silently drop to the agent default — surface it
	// loudly instead, mirroring the HTTP 400 and the never-silently-degrade
	// contract.
	if in.UserTier != "" && rec.userTierKnown != nil && !rec.userTierKnown(ctx, in.TenantID, in.UserTier) {
		rec.releaseHeld(ctx, name, held)
		rec.finish(span, whKey, did, "rejected_unknown_user_tier", "")
		writeError(w, http.StatusBadRequest, "unknown_user_tier", "")
		return
	}

	// RFC H Decision 10 "Layer 2" durable dedup: stamp the run with the
	// webhook-scoped delivery key so CreateRun persists it to
	// runs.idempotency_key, and its second identity to delivery_alt_key.
	// Never the bare did — those indexes are global. With a dedup_key the
	// run carries them too: they outlive its lifetime, so a captured body
	// is still refused after it; retaking a failed run's claim clears them.
	in.IdempotencyKey = dk.key
	in.DeliveryAltKey = dk.alt

	// Layer-2 BEFORE-spawn check: if a run already carries this delivery
	// key (a redelivery that survived past the in-memory Layer-1 TTL, or
	// landed on a different replica), return the existing run as accepted
	// without spawning a duplicate. The store is nil for yaml-only
	// deployments; treat a lookup error as "not found" (fail open to the
	// spawn path — the unique index is the real backstop).
	if rec.store != nil && did != "" {
		if existing, ok := rec.priorDeliveryRun(ctx, dk, did, wd); ok {
			rec.setHeldRun(name, held, existing.ID)
			rec.dedup.recordDuplicate(dk)
			// A run already carries this delivery: it is answered, and
			// counted, as the re-send it is.
			rec.finish(span, whKey, did, verdictAcceptedReplay, existing.ID)
			writeJSON(w, http.StatusAccepted, map[string]string{
				"webhook_name": name,
				"delivery_id":  did,
				"run_id":       existing.ID,
				"deduped":      "true",
			})
			return
		}
	}

	wantSync := r.URL.Query().Get("sync") == "true" && wd.SyncResponse.Enabled

	// userID selects the on_complete hook scope. It is the same value
	// buildRunInput stamped onto in.UserID (proj.Fields["user_id"]); read
	// from proj so the source is explicit at the call site.
	userID := proj.Fields["user_id"]

	if !wantSync {
		rec.spawnAsync(ctx, w, span, name, whKey, did, dk, held, wd, in, userID)
		return
	}
	rec.spawnSync(ctx, w, span, name, whKey, did, dk, held, wd, in, userID)
}

// priorDeliveryRun is the Layer-2 lookup: the run already started for this
// delivery, if any — a run whose idempotency_key or delivery_alt_key is
// either of its keys (dk.alt also matches a run an earlier release keyed on
// the sender's id). A lookup error reads as "none" (the unique indexes are
// the real backstop).
//
// Transitional — remove in the release after this one. Runs accepted by
// earlier releases carry the BARE delivery id as their idempotency_key, so a
// sender retry that straddles the upgrade misses the scoped key and would
// start a duplicate run. On a miss it falls back to the bare id, but accepts
// that row only when it ran as this def's tenant and agent: a bare id is
// global, and matching it unconditionally would bring back the dedup against
// another webhook's (or tenant's) delivery that scoping the key removed.
func (rec *Receiver) priorDeliveryRun(ctx context.Context, dk deliveryKeys, did string, wd config.Webhook) (store.Run, bool) {
	if existing, ok, err := rec.store.RunByDeliveryKeys(ctx, []string{dk.key, dk.alt}); err == nil && ok {
		return existing, true
	}
	existing, ok, err := rec.store.RunByIdempotencyKey(ctx, did)
	if err != nil || !ok || existing.TenantID != wd.TenantID || existing.Agent != wd.Agent {
		return store.Run{}, false
	}
	return existing, true
}

// spawnAsync fires the run on a detached background ctx (so a client
// disconnect does NOT abort an accepted run) and returns 202 with the run
// id. We wait briefly for ONE of two signals before responding:
//
//   - OnRegistered fires → the run was admitted; 202 with the run id.
//   - RunOnce returns an error before OnRegistered → a setup-time rejection
//     (unknown agent / backpressure / runtime paused); 503, no run id.
//
// OnRegistered fires after the cancel-registry entry is in place but before
// the loop starts, so on the happy path it always precedes any meaningful
// work — the 202 carries a real id. The select also guards a (rare) hung
// setup with a timeout that surfaces 503 rather than hanging the request.
func (rec *Receiver) spawnAsync(ctx context.Context, w http.ResponseWriter, span trace.Span, name, whKey, did string, dk deliveryKeys, held *heldKeys, wd config.Webhook, in runner.RunInput, userID string) {
	registered := make(chan string, 1)
	setupErr := make(chan error, 1)
	var spawnedRunID, spawnedAgentID string
	// linkErr is the link of the run to its claim, made as it registers; the
	// run is refused before its first model call when it failed. Written
	// and read on RunOnce's goroutine.
	var linkErr error
	cb := runner.RunCallbacks{
		OnRegistered: func(agentID, runID, _, _ string) {
			spawnedRunID, spawnedAgentID = runID, agentID
			if linkErr = rec.linkSpawnedRun(name, held, runID); linkErr != nil {
				return // not accepted: Admit refuses it
			}
			select {
			case registered <- runID:
			default:
			}
		},
		Admit: func(string) error { return linkErr },
	}
	safego.Go(ctx, "webhook.async_run", func() {
		// A RunOnce that panicked is a failed run: its claim goes back and
		// the select below is signalled, as for any other failure.
		err := errRunPanicked
		defer func() { setupErr <- err }()
		tidied := false
		defer func() {
			if !tidied {
				rec.afterSpawn(name, held, dk, err, linkErr, spawnedRunID)
			}
		}()
		err = rec.runner.RunOnce(deliveryRunCtx(ctx), in, cb)
		if errors.Is(err, store.ErrVolumeCorrupt) {
			rec.logCorruptVolume(name, wd.TenantID, spawnedRunID)
		} else if err != nil {
			rec.logger.Warn("webhook: async run failed", "webhook", name, "run_id", spawnedRunID, "err", err)
		}
		// Here, not in the response's select: a setup that outlasts the
		// response's wait may still start the run.
		tidied = true
		rec.afterSpawn(name, held, dk, err, linkErr, spawnedRunID)
		// Fire on_complete hooks AFTER the run returns. Only when the run was
		// actually admitted (OnRegistered fired → spawnedRunID set) and the
		// Def declares hooks. A setup-time rejection (err before OnRegistered)
		// never reaches a run completion, so no hooks fire. Detached ctx — the
		// request ctx is long gone. Best-effort; never affects the response.
		if err == nil && spawnedRunID != "" && len(wd.OnComplete) > 0 {
			rec.dispatchOnComplete(context.Background(), name, wd, spawnedRunID, spawnedAgentID, userID)
		}
		// Always signal completion (the deferred send above) so a setup-time
		// error, which returns before OnRegistered, unblocks the select
		// below. A nil err after OnRegistered already fired is harmless —
		// the select will have returned the run id already.
	})

	select {
	case runID := <-registered:
		// Run admitted = delivery accepted. Record the id now (not at the
		// guard) so a setup-time rejection below stays retryable.
		rec.dedup.recordAccepted(dk)
		rec.finish(span, whKey, did, verdictAccepted, runID)
		writeJSON(w, http.StatusAccepted, map[string]string{
			"webhook_name": name,
			"delivery_id":  did,
			"run_id":       runID,
		})
	case err := <-setupErr:
		// RunOnce returned with no error. The run WAS admitted whenever
		// OnRegistered fired (spawnedRunID set) — but that does NOT mean the
		// `registered` arm of this select won the race: a fast-completing run
		// makes both `registered` and `setupErr` ready at once, and Go's
		// select chooses at random, so we can land here even though a run id
		// exists. Recover it from spawnedRunID (set before RunOnce returned,
		// so the setupErr channel receive makes it visible here) rather than
		// reporting an empty run_id. Only a genuine setup rejection (err
		// returned BEFORE OnRegistered) leaves spawnedRunID empty.
		if err == nil {
			rec.dedup.recordAccepted(dk)
			rec.finish(span, whKey, did, verdictAccepted, spawnedRunID)
			resp := map[string]string{"webhook_name": name, "delivery_id": did}
			if spawnedRunID != "" {
				resp["run_id"] = spawnedRunID
			}
			writeJSON(w, http.StatusAccepted, resp)
			return
		}
		// RFC H Decision 10 concurrent-race: two deliveries with the same
		// id both passed the BEFORE-spawn Layer-2 check, and the unique
		// index let only one CreateRun win. The loser's RunOnce returns
		// ErrDuplicateIdempotencyKey (BEFORE its agent loop ran — no
		// double-execution). Re-look-up the winner and return it as
		// accepted (202), NOT a 503 — the delivery WAS processed, just by
		// the racing request.
		if errors.Is(err, store.ErrDuplicateIdempotencyKey) {
			if rec.store != nil && did != "" {
				if existing, ok, lerr := rec.store.RunByDeliveryKeys(context.Background(), []string{dk.key, dk.alt}); lerr == nil && ok {
					rec.setHeldRun(name, held, existing.ID)
					rec.dedup.recordDuplicate(dk)
					rec.finish(span, whKey, did, verdictAcceptedReplay, existing.ID)
					writeJSON(w, http.StatusAccepted, map[string]string{
						"webhook_name": name,
						"delivery_id":  did,
						"run_id":       existing.ID,
						"deduped":      "true",
					})
					return
				}
			}
			// Winner's row not visible yet (replication lag / nil store):
			// still accepted — the delivery was handled by the racing
			// request. Record so a retry doesn't re-spawn.
			rec.dedup.recordDuplicate(dk)
			rec.finish(span, whKey, did, verdictAcceptedReplay, "")
			writeJSON(w, http.StatusAccepted, map[string]string{
				"webhook_name": name,
				"delivery_id":  did,
				"deduped":      "true",
			})
			return
		}
		// The event's run is a later delivery's, which took this one's claim
		// over: this delivery is answered as the duplicate it now is.
		if errors.Is(err, errClaimTakenOver) {
			rec.answerHeldDuplicate(w, span, name, whKey, did, "")
			return
		}
		// Setup-time rejection: the id was NOT recorded, so the sender's
		// retry of this delivery is processed rather than dropped.
		rec.finish(span, whKey, did, "rejected_spawn_setup", "")
		rec.spawnSetupErrorResponse(w, err)
	case <-time.After(5 * time.Second):
		rec.finish(span, whKey, did, "rejected_spawn_setup", "")
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable", "")
	}
}

// deliveryRunCtx is the detached ctx a delivery's run starts on: a client
// disconnect never aborts an accepted run. It names the surface the run
// arrived on, for an access-control rule's `transport` condition evaluated
// under the def owner's set (RFC EZ §1.5), and the delivery's client address
// (stamped on src by withClient) for a `source_cidr` one (RFC FY Part E).
func deliveryRunCtx(src context.Context) context.Context {
	// No principal on a delivery: compat, stamped as every surface stamps its
	// requests. A definition's owner, when it has one, is compiled on the run
	// side and stamps that tenant's mode over this (triggerOwnerCtx).
	ctx := authz.WithSourceIP(authz.WithTransport(authz.WithMode(context.Background(), authz.ModeCompat), "webhook"), authz.SourceIPFrom(src))
	ctx = lcotel.WithRunTrigger(ctx, lcotel.TriggerWebhook)
	// The sender's trace context, when its delivery verified (handle).
	return lcotel.CarryInbound(ctx, src)
}

// withClient is r's ctx carrying the delivery's client address.
func (rec *Receiver) withClient(r *http.Request) context.Context {
	var ip net.IP
	if rec.clientIP != nil {
		ip = rec.clientIP(r)
	} else if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		ip = net.ParseIP(host)
	}
	return authz.WithSourceIP(r.Context(), ip)
}

// logCorruptVolume logs a delivery's run that a damaged volume refused: as an
// error, since the sender is told not to resend and only an operator can clear
// it. The volume and the damage are in lookup.VolumeReadError's line.
func (rec *Receiver) logCorruptVolume(name, tenant, runID string) {
	rec.logger.Error("webhook: run refused: a volume its agent binds is damaged", "webhook", name, "tenant", tenant, "run_id", runID, "reason", store.ErrVolumeCorrupt.Error())
}

// spawnSetupErrorResponse maps a runner setup-time sentinel to the wire
// status. Mirrors the HTTP run-endpoint mapping so a webhook-spawned run
// fails the same way an interactive run would.
func (rec *Receiver) spawnSetupErrorResponse(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, runner.ErrUnknownAgent), errors.Is(err, runner.ErrUnknownProvider), errors.Is(err, runner.ErrInvalidArgument):
		writeError(w, http.StatusBadRequest, "invalid_run", "")
	case errors.Is(err, store.ErrVolumeCorrupt):
		// The API answers a 500, but senders retry a 5xx, and a resend is
		// refused the same way until an operator repairs the volume.
		writeError(w, http.StatusBadRequest, "volume_corrupt", "")
	case errors.Is(err, runner.ErrTokenLimitExceeded):
		// RFC AW: a per-scope hard token budget refused the run at admission.
		// Mirror the HTTP run endpoint's 429 so a webhook client branches the
		// same way (retry-next-window / raise-limit) rather than treating it as
		// a transient 503 and retry-storming a budget-exhausted scope.
		writeError(w, http.StatusTooManyRequests, "token_limit_exceeded", "")
	case errors.Is(err, runner.ErrAgentNotAllowed):
		// The def owner's access-control rules do not allow running its
		// agent (RFC EZ §1.5): the delivery is refused, not retried — a
		// resend is refused the same way until the rules change.
		writeError(w, http.StatusForbidden, "agent_not_allowed", "")
	case errors.Is(err, runner.ErrBackpressure), errors.Is(err, runner.ErrPerUserQuotaExhausted), errors.Is(err, runner.ErrTenantQuotaExhausted):
		// Transient load (global queue / per-user or per-tenant cap) → 503 so a webhook client retries with backoff rather than
		// treating it as a permanent failure.
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable", "")
	default:
		writeError(w, http.StatusServiceUnavailable, "runtime_unavailable", "")
	}
}

// spawnSync subscribes to the run-state bus BEFORE starting the run, then
// blocks until this run's agent reaches a terminal state or the timeout.
func (rec *Receiver) spawnSync(ctx context.Context, w http.ResponseWriter, span trace.Span, name, whKey, did string, dk deliveryKeys, held *heldKeys, wd config.Webhook, in runner.RunInput, userID string) {
	if rec.runStateBus == nil {
		rec.releaseHeld(ctx, name, held)
		// Def asked for sync but the runtime has no bus — fail closed (503)
		// rather than silently degrade to async (Decision 9: never silently
		// degrade).
		rec.finish(span, whKey, did, "rejected_no_bus", "")
		writeError(w, http.StatusServiceUnavailable, "sync_unavailable", "")
		return
	}
	timeout := time.Duration(wd.SyncResponse.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	sub := rec.runStateBus.Subscribe(in.UserID)
	defer sub.Close()

	registered := make(chan struct {
		agentID string
		runID   string
	}, 1)
	var spawnedRunID, spawnedAgentID string
	// As spawnAsync's: a run whose claim refused it never registers here, and
	// the request ends at its timeout.
	var linkErr error
	cb := runner.RunCallbacks{
		OnRegistered: func(agentID, runID, _, _ string) {
			spawnedRunID, spawnedAgentID = runID, agentID
			if linkErr = rec.linkSpawnedRun(name, held, runID); linkErr != nil {
				return
			}
			select {
			case registered <- struct {
				agentID string
				runID   string
			}{agentID, runID}:
			default:
			}
		},
		Admit: func(string) error { return linkErr },
	}
	safego.Go(ctx, "webhook.sync_run", func() {
		// A RunOnce that panicked is a failed run: its claim goes back.
		err := errRunPanicked
		tidied := false
		defer func() {
			if !tidied {
				rec.afterSpawn(name, held, dk, err, linkErr, spawnedRunID)
			}
		}()
		err = rec.runner.RunOnce(deliveryRunCtx(ctx), in, cb)
		if errors.Is(err, store.ErrVolumeCorrupt) {
			rec.logCorruptVolume(name, wd.TenantID, spawnedRunID)
		} else if err != nil {
			rec.logger.Warn("webhook: sync run failed", "webhook", name, "run_id", spawnedRunID, "err", err)
		}
		tidied = true
		rec.afterSpawn(name, held, dk, err, linkErr, spawnedRunID)
		// Fire on_complete hooks AFTER the run returns, same posture as the
		// async path. OnRegistered runs before the loop, so spawnedRunID is
		// set by the time RunOnce returns nil. Detached ctx + best-effort.
		if err == nil && spawnedRunID != "" && len(wd.OnComplete) > 0 {
			rec.dispatchOnComplete(context.Background(), name, wd, spawnedRunID, spawnedAgentID, userID)
		}
	})

	// Learn our agent_id (the bus events are keyed by it) before matching.
	var ourAgentID, ourRunID string
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	select {
	case reg := <-registered:
		ourAgentID, ourRunID = reg.agentID, reg.runID
		// Run admitted = delivery accepted; record so a later terminal-wait
		// timeout does not leave the (now-running) delivery retryable.
		rec.dedup.recordAccepted(dk)
	case <-deadline.C:
		rec.finish(span, whKey, did, "timeout", "")
		writeError(w, http.StatusGatewayTimeout, "sync_timeout", "")
		return
	case <-ctx.Done():
		rec.finish(span, whKey, did, "client_gone", "")
		return
	}

	for {
		select {
		case evt := <-sub.C:
			if evt.AgentID != ourAgentID {
				continue
			}
			if isTerminal(evt.Status) {
				rec.finish(span, whKey, did, verdictAccepted, ourRunID)
				writeJSON(w, http.StatusOK, map[string]string{
					"webhook_name": name,
					"delivery_id":  did,
					"run_id":       ourRunID,
					"agent_id":     ourAgentID,
					"status":       evt.Status,
				})
				return
			}
		case <-deadline.C:
			rec.finish(span, whKey, did, "timeout", "")
			writeError(w, http.StatusGatewayTimeout, "sync_timeout", "")
			return
		case <-ctx.Done():
			rec.finish(span, whKey, did, "client_gone", "")
			return
		}
	}
}

// isTerminal reports whether a run status is a terminal state.
func isTerminal(status string) bool {
	return store.IsTerminalRunStatus(store.RunStatus(status))
}

// finish stamps the verdict on the span AND records a triage entry in the
// recent-deliveries ring (WH-5b) of the webhook def named by whKey
// (webhookKey's value; "" before a def resolved, which records nothing). accepted = Ok span status;
// everything else = Error status with the verdict as the description. We
// never put a secret or signature value on the span or the ring (only the
// verdict label, the delivery id, and — for accepted spawns — the run id).
//
// did is "" for rejects that fail before the delivery id is derived (unknown
// name, disabled, body read, signature). runID is "" except for accepted
// spawn deliveries. There is at most one ring per def and each ring is
// bounded, so recording on every terminal point (including rejects) cannot
// grow memory without limit.
func (rec *Receiver) finish(s trace.Span, whKey, did, verdict, runID string) {
	s.SetAttributes(attribute.String("webhook.verdict", verdict))
	// Both a fresh acceptance and an idempotent replay-ack are Ok outcomes —
	// a replay is a successful re-delivery, not an error.
	if verdict == verdictAccepted || verdict == verdictAcceptedReplay {
		s.SetStatus(codes.Ok, "")
	} else {
		s.SetStatus(codes.Error, verdict)
	}
	rec.recordDelivery(whKey, did, verdict, runID)
	rec.countDelivery(whKey, verdict)
}

// --- HTTP response helpers ---

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeError emits a minimal {"error":code} body. detail is included only
// when non-empty — the signature-failure path passes "" so no information
// leaks.
func writeError(w http.ResponseWriter, status int, code, detail string) {
	body := map[string]string{"error": code}
	if detail != "" {
		body["detail"] = detail
	}
	writeJSON(w, status, body)
}

// writeUnknownWebhook is the one answer for every delivery an unauthenticated
// caller must not learn more from: no such name, a disabled def, and a failed
// authentication all write these exact bytes.
func writeUnknownWebhook(w http.ResponseWriter) {
	writeError(w, http.StatusNotFound, "unknown_webhook", "")
}

// writeUnavailable answers a config-side failure on a def (its secret cannot
// be resolved, or it asks for no auth the operator has not enabled). 503 so a
// sender retries; nothing in the body names the cause.
func writeUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "unavailable", "")
}

// writeRetryAfter emits 429 + Retry-After (whole seconds, min 1).
func writeRetryAfter(w http.ResponseWriter, retry time.Duration) {
	secs := int(retry.Seconds())
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeError(w, http.StatusTooManyRequests, "rate_limited", "")
}

// osGetenv is the production env reader. Indirected so the Receiver's
// getenv field defaults to it while tests inject a map-backed reader.
func osGetenv(name string) string { return os.Getenv(name) }
