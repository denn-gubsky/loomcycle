package sign

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	a2asdk "github.com/a2aproject/a2a-go/v2/a2a"
)

// ecJWK is the minimal JWK shape for an EC public key (RFC 7517), as
// embedded in a JWS protected header's `jwk` parameter. We support only
// the P-256 curve ES256 uses.
type ecJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// PublicJWK renders an ECDSA P-256 public key as a JWK for embedding in
// the JWS protected header. This lets a signed card be self-contained:
// the verifier extracts the key from the signature rather than needing a
// separately-distributed key. (Trust in a self-described key is exactly
// as strong as trust in the transport that delivered the card — TLS to
// the operator-registered peer URL; A2A-6 leaves a stronger PKI binding
// to a later slice.)
func PublicJWK(pub *ecdsa.PublicKey) (json.RawMessage, error) {
	if pub == nil || pub.Curve != elliptic.P256() {
		return nil, errors.New("a2a sign: public key is not P-256")
	}
	size := (pub.Curve.Params().BitSize + 7) / 8
	xb := make([]byte, size)
	yb := make([]byte, size)
	pub.X.FillBytes(xb)
	pub.Y.FillBytes(yb)
	return json.Marshal(ecJWK{
		Kty: "EC",
		Crv: "P-256",
		X:   base64.RawURLEncoding.EncodeToString(xb),
		Y:   base64.RawURLEncoding.EncodeToString(yb),
	})
}

// publicKeyFromJWK parses an embedded EC P-256 JWK back into a public
// key. Rejects any other key type/curve so a verifier never accepts a
// key shape it cannot actually validate.
func publicKeyFromJWK(raw json.RawMessage) (*ecdsa.PublicKey, error) {
	var jwk ecJWK
	if err := json.Unmarshal(raw, &jwk); err != nil {
		return nil, fmt.Errorf("a2a sign: parse jwk: %w", err)
	}
	if jwk.Kty != "EC" || jwk.Crv != "P-256" {
		return nil, fmt.Errorf("a2a sign: unsupported jwk kty=%q crv=%q (want EC/P-256)", jwk.Kty, jwk.Crv)
	}
	x, err := base64.RawURLEncoding.DecodeString(jwk.X)
	if err != nil {
		return nil, fmt.Errorf("a2a sign: decode jwk x: %w", err)
	}
	y, err := base64.RawURLEncoding.DecodeString(jwk.Y)
	if err != nil {
		return nil, fmt.Errorf("a2a sign: decode jwk y: %w", err)
	}
	return &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(x),
		Y:     new(big.Int).SetBytes(y),
	}, nil
}

// es256ProtectedWithJWK is the protected header when the public key is
// embedded for self-contained verification.
type es256ProtectedWithJWK struct {
	Alg string          `json:"alg"`
	JWK json.RawMessage `json:"jwk,omitempty"`
	KID string          `json:"kid,omitempty"`
	// Typ is in a signature of the standard form. One without it may be of the
	// older form (see SignCardSelfContained).
	Typ string `json:"typ,omitempty"`
	// Crit names header extensions a verifier must understand (RFC 7515
	// §4.1.11). None is written, and none is understood on reading.
	Crit json.RawMessage `json:"crit,omitempty"`
}

// SignCardSelfContained signs card with key twice, each signature embedding the
// public key as a `jwk` protected-header param, so a verifier needs no key
// from elsewhere:
//
//   - first in loomcycle's own older form, over the canonical card as it is. A
//     loomcycle up to v1.194.0 checks the first signature only, and only that
//     form;
//   - then as RFC 7515 and the A2A specification say, over the canonical card
//     in base64url, with a typ. Any other implementation checks this one; the
//     A2A libraries try each signature until one holds.
//
// Both have a kid. Only the second needs one, but those libraries ask their user
// for the key of every signature they try, and a lookup of no kid can raise an
// error that ends the check before the second.
//
// On an error the card keeps no signature of this call.
func SignCardSelfContained(card *a2asdk.AgentCard, key *ecdsa.PrivateKey) error {
	if card == nil {
		return errors.New("a2a sign: nil card")
	}
	if key == nil {
		return errors.New("a2a sign: nil signing key")
	}
	jwk, err := PublicJWK(&key.PublicKey)
	if err != nil {
		return err
	}
	clone := *card
	clone.Signatures = nil
	canon, err := Canonicalize(&clone)
	if err != nil {
		return err
	}
	before := card.Signatures
	kid := es256Thumbprint(jwk)
	for _, hdr := range []es256ProtectedWithJWK{
		{Alg: algES256, JWK: jwk, KID: kid},
		{Alg: algES256, JWK: jwk, KID: kid, Typ: "JOSE"},
	} {
		protected, err := json.Marshal(hdr)
		if err != nil {
			card.Signatures = before
			return fmt.Errorf("a2a sign: marshal protected header: %w", err)
		}
		protectedB64 := base64.RawURLEncoding.EncodeToString(protected)
		payload := canon
		if hdr.Typ != "" {
			payload = []byte(base64.RawURLEncoding.EncodeToString(canon))
		}
		if err := signWith(card, key, protectedB64, append([]byte(protectedB64+"."), payload...)); err != nil {
			card.Signatures = before
			return err
		}
	}
	return nil
}

