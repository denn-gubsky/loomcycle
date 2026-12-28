package http

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/cryptoops"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
)

// RFC ID part C step 2 (RFC FL's deferred P3): loomcycle as an OpenID
// Connect provider, opt-in per declared client (oidc: true).
//
//   - An OIDC client's sign-in gets an id_token (ES256, or ML-DSA-65 for a
//     client that asks for it, RFC JD) and an access token
//     good only for userinfo, never a loomcycle API bearer; a refresh token
//     only with offline_access.
//   - The signing keys are runtime-wide, sealed under LOOMCYCLE_SECRET_KEY,
//     and rotate: a new key is published oidcKeyPrepublish before it signs,
//     and an old one stays published oidcKeyRetain after it stops.
//   - sub is the tenant and the subject together (section 5c), so one
//     subject in two tenants is two people at the relying party.
//
// The access token is a JWT with aud the userinfo endpoint, always signed with
// the ES256 key: an id_token (aud the client) is never accepted there, and the
// auth middleware never accepts either, since it knows only stored bearers.

const (
	// oidcKeyRotateAfter is how long a key signs before the next one is made.
	oidcKeyRotateAfter = 30 * 24 * time.Hour
	// oidcKeyPrepublish is how long a new key is published before it signs,
	// so relying parties that cache the JWKS have it first.
	oidcKeyPrepublish = 24 * time.Hour
	// oidcKeyRetain is how long a key stays published after it stops
	// signing: longer than the longest token it signed (an access token's
	// lifetime is at most 24h, an id_token's the same) plus clock skew.
	oidcKeyRetain = 7 * 24 * time.Hour
	// oidcMaxNonceLen bounds the relying party's nonce, which is stored with
	// the code and echoed in the id_token.
	oidcMaxNonceLen = 512
	// oidcKeyReplaceAfter is how old the signing key must be before one this
	// server cannot open (LOOMCYCLE_SECRET_KEY changed) is replaced at once.
	// The floor stops two replicas with different secret keys from minting a
	// key on every request, each unable to open the other's.
	oidcKeyReplaceAfter = time.Hour
	// oidcUserinfoFailLimit is how many tokens that fail verification one
	// client address may send to userinfo per oauthThrottleWindow. Only
	// failures count, so junk bearers behind a shared proxy cannot lock a
	// relying party out; the limit bounds the work a flood costs.
	oidcUserinfoFailLimit = 3000
	// oidcMaxScopeLen bounds the scope parameter.
	oidcMaxScopeLen = 1024
	// oidcKeySealScope names the signing key in its sealed value's AAD, so a
	// sealed key cannot be opened as any other sealed value.
	oidcKeySealScope = "oidc_signing_key"
	oidcUserinfoPath = "/v1/_oauth/userinfo"
	// oidcMLDSAPath is the ML-DSA issuer: the public URL and this path.
	oidcMLDSAPath = "/v1/_oauth/ml-dsa-65"
)

// oidcSigner is one id_token algorithm: its JOSE name, its key type, and the
// issuer and key set that go with it. ML-DSA-65 has its own of both because
// one key set for all would break clients that never asked for it: a parser
// that does not know the key's type often refuses the whole set (go-jose 4.0.5
// and 4.1.3 do, 4.1.9 does not, and many Go relying parties use it), and any
// tenant may register a client.
type oidcSigner struct {
	alg        string
	keyType    cryptoops.KeyType
	issuerPath string
	jwksPath   string
}

func oidcES256() oidcSigner {
	return oidcSigner{alg: store.OIDCAlgES256, keyType: cryptoops.ECDSAP256, jwksPath: "/v1/_oauth/jwks"}
}

func oidcMLDSA65() oidcSigner {
	return oidcSigner{alg: config.OIDCAlgMLDSA65, keyType: cryptoops.MLDSA65,
		issuerPath: oidcMLDSAPath, jwksPath: oidcMLDSAPath + "/jwks"}
}

// oidcSignerOf is the signer of a client's id_tokens.
func oidcSignerOf(client config.AppClient) oidcSigner {
	if client.OIDCMLDSA {
		return oidcMLDSA65()
	}
	return oidcES256()
}

// clientIssuer is the issuer a client's sign-ins name, "" when the server has
// none.
func (s *Server) clientIssuer(client config.AppClient) string {
	iss := s.oauthIssuer()
	if iss == "" {
		return ""
	}
	return iss + oidcSignerOf(client).issuerPath
}

