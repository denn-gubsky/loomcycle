package sign

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	a2asdk "github.com/a2aproject/a2a-go/v2/a2a"
	jose "github.com/go-jose/go-jose/v4"
)

func testKeys(t *testing.T) Keys {
	t.Helper()
	ml, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	return Keys{ES256: testKey(t), MLDSA65: ml}
}

func twoSignatureCard(t *testing.T) *a2asdk.AgentCard {
	t.Helper()
	card := testCard()
	if err := SignCardSelfContainedKeys(card, testKeys(t)); err != nil {
		t.Fatal(err)
	}
	// As a peer gets it: through JSON.
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	got := new(a2asdk.AgentCard)
	if err := json.Unmarshal(raw, got); err != nil {
		t.Fatal(err)
	}
	if len(got.Signatures) != 2 {
		t.Fatalf("got %d signatures, want 2", len(got.Signatures))
	}
	return got
}

// verifyAsV1194 is VerifyCardSelfContained as loomcycle v1.194.0 shipped it: a
// peer that has never heard of ML-DSA. Do not update it with the package.
func verifyAsV1194(card *a2asdk.AgentCard) error {
	if len(card.Signatures) == 0 {
		return ErrNoSignature
	}
	candidate := card.Signatures[0]
	protectedJSON, err := base64.RawURLEncoding.DecodeString(candidate.Protected)
	if err != nil {
		return err
	}
	var hdr struct {
		Alg string          `json:"alg"`
		JWK json.RawMessage `json:"jwk"`
	}
	if err := json.Unmarshal(protectedJSON, &hdr); err != nil {
		return err
	}
	if hdr.Alg != "ES256" {
		return fmt.Errorf("unsupported alg %q (want ES256)", hdr.Alg)
	}
	pub, err := publicKeyFromJWK(hdr.JWK)
	if err != nil {
		return err
	}
	clone := *card
	clone.Signatures = nil
	canon, err := Canonicalize(&clone)
	if err != nil {
		return err
	}
	sig, err := base64.RawURLEncoding.DecodeString(candidate.Signature)
	if err != nil {
		return err
	}
	r, s, err := decodeES256Signature(sig)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(append([]byte(candidate.Protected+"."), canon...))
	if !ecdsa.Verify(pub, digest[:], r, s) {
		return errors.New("signature does not verify")
	}
	return nil
}

func TestSignCardSelfContainedKeys_AnOldPeerAcceptsTheCard(t *testing.T) {
	card := twoSignatureCard(t)
	if err := verifyAsV1194(card); err != nil {
		t.Fatalf("a v1.194.0 peer refuses a card with an ML-DSA signature: %v", err)
	}
	// The order is what makes it so.
	slices.Reverse(card.Signatures)
	if err := verifyAsV1194(card); err == nil {
		t.Fatal("the order no longer matters to the old peer; the comment on ES256 first is stale")
	}
}

