package cryptoops

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// Keys and compact JWEs from draft-ietf-jose-hpke-pq-pqt-02 Appendix A,
// produced by the draft author's own implementation.
//
//go:embed testdata/jose-hpke-pq-pqt-02.json
var joseHPKEVectors []byte

var hybridTypes = []KeyType{MLKEM768X25519, MLKEM1024P384}

func TestHybridJWE_OpensTheDraftsVectors(t *testing.T) {
	var vec map[string]struct {
		JWK     map[string]string `json:"jwk"`
		Compact string            `json:"compact"`
	}
	if err := json.Unmarshal(joseHPKEVectors, &vec); err != nil {
		t.Fatal(err)
	}
	for alg, k := range map[string]KeyType{"HPKE-9": MLKEM768X25519, "HPKE-10": MLKEM1024P384} {
		v, ok := vec[alg]
		if !ok {
			t.Fatalf("no vector for %s", alg)
		}
		// The JWK's "priv" is the stored material, as pasted.
		seed, err := ParseMaterial(k, v.JWK["priv"], "")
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
			t.Errorf("%s: the public key derived from the seed is not the draft's", alg)
		}
		pt, kid, ok := DecryptJWE(k, seed, v.Compact)
		if !ok || kid != v.JWK["kid"] || !strings.Contains(string(pt), "Frodo") {
			t.Errorf("%s: %q %q %v", alg, pt, kid, ok)
		}
	}
}

func TestHybrid_SealOpenBindsKeyAndContext(t *testing.T) {
	for _, k := range hybridTypes {
		seed, err := Generate(k)
		if err != nil {
			t.Fatal(err)
		}
		other, _ := Generate(k)
		aad := AAD("t1", SourceKeyTenant, "vault", 1, "rec:1")
		a, err := Seal(k, seed, []byte("secret"), aad)
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := Seal(k, seed, []byte("secret"), aad); bytes.Equal(a, b) {
			t.Errorf("%s: two seals are equal", k)
		}
		if pt, err := Open(k, seed, a, aad); err != nil || string(pt) != "secret" {
			t.Fatalf("%s: %q %v", k, pt, err)
		}
		if _, err := Open(k, other, a, aad); err != ErrDecrypt {
			t.Errorf("%s: another key: %v", k, err)
		}
		if _, err := Open(k, seed, a, AAD("t2", SourceKeyTenant, "vault", 1, "rec:1")); err != ErrDecrypt {
			t.Errorf("%s: another tenant: %v", k, err)
		}
		for _, n := range []int{0, 1, k.kemEncSize() - 1, k.kemEncSize(), len(a) - 1} {
			if _, err := Open(k, seed, a[:n], aad); err != ErrDecrypt {
				t.Errorf("%s: cut to %d bytes: %v", k, n, err)
			}
		}
	}
}

// Both halves of the hybrid must be load-bearing: a changed byte in the ML-KEM
// ciphertext or in the curve's ephemeral key must each make it fail.
func TestHybrid_AChangeInEitherHalfFails(t *testing.T) {
	mlkemSize := map[KeyType]int{MLKEM768X25519: 1088, MLKEM1024P384: 1568}
	for _, k := range hybridTypes {
		seed, _ := Generate(k)
		sealed, err := Seal(k, seed, []byte("secret"), nil)
		if err != nil {
			t.Fatal(err)
		}
		for where, i := range map[string]int{
			"ML-KEM first": 0, "ML-KEM last": mlkemSize[k] - 1,
			"curve first": mlkemSize[k], "curve middle": mlkemSize[k] + 10,
			"ciphertext": k.kemEncSize(), "tag": len(sealed) - 1,
		} {
			bad := bytes.Clone(sealed)
			bad[i] ^= 1
			if _, err := Open(k, seed, bad, nil); err != ErrDecrypt {
				t.Errorf("%s: %s changed: %v", k, where, err)
			}
		}
	}
}

