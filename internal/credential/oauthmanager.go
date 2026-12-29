package credential

// The OAuth manager (RFC GB): connects OAuth credentials through the device
// authorization grant (RFC 8628), keeps their access tokens fresh, and
// disconnects them. Every write goes through the engine's conditional write,
// so two replicas — or a poller and a status check on one — never both act
// on the same read.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// Lease timings. Constants, not configuration: they bound how long a replica
// that died mid-refresh holds the others up, and how often a waiter looks.
const (
	oauthLeaseTTL  = 30 * time.Second
	oauthLeasePoll = 250 * time.Millisecond
	// oauthCallTimeout bounds one flight (a refresh, a revoke): a cancelled
	// caller does not end it, this does.
	oauthCallTimeout = 30 * time.Second
	// oauthDefaultInterval is the device poll interval when the server
	// names none (RFC 8628 §3.2).
	oauthDefaultInterval = 5
	// oauthSlowDownStep is what a slow_down adds to the interval (RFC 8628
	// §3.5).
	oauthSlowDownStep = 5
)

// OAuthConnectStart is what the owner is shown to connect. The device flow:
// where to go and the code to enter, never the device code. The code flow
// (RFC IM §3.3): the authorization URL to open in a browser.
type OAuthConnectStart struct {
	Flow                    string
	UserCode                string
	VerificationURI         string
	VerificationURIComplete string
	AuthorizationURL        string
	ExpiresIn               int64
	Interval                int
}

// OAuthConnectRequest is how a connect is asked for. Flow is "" for the
// credential's default (its client.flow, else code for a static client and
// device for a dynamic one). StartedTenant and StartedBy are the
// authenticated principal who started it (never a caller-supplied user id):
// a code flow's callback carries no bearer, so it is completed only from a
// Web UI session of that same principal, and the grant is recorded as their
// connect. A code flow refuses to start without them.
type OAuthConnectRequest struct {
	Flow          string
	StartedTenant string
	StartedBy     string
}

// OAuthCallbackPerson is the signed-in Web UI principal a code flow's
// callback comes from; zero when the browser has no session.
type OAuthCallbackPerson struct {
	Tenant  string
	Subject string
}

// OAuthCallbackPath is the code flow's redirect route under
// LOOMCYCLE_PUBLIC_URL (RFC IM Q3).
const OAuthCallbackPath = "/v1/_oauth/credential/callback"

// oauthCodeTTL is how long a code flow's state is good for (RFC IM Q3).
const oauthCodeTTL = 10 * time.Minute

// ErrOAuthCodeNoStarter: a code flow was asked for by a call that carries
// no authenticated principal (open mode, or a run with none), so there is
// no person its callback could be bound to.
var ErrOAuthCodeNoStarter = errors.New("credential: the OAuth code flow must be started by a signed-in principal, whose Web UI session then completes it")

// ErrOAuthNoPublicURL: a code flow was asked for on a deployment without
// LOOMCYCLE_PUBLIC_URL, which its redirect URI is built from.
var ErrOAuthNoPublicURL = errors.New("credential: the OAuth code flow needs LOOMCYCLE_PUBLIC_URL, which its redirect URI is built from")

// OAuthManager connects, refreshes and disconnects OAuth credentials. Safe
// for concurrent use.
type OAuthManager struct {
	engine *Engine
	client *oauthClient
	holder string
	now    func() time.Time
	// wait sleeps d or until ctx ends; replaced in tests.
	wait func(ctx context.Context, d time.Duration) error
	// leaseTTL and leasePoll are the constants above; tests shorten them.
	leaseTTL, leasePoll time.Duration

	sf singleflight.Group

	mu      sync.Mutex
	pollers map[string]*oauthPoller
	backoff map[string]oauthBackoff
	audit   audit.Sink
	bg      context.Context
	// redirectURI is <LOOMCYCLE_PUBLIC_URL>/v1/_oauth/credential/callback,
	// "" when the deployment names no public URL.
	redirectURI string
}

type oauthPoller struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type oauthBackoff struct {
	failures int
	until    time.Time
}

// NewOAuthHTTPClient is the client production uses to reach authorization
// servers: guarded against private and metadata addresses (unless the
// operator allowlisted the host), and following no redirect at all, so a
// token request is never re-sent to another host.
func NewOAuthHTTPClient(privateHostAllowlist []string) *http.Client {
	c := netguard.NewGuardedClient(oauthCallTimeout, privateHostAllowlist)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c
}

