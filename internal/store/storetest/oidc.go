package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC ID part C step 2 contract: an OpenID Connect sign-in's scope and
// nonce, and the runtime-wide id_token signing keys.

func testOAuthCodeAndFamilyCarryTheOIDCScopeAndNonce(t *testing.T, s store.Store) {
	ctx := context.Background()
	code := oauthCode("c-oidc", pwgT0.Add(time.Minute))
	code.OIDCScope, code.Nonce = "openid email offline_access", "n-0S6_WzA2Mj"
	if err := s.OAuthCodeCreate(ctx, code); err != nil {
		t.Fatal(err)
	}
	got, first, err := s.OAuthCodeConsume(ctx, "c-oidc", "fam-oidc", pwgT0.Add(time.Second))
	if err != nil || !first || got.OIDCScope != code.OIDCScope || got.Nonce != code.Nonce {
		t.Fatalf("code round trip = %+v first=%v err=%v", got, first, err)
	}
	plain := oauthCode("c-plain", pwgT0.Add(time.Minute))
	if err := s.OAuthCodeCreate(ctx, plain); err != nil {
		t.Fatal(err)
	}
	if got, _, err := s.OAuthCodeConsume(ctx, "c-plain", "fam-plain", pwgT0.Add(time.Second)); err != nil || got.OIDCScope != "" || got.Nonce != "" {
		t.Fatalf("a plain code = %+v err=%v, want no OIDC scope or nonce", got, err)
	}
	fam := oauthFamily("fam-oidc", "forge")
	fam.OIDCScope = code.OIDCScope
	if err := s.OAuthFamilyCreate(ctx, fam); err != nil {
		t.Fatal(err)
	}
	if got, err := s.OAuthFamilyGet(ctx, "fam-oidc"); err != nil || got.OIDCScope != code.OIDCScope {
		t.Fatalf("family round trip = %+v err=%v", got, err)
	}
	list, err := s.OAuthFamilyList(ctx, "acme", "alice", pwgT0.Add(time.Second))
	if err != nil || len(list) != 1 || list[0].OIDCScope != code.OIDCScope {
		t.Fatalf("family list = %+v err=%v", list, err)
	}
}

func testOIDCSigningKeysListInActiveOrderAndDelete(t *testing.T, s store.Store) {
	for _, alg := range []string{store.OIDCAlgES256, "ML-DSA-65"} {
		t.Run(alg, func(t *testing.T) { testOIDCSigningKeys(t, s, alg) })
	}
	// What ES256 kept and what ML-DSA-65 kept are apart, the generation
	// included: both runs above used 1 and 2.
	for alg, kid := range map[string]string{store.OIDCAlgES256: "ES256-k2", "ML-DSA-65": "ML-DSA-65-k2", "ML-DSA-87": ""} {
		keys, err := s.OIDCSigningKeyList(context.Background(), alg)
		if err != nil || (kid == "" && len(keys) != 0) || (kid != "" && (len(keys) != 1 || keys[0].KID != kid)) {
			t.Errorf("%s keys = %+v err=%v, want only its own", alg, keys, err)
		}
	}
	if err := s.OIDCSigningKeyDelete(context.Background(), store.OIDCAlgES256, "ML-DSA-65-k2"); err != nil {
		t.Fatal(err)
	}
	if keys, err := s.OIDCSigningKeyList(context.Background(), "ML-DSA-65"); err != nil || len(keys) != 1 {
		t.Errorf("a delete for ES256 took another algorithm's key: %+v %v", keys, err)
	}
}

