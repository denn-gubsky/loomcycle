package cryptoops

import (
	"crypto/hpke"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// The post-quantum encryption types (RFC JD) are hybrids: HPKE (RFC 9180) with
// a KEM that combines ML-KEM with an elliptic curve, so a ciphertext stays
// secret while either half holds. An attacker who records it today and gets a
// quantum computer later still has to break ML-KEM; a flaw found in ML-KEM
// still leaves the curve.
//
// One suite per type, matching the JOSE algorithms HPKE-9 and HPKE-10
// (draft-ietf-jose-hpke-pq-pqt-02): KDF SHAKE256, AEAD AES-256-GCM. The
// private key is the KEM's 32-byte seed, from which both halves are derived.
//
// The exception is a key AWS KMS holds: AWS has ML-KEM alone, without the
// curve, so MLKEM768 and MLKEM1024 (HPKE-12 and HPKE-13) exist for such a key
// only. If ML-KEM is broken, so is what was sealed to one.

const (
	hybridSeedSize = 32
	jweAlgHPKE9    = "HPKE-9"  // MLKEM768-X25519
	jweAlgHPKE10   = "HPKE-10" // MLKEM1024-P384
	jweAlgHPKE12   = "HPKE-12" // ML-KEM-768
	jweAlgHPKE13   = "HPKE-13" // ML-KEM-1024
)

// hpkeEnvelopeInfo separates an envelope (which binds a tenant, a key and a
// context as associated data) from a JWE made to the same key, whose HPKE info
// is empty by the JOSE draft: neither opens as the other.
var hpkeEnvelopeInfo = []byte("loomcycle/crypto/hpke/v1")

// IsHybridKEM reports whether k is a post-quantum hybrid encryption type.
func (k KeyType) IsHybridKEM() bool { return k == MLKEM768X25519 || k == MLKEM1024P384 }

// IsMLKEM reports whether k encrypts with HPKE over ML-KEM: a hybrid, or ML-KEM
// alone in AWS KMS.
func (k KeyType) IsMLKEM() bool { return k.IsHybridKEM() || k.HeldOnlyByKMS() }

// QuantumVulnerable reports whether a quantum computer running Shor's
// algorithm would break k: every elliptic-curve and RSA type. The symmetric
// types (256-bit keys), ML-KEM and ML-DSA are not.
func (k KeyType) QuantumVulnerable() bool {
	return (k.IsSigning() || k.IsRecipient()) && !k.IsMLKEM() && !k.IsMLDSA()
}

// Replacement is the type to use instead of a quantum-vulnerable k, or "" when
// there is none.
func (k KeyType) Replacement() KeyType {
	switch {
	case !k.QuantumVulnerable():
		return ""
	case k.IsSigning():
		return MLDSA65
	}
	return MLKEM768X25519
}

func (k KeyType) hpkeKEM() (hpke.KEM, error) {
	switch k {
	case MLKEM768X25519:
		return hpke.MLKEM768X25519(), nil
	case MLKEM1024P384:
		return hpke.MLKEM1024P384(), nil
	case MLKEM768:
		return hpke.MLKEM768(), nil
	case MLKEM1024:
		return hpke.MLKEM1024(), nil
	}
	return nil, unknownType(k)
}

// mlkemTypeOf is the type of an HPKE public key, or "" for a KEM this package
// does not offer.
func mlkemTypeOf(pub hpke.PublicKey) KeyType {
	switch pub.KEM().ID() {
	case hpke.MLKEM768X25519().ID():
		return MLKEM768X25519
	case hpke.MLKEM1024P384().ID():
		return MLKEM1024P384
	case hpke.MLKEM768().ID():
		return MLKEM768
	case hpke.MLKEM1024().ID():
		return MLKEM1024
	}
	return ""
}

func hybridPrivate(k KeyType, seed []byte) (hpke.PrivateKey, error) {
	kem, err := k.hpkeKEM()
	if err != nil {
		return nil, err
	}
	if len(seed) != hybridSeedSize {
		return nil, fmt.Errorf("cryptoops: %s key must be the %d-byte seed, got %d bytes", k, hybridSeedSize, len(seed))
	}
	return kem.NewPrivateKey(seed)
}

// sealHPKE returns the encapsulated key and the ciphertext separately, as a
// JWE carries them.
func sealHPKE(pub hpke.PublicKey, info, aad, plaintext []byte) (enc, ct []byte, err error) {
	enc, s, err := hpke.NewSender(pub, hpke.SHAKE256(), hpke.AES256GCM(), info)
	if err != nil {
		return nil, nil, errors.New("cryptoops: key encapsulation failed")
	}
	ct, err = s.Seal(aad, plaintext)
	if err != nil {
		return nil, nil, err
	}
	return enc, ct, nil
}

// openHPKE reverses sealHPKE. Every failure is ErrDecrypt.
func openHPKE(k KeyType, seed, info, aad, enc, ct []byte) ([]byte, error) {
	priv, err := hybridPrivate(k, seed)
	if err != nil {
		return nil, ErrDecrypt
	}
	r, err := hpke.NewRecipient(enc, priv, hpke.SHAKE256(), hpke.AES256GCM(), info)
	if err != nil {
		return nil, ErrDecrypt
	}
	pt, err := r.Open(aad, ct)
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}

// kemEncSize is the length of the encapsulated key: ML-KEM's ciphertext,
// followed in a hybrid by the curve's ephemeral public key.
func (k KeyType) kemEncSize() int {
	switch k {
	case MLKEM768X25519:
		return 1088 + 32
	case MLKEM1024P384:
		return 1568 + 97
	case MLKEM768:
		return 1088
	case MLKEM1024:
		return 1568
	}
	return 0
}

// sealHybrid is Seal for a hybrid type: enc || ciphertext || tag.
func sealHybrid(k KeyType, seed, plaintext, aad []byte) ([]byte, error) {
	priv, err := hybridPrivate(k, seed)
	if err != nil {
		return nil, err
	}
	enc, ct, err := sealHPKE(priv.PublicKey(), hpkeEnvelopeInfo, aad, plaintext)
	if err != nil {
		return nil, err
	}
	return append(enc, ct...), nil
}

func openHybrid(k KeyType, seed, sealed, aad []byte) ([]byte, error) {
	n := k.kemEncSize()
	if n == 0 || len(sealed) < n {
		return nil, ErrDecrypt
	}
	return openHPKE(k, seed, hpkeEnvelopeInfo, aad, sealed[:n], sealed[n:])
}

// sealHPKEJWE makes a compact JWE by integrated encryption
// (draft-ietf-jose-hpke-encrypt §5): the encapsulated key is the JWE Encrypted
// Key, the HPKE ciphertext (with its tag) the JWE Ciphertext, the associated
// data the protected header, and there is no "enc", IV or tag.
func sealHPKEJWE(k KeyType, pub hpke.PublicKey, plaintext []byte, kid string) (string, error) {
	alg, err := jweAlg(k)
	if err != nil {
		return "", err
	}
	protected, err := encodeJWEHeader(jweHeader{Alg: alg, Kid: kid})
	if err != nil {
		return "", err
	}
	enc, ct, err := sealHPKE(pub, nil, []byte(protected), plaintext)
	if err != nil {
		return "", err
	}
	b64 := base64.RawURLEncoding.EncodeToString
	return strings.Join([]string{protected, b64(enc), "", b64(ct), ""}, "."), nil
}

// openHPKEJWE opens one. parts and h are the token's, already parsed; the
// caller has checked h.Alg is k's.
func openHPKEJWE(k KeyType, seed []byte, h jweHeader, parts []string) ([]byte, bool) {
	enc, ct, ok := splitHPKEJWE(k, h, parts)
	if !ok {
		return nil, false
	}
	pt, err := openHPKE(k, seed, nil, []byte(parts[0]), enc, ct)
	return pt, err == nil
}

// splitHPKEJWE reads the encapsulated key and the ciphertext of one, refusing
// what belongs to other modes: "enc" and "ek", an IV or a tag.
func splitHPKEJWE(k KeyType, h jweHeader, parts []string) (enc, ct []byte, ok bool) {
	if h.Enc != "" || h.Ek != nil || parts[2] != "" || parts[4] != "" {
		return nil, nil, false
	}
	dec := base64.RawURLEncoding.Strict().DecodeString
	enc, err1 := dec(parts[1])
	ct, err2 := dec(parts[3])
	if err1 != nil || err2 != nil || len(enc) != k.kemEncSize() {
		return nil, nil, false
	}
	return enc, ct, true
}