// es256Thumbprint is the RFC 7638 thumbprint of a key PublicJWK made. Its input
// is the required members in lexical order (crv, kty, x, y), which a map
// marshals in.
func es256Thumbprint(jwk json.RawMessage) string {
	var m map[string]string
	_ = json.Unmarshal(jwk, &m) // PublicJWK's own output
	in, _ := json.Marshal(m)
	sum := sha256.Sum256(in)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// VerifyCardSelfContained verifies card's signatures using the public key
// embedded in each one's protected header (the `jwk` param written by
// SignCardSelfContained). Returns ErrNoSignature for an unsigned card.
//
// It checks the first signature of each kind it knows (ES256 without a typ,
// ES256 with one, ML-DSA-65) that embeds a key. Each of those must verify, so a
// card whose ML-DSA signature is broken is refused even though its ES256 one
// holds; and there must be at least one. A signature by any other algorithm, with no
// embedded key or with a crit header is passed over: it cannot be judged here.
//
// This is the verification path the OUTBOUND client uses when an
// A2AAgentDef sets verify_signed_card=true: it proves the card was
// signed by whoever holds the private key matching the embedded public
// key, and that the card bytes were not tampered after signing. It does not
// prove that a signature was not REMOVED: with no key known beforehand,
// nothing says how many a card should have.
func VerifyCardSelfContained(card *a2asdk.AgentCard) error {
	if card == nil {
		return errors.New("a2a sign: nil card")
	}
	if len(card.Signatures) == 0 {
		return ErrNoSignature
	}
	checked := map[string]bool{}
	var passedOver error
	for _, sig := range card.Signatures {
		protectedJSON, err := base64.RawURLEncoding.DecodeString(sig.Protected)
		if err != nil {
			passedOver = cmp.Or(passedOver, fmt.Errorf("a2a sign: decode protected header: %w", err))
			continue
		}
		var hdr es256ProtectedWithJWK
		if err := json.Unmarshal(protectedJSON, &hdr); err != nil {
			passedOver = cmp.Or(passedOver, fmt.Errorf("a2a sign: parse protected header: %w", err))
			continue
		}
		switch {
		case hdr.Alg != algES256 && hdr.Alg != algMLDSA65:
			passedOver = cmp.Or(passedOver, fmt.Errorf("a2a sign: unsupported alg %q (want %s or %s)", hdr.Alg, algES256, algMLDSA65))
			continue
		case len(hdr.Crit) != 0:
			passedOver = cmp.Or(passedOver, errors.New("a2a sign: signature header has a crit extension, and none is known here"))
			continue
		case len(hdr.JWK) == 0:
			passedOver = cmp.Or(passedOver, errors.New("a2a sign: signature carries no embedded jwk to verify against"))
			continue
		}
		kind := hdr.Alg
		if hdr.Alg == algES256 && hdr.Typ != "" {
			kind += "+typ"
		}
		if checked[kind] {
			continue
		}
		checked[kind] = true
		if hdr.Alg == algMLDSA65 {
			err = verifyMLDSA65(card, sig, hdr.JWK)
		} else {
			err = verifyES256SelfContained(card, sig, hdr)
		}
		if err != nil {
			return err
		}
	}
	if len(checked) == 0 {
		return passedOver
	}
	return nil
}

// verifyES256SelfContained takes the standard form and, from a signer that wrote
// no typ, loomcycle's older form too. No bytes are a signing input of both: a
// canonical card starts with "{", which base64url never has.
func verifyES256SelfContained(card *a2asdk.AgentCard, sig a2asdk.AgentCardSignature, hdr es256ProtectedWithJWK) error {
	pub, err := publicKeyFromJWK(hdr.JWK)
	if err != nil {
		return err
	}
	input, err := jwsSigningInput(card, sig.Protected)
	if err != nil {
		return err
	}
	err = verifyES256(pub, input, sig.Signature)
	if err == nil || hdr.Typ != "" {
		return err
	}
	only := *card
	only.Signatures = []a2asdk.AgentCardSignature{sig}
	return VerifyCard(&only, pub)
}