// NewOAuthManager builds a manager over engine. httpClient must follow no
// redirect (NewOAuthHTTPClient). holder names this replica in a lease.
// auditSink may be nil.
func NewOAuthManager(engine *Engine, httpClient *http.Client, holder string, auditSink audit.Sink) *OAuthManager {
	return &OAuthManager{
		engine: engine, client: &oauthClient{http: httpClient}, holder: holder,
		now: time.Now, wait: sleepCtx, leaseTTL: oauthLeaseTTL, leasePoll: oauthLeasePoll,
		pollers: map[string]*oauthPoller{}, backoff: map[string]oauthBackoff{},
		audit: auditSink, bg: context.Background(),
	}
}

// SetAudit sets where connect and refresh outcomes are recorded.
func (m *OAuthManager) SetAudit(s audit.Sink) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.audit = s
}

// SetPublicURL sets the deployment's public URL, which the code flow's
// redirect URI is built from (RFC IM §3.3); "" refuses the code flow.
func (m *OAuthManager) SetPublicURL(publicURL string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.redirectURI = ""
	if p := strings.TrimRight(strings.TrimSpace(publicURL), "/"); p != "" {
		m.redirectURI = p + OAuthCallbackPath
	}
}

// RedirectURI is the code flow's redirect URI, which the owner registers
// with the authorization server (shown by get); "" when the deployment
// names no public URL.
func (m *OAuthManager) RedirectURI() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.redirectURI
}

// SetBackground sets the context device pollers run under: ended at
// shutdown.
func (m *OAuthManager) SetBackground(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bg = ctx
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// record writes an audit event for r, never anything secret.
func (m *OAuthManager) record(action string, r oauthRow, issuer, outcome, reason string) {
	m.recordEvent(audit.Event{Action: action, TargetTenant: r.row.TenantID, TargetName: r.row.Name,
		OAuthScope: r.row.Scope, OAuthIssuer: issuer, OAuthOutcome: outcome, OAuthReason: reason}, r.row.Scope, r.row.ScopeID)
}

// recordEvent writes ev, naming the user a user-scope credential belongs to.
func (m *OAuthManager) recordEvent(ev audit.Event, scope, scopeID string) {
	m.mu.Lock()
	sink := m.audit
	m.mu.Unlock()
	if sink == nil {
		return
	}
	if scope == "user" {
		ev.TargetSubject = scopeID
	}
	if err := sink.Record(ev); err != nil {
		slog.Warn("oauth: audit record failed", "action", ev.Action, "err", err)
	}
}

// reasonOf is the audit- and status-safe reason for err: an authorization
// server's error code, or a fixed phrase. Never a description, which the
// server wrote.
func reasonOf(err error) string {
	var oe *oauthError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &oe):
		return oe.Code
	case isTransient(err):
		return "authorization server unavailable"
	default:
		return "connect failed"
	}
}