// The scopes an OIDC sign-in may be granted. Others are ignored, as OpenID
// Connect Core §3.1.2.1 asks of scope values a server does not understand.
const (
	oidcScopeOpenID  = "openid"
	oidcScopeProfile = "profile"
	oidcScopeEmail   = "email"
	oidcScopeOffline = "offline_access"
)

var oidcScopesSupported = []string{oidcScopeOpenID, oidcScopeProfile, oidcScopeEmail, oidcScopeOffline}

// SetOIDCKeySealer gives the server the sealer for the id_token signing keys.
// None, or a disabled one (no LOOMCYCLE_SECRET_KEY), leaves OpenID Connect
// off: no discovery, and an OIDC client's authorize is refused.
func (s *Server) SetOIDCKeySealer(sealer *credential.Sealer) { s.oidcSealer = sealer }

func (s *Server) oidcAvailable() bool {
	return s.oidcSealer != nil && s.oidcSealer.Enabled() && s.store != nil && s.oauthIssuer() != ""
}

// oidcGrantedScope is the granted scope of an authorize request: the
// supported values asked for, in a fixed order. ok is false without openid.
func oidcGrantedScope(asked string) (string, bool) {
	fields := strings.Fields(asked)
	var out []string
	for _, v := range oidcScopesSupported {
		if slices.Contains(fields, v) {
			out = append(out, v)
		}
	}
	if !slices.Contains(out, oidcScopeOpenID) {
		return "", false
	}
	return strings.Join(out, " "), true
}

func oidcHasScope(granted, v string) bool { return slices.Contains(strings.Fields(granted), v) }

// oidcSubject is the sub claim: the tenant and the subject, each with every
// byte outside a safe printable set percent-escaped (":" included), joined by
// ":". Unique per (tenant, subject), stable, and readable for the usual
// subject (acme:alice@example.com).
func oidcSubject(tenant, subject string) string {
	return oidcEscape(tenant) + ":" + oidcEscape(subject)
}

func oidcEscape(v string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		c := v[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-._~@+", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0f])
	}
	return b.String()
}

func oidcKeyIdentity(kid string) credential.Identity {
	return credential.Identity{Scope: oidcKeySealScope, Name: kid}
}

// oidcKeys returns alg's signing keys at now after rotating them: the first
// key is made active at once; a key that has signed oidcKeyRotateAfter gets
// a successor active oidcKeyPrepublish later; a key whose successor has
// signed for oidcKeyRetain is deleted. Two replicas rotating at once may each
// add a key: both are published and the later one signs, which is harmless.
func (s *Server) oidcKeys(ctx context.Context, alg oidcSigner, now time.Time) ([]store.OIDCSigningKeyRow, error) {
	keys, err := s.store.OIDCSigningKeyList(ctx, alg.alg)
	if err != nil {
		return nil, err
	}
	var add *time.Time
	switch signer := oidcSignerIndex(keys, now); {
	case len(keys) == 0:
		add = &now
	case signer == len(keys)-1 && !now.Before(keys[signer].ActiveAt.Add(oidcKeyRotateAfter)):
		at := now.Add(oidcKeyPrepublish)
		add = &at
	case signer < 0:
		// Only keys not yet active (a clock moved back): make one active now.
		add = &now
	}
	if add != nil {
		if err := s.oidcAddKey(ctx, alg, keys, now, *add); err != nil {
			return nil, err
		}
		if keys, err = s.store.OIDCSigningKeyList(ctx, alg.alg); err != nil {
			return nil, err
		}
	}
	out := keys[:0:0]
	for i, k := range keys {
		if i+1 < len(keys) && !now.Before(keys[i+1].ActiveAt.Add(oidcKeyRetain)) {
			if err := s.store.OIDCSigningKeyDelete(ctx, alg.alg, k.KID); err != nil {
				slog.WarnContext(ctx, "oidc: deleting a retired signing key failed", "kid", k.KID, "err", err)
			}
			continue
		}
		out = append(out, k)
	}
	return out, nil
}

