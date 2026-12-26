package jwtverify

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"reflect"
	"testing"

	jose "github.com/go-jose/go-jose/v4"
)

// A key set in the middle of a migration may give one kid to an old key and a
// new one, and need not name either's alg.
func TestPickKey_OneKidForSeveralKeyTypes(t *testing.T) {
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ed, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	mk, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	want := map[jose.SignatureAlgorithm]any{"RS256": &rk.PublicKey, "PS256": &rk.PublicKey, "ES256": &ek.PublicKey, "EdDSA": ed, "ML-DSA-65": mk.PublicKey()}
	var keys StaticKeys
	for _, k := range []any{&rk.PublicKey, &ek.PublicKey, ed, mk.PublicKey()} {
		keys = append(keys, jose.JSONWebKey{Key: k, KeyID: "1"})
	}
	for alg, w := range want {
		for _, kid := range []string{"1", ""} {
			got, err := keys.Key(context.Background(), kid, alg)
			if err != nil || !reflect.DeepEqual(got.Key, w) {
				t.Errorf("%s with kid %q: %T, %v", alg, kid, got.Key, err)
			}
		}
	}
	if _, err := keys.Key(context.Background(), "1", "HS256"); err == nil {
		t.Error("a public key was picked for an HMAC token")
	}
}