// ConnectStart starts connecting the OAuth credential stored exactly under
// id, by the flow req names (or the credential's default). The device flow
// discovers the authorization server, registers the runtime as a client if
// it is not yet, and starts a device authorization; a poller on this replica
// then waits for the owner to approve it. The code flow (RFC IM §3.3)
// discovers, seals a PKCE verifier and a one-time state, and returns the
// authorization URL; the callback route completes it. A second start
// supersedes the first. Never returns a device code, a verifier or a secret.
func (m *OAuthManager) ConnectStart(ctx context.Context, id Identity, req OAuthConnectRequest) (OAuthConnectStart, error) {
	if !m.engine.sealer.Enabled() {
		return OAuthConnectStart{}, ErrNoKey
	}
	r, err := m.engine.getOAuth(ctx, id)
	if err != nil {
		return OAuthConnectStart{}, err
	}
	flow, err := connectFlow(r.def.Config.Client, req.Flow)
	if err != nil {
		return OAuthConnectStart{}, err
	}
	redirect := m.RedirectURI()
	if flow == OAuthFlowCode && redirect == "" {
		return OAuthConnectStart{}, ErrOAuthNoPublicURL
	}
	if flow == OAuthFlowCode && (req.StartedTenant == "" || req.StartedBy == "") {
		return OAuthConnectStart{}, ErrOAuthCodeNoStarter
	}
	sec, err := m.engine.openOAuthSecret(r)
	if err != nil {
		return OAuthConnectStart{}, err
	}
	if err := staticClientHeld(r, sec); err != nil {
		return OAuthConnectStart{}, err
	}
	about := m.engine.metaOf(r.row)
	about.OAuth.Config.Client.Flow = flow // the one this connect takes
	if err := recordAhead(ctx, about); err != nil {
		return OAuthConnectStart{}, err
	}
	// Mark the connect under way first, so a refresh on another replica
	// stops using the old grant and a status check does not poll.
	def := r.def
	def.Lease = &oauthLease{Holder: m.holder, Purpose: leaseConnect, Until: m.now().Add(m.leaseTTL)}
	r, ok, err := m.engine.casOAuth(ctx, r, def, nil)
	if err != nil {
		return OAuthConnectStart{}, err
	}
	if !ok {
		return OAuthConnectStart{}, errors.New("credential: the OAuth credential changed while the connect started; try again")
	}
	if flow == OAuthFlowCode {
		return m.startCode(ctx, r, sec, redirect, req)
	}
	dev, sec, err := m.authorizeDevice(ctx, r, sec)
	if err != nil {
		m.failConnect(ctx, r, err)
		return OAuthConnectStart{}, fmt.Errorf("connect: %w", err)
	}
	now := m.now()
	sec.clearGrant()
	sec.DeviceCode = dev.DeviceCode
	sec.DeviceExpiresAt = deviceDeadline(now, dev)
	sec.Interval = dev.Interval
	if sec.Interval <= 0 {
		sec.Interval = oauthDefaultInterval
	}
	def = r.def
	def.Status = OAuthStatus{State: OAuthPendingConnect}
	def.Lease = &oauthLease{Holder: m.holder, Purpose: leaseConnect, Until: now.Add(m.leaseTTL)}
	r, ok, err = m.engine.casOAuth(ctx, r, def, &sec)
	if err != nil {
		return OAuthConnectStart{}, err
	}
	if !ok {
		return OAuthConnectStart{}, errors.New("credential: the OAuth credential changed while the connect started; try again")
	}
	m.startPoller(r, sec)
	return OAuthConnectStart{Flow: OAuthFlowDevice, UserCode: dev.UserCode, VerificationURI: dev.VerificationURI,
		VerificationURIComplete: dev.VerificationURIComplete, ExpiresIn: dev.ExpiresIn, Interval: sec.Interval}, nil
}

// connectFlow is the flow a connect takes: the one asked for, which must
// agree with a flow the config fixes; else the config's default.
func connectFlow(c OAuthClientConfig, asked string) (string, error) {
	switch asked {
	case "":
		return c.defaultFlow(), nil
	case OAuthFlowDevice, OAuthFlowCode:
	default:
		return "", fmt.Errorf("credential: flow must be code or device (got %q)", asked)
	}
	if c.Flow != "" && c.Flow != asked {
		return "", fmt.Errorf("credential: this OAuth credential's config fixes flow %s", c.Flow)
	}
	return asked, nil
}

// staticClientHeld refuses to connect a static confidential client whose
// secret is not held: a snapshot carries no sealed secret, so a restored
// one comes back without it.
func staticClientHeld(r oauthRow, sec oauthSecret) error {
	c := r.def.Config.Client
	if c.static() && c.TokenEndpointAuth != OAuthAuthNone && sec.ClientSecret == "" {
		return fmt.Errorf("credential: the client secret of %q (%s scope) is not held here (a snapshot does not carry it); delete the credential and create it again with its client_secret", r.row.Name, r.row.Scope)
	}
	return nil
}