// oidcAddKey makes the next signing key, active at activeAt. Its generation
// is one past the newest key's, unique in the store: of replicas rotating at
// once only one writes a key, and the others read it.
func (s *Server) oidcAddKey(ctx context.Context, alg oidcSigner, keys []store.OIDCSigningKeyRow, now, activeAt time.Time) error {
	var gen int64
	for _, k := range keys {
		gen = max(gen, k.Generation)
	}
	k, err := s.oidcNewKey(alg, now, activeAt)
	if err != nil {
		return err
	}
	k.Generation = gen + 1
	err = s.store.OIDCSigningKeyCreate(ctx, k)
	var conflict *store.ErrConflict
	if errors.As(err, &conflict) {
		return nil
	}
	return err
}

// oidcSignerIndex is the key that signs at now: the last one active by then,
// -1 when none is.
func oidcSignerIndex(keys []store.OIDCSigningKeyRow, now time.Time) int {
	idx := -1
	for i, k := range keys {
		if !now.Before(k.ActiveAt) {
			idx = i
		}
	}
	return idx
}

func (s *Server) oidcNewKey(alg oidcSigner, now, activeAt time.Time) (store.OIDCSigningKeyRow, error) {
	priv, err := cryptoops.Generate(alg.keyType)
	if err != nil {
		return store.OIDCSigningKeyRow{}, err
	}
	pub, err := cryptoops.PublicKeyOf(alg.keyType, priv)
	if err != nil {
		return store.OIDCSigningKeyRow{}, err
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return store.OIDCSigningKeyRow{}, err
	}
	kid := hex.EncodeToString(b[:])
	jwk, err := cryptoops.PublicKeyJWK(pub, kid)
	if err != nil {
		return store.OIDCSigningKeyRow{}, err
	}
	jwk["alg"], jwk["use"] = alg.alg, "sig"
	jwkJSON, err := json.Marshal(jwk)
	if err != nil {
		return store.OIDCSigningKeyRow{}, err
	}
	sealed, err := s.oidcSealer.Seal(priv, oidcKeyIdentity(kid))
	if err != nil {
		return store.OIDCSigningKeyRow{}, err
	}
	sealedJSON, err := json.Marshal(sealed)
	if err != nil {
		return store.OIDCSigningKeyRow{}, err
	}
	return store.OIDCSigningKeyRow{Alg: alg.alg, KID: kid, PublicJWK: string(jwkJSON), PrivateSealed: string(sealedJSON),
		CreatedAt: now, ActiveAt: activeAt}, nil
}

// oidcPublishedJWKS is alg's JWKS keys at now.
func (s *Server) oidcPublishedJWKS(ctx context.Context, alg oidcSigner, now time.Time) ([]any, error) {
	keys, err := s.oidcKeys(ctx, alg, now)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		var jwk map[string]any
		if err := json.Unmarshal([]byte(k.PublicJWK), &jwk); err != nil {
			return nil, err
		}
		out = append(out, jwk)
	}
	return out, nil
}

// oidcSign signs claims as a JWT with alg's key that signs at now.
func (s *Server) oidcSign(ctx context.Context, alg oidcSigner, now time.Time, claims map[string]any) (string, error) {
	keys, err := s.oidcKeys(ctx, alg, now)
	if err != nil {
		return "", err
	}
	i := oidcSignerIndex(keys, now)
	if i < 0 {
		return "", errors.New("oidc: no signing key is active")
	}
	priv, err := s.oidcOpenKey(keys[i])
	if err != nil && now.Sub(keys[i].CreatedAt) >= oidcKeyReplaceAfter {
		// The key was sealed under a LOOMCYCLE_SECRET_KEY this server no
		// longer has: replace it now rather than leave OpenID Connect down
		// until the next rotation. Tokens it signed stay verifiable, its
		// public half being still published.
		slog.WarnContext(ctx, "oidc: the signing key cannot be opened, replacing it", "kid", keys[i].KID, "err", err)
		if err = s.oidcAddKey(ctx, alg, keys, now, now); err != nil {
			return "", err
		}
		if keys, err = s.oidcKeys(ctx, alg, now); err != nil {
			return "", err
		}
		if i = oidcSignerIndex(keys, now); i < 0 {
			return "", errors.New("oidc: no signing key is active")
		}
		priv, err = s.oidcOpenKey(keys[i])
	}
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return cryptoops.SignJWT(alg.keyType, priv, payload, keys[i].KID)
}

