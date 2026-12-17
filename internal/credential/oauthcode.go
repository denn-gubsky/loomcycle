package credential

// The authorization code flow of an OAuth credential (RFC IM §3.3): a
// connect returns an authorization URL; the authorization server redirects
// the owner's browser to the callback route with a code and the state; the
// callback exchanges the code (with the PKCE verifier and the client's
// secret) and stores the grant, as the device poller does.
//
// The callback carries no bearer, so the state is what binds it to the one
// credential waiting for it. It is two parts joined by a dot:
//
//	<32 random bytes, base64url>.<sealed envelope naming the credential>
//
// The envelope is sealed under the deployment's key and bound to the random
// part, so it cannot be forged or spliced onto another state, and it keeps
// the credential's tenant, name and owner out of the URL the authorization
// server and the browser see. It only says where to look: the whole state
// must also equal the one sealed in that credential's secret, which the
// first callback clears (a conditional write), so a state is spent once,
// on one replica, and lapses after oauthCodeTTL.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/audit"
)

// maxCodeStateLen bounds the state a callback is asked to open.
const maxCodeStateLen = 2048

// The reasons a callback is refused (RFC IM §4), recorded as oauth_refused.
const (
	OAuthRefusedStateUnknown  = "state_unknown"
	OAuthRefusedStateExpired  = "state_expired"
	OAuthRefusedExchange      = "exchange_failed"
	OAuthRefusedAuthorization = "authorization_refused"
	// OAuthRefusedSession: the callback came from no Web UI session, or from
	// one of another principal than the one who started the connect.
	OAuthRefusedSession = "session_mismatch"
)

// OAuthCallbackError is a refused callback. Reason is one of the
// OAuthRefused* constants; it never carries a code, a state or a token.
type OAuthCallbackError struct {
	Reason string
}

func (e *OAuthCallbackError) Error() string { return "credential: OAuth callback refused: " + e.Reason }

// OAuthCallbackResult is a completed code flow: which scope the credential
// is in (so the browser is sent to the page that lists it) and the account
// it connected as.
type OAuthCallbackResult struct {
	Scope       string
	ConnectedAs string
}

// codeStateIdentity is what a state's envelope is sealed under: no row's
// identity (its scope is no credential scope), bound to the state's random
// part.
func codeStateIdentity(random string) Identity {
	return Identity{Scope: "oauth_code_state", Name: "state", Bound: []byte("oauth-code-state\x1e" + random)}
}

// codeStateRef is the sealed envelope's plaintext: the credential a state
// belongs to.
type codeStateRef struct {
	TenantID string `json:"t"`
	Scope    string `json:"s"`
	ScopeID  string `json:"i,omitempty"`
	Name     string `json:"n"`
}

// newCodeState makes a fresh state for the credential id names.
func (e *Engine) newCodeState(id Identity) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	random := base64.RawURLEncoding.EncodeToString(b[:])
	pt, err := json.Marshal(codeStateRef{TenantID: id.TenantID, Scope: id.Scope, ScopeID: id.ScopeID, Name: id.Name})
	if err != nil {
		return "", err
	}
	sealed, err := e.sealer.Seal(pt, codeStateIdentity(random))
	if err != nil {
		return "", err
	}
	env, err := json.Marshal(sealed)
	if err != nil {
		return "", err
	}
	return random + "." + base64.RawURLEncoding.EncodeToString(env), nil
}

// codeStateOwner opens state's envelope and names the credential it was
// made for. Any failure is the same error: a caller learns nothing of why.
func (e *Engine) codeStateOwner(state string) (Identity, error) {
	bad := errors.New("unknown state")
	if len(state) > maxCodeStateLen {
		return Identity{}, bad
	}
	random, envB64, ok := strings.Cut(state, ".")
	if !ok || random == "" || envB64 == "" {
		return Identity{}, bad
	}
	env, err := base64.RawURLEncoding.DecodeString(envB64)
	if err != nil {
		return Identity{}, bad
	}
	var sealed Sealed
	if json.Unmarshal(env, &sealed) != nil {
		return Identity{}, bad
	}
	pt, err := e.sealer.Open(sealed, codeStateIdentity(random))
	if err != nil {
		return Identity{}, bad
	}
	var ref codeStateRef
	if json.Unmarshal(pt, &ref) != nil || ref.Name == "" {
		return Identity{}, bad
	}
	return Identity{TenantID: ref.TenantID, Scope: ref.Scope, ScopeID: ref.ScopeID, Name: ref.Name}, nil
}

// newPKCE makes a PKCE verifier (RFC 7636 §4.1: 43 characters from 32
// random bytes) and its S256 challenge.
func newPKCE() (verifier, challenge string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(b[:])
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:]), nil
}