// startCode starts a code flow over r, whose connect lease is held:
// discovers, then seals a fresh PKCE verifier and state with the redirect
// URI and who started it, and answers the authorization URL.
func (m *OAuthManager) startCode(ctx context.Context, r oauthRow, sec oauthSecret, redirect string, req OAuthConnectRequest) (OAuthConnectStart, error) {
	// A device poller of an earlier start must not store a grant over this
	// one; its writes would lose to the one below anyway.
	m.stopPoller(r.key())
	cfg := r.def.Config
	ep, err := m.client.discover(ctx, cfg)
	if err != nil {
		m.failConnect(ctx, r, err)
		return OAuthConnectStart{}, fmt.Errorf("connect: %w", err)
	}
	if ep.Authorization == "" {
		err := errors.New("the authorization server names no authorization_endpoint the code flow may use (a dynamic client takes only one on the issuer's or the resource's host)")
		m.failConnect(ctx, r, err)
		return OAuthConnectStart{}, fmt.Errorf("connect: %w", err)
	}
	state, err := m.engine.newCodeState(r.id)
	if err != nil {
		return OAuthConnectStart{}, err
	}
	verifier, challenge, err := newPKCE()
	if err != nil {
		return OAuthConnectStart{}, err
	}
	now := m.now()
	sec.Endpoints = ep
	if cfg.Client.static() {
		sec.ClientID, sec.RegistrationIssuer = cfg.Client.ClientID, ep.Issuer
	} else if !sec.registered(ep.Issuer) || sec.RegisteredRedirect != redirect {
		// A dynamic client registers with the callback as its redirect URI
		// (RFC IM Q6), and again when it was registered for the device flow
		// or under another public URL: the authorization server redirects
		// only to a URI the client registered.
		id, secret, err := m.client.register(ctx, ep, cfg, redirect)
		if err != nil {
			m.failConnect(ctx, r, err)
			return OAuthConnectStart{}, fmt.Errorf("connect: %w", err)
		}
		sec.ClientID, sec.ClientSecret, sec.RegistrationIssuer, sec.RegisteredRedirect = id, secret, ep.Issuer, redirect
	}
	sec.clearGrant()
	sec.CodeState, sec.CodeVerifier, sec.CodeRedirect = state, verifier, redirect
	sec.CodeExpiresAt = now.Add(oauthCodeTTL)
	sec.CodeStartedTenant, sec.CodeStartedBy = req.StartedTenant, req.StartedBy
	authURL, err := authorizationURL(cfg, sec, challenge)
	if err != nil {
		return OAuthConnectStart{}, err
	}
	def := r.def
	def.Status = OAuthStatus{State: OAuthPendingConnect}
	def.Lease = nil // no poller: the callback completes it
	if _, ok, err := m.engine.casOAuth(ctx, r, def, &sec); err != nil {
		return OAuthConnectStart{}, err
	} else if !ok {
		return OAuthConnectStart{}, errors.New("credential: the OAuth credential changed while the connect started; try again")
	}
	return OAuthConnectStart{Flow: OAuthFlowCode, AuthorizationURL: authURL, ExpiresIn: int64(oauthCodeTTL / time.Second)}, nil
}

// authorizeDevice discovers, registers when needed, and starts a device
// authorization. A registration the server no longer knows (invalid_client)
// is dropped and made again, once.
func (m *OAuthManager) authorizeDevice(ctx context.Context, r oauthRow, sec oauthSecret) (deviceResponse, oauthSecret, error) {
	cfg := r.def.Config
	ep, err := m.client.discover(ctx, cfg)
	if err != nil {
		return deviceResponse{}, sec, err
	}
	if ep.DeviceAuthorization == "" {
		return deviceResponse{}, sec, errors.New("the authorization server names no device_authorization_endpoint, which the device flow needs")
	}
	sec.Endpoints = ep
	if cfg.Client.static() {
		// Never registered, never re-registered (RFC IM §3.1): an
		// invalid_client is the owner's client, gone or wrong.
		sec.ClientID, sec.RegistrationIssuer = cfg.Client.ClientID, ep.Issuer
		dev, err := m.client.deviceAuthorize(ctx, cfg, sec)
		return dev, sec, err
	}
	for attempt := 0; ; attempt++ {
		if !sec.registered(ep.Issuer) {
			id, secret, err := m.client.register(ctx, ep, cfg, "")
			if err != nil {
				return deviceResponse{}, sec, err
			}
			sec.ClientID, sec.ClientSecret, sec.RegistrationIssuer, sec.RegisteredRedirect = id, secret, ep.Issuer, ""
			if attempt > 0 {
				m.record("oauth_reregistered", r, ep.Issuer, "ok", "invalid_client")
			}
		}
		dev, err := m.client.deviceAuthorize(ctx, cfg, sec)
		if attempt == 0 && isOAuthCode(err, "invalid_client") {
			sec.ClientID, sec.ClientSecret, sec.RegistrationIssuer = "", "", ""
			continue
		}
		return dev, sec, err
	}
}