func TestHybridJWE_RefusesSteering(t *testing.T) {
	seed, _ := Generate(MLKEM768X25519)
	big, _ := Generate(MLKEM1024P384)
	pub, _ := PublicKeyOf(MLKEM768X25519, seed)
	tok, err := EncryptJWETo(MLKEM768X25519, pub, []byte("secret"), "k.v1")
	if err != nil {
		t.Fatal(err)
	}
	if !IsJWE(tok) || JWEKid(tok) != "k.v1" {
		t.Fatal("not a JWE with our kid")
	}
	if pt, _, ok := DecryptJWE(MLKEM768X25519, seed, tok); !ok || string(pt) != "secret" {
		t.Fatalf("round trip: %q %v", pt, ok)
	}
	parts := strings.Split(tok, ".")
	header := func(h string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(h)) + "." + strings.Join(parts[1:], ".")
	}
	with := func(i int, v string) string {
		p := append([]string(nil), parts...)
		p[i] = v
		return strings.Join(p, ".")
	}
	for name, c := range map[string]struct {
		k   KeyType
		key []byte
		tok string
	}{
		"other hybrid":   {MLKEM1024P384, big, tok},
		"alg HPKE-10":    {MLKEM768X25519, seed, header(`{"alg":"HPKE-10","kid":"k.v1"}`)},
		"alg HPKE-9-KE":  {MLKEM768X25519, seed, header(`{"alg":"HPKE-9-KE","kid":"k.v1"}`)},
		"alg dir":        {MLKEM768X25519, seed, header(`{"alg":"dir","enc":"A256GCM"}`)},
		"an enc":         {MLKEM768X25519, seed, header(`{"alg":"HPKE-9","enc":"A256GCM","kid":"k.v1"}`)},
		"an ek":          {MLKEM768X25519, seed, header(`{"alg":"HPKE-9","ek":"AA","kid":"k.v1"}`)},
		"crit":           {MLKEM768X25519, seed, header(`{"alg":"HPKE-9","crit":["x"],"kid":"k.v1"}`)},
		"kid changed":    {MLKEM768X25519, seed, header(`{"alg":"HPKE-9","kid":"k.v2"}`)},
		"an IV":          {MLKEM768X25519, seed, with(2, "AAAA")},
		"a tag":          {MLKEM768X25519, seed, with(4, "AAAA")},
		"no enc key":     {MLKEM768X25519, seed, with(1, "")},
		"x25519 key":     {X25519, seed, tok},
		"ML-DSA-ish key": {Ed25519, seed, tok},
	} {
		if pt, _, ok := DecryptJWE(c.k, c.key, c.tok); ok || pt != nil {
			t.Errorf("%s: opened", name)
		}
	}
	// An envelope body and a JWE never open as each other.
	ek, _ := base64.RawURLEncoding.DecodeString(parts[1])
	ct, _ := base64.RawURLEncoding.DecodeString(parts[3])
	if _, err := Open(MLKEM768X25519, seed, append(ek, ct...), []byte(parts[0])); err != ErrDecrypt {
		t.Error("a JWE opened as an envelope body")
	}
}

func TestHybrid_MaterialAndPublicKeyForms(t *testing.T) {
	for _, k := range hybridTypes {
		if err := ValidateMaterial(k, make([]byte, 31)); err == nil {
			t.Errorf("%s: accepted a 31-byte seed", k)
		}
		if _, err := ParseMaterial(k, "x", "pem"); err == nil || !strings.Contains(err.Error(), "no PEM form") {
			t.Errorf("%s: PEM: %v", k, err)
		}
		seed, _ := Generate(k)
		pub, _ := PublicKeyOf(k, seed)
		if _, err := PublicKeyPEM(pub); err == nil {
			t.Errorf("%s: made a PEM", k)
		}
		jwk, _ := PublicKeyJWK(pub, "")
		jb, _ := json.Marshal(jwk)
		if kt, _, err := ParseRecipientKey(string(jb)); err != nil || kt != k {
			t.Errorf("%s: parsed as %s %v", k, kt, err)
		}
		if _, _, err := ParsePublicKey(string(jb)); err == nil {
			t.Errorf("%s: accepted to verify a signature", k)
		}
		jwk["priv"] = "AAAA"
		jb, _ = json.Marshal(jwk)
		if _, _, err := ParseRecipientKey(string(jb)); err == nil || !strings.Contains(err.Error(), "private key") {
			t.Errorf("%s: a private JWK: %v", k, err)
		}
	}
	for _, s := range []string{`{"kty":"AKP","pub":"AAAA"}`, `{"kty":"AKP","alg":"HPKE-9","pub":"AAAA"}`, `{"kty":"AKP","alg":"HPKE-12","pub":"AAAA"}`} {
		if _, _, err := ParseRecipientKey(s); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestQuantumVulnerable_IsEveryCurveAndRSAType(t *testing.T) {
	safe := map[KeyType]bool{AES256GCM: true, XChaCha20Poly1305: true, HMACSHA256: true, HMACSHA512: true, TOTP: true,
		MLKEM768X25519: true, MLKEM1024P384: true, MLDSA44: true, MLDSA65: true, MLDSA87: true, MLKEM768: true, MLKEM1024: true}
	for _, k := range allKeyTypes {
		if k.QuantumVulnerable() == safe[k] {
			t.Errorf("%s: QuantumVulnerable = %v", k, k.QuantumVulnerable())
		}
		// A vulnerable type always has a safe replacement that does the same.
		r := k.Replacement()
		if (r == "") == k.QuantumVulnerable() || r.QuantumVulnerable() || (r != "" && r.IsSigning() != k.IsSigning()) {
			t.Errorf("%s: replacement %q", k, r)
		}
	}
	if X25519.Replacement() != MLKEM768X25519 || RSAOAEP4096.Replacement() != MLKEM768X25519 || AES256GCM.Replacement() != "" || Ed25519.Replacement() != MLDSA65 {
		t.Error("replacements")
	}
}
