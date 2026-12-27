package cryptoops

import (
	"crypto"
	"crypto/hpke"
	"crypto/sha3"
	"encoding/binary"
	"fmt"
)

// An ML-KEM key (a hybrid, or ML-KEM alone) whose private half an external KMS
// holds. The KMS does only the
// decapsulation and returns the KEM's shared secret; the rest of HPKE runs
// here. crypto/hpke takes a private key, never a shared secret, so the
// recipient's key schedule is written out below for the one suite this package
// uses. The tests check it against crypto/hpke, which stays the sending side.

// kemSecretSize is the KEM shared secret: SHA3-256 in a hybrid, FIPS 203's own
// for ML-KEM alone, which HPKE takes as it is.
const kemSecretSize = 32

// Decapsulate asks the holder of an ML-KEM private key for the shared secret of
// an encapsulated key. It returns nil when the KMS says enc is not valid (the
// ciphertext then does not open, like any other that is wrong), and an error
// for a failure that is not the input's (the KMS down, credentials refused).
type Decapsulate func(enc []byte) ([]byte, error)

// SealTo is Seal for an ML-KEM key of which only the public half is at hand:
// enc||ciphertext||tag, which Open reads with the private seed and
// OpenDecapsulated without it.
func SealTo(k KeyType, pub crypto.PublicKey, plaintext, aad []byte) ([]byte, error) {
	if !k.IsMLKEM() || !publicMatches(k, pub) {
		return nil, fmt.Errorf("cryptoops: cannot seal to a %T as %s", pub, k)
	}
	enc, ct, err := sealHPKE(pub.(hpke.PublicKey), hpkeEnvelopeInfo, aad, plaintext)
	if err != nil {
		return nil, err
	}
	return append(enc, ct...), nil
}

// OpenDecapsulated is Open for an ML-KEM key held elsewhere. Everything that
// does not open is ErrDecrypt; an error of decap's is returned as is.
func OpenDecapsulated(k KeyType, sealed, aad []byte, decap Decapsulate) ([]byte, error) {
	n := k.kemEncSize()
	if n == 0 || len(sealed) < n {
		return nil, ErrDecrypt
	}
	return openHPKEWith(k, hpkeEnvelopeInfo, aad, sealed[:n], sealed[n:], decap)
}

// DecryptJWEDecapsulated is DecryptJWE for an ML-KEM key held elsewhere. A token
// that does not open is ok == false; an error of decap's is returned as is.
func DecryptJWEDecapsulated(k KeyType, token string, decap Decapsulate) (plaintext []byte, kid string, ok bool, err error) {
	wantAlg, err := jweAlg(k)
	if err != nil || !k.IsMLKEM() {
		return nil, "", false, nil
	}
	h, parts, ok := jweParseHeader(token)
	if !ok || h.Alg != wantAlg {
		return nil, "", false, nil
	}
	enc, ct, ok := splitHPKEJWE(k, h, parts)
	if !ok {
		return nil, "", false, nil
	}
	pt, err := openHPKEWith(k, nil, []byte(parts[0]), enc, ct, decap)
	switch {
	case err == ErrDecrypt:
		return nil, "", false, nil
	case err != nil:
		return nil, "", false, err
	}
	return pt, h.Kid, true, nil
}

func openHPKEWith(k KeyType, info, aad, enc, ct []byte, decap Decapsulate) ([]byte, error) {
	kem, err := k.hpkeKEM()
	if err != nil {
		return nil, ErrDecrypt
	}
	secret, err := decap(enc)
	if err != nil {
		return nil, err
	}
	defer clear(secret)
	if len(secret) != kemSecretSize {
		return nil, ErrDecrypt
	}
	key, nonce := hpkeKeyAndNonce(kem.ID(), secret, info)
	defer clear(key)
	a, err := newAEAD(AES256GCM, key)
	if err != nil {
		return nil, ErrDecrypt
	}
	pt, err := a.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, ErrDecrypt
	}
	return pt, nil
}

// hpkeKeyAndNonce is the HPKE key schedule in base mode for a one-stage KDF
// (draft-ietf-hpke-hpke §5.1), with SHAKE256 and AES-256-GCM, for the first
// message of a context, whose nonce is the base nonce itself:
//
//	secrets = psk ("") || shared_secret           each with a 2-byte length
//	context = mode (0) || psk_id ("") || info     the last two likewise
//	LabeledDerive(secrets, "secret", context, Nk+Nn+Nh)
func hpkeKeyAndNonce(kemID uint16, sharedSecret, info []byte) (key, nonce []byte) {
	const (
		nk, nn, nh = 32, 12, 64
		label      = "secret"
	)
	u16 := binary.BigEndian.AppendUint16
	// Big enough from the start: growing it would leave copies of the secret
	// behind that the clear below does not reach.
	b := make([]byte, 0, 128+len(sharedSecret)+len(info))
	b = u16(b, 0)
	b = u16(b, uint16(len(sharedSecret)))
	b = append(b, sharedSecret...)
	b = append(b, "HPKE-v1"...)
	b = append(b, "HPKE"...)
	b = u16(b, kemID)
	b = u16(b, hpke.SHAKE256().ID())
	b = u16(b, hpke.AES256GCM().ID())
	b = u16(b, uint16(len(label)))
	b = append(b, label...)
	b = u16(b, nk+nn+nh)
	b = append(b, 0)
	b = u16(b, 0)
	b = u16(b, uint16(len(info))) // a fixed string here, or empty
	b = append(b, info...)
	defer clear(b)
	out := sha3.SumSHAKE256(b, nk+nn+nh)
	clear(out[nk+nn:]) // the exporter secret, not used
	return out[:nk], out[nk : nk+nn]
}
