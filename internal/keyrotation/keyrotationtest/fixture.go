// Package keyrotationtest is the key rotation contract (RFC JE), run against
// both store backends from their own tests, and the database it runs on: one
// row of every kind that depends on LOOMCYCLE_SECRET_KEY, written as the
// server writes it. It lives with keyrotation rather than in storetest, as
// auditchain/chaintest does: keyrotation sits on the store.
package keyrotationtest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auditchain"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authgate/password"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/keyrotation"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Key is a master key made of one repeated byte: three keys a test can tell
// apart, none of them real.
func Key(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }

// Tenant is the tenant every row of the fixture belongs to.
const Tenant = "acme-tenant"

// Rows is what Fill wrote for one suffix: the plaintexts, to check they still
// open, and the names, to check no output carries them.
type Rows struct {
	Subject string
	// Plain, Bound are the names of an ordinary credential and one with a URL
	// restriction and a user name; Crypto, KMS and OAuth of the others.
	Plain, Bound, Crypto, KMS, OAuth string
	Secret                           string // Plain's and Bound's value
	V1, V2                           []byte // Crypto's versions
	Ref                              []byte // KMS's reference
	ClientSecret                     string // OAuth's client secret
	TOTP                             []byte
	OIDCKIDs                         map[string]string // alg → kid
	OIDCPrivate                      []byte
	RunID                            string
	QueuedSecrets                    string
	TokenDefID, Token                string
	Password                         string
	// RecoveryBare is stored without its pepper's id, RecoveryTagged with it.
	RecoveryBare, RecoveryTagged string
	AuditEvents                  int
}

// SealedRows is how many rows with a sealed value Fill writes, per store.
var SealedRows = map[string]int64{
	keyrotation.StoreCredentials:     5,
	keyrotation.StoreTOTPSecrets:     1,
	keyrotation.StoreOIDCSigningKeys: 2,
	keyrotation.StoreQueuedSecrets:   1,
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Fill writes one row of every kind under key. suffix keeps two calls' rows
// apart.
func Fill(t *testing.T, st store.Store, key, suffix string) Rows {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	r := Rows{
		Subject: "subject-" + suffix,
		Plain:   "plain-" + suffix, Bound: "bound-" + suffix, Crypto: "crypto-" + suffix, KMS: "kms-" + suffix, OAuth: "oauth-" + suffix,
		Secret: "credential-value-" + suffix, V1: bytes.Repeat([]byte("1"), 32), V2: bytes.Repeat([]byte("2"), 32),
		Ref: []byte(`{"key":"kms-ref-` + suffix + `"}`), ClientSecret: "client-value-" + suffix,
		TOTP: []byte("totp-value-" + suffix), OIDCPrivate: []byte("oidc-value-" + suffix),
		OIDCKIDs:      map[string]string{store.OIDCAlgES256: "es-" + suffix, "ML-DSA-65": "mldsa-" + suffix},
		QueuedSecrets: `{"user_bearer":"bearer-value-` + suffix + `"}`,
		TokenDefID:    "def_token_" + suffix, Token: "lct_token-value-" + suffix,
		Password: "password-value-" + suffix, RecoveryBare: "aaaaa-aaaa" + suffix[:1], RecoveryTagged: "bbbbb-bbbb" + suffix[:1],
		AuditEvents: 3,
	}
	sealer, err := credential.NewSealer(key, "")
	ok(t, err)
	seal := func(pt []byte, id credential.Identity) string {
		s, err := sealer.Seal(pt, id)
		ok(t, err)
		raw, err := json.Marshal(s)
		ok(t, err)
		return string(raw)
	}

	// Credentials: every kind of definition that seals something, and two
	// that seal nothing and must not be counted.
	eng := credential.NewEngine(st, sealer)
	user := func(name string) credential.Identity {
		return credential.Identity{TenantID: Tenant, Scope: "user", ScopeID: r.Subject, Name: name}
	}
	login := "login-name"
	_, err = eng.PutInline(ctx, credential.Identity{TenantID: Tenant, Scope: "tenant", Name: r.Plain}, r.Secret, nil, nil, nil)
	ok(t, err)
	_, err = eng.PutInline(ctx, user(r.Bound), r.Secret, nil, &[]string{"https://api.example.test/"}, &login)
	ok(t, err)
	_, err = eng.PutCryptoKey(ctx, user(r.Crypto), "aes-256-gcm", r.V1, nil)
	ok(t, err)
	_, err = eng.RotateCryptoKey(ctx, user(r.Crypto), r.V2)
	ok(t, err)
	_, err = eng.PutExternalCryptoKey(ctx, user(r.KMS), "aes-256-gcm", credential.ExternalKey{Kind: "vault", Ref: r.Ref}, nil)
	ok(t, err)
	oauthCfg := func(c credential.OAuthClientConfig) credential.OAuthConfig {
		return credential.OAuthConfig{Resource: "https://api.example.test/mcp", Issuer: "https://as.example.test", Client: c}
	}
	_, err = eng.PutOAuth(ctx, user(r.OAuth), oauthCfg(credential.OAuthClientConfig{Registration: credential.OAuthRegistrationStatic,
		ClientID: "client-id", TokenEndpointAuth: credential.OAuthAuthClientSecretBasic}), nil, r.ClientSecret)
	ok(t, err)
	_, err = eng.PutOAuth(ctx, user("unconnected-"+suffix), oauthCfg(credential.OAuthClientConfig{Registration: credential.OAuthRegistrationDynamic,
		TokenEndpointAuth: credential.OAuthAuthNone}), nil, "")
	ok(t, err)
	_, err = st.CredentialDefPut(ctx, credentialdef.Row{TenantID: Tenant, Scope: "tenant", Name: "pointer-" + suffix,
		Backend: credential.BackendVault, Definition: json.RawMessage(`{"path":"kv/x"}`)})
	ok(t, err)

	totp, err := password.SealTOTP(sealer, Tenant, r.Subject, r.TOTP)
	ok(t, err)
	ok(t, st.UserTOTPPut(ctx, store.UserTOTPRow{TenantID: Tenant, Subject: r.Subject, Sealed: totp, CreatedAt: now, ConfirmedAt: now, LastStep: 7}))

	// The identities of these two are written out: they are stored formats,
	// and a change to either would lose every row sealed before it.
	gen := time.Now().UnixNano()
	for alg, kid := range r.OIDCKIDs {
		gen++
		ok(t, st.OIDCSigningKeyCreate(ctx, store.OIDCSigningKeyRow{Alg: alg, KID: kid, PublicJWK: `{"kty":"EC"}`,
			PrivateSealed: seal(r.OIDCPrivate, credential.Identity{Scope: "oidc_signing_key", Name: kid}),
			CreatedAt:     now, ActiveAt: now, Generation: gen}))
	}
	sess, err := st.CreateSession(ctx, Tenant, "chat", r.Subject)
	ok(t, err)
	run, err := st.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_" + suffix, UserID: r.Subject, TenantID: Tenant})
	ok(t, err)
	r.RunID = run.ID
	input, err := json.Marshal(map[string]any{
		"input": map[string]string{"Agent": "chat"},
		"secrets": json.RawMessage(seal([]byte(r.QueuedSecrets),
			credential.Identity{TenantID: Tenant, Scope: "queued_run", ScopeID: run.ID, Name: "run_secrets"})),
		"acl_origin": map[string]any{},
	})
	ok(t, err)
	ok(t, st.SetQueuedInput(ctx, run.ID, input))

	// Keyed hashes: a token, a password, and recovery codes of both forms.
	_, err = st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: r.TokenDefID, Name: "token-" + suffix, TenantID: Tenant,
		Subject: r.Subject, TokenHash: Tokens(t, key, "").Hash(r.Token), AllowedScopes: []string{auth.ScopeRunsRead}})
	ok(t, err)
	_, err = st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: r.TokenDefID + "_retired", Name: "retired-" + suffix, TenantID: Tenant,
		Subject: r.Subject, TokenHash: Tokens(t, key, "").Hash("lct_retired-" + suffix), RetiredAt: now.Add(-time.Hour)})
	ok(t, err)
	hasher := Passwords(t, key, "")
	phc, kid, err := hasher.Hash(ctx, r.Password)
	ok(t, err)
	ok(t, st.UserCredentialSet(ctx, store.UserCredentialRow{TenantID: Tenant, Subject: r.Subject, Kind: store.CredentialKindPassword,
		PHC: phc, PepperKID: kid, UpdatedAt: now}))
	mac := func(code string) string {
		return hasher.MAC(password.RecoveryPurpose, password.NormalizeRecoveryCode(code))
	}
	ok(t, st.UserRecoveryCodesReplace(ctx, Tenant, r.Subject, []string{mac(r.RecoveryBare), hasher.PepperKID() + ":" + mac(r.RecoveryTagged)}, now))

	Record(t, st, key, r.AuditEvents)
	return r
}

