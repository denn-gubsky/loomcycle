package cryptoops

import (
	"bytes"
	"crypto"
	"crypto/hpke"
	"crypto/mlkem"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func mlkemAloneKeys(t *testing.T) map[KeyType]struct {
	dk  crypto.Decapsulator
	alg string
} {
	t.Helper()
	k768, err := mlkem.GenerateKey768()
	if err != nil {
		t.Fatal(err)
	}
	k1024, err := mlkem.GenerateKey1024()
	if err != nil {
		t.Fatal(err)
	}
	return map[KeyType]struct {
		dk  crypto.Decapsulator
		alg string
	}{MLKEM768: {k768, "HPKE-12"}, MLKEM1024: {k1024, "HPKE-13"}}
}

// ML-KEM's own shared secret is HPKE's, so a KMS that does only FIPS 203
// decapsulation opens what crypto/hpke sealed.
func TestMLKEMAlone_OpensWithTheFIPS203Secret(t *testing.T) {
	for k, key := range mlkemAloneKeys(t) {
		priv, err := hpke.NewMLKEMPrivateKey(key.dk)
		if err != nil {
			t.Fatal(err)
		}
		pub := priv.PublicKey()
		decap := func(enc []byte) ([]byte, error) { return key.dk.Decapsulate(enc) }

		sealed, err := SealTo(k, pub, []byte("iban"), []byte("aad"))
		if err != nil {
			t.Fatal(err)
		}
		if pt, err := OpenDecapsulated(k, sealed, []byte("aad"), decap); err != nil || string(pt) != "iban" {
			t.Errorf("%s envelope = %q, %v", k, pt, err)
		}
		for name, bad := range map[string][]byte{
			"changed enc":        append([]byte{sealed[0] ^ 1}, sealed[1:]...),
			"changed ciphertext": append(bytes.Clone(sealed[:len(sealed)-1]), sealed[len(sealed)-1]^1),
			"cut":                sealed[:100],
		} {
			if _, err := OpenDecapsulated(k, bad, []byte("aad"), decap); !errors.Is(err, ErrDecrypt) {
				t.Errorf("%s, %s: %v, want ErrDecrypt", k, name, err)
			}
		}
		if _, err := OpenDecapsulated(k, sealed, []byte("other"), decap); !errors.Is(err, ErrDecrypt) {
			t.Errorf("%s, other aad: %v", k, err)
		}

		tok, err := EncryptJWETo(k, pub, []byte("iban"), "inbox")
		if err != nil {
			t.Fatal(err)
		}
		head, _ := base64.RawURLEncoding.DecodeString(strings.SplitN(tok, ".", 2)[0])
		if want := `{"alg":"` + key.alg + `","kid":"inbox"}`; string(head) != want {
			t.Errorf("%s header = %s, want %s", k, head, want)
		}
		if pt, kid, ok, err := DecryptJWEDecapsulated(k, tok, decap); !ok || err != nil || string(pt) != "iban" || kid != "inbox" {
			t.Errorf("%s JWE = %q %q %v %v", k, pt, kid, ok, err)
		}
		// The hybrid of the same size takes neither.
		if _, _, ok, _ := DecryptJWEDecapsulated(MLKEM768X25519, tok, decap); ok {
			t.Errorf("a %s JWE opened as the hybrid", k)
		}

		jwk, err := PublicKeyJWK(pub, "")
		if err != nil || jwk["kty"] != "AKP" || jwk["alg"] != key.alg {
			t.Errorf("%s JWK = %v, %v", k, jwk, err)
		}
		if _, err := PublicKeyPEM(pub); err == nil {
			t.Errorf("%s has a PEM", k)
		}
	}
}

// Such a key is never loomcycle's own: it cannot be made, read in, or derived,
// and a stranger's public half is not encrypted to.
func TestMLKEMAlone_IsOnlyHeldByAKMS(t *testing.T) {
	for k, key := range mlkemAloneKeys(t) {
		if _, err := ParseKeyType(string(k)); err != nil {
			t.Error(err)
		}
		if _, err := ParseHeldKeyType(string(k)); err == nil || !strings.Contains(err.Error(), "AWS KMS") {
			t.Errorf("%s as a held type: %v", k, err)
		}
		if _, err := Generate(k); err == nil {
			t.Errorf("generated a %s key", k)
		}
		for _, n := range []int{32, 64} {
			if ValidateMaterial(k, make([]byte, n)) == nil {
				t.Errorf("%s takes %d bytes of material", k, n)
			}
		}
		if _, err := ParseMaterial(k, base64.StdEncoding.EncodeToString(make([]byte, 64)), "base64"); err == nil {
			t.Errorf("%s reads a value", k)
		}
		if _, err := Derive(k, []byte("a long enough secret for a key"), "n"); err == nil {
			t.Errorf("%s is derived", k)
		}
		if k.QuantumVulnerable() || !k.IsRecipient() || k.IsHybridKEM() {
			t.Errorf("%s: vulnerable %v, recipient %v, hybrid %v", k, k.QuantumVulnerable(), k.IsRecipient(), k.IsHybridKEM())
		}
		priv, err := hpke.NewMLKEMPrivateKey(key.dk)
		if err != nil {
			t.Fatal(err)
		}
		jwk := `{"kty":"AKP","alg":"` + key.alg + `","pub":"` + base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()) + `"}`
		if _, _, err := ParseRecipientKey(jwk); err == nil {
			t.Errorf("a stranger's %s key is accepted", k)
		}
	}
	if _, err := ParseHeldKeyType("nope"); err == nil || strings.Contains(err.Error(), "mlkem768,") {
		t.Errorf("the list of held types = %v", err)
	}
	if k, err := ParseHeldKeyType(" AES-256-GCM "); err != nil || k != AES256GCM {
		t.Errorf("aes = %q, %v", k, err)
	}
}