// The ML-DSA signature must be one any JOSE library checks: go-jose does here,
// given the card's canonical bytes and the header's own key.
func TestSignCardSelfContainedKeys_TheMLDSASignatureIsAStandardJWS(t *testing.T) {
	card := twoSignatureCard(t)
	sig := card.Signatures[1]
	clone := *card
	clone.Signatures = nil
	canon, err := Canonicalize(&clone)
	if err != nil {
		t.Fatal(err)
	}
	jws, err := jose.ParseSignedCompact(sig.Protected+"."+base64.RawURLEncoding.EncodeToString(canon)+"."+sig.Signature,
		[]jose.SignatureAlgorithm{jose.MLDSA65})
	if err != nil {
		t.Fatal(err)
	}
	key := jws.Signatures[0].Protected.JSONWebKey
	if key == nil || !key.IsPublic() {
		t.Fatalf("embedded key = %v", key)
	}
	if _, err := jws.Verify(key); err != nil {
		t.Fatal(err)
	}
	thumb, err := key.Thumbprint(crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if kid := jws.Signatures[0].Protected.KeyID; kid != base64.RawURLEncoding.EncodeToString(thumb) {
		t.Fatalf("kid %q is not the key's thumbprint", kid)
	}
}

func TestVerifyCardSelfContained_ChecksEverySignatureItKnows(t *testing.T) {
	flip := func(s string) string {
		raw, _ := base64.RawURLEncoding.DecodeString(s)
		raw[len(raw)/2] ^= 1
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	unknown := a2asdk.AgentCardSignature{Protected: base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"k"}`)), Signature: "AAAA"}
	noKey := a2asdk.AgentCardSignature{Protected: base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"k"}`)), Signature: "AAAA"}
	other := twoSignatureCard(t)
	for name, tc := range map[string]struct {
		edit func(c *a2asdk.AgentCard)
		ok   bool
	}{
		"as signed":          {func(*a2asdk.AgentCard) {}, true},
		"in the other order": {func(c *a2asdk.AgentCard) { slices.Reverse(c.Signatures) }, true},
		"ES256 alone":        {func(c *a2asdk.AgentCard) { c.Signatures = c.Signatures[:1] }, true},
		"ML-DSA alone":       {func(c *a2asdk.AgentCard) { c.Signatures = c.Signatures[1:] }, true},
		"after an unknown one": {func(c *a2asdk.AgentCard) {
			c.Signatures = append([]a2asdk.AgentCardSignature{unknown}, c.Signatures...)
		}, true},
		"after one with no key":  {func(c *a2asdk.AgentCard) { c.Signatures = append([]a2asdk.AgentCardSignature{noKey}, c.Signatures...) }, true},
		"only an unknown one":    {func(c *a2asdk.AgentCard) { c.Signatures = []a2asdk.AgentCardSignature{unknown} }, false},
		"only one with no key":   {func(c *a2asdk.AgentCard) { c.Signatures = []a2asdk.AgentCardSignature{noKey} }, false},
		"a changed card":         {func(c *a2asdk.AgentCard) { c.Name = "spoofed" }, false},
		"a changed card, ML-DSA": {func(c *a2asdk.AgentCard) { c.Name = "spoofed"; c.Signatures = c.Signatures[1:] }, false},
		"a broken ES256":         {func(c *a2asdk.AgentCard) { c.Signatures[0].Signature = flip(c.Signatures[0].Signature) }, false},
		"a broken ML-DSA":        {func(c *a2asdk.AgentCard) { c.Signatures[1].Signature = flip(c.Signatures[1].Signature) }, false},
		"a cut ML-DSA":           {func(c *a2asdk.AgentCard) { c.Signatures[1].Signature = c.Signatures[1].Signature[:100] }, false},
		"another card's ML-DSA":  {func(c *a2asdk.AgentCard) { c.Signatures[1].Signature = other.Signatures[1].Signature }, false},
		"an EC key under ML-DSA": {func(c *a2asdk.AgentCard) {
			h, _ := base64.RawURLEncoding.DecodeString(c.Signatures[0].Protected)
			c.Signatures[1].Protected = base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(h), `"ES256"`, `"ML-DSA-65"`, 1)))
		}, false},
	} {
		card := twoSignatureCard(t)
		tc.edit(card)
		if err := VerifyCardSelfContained(card); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok = %v", name, err, tc.ok)
		}
	}
}

func pkcs8(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestParsePrivateKeys_ReadsBothKeysInEitherOrder(t *testing.T) {
	keys := testKeys(t)
	ec, ml := pkcs8(t, keys.ES256), pkcs8(t, keys.MLDSA65)
	small, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	junk := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("x")}))
	params := string(pem.EncodeToMemory(&pem.Block{Type: "EC PARAMETERS", Bytes: []byte("x")}))
	for name, tc := range map[string]struct {
		pem     string
		ok, two bool
	}{
		"both":                        {ec + ml, true, true},
		"the other order":             {ml + ec, true, true},
		"EC alone":                    {ec, true, false},
		"EC with a certificate after": {ec + junk, true, false},
		"EC after its parameters":     {params + ec, true, false},
		"EC with an RSA key after":    {ec + pkcs8(t, rsaKey), true, false},
		"EC with a second EC key":     {ec + pkcs8(t, testKey(t)), true, false},
		"ML-DSA alone":                {ml, false, false},
		"ML-DSA-44 beside":            {ec + pkcs8(t, small), false, false},
		"RSA alone":                   {pkcs8(t, rsaKey), false, false},
		"a certificate alone":         {junk, false, false},
		"nothing":                     {"", false, false},
	} {
		got, err := ParsePrivateKeys([]byte(tc.pem))
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok = %v", name, err, tc.ok)
			continue
		}
		if !tc.ok {
			continue
		}
		if !got.ES256.Equal(keys.ES256) || (got.MLDSA65 != nil) != tc.two || (tc.two && !got.MLDSA65.Equal(keys.MLDSA65)) {
			t.Errorf("%s: wrong keys", name)
		}
	}
}