func (s *Server) oidcOpenKey(k store.OIDCSigningKeyRow) ([]byte, error) {
	var sealed credential.Sealed
	if err := json.Unmarshal([]byte(k.PrivateSealed), &sealed); err != nil {
		return nil, err
	}
	return s.oidcSealer.Open(sealed, oidcKeyIdentity(k.KID))
}

// oidcAccessClaims are an OIDC access token's claims, read after its
// signature verified.
type oidcAccessClaims struct {
	Iss      string `json:"iss"`
	Aud      string `json:"aud"`
	Exp      int64  `json:"exp"`
	ClientID string `json:"client_id"`
	Family   string `json:"fid"`
}

// oidcVerifyAccess verifies tok as an access token this server issued and
// that is good at now: a published key's signature, this issuer, the
// userinfo audience (never an id_token's) and not expired.
func (s *Server) oidcVerifyAccess(ctx context.Context, tok string, now time.Time) (oidcAccessClaims, bool) {
	if strings.Count(tok, ".") != 2 || !s.oidcAvailable() {
		return oidcAccessClaims{}, false
	}
	_, _, _, kid, ok := cryptoops.ParseJWS(cryptoops.ECDSAP256, tok)
	if !ok {
		return oidcAccessClaims{}, false
	}
	keys, err := s.oidcKeys(ctx, oidcES256(), now)
	if err != nil {
		slog.WarnContext(ctx, "oidc: reading the signing keys failed", "err", err)
		return oidcAccessClaims{}, false
	}
	i := slices.IndexFunc(keys, func(k store.OIDCSigningKeyRow) bool { return k.KID == kid })
	if i < 0 {
		return oidcAccessClaims{}, false
	}
	kt, pub, err := cryptoops.ParsePublicKey(keys[i].PublicJWK)
	if err != nil || kt != cryptoops.ECDSAP256 {
		return oidcAccessClaims{}, false
	}
	payload, _, ok := cryptoops.VerifyJWS(cryptoops.ECDSAP256, nil, pub, tok)
	if !ok {
		return oidcAccessClaims{}, false
	}
	var c oidcAccessClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return oidcAccessClaims{}, false
	}
	iss := s.oauthIssuer()
	if c.Iss != iss || c.Aud != iss+oidcUserinfoPath || c.ClientID == "" || c.Family == "" || now.Unix() >= c.Exp {
		return oidcAccessClaims{}, false
	}
	return c, true
}

// oidcUserClaims are the claims about the person of a sign-in, shared by the
// id_token and userinfo: sub and the tenant always; name with profile;
// email with email, a verified address from a gate the client trusts, else
// for an oidc_fallback_email client the git.author fallback address marked
// unverified;
// groups only for a client marked for them.
func (s *Server) oidcUserClaims(ctx context.Context, client config.AppClient, fam store.OAuthFamilyRow, user store.UserRow) map[string]any {
	c := map[string]any{"sub": oidcSubject(fam.TenantID, fam.Subject), "loomcycle_tenant": fam.TenantID}
	if oidcHasScope(fam.OIDCScope, oidcScopeProfile) && strings.TrimSpace(user.DisplayName) != "" {
		c["name"] = strings.TrimSpace(user.DisplayName)
	}
	if oidcHasScope(fam.OIDCScope, oidcScopeEmail) {
		ids, err := s.store.UserIdentityListSubject(ctx, fam.TenantID, fam.Subject)
		if err != nil {
			slog.WarnContext(ctx, "oidc: reading the sign-in identities failed", "err", err)
		} else if email, ok := useraddr.Verified(ids, client.OIDCEmailGates); ok {
			c["email"], c["email_verified"] = email, true
		} else if client.OIDCFallbackEmail {
			// RFC IF Q6: the address commits name the person by, computed
			// from git.author's domain and tenant switch whatever its mode,
			// and never claimed verified. Not on a read fault: a fault
			// would then hand an app a different address than a good read.
			_, p := s.gitAuthorPolicy()
			c["email"], c["email_verified"] = p.Fallback(fam.TenantID, fam.Subject), false
		}
	}
	if client.OIDCGroups && s.aclResolver != nil {
		p, err := s.aclResolver.Resolve(ctx, auth.Principal{TenantID: fam.TenantID, Subject: fam.Subject})
		if err != nil {
			slog.WarnContext(ctx, "oidc: resolving the groups failed", "err", err)
		} else {
			groups := p.Groups
			if groups == nil {
				groups = []string{}
			}
			c["groups"] = groups
		}
	}
	return c
}