// failConnect records a connect that could not start, and puts the reason
// on the credential's status (keeping its state), clearing the lease.
func (m *OAuthManager) failConnect(ctx context.Context, r oauthRow, cause error) {
	reason := reasonOf(cause)
	m.record("oauth_connect_failed", r, "", "failed", reason)
	def := r.def
	def.Lease = nil
	def.Status.LastError = reason
	if _, _, err := m.engine.casOAuth(context.WithoutCancel(ctx), r, def, nil); err != nil {
		slog.Warn("oauth: could not record a failed connect", "credential", r.row.Name, "scope", r.row.Scope, "err", err)
	}
}

// startPoller starts polling r's device grant on this replica, cancelling
// any poller already running for the credential.
func (m *OAuthManager) startPoller(r oauthRow, sec oauthSecret) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.pollers[r.key()]; p != nil {
		p.cancel()
	}
	ctx, cancel := context.WithCancel(m.bg)
	p := &oauthPoller{cancel: cancel, done: make(chan struct{})}
	m.pollers[r.key()] = p
	safego.Go(ctx, "credential.oauth_poller", func() {
		defer close(p.done)
		defer cancel()
		// Deferred so a poll that panics is still removed: a dead entry
		// would keep hasPoller reporting the authorization as being polled.
		defer func() {
			m.mu.Lock()
			if m.pollers[r.key()] == p {
				delete(m.pollers, r.key())
			}
			m.mu.Unlock()
		}()
		m.poll(ctx, r, sec)
	})
}

// stopPoller cancels and waits for the poller of key, if any.
func (m *OAuthManager) stopPoller(key string) {
	m.mu.Lock()
	p := m.pollers[key]
	delete(m.pollers, key)
	m.mu.Unlock()
	if p != nil {
		p.cancel()
		<-p.done
	}
}

// hasPoller reports whether this replica polls key.
func (m *OAuthManager) hasPoller(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pollers[key] != nil
}

// poll waits for the owner to approve the device authorization: one token
// request per interval until it is granted, refused, or the device code
// expires. Each write is conditional on the last one this poller made;
// losing one means someone else changed the credential (a new start, a
// disconnect), and the poller stops quietly.
func (m *OAuthManager) poll(ctx context.Context, r oauthRow, sec oauthSecret) {
	interval := sec.Interval
	for {
		if err := m.wait(ctx, time.Duration(interval)*time.Second); err != nil {
			return
		}
		next, done := m.pollStep(ctx, r, sec, &interval)
		if done {
			return
		}
		// Keep the connect lease live while this poller runs, so a status
		// check elsewhere does not poll beside it.
		if next.def.Lease != nil && next.def.Lease.Until.Sub(m.now()) < m.leaseTTL/2 {
			def := next.def
			def.Lease = &oauthLease{Holder: m.holder, Purpose: leaseConnect, Until: m.now().Add(m.leaseTTL)}
			nr, ok, err := m.engine.casOAuth(ctx, next, def, nil)
			if err != nil || !ok {
				return
			}
			next = nr
		}
		r = next
	}
}

// pollStep makes one token request for r's device code and acts on the
// answer. done is true when polling is over; *interval grows on slow_down.
func (m *OAuthManager) pollStep(ctx context.Context, r oauthRow, sec oauthSecret, interval *int) (oauthRow, bool) {
	if !m.now().Before(sec.DeviceExpiresAt) {
		m.loseGrant(ctx, r, "device code expired; start again", "oauth_connect_failed")
		return r, true
	}
	tok, err := m.client.tokenDevice(ctx, r.def.Config, sec)
	switch {
	case err == nil:
		m.connected(ctx, r, sec, tok, OAuthFlowDevice, "")
		return r, true
	case isOAuthCode(err, "authorization_pending"):
		return r, false
	case isOAuthCode(err, "slow_down"):
		*interval += oauthSlowDownStep
		return r, false
	case isTransient(err) || ctx.Err() != nil:
		// Keep polling until the device code expires.
		return r, false
	default:
		m.loseGrant(ctx, r, reasonOf(err), "oauth_connect_failed")
		return r, true
	}
}