// Record appends n events to Tenant's audit chain, signed under key.
func Record(t *testing.T, st store.Store, key string, n int) {
	t.Helper()
	chainKey, err := credential.DeriveAuditChainKey(key)
	ok(t, err)
	sink, err := auditchain.NewStoreSink(st, auditchain.ChainKeys{Current: chainKey})
	ok(t, err)
	for range n {
		ok(t, sink.Record(audit.Event{Action: "auth_login", ActorTenant: Tenant, ActorSubject: "audit-subject"}))
	}
}

// Tokens is the token hasher of a server with these keys.
func Tokens(t *testing.T, current, previous string) auth.TokenHasher {
	t.Helper()
	cur, err := credential.DeriveTokenPepper(current)
	ok(t, err)
	prev, err := credential.DeriveTokenPepper(previous)
	ok(t, err)
	return auth.NewTokenHasher("", cur, prev)
}

// Passwords is the password hasher of a server with these keys.
func Passwords(t *testing.T, current, previous string) *password.Hasher {
	t.Helper()
	cur, err := credential.DerivePasswordPepper(current)
	ok(t, err)
	prev, err := credential.DerivePasswordPepper(previous)
	ok(t, err)
	h, err := password.NewHasher(cur, prev)
	ok(t, err)
	return h
}

// Keys is the keyrotation.Keys of a server with these keys.
func Keys(t *testing.T, current, previous string) keyrotation.Keys {
	t.Helper()
	k, err := keyrotation.NewKeys(current, previous, Tokens(t, current, previous))
	ok(t, err)
	return k
}

// Private is every text of the fixture that no count, log line or error may
// carry: secrets, names and the keys themselves.
func (r Rows) Private(keys ...string) []string {
	out := append([]string{}, keys...)
	return append(out, r.Subject, r.Plain, r.Bound, r.Crypto, r.KMS, r.OAuth, r.Secret, string(r.V1), string(r.V2), string(r.Ref),
		r.ClientSecret, string(r.TOTP), string(r.OIDCPrivate), r.RunID, r.QueuedSecrets, r.TokenDefID, r.Token, r.Password,
		r.RecoveryBare, r.RecoveryTagged, Tenant, "ciphertext", "nonce", "$argon2id", "p1:", "w1:", "pw1:")
}