// ConnectCallback completes a code flow: the authorization server sent the
// owner's browser back with code and state, or with an error code
// (asError). It writes nothing for a state it does not know; it spends a
// known one before the exchange, so a replayed callback finds nothing.
// by is the signed-in Web UI principal the callback comes from: it must be
// the one who started the connect, or the state is spent and nothing is
// stored. Else an attacker could start a connect and have a victim's
// browser approve it (the victim's account lands in the attacker's
// credential), or the reverse. The grant is recorded as the starter's
// connect.
func (m *OAuthManager) ConnectCallback(ctx context.Context, state, code, asError string, by OAuthCallbackPerson) (OAuthCallbackResult, error) {
	id, err := m.engine.codeStateOwner(state)
	if err != nil {
		return OAuthCallbackResult{}, m.refuseCallback(nil, "", OAuthRefusedStateUnknown)
	}
	r, err := m.engine.getOAuth(ctx, id)
	if err != nil {
		return OAuthCallbackResult{}, m.refuseCallback(nil, "", OAuthRefusedStateUnknown)
	}
	sec, err := m.engine.openOAuthSecret(r)
	if err != nil || sec.CodeState == "" || subtle.ConstantTimeCompare([]byte(sec.CodeState), []byte(state)) != 1 {
		// Spent, superseded by a newer start, or never this credential's.
		return OAuthCallbackResult{}, m.refuseCallback(&r, "", OAuthRefusedStateUnknown)
	}
	issuer := sec.Endpoints.Issuer
	if !sameStarter(sec, by) {
		// Spend the state: the approval may be the wrong person's, and a
		// browser that holds this link once must not get a second try.
		m.loseGrant(ctx, r, "the connect was completed from another session than the one that started it; start again", "oauth_connect_failed")
		return OAuthCallbackResult{}, m.refuseCallback(&r, issuer, OAuthRefusedSession)
	}
	if !m.now().Before(sec.CodeExpiresAt) {
		m.loseGrant(ctx, r, "authorization expired; start again", "oauth_connect_failed")
		return OAuthCallbackResult{}, m.refuseCallback(&r, issuer, OAuthRefusedStateExpired)
	}
	if asError != "" || code == "" {
		// The owner declined, or the server refused the request. Its error
		// code is kept only when it is one (the browser could send anything).
		reason := "authorization refused"
		if validErrorCode(asError) {
			reason = asError
		}
		m.loseGrant(ctx, r, reason, "oauth_connect_failed")
		return OAuthCallbackResult{}, m.refuseCallback(&r, issuer, OAuthRefusedAuthorization)
	}
	// Spend the state before the exchange: a second callback with it — on
	// this replica or another — loses this write or finds it cleared.
	spent := sec
	spent.clearCode()
	def := r.def
	def.Lease = nil
	taken, ok, err := m.engine.casOAuth(context.WithoutCancel(ctx), r, def, &spent)
	if err != nil || !ok {
		return OAuthCallbackResult{}, m.refuseCallback(&r, issuer, OAuthRefusedStateUnknown)
	}
	r = taken
	xctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), oauthCallTimeout)
	defer cancel()
	tok, err := m.client.tokenCode(xctx, r.def.Config, sec, code)
	if err != nil {
		// A dynamic registration the server no longer knows goes with the
		// grant, so the next connect registers again. Only on the token
		// endpoint's own answer, never on the browser's error parameter.
		dropClient := !r.def.Config.Client.static() && isOAuthCode(err, "invalid_client")
		m.endGrant(ctx, r, reasonOf(err), "oauth_connect_failed", dropClient)
		return OAuthCallbackResult{}, m.refuseCallback(&r, issuer, OAuthRefusedExchange)
	}
	name, ok := m.connected(xctx, r, spent, tok, OAuthFlowCode, sec.CodeStartedBy)
	if !ok {
		return OAuthCallbackResult{}, m.refuseCallback(&r, issuer, OAuthRefusedStateUnknown)
	}
	return OAuthCallbackResult{Scope: r.row.Scope, ConnectedAs: name}, nil
}

// sameStarter reports whether by is the principal who started the code
// flow sec holds, compared in constant time. A start always records one
// (ConnectStart refuses without), so an empty one matches nothing.
func sameStarter(sec oauthSecret, by OAuthCallbackPerson) bool {
	if sec.CodeStartedTenant == "" || sec.CodeStartedBy == "" || by.Tenant == "" || by.Subject == "" {
		return false
	}
	// Both compared whole, without a short cut, so the time says nothing
	// about which part differed.
	tenant := subtle.ConstantTimeCompare([]byte(sec.CodeStartedTenant), []byte(by.Tenant))
	subject := subtle.ConstantTimeCompare([]byte(sec.CodeStartedBy), []byte(by.Subject))
	return tenant&subject == 1
}

// refuseCallback records a refused callback (oauth_refused, with the
// credential when the state named one) and returns its error.
func (m *OAuthManager) refuseCallback(r *oauthRow, issuer, reason string) error {
	ev := audit.Event{Action: "oauth_refused", OAuthFlow: OAuthFlowCode, OAuthIssuer: issuer,
		OAuthOutcome: "refused", OAuthReason: reason}
	scope, scopeID := "", ""
	if r != nil {
		ev.TargetTenant, ev.TargetName, ev.OAuthScope = r.row.TenantID, r.row.Name, r.row.Scope
		scope, scopeID = r.row.Scope, r.row.ScopeID
	}
	m.recordEvent(ev, scope, scopeID)
	return &OAuthCallbackError{Reason: reason}
}