// connected stores a granted token as r's grant, by flow, and records it
// as the connect startedBy began ("" when the starter is not known: the
// device poller). Returns the account it connected as, and false when a
// newer write came first and the grant was not stored.
func (m *OAuthManager) connected(ctx context.Context, r oauthRow, sec oauthSecret, tok tokenResponse, flow, startedBy string) (string, bool) {
	now := m.now()
	sec.clearGrant()
	sec.AccessToken, sec.RefreshToken = tok.AccessToken, tok.RefreshToken
	sec.IssuedAt, sec.ExpiresAt = now, accessExpiry(now, tok)
	connectedAs := m.client.userinfo(ctx, sec, tok.Scope)
	if connectedAs == "" {
		connectedAs = m.client.idTokenName(ctx, sec, tok.IDToken)
	}
	def := r.def
	def.Lease = nil
	def.Status = OAuthStatus{State: OAuthConnected, ConnectedAs: connectedAs, ConnectedAt: &now, AccessExpiresAt: &sec.ExpiresAt}
	if _, ok, err := m.engine.casOAuth(context.WithoutCancel(ctx), r, def, &sec); err != nil || !ok {
		// The grant is lost with this write (a new start or a disconnect
		// came first); nothing else holds it.
		slog.Info("oauth: a granted connect was superseded before it was stored", "credential", r.row.Name, "scope", r.row.Scope)
		return "", false
	}
	ev := audit.Event{Action: "oauth_connected", TargetTenant: r.row.TenantID, TargetName: r.row.Name,
		OAuthScope: r.row.Scope, OAuthIssuer: sec.Endpoints.Issuer, OAuthOutcome: "ok", OAuthFlow: flow}
	if startedBy != "" {
		ev.ActorTenant, ev.ActorSubject = r.row.TenantID, startedBy
	}
	m.recordEvent(ev, r.row.Scope, r.row.ScopeID)
	return connectedAs, true
}

// accessExpiry is when an access token issued at now expires. A server that
// names no lifetime is taken at a cautious five minutes.
func accessExpiry(now time.Time, tok tokenResponse) time.Time {
	life := time.Duration(tok.ExpiresIn) * time.Second
	if life <= 0 {
		life = 5 * time.Minute
	}
	return now.Add(life)
}

// loseGrant moves r to needs_reauth with reason, dropping its tokens and
// device code but keeping its registration, and records action.
func (m *OAuthManager) loseGrant(ctx context.Context, r oauthRow, reason, action string) bool {
	return m.endGrant(ctx, r, reason, action, false)
}

// endGrant is loseGrant, dropping the client registration too when
// dropClient.
func (m *OAuthManager) endGrant(ctx context.Context, r oauthRow, reason, action string, dropClient bool) bool {
	sec, err := m.engine.openOAuthSecret(r)
	if err != nil {
		sec = oauthSecret{}
	}
	sec.clearGrant()
	if dropClient {
		sec.ClientID, sec.ClientSecret, sec.RegistrationIssuer, sec.RegisteredRedirect = "", "", "", ""
	}
	def := r.def
	def.Lease = nil
	def.Status = OAuthStatus{State: OAuthNeedsReauth, LastError: reason}
	_, ok, err := m.engine.casOAuth(context.WithoutCancel(ctx), r, def, &sec)
	if err != nil || !ok {
		return false
	}
	m.record(action, r, sec.Endpoints.Issuer, "failed", reason)
	return true
}

// ConnectStatus returns the metadata of the OAuth credential stored exactly
// under id. A connect started on a replica that is gone (no poller holds
// its lease) is advanced here by one poll step, under a lease of its own,
// so a restart does not strand it; an expired device code moves the
// credential to needs_reauth.
func (m *OAuthManager) ConnectStatus(ctx context.Context, id Identity) (Meta, error) {
	r, err := m.engine.getOAuth(ctx, id)
	if err != nil {
		return Meta{}, err
	}
	if r.def.Status.State == OAuthPendingConnect && !m.connectLeaseLive(r) {
		m.statusStep(ctx, r)
	}
	return m.engine.Get(ctx, id)
}

// connectLeaseLive reports whether a poller is (or may be) at work on r: a
// lease that has not lapsed, unless it names this replica, which has no
// poller for it (this replica restarted under the same name).
func (m *OAuthManager) connectLeaseLive(r oauthRow) bool {
	l := r.def.Lease
	if l == nil || !m.now().Before(l.Until) {
		return false
	}
	if l.Holder == m.holder {
		return m.hasPoller(r.key())
	}
	return true
}