func testOIDCSigningKeys(t *testing.T, s store.Store, alg string) {
	ctx := context.Background()
	if keys, err := s.OIDCSigningKeyList(ctx, alg); err != nil || len(keys) != 0 {
		t.Fatalf("empty list = %+v err=%v", keys, err)
	}
	newer := store.OIDCSigningKeyRow{Alg: alg, KID: alg + "-k2", PublicJWK: `{"kty":"EC","kid":"k2"}`, PrivateSealed: `{"key_id":"x"}`,
		CreatedAt: pwgT0.Add(time.Hour), ActiveAt: pwgT0.Add(25 * time.Hour), Generation: 2}
	older := store.OIDCSigningKeyRow{Alg: alg, KID: alg + "-k1", PublicJWK: `{"kty":"EC","kid":"k1"}`, PrivateSealed: `{"key_id":"y"}`,
		CreatedAt: pwgT0, ActiveAt: pwgT0, Generation: 1}
	for _, k := range []store.OIDCSigningKeyRow{newer, older} {
		if err := s.OIDCSigningKeyCreate(ctx, k); err != nil {
			t.Fatal(err)
		}
	}
	var conflict *store.ErrConflict
	if err := s.OIDCSigningKeyCreate(ctx, older); !errors.As(err, &conflict) {
		t.Fatalf("a duplicate kid: %v, want a conflict", err)
	}
	// Two replicas minting the same generation: one row wins, the other
	// gets a conflict, so at most one key is made per rotation.
	race := store.OIDCSigningKeyRow{Alg: alg, KID: alg + "-k3", PublicJWK: `{"kty":"EC","kid":"k3"}`, PrivateSealed: `{"key_id":"z"}`,
		CreatedAt: pwgT0.Add(time.Hour), ActiveAt: pwgT0.Add(25 * time.Hour), Generation: 2}
	if err := s.OIDCSigningKeyCreate(ctx, race); !errors.As(err, &conflict) {
		t.Fatalf("a duplicate generation: %v, want a conflict", err)
	}
	keys, err := s.OIDCSigningKeyList(ctx, alg)
	same := func(a, b store.OIDCSigningKeyRow) bool {
		return a.Alg == b.Alg && a.KID == b.KID && a.PublicJWK == b.PublicJWK && a.PrivateSealed == b.PrivateSealed &&
			a.CreatedAt.Equal(b.CreatedAt) && a.ActiveAt.Equal(b.ActiveAt) && a.Generation == b.Generation
	}
	if err != nil || len(keys) != 2 || !same(keys[0], older) || !same(keys[1], newer) {
		t.Fatalf("list = %+v err=%v, want k1 then k2 as written", keys, err)
	}
	if err := s.OIDCSigningKeyDelete(ctx, alg, alg+"-k1"); err != nil {
		t.Fatal(err)
	}
	if keys, err := s.OIDCSigningKeyList(ctx, alg); err != nil || len(keys) != 1 || keys[0].KID != alg+"-k2" {
		t.Fatalf("after delete = %+v err=%v", keys, err)
	}
}

// An identity login refreshes the address the gate asserts: one the
// provider dropped or no longer verifies stops being asserted (as the OIDC
// email claim) at the next login.
func testUserIdentityRecordLoginReplacesTheGatesAddress(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := store.UserIdentityRow{TenantID: "acme", Subject: "alice", Gate: "oidc", Issuer: "https://idp.example.test",
		ExternalSubject: "sub-9", Email: "alice@old.example", EmailVerified: true, CreatedAt: pwgT0}
	if err := s.UserIdentityCreate(ctx, row); err != nil {
		t.Fatal(err)
	}
	at := pwgT0.Add(time.Hour)
	if err := s.UserIdentityRecordLogin(ctx, "oidc", row.Issuer, "sub-9", "alice@new.example", false, "", at); err != nil {
		t.Fatal(err)
	}
	got, err := s.UserIdentityGet(ctx, "oidc", row.Issuer, "sub-9")
	if err != nil || got.Email != "alice@new.example" || got.EmailVerified || !got.LastLoginAt.Equal(at) {
		t.Fatalf("after the login = %+v err=%v, want the new unverified address and the login time", got, err)
	}
	if err := s.UserIdentityRecordLogin(ctx, "oidc", row.Issuer, "nobody", "", false, "", at); !pwgNotFound(err) {
		t.Fatalf("an unknown identity: %v, want not-found", err)
	}
}

// oidcTests are the RFC ID part C step 2 cases, appended to Run's table
// (kept out of it so Run stays within its length allowance).
func oidcTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"OAuthCodeAndFamilyCarryTheOIDCScopeAndNonce", testOAuthCodeAndFamilyCarryTheOIDCScopeAndNonce},
		{"OIDCSigningKeysListInActiveOrderAndDelete", testOIDCSigningKeysListInActiveOrderAndDelete},
		{"UserIdentityRecordLoginReplacesTheGatesAddress", testUserIdentityRecordLoginReplacesTheGatesAddress},
	}
}
