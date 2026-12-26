package cryptoops

import (
	"crypto/mldsa"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
)

// The JOSE examples of RFC 9964 Appendix A.1: keys and compact JWS.
//
//go:embed testdata/rfc9964.json
var rfc9964Vectors []byte

var mldsaTypes = map[string]KeyType{"ML-DSA-44": MLDSA44, "ML-DSA-65": MLDSA65, "ML-DSA-87": MLDSA87}

func TestMLDSA_RFC9964Vectors(t *testing.T) {
	var vec map[string]struct {
		JWK     map[string]string `json:"jwk"`
		Compact string            `json:"compact"`
	}
	if err := json.Unmarshal(rfc9964Vectors, &vec); err != nil {
		t.Fatal(err)
	}
	if len(vec) != len(mldsaTypes) {
		t.Fatalf("%d vectors, want %d", len(vec), len(mldsaTypes))
	}
	for alg, k := range mldsaTypes {
		v := vec[alg]
		seed, err := ParseMaterial(k, v.JWK["priv"], "") // as pasted from the JWK
		if err != nil {
			t.Fatalf("%s: %v", alg, err)
		}
		pub, err := PublicKeyOf(k, seed)
		if err != nil {
			t.Fatal(err)
		}
		jwk, err := PublicKeyJWK(pub, v.JWK["kid"])
		if err != nil {
			t.Fatal(err)
		}
		if jwk["pub"] != v.JWK["pub"] || jwk["alg"] != alg || jwk["kty"] != "AKP" {
			t.Errorf("%s: the public key derived from the seed is not the RFC's", alg)
		}
		delete(v.JWK, "priv")
		b, _ := json.Marshal(v.JWK)
		kt, parsed, err := ParsePublicKey(string(b))
		if err != nil || kt != k {
			t.Fatalf("%s: parsed as %q, %v", alg, kt, err)
		}
		payload, kid, ok := VerifyJWS(k, nil, parsed, v.Compact)
		if !ok || kid != v.JWK["kid"] || !strings.Contains(string(payload), "Frodo") {
			t.Errorf("%s: the RFC's token: %q %q %v", alg, payload, kid, ok)
		}
		// Our own token verifies the same way, and says the same header.
		ours, err := SignJWS(k, seed, payload, kid)
		if err != nil {
			t.Fatal(err)
		}
		if strings.SplitN(ours, ".", 2)[0] != strings.SplitN(v.Compact, ".", 2)[0] {
			t.Errorf("%s: our header differs from the RFC's", alg)
		}
		if _, _, ok := VerifyJWS(k, nil, parsed, ours); !ok {
			t.Errorf("%s: our token does not verify", alg)
		}
	}
}

func TestMLDSA_RawSignatureBindsKeyTypeAndData(t *testing.T) {
	for _, k := range mldsaTypes {
		seed, err := Generate(k)
		if err != nil {
			t.Fatal(err)
		}
		pub, err := PublicKeyOf(k, seed)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := Sign(k, seed, []byte("data"))
		if err != nil {
			t.Fatal(err)
		}
		if !Verify(k, pub, []byte("data"), sig) {
			t.Fatalf("%s: does not verify", k)
		}
		changed := append([]byte{}, sig...)
		changed[len(changed)/2] ^= 1
		otherSeed, _ := Generate(k)
		otherPub, _ := PublicKeyOf(k, otherSeed)
		for name, ok := range map[string]bool{
			"other data":  Verify(k, pub, []byte("datb"), sig),
			"changed":     Verify(k, pub, []byte("data"), changed),
			"cut":         Verify(k, pub, []byte("data"), sig[:len(sig)-1]),
			"longer":      Verify(k, pub, []byte("data"), append(sig[:len(sig):len(sig)], 0)),
			"empty":       Verify(k, pub, []byte("data"), nil),
			"another key": Verify(k, otherPub, []byte("data"), sig),
			"nil key":     Verify(k, (*mldsa.PublicKey)(nil), []byte("data"), sig),
		} {
			if ok {
				t.Errorf("%s: %s verifies", k, name)
			}
		}
		// The same seed under another parameter set is another key.
		for _, o := range mldsaTypes {
			if o != k && Verify(o, pub, []byte("data"), sig) {
				t.Errorf("a %s signature verifies as %s", k, o)
			}
		}
		// A signature over a FIPS 204 context is not one over none.
		priv, _ := mldsaPrivate(k, seed)
		withCtx, err := priv.Sign(nil, []byte("data"), &mldsa.Options{Context: "c"})
		if err != nil {
			t.Fatal(err)
		}
		if Verify(k, pub, []byte("data"), withCtx) {
			t.Errorf("%s: a signature made with a context verifies", k)
		}
	}
}