// statusStep makes one poll step for a stranded connect.
func (m *OAuthManager) statusStep(ctx context.Context, r oauthRow) {
	sec, err := m.engine.openOAuthSecret(r)
	if err != nil {
		return
	}
	if sec.CodeState != "" && !m.now().Before(sec.CodeExpiresAt) {
		m.loseGrant(ctx, r, "authorization expired; start again", "oauth_connect_failed")
		return
	}
	if sec.DeviceCode == "" {
		return
	}
	if !m.now().Before(sec.DeviceExpiresAt) {
		m.loseGrant(ctx, r, "device code expired; start again", "oauth_connect_failed")
		return
	}
	interval := sec.Interval
	if interval <= 0 {
		interval = oauthDefaultInterval
	}
	// The lease spaces status checks by the interval, and keeps a second
	// one from exchanging the same device code beside this one.
	def := r.def
	def.Lease = &oauthLease{Holder: m.holder, Purpose: leaseConnect, Until: m.now().Add(time.Duration(interval) * time.Second)}
	r, ok, err := m.engine.casOAuth(ctx, r, def, nil)
	if err != nil || !ok {
		return
	}
	m.pollStep(ctx, r, sec, &interval)
}

// ErrGrantRevoked is a disconnect or a delete that stopped half-way: the
// authorization server revoked the grant, and the change here was then not
// made. The credential is still stored, and its refresh token is dead.
var ErrGrantRevoked = errors.New("credential: the grant was revoked at the authorization server, but the credential here was not changed; try again")

// Disconnect revokes the OAuth credential stored exactly under id (best
// effort: the server may be unreachable) and clears its grant, whatever the
// revocation answered. The registration is kept for a later connect.
// ErrGrantRevoked, with why, when only the revocation was done.
func (m *OAuthManager) Disconnect(ctx context.Context, id Identity) (Meta, error) {
	r, err := m.engine.getOAuth(ctx, id)
	if err != nil {
		return Meta{}, err
	}
	if err := recordAhead(ctx, m.engine.metaOf(r.row)); err != nil {
		return Meta{}, err
	}
	m.stopPoller(r.key())
	// A caller that leaves does not stop it between the revocation and the
	// write that clears the grant.
	ctx = context.WithoutCancel(ctx)
	revoked := false
	failed := func(err error) (Meta, error) {
		if revoked {
			err = fmt.Errorf("%w: %w", ErrGrantRevoked, err)
		}
		return Meta{}, err
	}
	for attempt := 0; attempt < 5; attempt++ {
		sec, oerr := m.engine.openOAuthSecret(r)
		if oerr == nil {
			revoked = m.revoke(ctx, r, sec) || revoked
		} else {
			sec = oauthSecret{} // unopenable: nothing to keep, nothing to revoke
		}
		sec.clearGrant()
		def := r.def
		def.Lease = nil
		def.Status = OAuthStatus{State: OAuthRevoked}
		cleared, ok, err := m.engine.casOAuth(ctx, r, def, &sec)
		if err != nil {
			return failed(err)
		}
		if ok {
			return m.engine.metaOf(cleared.row), nil
		}
		// Someone wrote between the read and this write (a refresh); read
		// again and revoke what it holds now.
		if r, err = m.engine.getOAuth(ctx, id); err != nil {
			return failed(err)
		}
	}
	return failed(errors.New("credential: the OAuth credential kept changing; try the disconnect again"))
}

// RevokeBeforeDelete revokes the grant of the OAuth credential stored
// exactly under id, best effort, before it is deleted; any other credential
// is left alone. revoked is true when the server revoked it: a delete that
// then fails is ErrGrantRevoked. An error is WithRecordAhead's: nothing was
// revoked, and the credential must not be deleted either.
func (m *OAuthManager) RevokeBeforeDelete(ctx context.Context, id Identity) (revoked bool, err error) {
	r, err := m.engine.getOAuth(ctx, id)
	if err != nil {
		return false, nil
	}
	if err := recordAhead(ctx, m.engine.metaOf(r.row)); err != nil {
		return false, err
	}
	m.stopPoller(r.key())
	if sec, err := m.engine.openOAuthSecret(r); err == nil {
		revoked = m.revoke(ctx, r, sec)
	}
	return revoked, nil
}

// revoke revokes sec's refresh token, bounded, logging (never returning) a
// failure. true when there was one and the server revoked it.
func (m *OAuthManager) revoke(ctx context.Context, r oauthRow, sec oauthSecret) bool {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), oauthCallTimeout)
	defer cancel()
	if err := m.client.revoke(rctx, r.def.Config, sec); err != nil {
		slog.Warn("oauth: revocation failed; the grant is cleared here anyway", "credential", r.row.Name, "scope", r.row.Scope, "reason", reasonOf(err))
		return false
	}
	return sec.RefreshToken != "" && sec.Endpoints.Revocation != ""
}
