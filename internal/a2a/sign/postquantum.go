package sign

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	a2asdk "github.com/a2aproject/a2a-go/v2/a2a"
)

// The post-quantum signature of a card (RFC JD): ML-DSA-65 with the JOSE names
// of RFC 9964, beside the ES256 one and never instead of it. ES256 stays FIRST:
// a loomcycle before this change checks only the first signature of a card and
// refuses any algorithm but ES256 there.
//
// Its signing input is the RFC 7515 form, base64url(header) "."
// base64url(canonical card), which the A2A specification asks for. The ES256 signature here signs the canonical bytes
// unencoded, and must go on doing so for the loomcycles that verify it that way.

const (
	algES256   = "ES256"
	algMLDSA65 = "ML-DSA-65"
)

// Keys are the keys that sign a card.
type Keys struct {
	ES256 *ecdsa.PrivateKey
	// MLDSA65 adds the second, post-quantum signature; nil leaves it out.
	MLDSA65 *mldsa.PrivateKey
}

// ParsePrivateKeys reads the PEM of a card's signing keys: an EC P-256 key and,
// optionally, an ML-DSA-65 one, in either order. Of several of a kind the
// first signs. The P-256 key is required, since peers that know no ML-DSA check
// only its signature.
//
// A key that cannot be used beside a good P-256 one does not cost the card that
// key's signature: keys then holds the P-256 key alone and ignored says what was
// wrong with the other. err is a PEM with no usable P-256 key.
func ParsePrivateKeys(pemBytes []byte) (keys Keys, ignored, err error) {
	found := false
	for block, rest := pem.Decode(pemBytes); block != nil; block, rest = pem.Decode(rest) {
		found = true
		key, err := parsePrivateKeyDER(block.Bytes)
		if err != nil {
			// A block that is no private key (EC PARAMETERS, a certificate)
			// is nothing to report.
			if strings.HasSuffix(block.Type, "PRIVATE KEY") {
				ignored = cmp.Or(ignored, err)
			}
			continue
		}
		switch k := key.(type) {
		case *ecdsa.PrivateKey:
			keys.ES256 = cmp.Or(keys.ES256, k)
		case *mldsa.PrivateKey:
			if k.PublicKey().Parameters() != mldsa.MLDSA65() {
				ignored = cmp.Or(ignored, fmt.Errorf("a2a sign: the post-quantum key is %s, want ML-DSA-65", k.PublicKey().Parameters()))
				continue
			}
			keys.MLDSA65 = cmp.Or(keys.MLDSA65, k)
		default:
			ignored = cmp.Or(ignored, fmt.Errorf("a2a sign: a signing key is %T, want an EC P-256 or an ML-DSA-65 key", key))
		}
	}
	switch {
	case !found:
		return Keys{}, nil, errors.New("a2a sign: no PEM block in signing key")
	case keys.ES256 == nil && ignored != nil:
		return Keys{}, nil, ignored
	case keys.ES256 == nil:
		return Keys{}, nil, errors.New("a2a sign: the signing key PEM has no EC P-256 key; an ML-DSA-65 key signs beside one, not alone")
	}
	return keys, ignored, nil
}

func parsePrivateKeyDER(der []byte) (any, error) {
	if k, err := x509.ParseECPrivateKey(der); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, fmt.Errorf("a2a sign: parse private key: %w", err)
	}
	return k, nil
}

// akpJWK is an ML-DSA public key as a JWK (RFC 9964 §3).
type akpJWK struct {
	Alg string `json:"alg"`
	Kty string `json:"kty"`
	Pub string `json:"pub"`
}

type mldsaProtected struct {
	Alg string `json:"alg"`
	JWK akpJWK `json:"jwk"`
	// KID is the key's RFC 7638 thumbprint. The A2A specification requires a
	// kid and a typ in a card signature's header.
	KID string `json:"kid"`
	Typ string `json:"typ"`
}

// SignCardSelfContainedKeys signs card with every key given: ES256 first, then
// ML-DSA-65 when there is one. On an error the card keeps no signature of
// this call.
func SignCardSelfContainedKeys(card *a2asdk.AgentCard, keys Keys) error {
	if card == nil {
		return errors.New("a2a sign: nil card")
	}
	before := card.Signatures
	if err := SignCardSelfContained(card, keys.ES256); err != nil {
		return err
	}
	if keys.MLDSA65 == nil {
		return nil
	}
	if err := signMLDSA65(card, keys.MLDSA65); err != nil {
		card.Signatures = before
		return err
	}
	return nil
}

func signMLDSA65(card *a2asdk.AgentCard, key *mldsa.PrivateKey) error {
	jwk := akpJWK{Alg: algMLDSA65, Kty: "AKP", Pub: base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())}
	// The thumbprint input is the required members in lexical order, which is
	// akpJWK's field order.
	thumbInput, err := json.Marshal(jwk)
	if err != nil {
		return fmt.Errorf("a2a sign: marshal jwk: %w", err)
	}
	thumb := sha256.Sum256(thumbInput)
	header, err := json.Marshal(mldsaProtected{Alg: algMLDSA65, JWK: jwk,
		KID: base64.RawURLEncoding.EncodeToString(thumb[:]), Typ: "JOSE"})
	if err != nil {
		return fmt.Errorf("a2a sign: marshal protected header: %w", err)
	}
	protected := base64.RawURLEncoding.EncodeToString(header)
	input, err := mldsaSigningInput(card, protected)
	if err != nil {
		return err
	}
	sig, err := key.Sign(nil, input, &mldsa.Options{})
	if err != nil {
		return fmt.Errorf("a2a sign: ml-dsa: %w", err)
	}
	card.Signatures = append(card.Signatures, a2asdk.AgentCardSignature{
		Protected: protected,
		Signature: base64.RawURLEncoding.EncodeToString(sig),
	})
	return nil
}

func mldsaSigningInput(card *a2asdk.AgentCard, protected string) ([]byte, error) {
	clone := *card
	clone.Signatures = nil
	canon, err := Canonicalize(&clone)
	if err != nil {
		return nil, err
	}
	return []byte(protected + "." + base64.RawURLEncoding.EncodeToString(canon)), nil
}

func verifyMLDSA65(card *a2asdk.AgentCard, sig a2asdk.AgentCardSignature, rawJWK json.RawMessage) error {
	var jwk akpJWK
	if err := json.Unmarshal(rawJWK, &jwk); err != nil {
		return fmt.Errorf("a2a sign: parse jwk: %w", err)
	}
	if jwk.Kty != "AKP" || jwk.Alg != algMLDSA65 {
		return fmt.Errorf("a2a sign: unsupported jwk kty=%q alg=%q (want AKP/%s)", jwk.Kty, jwk.Alg, algMLDSA65)
	}
	pubBytes, err := base64.RawURLEncoding.DecodeString(jwk.Pub)
	if err != nil {
		return fmt.Errorf("a2a sign: decode jwk pub: %w", err)
	}
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pubBytes)
	if err != nil {
		return fmt.Errorf("a2a sign: parse ML-DSA-65 public key: %w", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(sig.Signature)
	if err != nil {
		return fmt.Errorf("a2a sign: decode signature: %w", err)
	}
	input, err := mldsaSigningInput(card, sig.Protected)
	if err != nil {
		return err
	}
	if err := mldsa.Verify(pub, input, raw, nil); err != nil {
		return errors.New("a2a sign: ML-DSA-65 signature does not verify (card tampered or wrong key)")
	}
	return nil
}