// A token signed by any type is refused by a key of every other type, and by
// the same key when the header names another algorithm.
func TestJWS_NoTypeAcceptsAnothersToken(t *testing.T) {
	keys := map[KeyType][]byte{}
	for _, k := range allKeyTypes {
		if _, err := jwsAlg(k); err != nil || k.rsaBits() > 2048 {
			continue // the larger RSA sizes share PS256 and take seconds to make
		}
		m, err := Generate(k)
		if err != nil {
			t.Fatal(err)
		}
		keys[k] = m
	}
	for signer, m := range keys {
		token, err := SignJWS(signer, m, []byte("p"), "")
		if err != nil {
			t.Fatal(err)
		}
		_, rest, _ := strings.Cut(token, ".")
		for verifier, vm := range keys {
			if _, _, ok := VerifyJWS(verifier, vm, nil, token); ok != (signer == verifier) {
				t.Errorf("%s token under a %s key: %v", signer, verifier, ok)
			}
			if signer == verifier {
				continue
			}
			alg, _ := jwsAlg(verifier)
			relabelled := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"`+alg+`"}`)) + "." + rest
			for _, k := range []KeyType{signer, verifier} {
				if _, _, ok := VerifyJWS(k, keys[k], nil, relabelled); ok {
					t.Errorf("a %s token relabelled %s verifies under the %s key", signer, alg, k)
				}
			}
		}
	}
}

// A key no parser returned must fail, not panic: crypto/mldsa panics on the
// parameters of a zero key.
func TestMLDSA_AnEmptyKeyIsRefused(t *testing.T) {
	for _, pub := range []*mldsa.PublicKey{nil, {}} {
		if Verify(MLDSA65, pub, []byte("x"), []byte("y")) {
			t.Error("an empty key verified")
		}
		if _, err := PublicKeyJWK(pub, "k"); err == nil {
			t.Error("an empty key has a JWK")
		}
	}
}

func TestMLDSA_KeyFormats(t *testing.T) {
	seed, _ := Generate(MLDSA65)
	priv, err := mldsaPrivate(MLDSA65, seed)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	p := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	b64 := base64.StdEncoding.EncodeToString(seed)
	for name, tc := range map[string][2]string{"pem unnamed": {p, ""}, "pem": {p, "pem"}, "seed unnamed": {b64, ""}, "seed": {b64, "base64"}} {
		if m, err := ParseMaterial(MLDSA65, tc[0], tc[1]); err != nil || string(m) != string(seed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := ParseMaterial(MLDSA87, p, ""); err == nil || !strings.Contains(err.Error(), "ml-dsa-65") {
		t.Errorf("an ML-DSA-65 PEM as ml-dsa-87: %v", err)
	}
	if _, err := ParseMaterial(Ed25519, p, ""); err == nil {
		t.Error("an ML-DSA PEM as ed25519 is accepted")
	}
	if err := ValidateMaterial(MLDSA65, seed[:31]); err == nil {
		t.Error("a 31-byte seed is accepted")
	}

	pub := priv.PublicKey()
	pubPEM, err := PublicKeyPEM(pub)
	if err != nil {
		t.Fatal(err)
	}
	if kt, got, err := ParsePublicKey(pubPEM); err != nil || kt != MLDSA65 || !pub.Equal(got) {
		t.Errorf("public PEM: %q %v", kt, err)
	}
	if _, _, err := ParseRecipientKey(pubPEM); err == nil {
		t.Error("an ML-DSA key can be encrypted to")
	}
	raw := base64.RawURLEncoding.EncodeToString(pub.Bytes())
	for name, jwk := range map[string]string{
		"another size":  `{"kty":"AKP","alg":"ML-DSA-44","pub":"` + raw + `"}`,
		"no alg":        `{"kty":"AKP","pub":"` + raw + `"}`,
		"unknown alg":   `{"kty":"AKP","alg":"ML-DSA-65-Ed25519","pub":"` + raw + `"}`,
		"private":       `{"kty":"AKP","alg":"ML-DSA-65","pub":"` + raw + `","priv":"AA"}`,
		"cut":           `{"kty":"AKP","alg":"ML-DSA-65","pub":"` + raw[:100] + `"}`,
		"not base64url": `{"kty":"AKP","alg":"ML-DSA-65","pub":"!"}`,
	} {
		if _, _, err := ParsePublicKey(jwk); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
