package sign

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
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

// signedCard carries, in order: ES256 in the older form, ES256 in the standard
// one, ML-DSA-65.
func signedCard(t *testing.T) *a2asdk.AgentCard {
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
	if len(got.Signatures) != 3 {
		t.Fatalf("got %d signatures, want 3", len(got.Signatures))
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
	card := signedCard(t)
	if err := verifyAsV1194(card); err != nil {
		t.Fatalf("a v1.194.0 peer refuses the card: %v", err)
	}
	// The order is what makes it so.
	slices.Reverse(card.Signatures)
	if err := verifyAsV1194(card); err == nil {
		t.Fatal("the order no longer matters to the old peer; the comment on ES256 first is stale")
	}
}

// The standard signatures must be ones any JOSE library checks: go-jose does
// here, given the card's canonical bytes and the header's own key.
func TestSignCardSelfContainedKeys_TheOthersAreStandardJWS(t *testing.T) {
	card := signedCard(t)
	clone := *card
	clone.Signatures = nil
	canon, err := Canonicalize(&clone)
	if err != nil {
		t.Fatal(err)
	}
	check := func(sig a2asdk.AgentCardSignature, alg jose.SignatureAlgorithm) error {
		jws, err := jose.ParseSignedCompact(sig.Protected+"."+base64.RawURLEncoding.EncodeToString(canon)+"."+sig.Signature,
			[]jose.SignatureAlgorithm{alg})
		if err != nil {
			return err
		}
		h := jws.Signatures[0].Protected
		if h.JSONWebKey == nil || !h.JSONWebKey.IsPublic() {
			return fmt.Errorf("embedded key = %v", h.JSONWebKey)
		}
		if _, err := jws.Verify(h.JSONWebKey); err != nil {
			return err
		}
		thumb, err := h.JSONWebKey.Thumbprint(crypto.SHA256)
		if err != nil {
			return err
		}
		if h.KeyID != base64.RawURLEncoding.EncodeToString(thumb) {
			return fmt.Errorf("kid %q is not the key's thumbprint", h.KeyID)
		}
		if typ := h.ExtraHeaders[jose.HeaderType]; typ != "JOSE" {
			return fmt.Errorf("typ = %v", typ)
		}
		return nil
	}
	if err := check(card.Signatures[1], jose.ES256); err != nil {
		t.Errorf("ES256: %v", err)
	}
	if err := check(card.Signatures[2], jose.MLDSA65); err != nil {
		t.Errorf("ML-DSA-65: %v", err)
	}
	if older, std := kidOf(t, card.Signatures[0]), kidOf(t, card.Signatures[1]); older == "" || older != std {
		t.Errorf("kids %q and %q: a verifier that looks the key up by kid must find it for both", older, std)
	}
	if err := check(card.Signatures[0], jose.ES256); err == nil {
		t.Error("the first signature is a standard one now; the comment on the older form is stale")
	}
}

func kidOf(t *testing.T, sig a2asdk.AgentCardSignature) string {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(sig.Protected)
	if err != nil {
		t.Fatal(err)
	}
	var h es256ProtectedWithJWK
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	return h.KID
}

// es256Form signs card with a fresh key: over its base64url (standard) or as it
// is, with typ in the header unless empty.
func es256Form(t *testing.T, card *a2asdk.AgentCard, typ string, standard bool) a2asdk.AgentCardSignature {
	t.Helper()
	key := testKey(t)
	jwk, err := PublicJWK(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	h, err := json.Marshal(es256ProtectedWithJWK{Alg: "ES256", JWK: jwk, KID: "k", Typ: typ})
	if err != nil {
		t.Fatal(err)
	}
	only := *card
	only.Signatures = nil
	payload, err := Canonicalize(&only)
	if err != nil {
		t.Fatal(err)
	}
	if standard {
		payload = []byte(base64.RawURLEncoding.EncodeToString(payload))
	}
	protected := base64.RawURLEncoding.EncodeToString(h)
	if err := signWith(&only, key, protected, append([]byte(protected+"."), payload...)); err != nil {
		t.Fatal(err)
	}
	return only.Signatures[0]
}

func TestVerifyCardSelfContained_ChecksEverySignatureItKnows(t *testing.T) {
	flip := func(s string) string {
		raw, _ := base64.RawURLEncoding.DecodeString(s)
		raw[len(raw)/2] ^= 1
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	unknown := a2asdk.AgentCardSignature{Protected: base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"k"}`)), Signature: "AAAA"}
	noKey := a2asdk.AgentCardSignature{Protected: base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","kid":"k"}`)), Signature: "AAAA"}
	crit := a2asdk.AgentCardSignature{Protected: base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ES256","crit":["x"],"x":1,"jwk":{}}`)), Signature: "AAAA"}
	other := signedCard(t)
	for name, tc := range map[string]struct {
		edit func(c *a2asdk.AgentCard)
		ok   bool
	}{
		"as signed":                {func(*a2asdk.AgentCard) {}, true},
		"in the other order":       {func(c *a2asdk.AgentCard) { slices.Reverse(c.Signatures) }, true},
		"the older ES256 alone":    {func(c *a2asdk.AgentCard) { c.Signatures = c.Signatures[:1] }, true},
		"the standard ES256 alone": {func(c *a2asdk.AgentCard) { c.Signatures = c.Signatures[1:2] }, true},
		"ML-DSA alone":             {func(c *a2asdk.AgentCard) { c.Signatures = c.Signatures[2:] }, true},
		"after an unknown one": {func(c *a2asdk.AgentCard) {
			c.Signatures = append([]a2asdk.AgentCardSignature{unknown}, c.Signatures...)
		}, true},
		"after one with no key":  {func(c *a2asdk.AgentCard) { c.Signatures = append([]a2asdk.AgentCardSignature{noKey}, c.Signatures...) }, true},
		"standard with no typ":   {func(c *a2asdk.AgentCard) { c.Signatures = []a2asdk.AgentCardSignature{es256Form(t, c, "", true)} }, true},
		"the older form, a typ":  {func(c *a2asdk.AgentCard) { c.Signatures = []a2asdk.AgentCardSignature{es256Form(t, c, "JOSE", false)} }, false},
		"only a crit one":        {func(c *a2asdk.AgentCard) { c.Signatures = []a2asdk.AgentCardSignature{crit} }, false},
		"only an unknown one":    {func(c *a2asdk.AgentCard) { c.Signatures = []a2asdk.AgentCardSignature{unknown} }, false},
		"only one with no key":   {func(c *a2asdk.AgentCard) { c.Signatures = []a2asdk.AgentCardSignature{noKey} }, false},
		"a changed card":         {func(c *a2asdk.AgentCard) { c.Name = "spoofed" }, false},
		"a changed card, ES256":  {func(c *a2asdk.AgentCard) { c.Name = "spoofed"; c.Signatures = c.Signatures[1:2] }, false},
		"a changed card, ML-DSA": {func(c *a2asdk.AgentCard) { c.Name = "spoofed"; c.Signatures = c.Signatures[2:] }, false},
		"a broken older ES256":   {func(c *a2asdk.AgentCard) { c.Signatures[0].Signature = flip(c.Signatures[0].Signature) }, false},
		"a broken ES256":         {func(c *a2asdk.AgentCard) { c.Signatures[1].Signature = flip(c.Signatures[1].Signature) }, false},
		"a broken ML-DSA":        {func(c *a2asdk.AgentCard) { c.Signatures[2].Signature = flip(c.Signatures[2].Signature) }, false},
		"a cut ML-DSA":           {func(c *a2asdk.AgentCard) { c.Signatures[2].Signature = c.Signatures[2].Signature[:100] }, false},
		"another card's ML-DSA":  {func(c *a2asdk.AgentCard) { c.Signatures[2].Signature = other.Signatures[2].Signature }, false},
		"an EC key under ML-DSA": {func(c *a2asdk.AgentCard) {
			h, _ := base64.RawURLEncoding.DecodeString(c.Signatures[0].Protected)
			c.Signatures[2].Protected = base64.RawURLEncoding.EncodeToString([]byte(strings.Replace(string(h), `"ES256"`, `"ML-DSA-65"`, 1)))
		}, false},
	} {
		card := signedCard(t)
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
	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block := func(label string, der []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: label, Bytes: der}))
	}
	ecDER, _ := pem.Decode([]byte(ec))
	// What a second key was for must not decide whether the first one signs.
	for name, tc := range map[string]struct {
		pem              string
		ok, two, ignored bool
	}{
		"both":                         {ec + ml, true, true, false},
		"the other order":              {ml + ec, true, true, false},
		"EC alone":                     {ec, true, false, false},
		"EC with another label":        {block("EC KEY", ecDER.Bytes), true, false, false},
		"EC with a certificate after":  {ec + block("CERTIFICATE", []byte("x")), true, false, false},
		"EC after its parameters":      {block("EC PARAMETERS", []byte("x")) + ec, true, false, false},
		"EC with a second EC key":      {ec + pkcs8(t, testKey(t)), true, false, false},
		"EC with an RSA key":           {ec + pkcs8(t, rsaKey), true, false, true},
		"EC with a PKCS#1 RSA key":     {ec + block("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(rsaKey)), true, false, true},
		"EC with an Ed25519 key":       {ec + pkcs8(t, ed), true, false, true},
		"EC with an encrypted key":     {ec + block("ENCRYPTED PRIVATE KEY", []byte("x")), true, false, true},
		"EC with an unreadable ML-DSA": {ec + block("PRIVATE KEY", []byte("x")), true, false, true},
		"EC with ML-DSA-44":            {ec + pkcs8(t, small), true, false, true},
		"both and an unusable one":     {ec + pkcs8(t, small) + ml, true, true, true},
		"ML-DSA alone":                 {ml, false, false, false},
		"RSA alone":                    {pkcs8(t, rsaKey), false, false, false},
		"a certificate alone":          {block("CERTIFICATE", []byte("x")), false, false, false},
		"nothing":                      {"", false, false, false},
	} {
		got, ignored, err := ParsePrivateKeys([]byte(tc.pem))
		if (err == nil) != tc.ok || (ignored != nil) != tc.ignored {
			t.Errorf("%s: err = %v, ignored = %v, want ok = %v, ignored = %v", name, err, ignored, tc.ok, tc.ignored)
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