// oidcActiveUser is the sign-in's user when the person may still be signed in
// to an app: the gate is configured and allowed in the tenant, and the user
// is active. ok is false otherwise; err is a store fault.
func (s *Server) oidcActiveUser(ctx context.Context, fam store.OAuthFamilyRow) (store.UserRow, bool, error) {
	if _, ok := s.issuingGate(fam.Gate); !ok {
		return store.UserRow{}, false, nil
	}
	if err := s.tenantGateAllowed(ctx, fam.TenantID, fam.Gate); err != nil {
		return store.UserRow{}, false, nil
	}
	user, err := s.store.UserGet(ctx, fam.TenantID, fam.Subject)
	if isNotFound(err) {
		return store.UserRow{}, false, nil
	}
	if err != nil {
		return store.UserRow{}, false, err
	}
	// A guest's row may still read active after its membership lapsed.
	if g, guest, err := s.guestMembership(ctx, fam.TenantID, fam.Subject); err != nil || (guest && !s.guestStands(g, time.Now())) {
		return store.UserRow{}, false, err
	}
	return user, user.Status == "active", nil
}

func newOIDCTokenID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// oidcIssue answers an OIDC sign-in's token request: an id_token, a
// userinfo-only access token, and a refresh token only with offline_access.
// It re-reads the family afterwards, as oauthIssue does.
func (s *Server) oidcIssue(w http.ResponseWriter, r *http.Request, client config.AppClient, fam store.OAuthFamilyRow, grant, nonce string) {
	ctx := r.Context()
	refused := func(reason string) {
		s.recordAuthEvent(audit.Event{Action: "oauth_token_refused", TargetTenant: fam.TenantID, TargetSubject: fam.Subject,
			AuthGate: fam.Gate, AuthClient: client.ID, AuthRecordID: fam.FamilyID, AuthReason: reason, SourceAddr: s.clientSource(r)})
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
	}
	if !s.oidcAvailable() {
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	user, ok, err := s.oidcActiveUser(ctx, fam)
	if err != nil {
		slog.ErrorContext(ctx, "oidc: reading the user failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	if !ok {
		refused("user")
		return
	}
	now := time.Now().UTC()
	iss := s.oauthIssuer()
	ttl := appAccessTTL(client, fam, now)
	if ttl <= 0 {
		refused("expired")
		return
	}
	exp := now.Add(ttl).Unix()
	jti, err := newOIDCTokenID()
	if err != nil {
		oauthTokenError(w, http.StatusInternalServerError, "server_error", "")
		return
	}
	sub := oidcSubject(fam.TenantID, fam.Subject)
	// Only this server reads the access token, so it is ES256 for every client.
	access, err := s.oidcSign(ctx, oidcES256(), now, map[string]any{"iss": iss, "aud": iss + oidcUserinfoPath, "sub": sub,
		"client_id": client.ID, "scope": fam.OIDCScope, "fid": fam.FamilyID, "iat": now.Unix(), "exp": exp, "jti": jti})
	if err != nil {
		slog.ErrorContext(ctx, "oidc: signing an access token failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	idClaims := s.oidcUserClaims(ctx, client, fam, user)
	idClaims["iss"], idClaims["aud"], idClaims["iat"], idClaims["exp"] = s.clientIssuer(client), client.ID, now.Unix(), exp
	if nonce != "" {
		idClaims["nonce"] = nonce
	}
	idToken, err := s.oidcSign(ctx, oidcSignerOf(client), now, idClaims)
	if err != nil {
		slog.ErrorContext(ctx, "oidc: signing an id_token failed", "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	var refresh string
	if oidcHasScope(fam.OIDCScope, oidcScopeOffline) {
		if refresh, err = newOAuthSecret(); err == nil {
			refresh = oauthRefreshPrefix + refresh
			err = s.store.OAuthRefreshCreate(ctx, store.OAuthRefreshRow{TokenHash: hashOAuthSecret(refresh), FamilyID: fam.FamilyID, CreatedAt: now})
		}
		if err != nil {
			slog.ErrorContext(ctx, "oidc: storing a refresh token failed", "err", err)
			oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
			return
		}
	}
	if cur, err := s.store.OAuthFamilyGet(ctx, fam.FamilyID); err != nil || !cur.RevokedAt.IsZero() {
		s.revokeAppFamily(ctx, client.ID, fam.FamilyID, oauthRevokeCodeReuse)
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "")
		return
	}
	s.recordAuthEvent(audit.Event{Action: "oauth_token_issued", TargetTenant: fam.TenantID, TargetSubject: fam.Subject,
		AuthGate: fam.Gate, AuthAMR: fam.AMR, AuthClient: client.ID, AuthRecordID: fam.FamilyID, AuthReason: grant,
		SourceAddr: s.clientSource(r)})
	s.recordGuestEntered(ctx, r, client, fam, grant)
	writeJSON(w, http.StatusOK, oauthTokenResponse{AccessToken: access, TokenType: "Bearer",
		ExpiresIn: int64(ttl / time.Second), RefreshToken: refresh, IDToken: idToken, Scope: fam.OIDCScope})
}

// oidcRevokeAccess ends the sign-in of an OIDC access token the client
// presents to the revoke endpoint. It reports whether tok was one.
func (s *Server) oidcRevokeAccess(r *http.Request, client config.AppClient, tok string) bool {
	ctx := r.Context()
	c, ok := s.oidcVerifyAccess(ctx, tok, time.Now().UTC())
	if !ok {
		return false
	}
	if c.ClientID != client.ID {
		return true // another client's token: revocation answers 200 and changes nothing
	}
	fam, err := s.store.OAuthFamilyGet(ctx, c.Family)
	if err != nil || fam.ClientID != client.ID {
		return true
	}
	action := "oauth_revoked"
	if !s.revokeAppFamily(ctx, client.ID, fam.FamilyID, oauthRevokeByApp) {
		action = "oauth_revoke_repeat"
	}
	s.recordAuthEvent(audit.Event{Action: action, TargetTenant: fam.TenantID, TargetSubject: fam.Subject,
		AuthGate: fam.Gate, AuthClient: client.ID, AuthRecordID: fam.FamilyID, AuthReason: "access_token", SourceAddr: s.clientSource(r)})
	return true
}

// oidcUserinfoFailKey is the throttle key of the userinfo tokens from r's
// client address that failed to verify.
func (s *Server) oidcUserinfoFailKey(r *http.Request) (string, bool) {
	h, err := s.hasher()
	if err != nil {
		return "", false
	}
	return "oauth:" + h.Hash("oidc-userinfo-fail\x00"+throttleSourceKey(s.clientSource(r))), true
}

// oidcRefusedAuthorize refuses what an OIDC authorize request asks that this
// server does not do, rather than ignore it: a prompt other than login and
// select_account (which freshPrompt reads), and max_age, both ask for
// something about the sign-in that it would not honour. code is "" when the
// request may go on.
func oidcRefusedAuthorize(q map[string]string) (code, desc string) {
	switch {
	case q["prompt"] == "none":
		return "login_required", "prompt=none is not supported: the person must sign in"
	case q["prompt"] != "" && freshPrompt(q["prompt"]) == "":
		return "invalid_request", "prompt must be login or select_account"
	case q["max_age"] != "":
		return "invalid_request", "max_age is not supported"
	}
	return "", ""
}

// ---- GET /.well-known/openid-configuration ----

// oidcPublicRoutes registers the discovery document and the key set of each
// id_token algorithm's issuer.
func (s *Server) oidcPublicRoutes(mux *http.ServeMux) {
	mux.Handle("GET /.well-known/openid-configuration", recoveryMiddleware(s.handleOIDCDiscovery(oidcES256())))
	mux.Handle("GET /v1/_oauth/jwks", recoveryMiddleware(s.handleOIDCJWKS(oidcES256())))
	mux.Handle("GET /v1/_oauth/ml-dsa-65/.well-known/openid-configuration", recoveryMiddleware(s.handleOIDCDiscovery(oidcMLDSA65())))
	mux.Handle("GET /v1/_oauth/ml-dsa-65/jwks", recoveryMiddleware(s.handleOIDCJWKS(oidcMLDSA65())))
}

func (s *Server) handleOIDCDiscovery(alg oidcSigner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { s.serveOIDCDiscovery(w, alg) }
}

func (s *Server) serveOIDCDiscovery(w http.ResponseWriter, alg oidcSigner) {
	iss := s.oauthIssuer()
	if !s.oidcAvailable() {
		writeJSONError(w, http.StatusNotFound, "oidc_unavailable",
			"OpenID Connect needs LOOMCYCLE_PUBLIC_URL (the issuer) and LOOMCYCLE_SECRET_KEY (to seal the signing keys)")
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                iss + alg.issuerPath,
		"authorization_endpoint":                iss + "/v1/_oauth/authorize",
		"token_endpoint":                        iss + "/v1/_oauth/token",
		"userinfo_endpoint":                     iss + oidcUserinfoPath,
		"jwks_uri":                              iss + alg.jwksPath,
		"revocation_endpoint":                   iss + "/v1/_oauth/revoke",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{alg.alg},
		"scopes_supported":                      oidcScopesSupported,
		// Any other prompt, and max_age, are refused (oidcRefusedAuthorize).
		"prompt_values_supported": []string{authgate.PromptLogin, authgate.PromptSelectAccount},
		"claims_supported": []string{"sub", "iss", "aud", "exp", "iat", "nonce", "name", "email", "email_verified",
			"groups", "loomcycle_tenant"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          oauthClientAuthMethods,
		"revocation_endpoint_auth_methods_supported":     oauthClientAuthMethods,
		"authorization_response_iss_parameter_supported": true,
	})
}

// ---- GET /v1/_oauth/jwks ----

func (s *Server) handleOIDCJWKS(alg oidcSigner) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { s.serveOIDCJWKS(w, r, alg) }
}

func (s *Server) serveOIDCJWKS(w http.ResponseWriter, r *http.Request, alg oidcSigner) {
	if !s.oidcAvailable() {
		writeJSONError(w, http.StatusNotFound, "oidc_unavailable", "OpenID Connect is not enabled on this server")
		return
	}
	keys, err := s.oidcPublishedJWKS(r.Context(), alg, time.Now().UTC())
	if err != nil {
		slog.ErrorContext(r.Context(), "oidc: reading the signing keys failed", "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "public, max-age=300")
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

// ---- GET /v1/_oauth/userinfo ----

// handleOIDCUserinfo answers an OIDC access token with the person's claims.
// The sign-in must still stand: the family live and its client's, the
// client still an OIDC client serving the tenant, the user active.
func (s *Server) handleOIDCUserinfo(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	w.Header().Set("Cache-Control", "no-store")
	invalid := func() {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		w.Header().Set("WWW-Authenticate", `Bearer`)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
		return
	}
	slowDown := func() { writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "slow_down"}) }
	// Two throttles. Before the signature check, only tokens that FAILED to
	// verify count, per client address, against oidcUserinfoFailLimit: a
	// flood of forged tokens is bounded, yet junk from a shared proxy cannot
	// lock out the relying parties behind it. A verified token is then
	// throttled per client and address, as the token endpoint is.
	now := time.Now().UTC()
	failKey, ok := s.oidcUserinfoFailKey(r)
	if !ok {
		slowDown()
		return
	}
	if s.AuthGuard().Held(ctx, failKey) {
		slowDown()
		return
	}
	c, ok := s.oidcVerifyAccess(ctx, tok, now)
	if !ok {
		_, _ = s.AuthGuard().Count(ctx, failKey, oauthThrottleWindow, authguard.After(oidcUserinfoFailLimit, oauthThrottleWindow))
		invalid()
		return
	}
	if !s.oauthAllowed(ctx, r, c.ClientID) {
		slowDown()
		return
	}
	fam, err := s.store.OAuthFamilyGet(ctx, c.Family)
	if isNotFound(err) {
		invalid()
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "oidc: reading a sign-in failed", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
		return
	}
	client, found, err := s.appClient(ctx, c.ClientID)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
		return
	}
	if !found || fam.ClientID != c.ClientID || !fam.RevokedAt.IsZero() || fam.OIDCScope == "" || !client.OIDC ||
		!client.ServesTenant(fam.TenantID) || !client.GateAllowed(fam.Gate) {
		invalid()
		return
	}
	user, ok, err := s.oidcActiveUser(ctx, fam)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
		return
	}
	if !ok {
		invalid()
		return
	}
	writeJSON(w, http.StatusOK, s.oidcUserClaims(ctx, client, fam, user))
}
