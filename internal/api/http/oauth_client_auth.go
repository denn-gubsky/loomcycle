package http

// oauth_client_auth.go — RFC ID part C: confidential clients. A server-side
// app (a forge, say) holds a client secret and presents it at the token and
// revoke endpoints, as HTTP Basic (client_secret_basic) or in the form
// (client_secret_post), RFC 6749 §2.3.1. A public client presents none: a
// secret from one is refused rather than ignored, since an app that thinks
// it authenticates and does not is misconfigured.
//
// A ClientDef's secret is 256 random bits the server generates and shows once
// (at create, at rotate_secret, and when an update makes a client
// confidential); only its SHA-256 is stored. A config client's secrets come
// from the environment and are kept only as hashes too. Every comparison is
// constant-time, and every candidate is compared, so the answer's timing says
// nothing about which secret came close.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// oauthClientAuthMethods is the metadata's token_endpoint_auth_methods
// (RFC 8414): none for a public client, a secret for a confidential one.
var oauthClientAuthMethods = []string{"none", "client_secret_basic", "client_secret_post"}

// oauthClientCred is how a token or revoke request named its client, and the
// secret it presented. method is "" (no client authentication), "basic" or
// "post".
type oauthClientCred struct {
	id, secret, method string
}

// oauthAuthError is a client authentication failure that answers 401
// invalid_client (RFC 6749 §5.2); any other error answers invalid_request.
type oauthAuthError struct {
	msg           string
	invalidClient bool
}

func (e *oauthAuthError) Error() string { return e.msg }

// oauthClientCredentials reads the client id and secret from the Basic header
// or the form, refusing a request that uses both methods or names two
// clients. An Authorization header of another scheme is not client
// authentication and is ignored, as it always was here.
func oauthClientCredentials(r *http.Request, f map[string]string) (oauthClientCred, error) {
	formSecret, postSecret := f["client_secret"]
	scheme, rest, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Basic") {
		if postSecret {
			return oauthClientCred{id: f["client_id"], secret: formSecret, method: "post"}, nil
		}
		return oauthClientCred{id: f["client_id"]}, nil
	}
	if postSecret {
		return oauthClientCred{}, errors.New("use one client authentication method: HTTP Basic or client_secret in the form, not both")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rest))
	if err != nil {
		return oauthClientCred{}, &oauthAuthError{msg: "malformed Basic credentials", invalidClient: true}
	}
	encID, encSecret, ok := strings.Cut(string(raw), ":")
	if !ok {
		return oauthClientCred{}, &oauthAuthError{msg: "malformed Basic credentials", invalidClient: true}
	}
	// RFC 6749 §2.3.1: both halves are form-urlencoded before they are joined.
	id, err1 := url.QueryUnescape(encID)
	secret, err2 := url.QueryUnescape(encSecret)
	if err1 != nil || err2 != nil || id == "" {
		return oauthClientCred{}, &oauthAuthError{msg: "malformed Basic credentials", invalidClient: true}
	}
	if fid := f["client_id"]; fid != "" && fid != id {
		return oauthClientCred{}, errors.New("client_id in the form names another client than the Basic credentials")
	}
	return oauthClientCred{id: id, secret: secret, method: "basic"}, nil
}

// oauthClientAuthenticated checks the request's client authentication
// against the client's kind, writing the 401 when it fails. A store fault
// answers 503 and refuses. countFailure, when not nil, counts a failed attempt
// before it is answered; false answers 429 instead of saying it was wrong.
func (s *Server) oauthClientAuthenticated(w http.ResponseWriter, r *http.Request, client config.AppClient, cred oauthClientCred, countFailure func() bool) bool {
	fail := func(reason, msg string) bool {
		if countFailure != nil && !countFailure() {
			oauthTooMany(w)
			return false
		}
		s.recordAuthEvent(audit.Event{Action: "oauth_client_auth_failed", AuthClient: client.ID, AuthReason: reason,
			SourceAddr: s.clientSource(r)})
		w.Header().Set("WWW-Authenticate", `Basic realm="loomcycle"`)
		oauthTokenError(w, http.StatusUnauthorized, "invalid_client", msg)
		return false
	}
	if !client.Confidential {
		if cred.method != "" {
			return fail("public_client_secret", "this client is public: it authenticates with PKCE, never a secret")
		}
		return true
	}
	if cred.method == "" {
		return fail("missing", "this client is confidential: authenticate with client_secret_basic or client_secret_post")
	}
	ok, err := s.clientSecretMatches(r.Context(), client, cred.secret)
	if err != nil {
		slog.Error("oauth: reading a client's secrets failed", "client", client.ID, "err", err)
		oauthTokenError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "")
		return false
	}
	if !ok {
		return fail("secret", "client authentication failed")
	}
	return true
}

// clientSecretMatches reports whether secret is one of the client's live
// secrets: a config client's from its env vars, a ClientDef's from the store.
func (s *Server) clientSecretMatches(ctx context.Context, client config.AppClient, secret string) (bool, error) {
	if secret == "" {
		return false, nil
	}
	candidates := client.SecretSHA256
	if !client.FromConfig() {
		rows, err := s.store.ClientSecretsLive(ctx, client.ID, time.Now().UTC())
		if err != nil {
			return false, err
		}
		candidates = make([]string, 0, len(rows))
		for _, r := range rows {
			candidates = append(candidates, r.SecretHash)
		}
	}
	sum := sha256.Sum256([]byte(secret))
	got := []byte(hex.EncodeToString(sum[:]))
	match := 0
	for _, c := range candidates {
		match |= subtle.ConstantTimeCompare(got, []byte(c))
	}
	return match == 1, nil
}

// codePKCEHolds is the PKCE check of a code exchange. A code with a challenge
// needs its verifier. A code without one exists only for a confidential
// client, and a verifier sent for it is refused: accepting it would let PKCE
// be stripped from the authorize request unnoticed (RFC 9700 §2.1.1).
func codePKCEHolds(challenge, verifier string, client config.AppClient) bool {
	if challenge != "" {
		return verifier != "" && pkceS256Matches(verifier, challenge)
	}
	return verifier == "" && client.Confidential
}

// newClientSecret is a fresh ClientDef secret and its stored hash.
func newClientSecret() (secret, hash string, err error) {
	secret, err = newOAuthSecret()
	if err != nil {
		return "", "", err
	}
	secret = clientSecretPrefix + secret
	sum := sha256.Sum256([]byte(secret))
	return secret, hex.EncodeToString(sum[:]), nil
}

// clientSecretPrefix marks a client secret so a secret scanner and a person
// can tell it from a refresh or access token.
const clientSecretPrefix = "lccs_"
