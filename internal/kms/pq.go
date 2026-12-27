package kms

import (
	"context"
	"crypto"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/mlkem"
	"crypto/sha3"
	"crypto/x509/pkix"
	"encoding/asn1"
	"errors"
)

// Post-quantum keys: ML-DSA (FIPS 204) signatures on all three, the X-Wing
// hybrid KEM (ML-KEM-768 with X25519) on Google, and ML-KEM (FIPS 203) alone on
// AWS. A KMS signs pure
// ML-DSA with an empty context, which is what loomcycle's own ml-dsa keys and
// RFC 9964 use, so a signature verifies anywhere.

func isMLDSA(t string) bool { _, ok := mldsaParams(t); return ok }

func mldsaParams(t string) (mldsa.Parameters, bool) {
	switch t {
	case MLDSA44:
		return mldsa.MLDSA44(), true
	case MLDSA65:
		return mldsa.MLDSA65(), true
	case MLDSA87:
		return mldsa.MLDSA87(), true
	}
	return mldsa.Parameters{}, false
}

// mldsaPublic reads a FIPS 204 public key encoding.
func mldsaPublic(t string, raw []byte) (*mldsa.PublicKey, error) {
	params, ok := mldsaParams(t)
	if !ok || len(raw) != params.PublicKeySize() {
		return nil, errors.New("not a " + t + " public key")
	}
	return mldsa.NewPublicKey(params, raw)
}

// checkMLDSASignature refuses an answer that cannot be a t signature: a KMS
// that signed in another form would otherwise hand on something no verifier
// takes.
func (b *base) checkMLDSASignature(sig []byte) error {
	params, ok := mldsaParams(b.keyType)
	if ok && len(sig) != params.SignatureSize() {
		return errf(b.kind, "sign", ErrUnavailable, 0, "malformed signature in response")
	}
	return nil
}

// externalMu is the 64-byte message representative of FIPS 204 Algorithm 7
// for an empty context. Signing it gives the same signature as signing data,
// so data past a KMS's message limit is hashed here.
func externalMu(pub *mldsa.PublicKey, data []byte) []byte {
	tr := sha3.SumSHAKE256(pub.Bytes(), 64)
	h := sha3.NewSHAKE256()
	_, _ = h.Write(tr)
	_, _ = h.Write([]byte{0, 0}) // pure ML-DSA, a context of length 0
	_, _ = h.Write(data)
	mu := make([]byte, 64)
	_, _ = h.Read(mu)
	return mu
}

// xwingEncSize and xwingSecretSize are the sizes of an X-Wing encapsulated key
// (an ML-KEM-768 ciphertext and an X25519 key) and of its shared secret.
const (
	xwingEncSize    = 1088 + 32
	xwingSecretSize = 32
)

// Decapsulate and DecapsulationVersions are for the client of a KMS without
// KEM keys (see Supports).
func (b *base) Decapsulate(context.Context, []byte, int) ([]byte, int, error) {
	return nil, 0, b.need("decrypt", false)
}

func (b *base) DecapsulationVersions(context.Context) ([]int, error) {
	return nil, b.need("decrypt", false)
}

func xwingPublic(raw []byte) (hpke.PublicKey, error) { return hpke.MLKEM768X25519().NewPublicKey(raw) }

func isMLKEMAlone(t string) bool { return mlkemEncSize(t) != 0 }

// mlkemEncSize is the size of an ML-KEM ciphertext, the encapsulated key, or 0
// for another type.
func mlkemEncSize(t string) int {
	switch t {
	case MLKEM768:
		return mlkem.CiphertextSize768
	case MLKEM1024:
		return mlkem.CiphertextSize1024
	}
	return 0
}

// mlkemPublic reads the DER SubjectPublicKeyInfo of an ML-KEM key (RFC 9935):
// the algorithm with no parameters, and the bare FIPS 203 encapsulation key.
// crypto/x509 does not know the algorithm.
func mlkemPublic(t string, der []byte) (hpke.PublicKey, error) {
	kem, oid := hpke.MLKEM768(), asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 4, 2}
	if t == MLKEM1024 {
		kem, oid = hpke.MLKEM1024(), asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 4, 3}
	}
	var spki struct {
		Algorithm pkix.AlgorithmIdentifier
		Key       asn1.BitString
	}
	rest, err := asn1.Unmarshal(der, &spki)
	if err != nil || len(rest) != 0 || !spki.Algorithm.Algorithm.Equal(oid) ||
		len(spki.Algorithm.Parameters.FullBytes) != 0 || spki.Key.BitLength%8 != 0 {
		return nil, errors.New("not an " + t + " public key")
	}
	return kem.NewPublicKey(spki.Key.Bytes)
}

func checkPQPublic(keyType string, pub crypto.PublicKey) bool {
	switch pk := pub.(type) {
	case *mldsa.PublicKey:
		params, ok := mldsaParams(keyType)
		return ok && pk != nil && pk.Parameters() == params
	case hpke.PublicKey:
		switch keyType {
		case MLKEM768X25519:
			return pk.KEM().ID() == hpke.MLKEM768X25519().ID()
		case MLKEM768:
			return pk.KEM().ID() == hpke.MLKEM768().ID()
		case MLKEM1024:
			return pk.KEM().ID() == hpke.MLKEM1024().ID()
		}
	}
	return false
}
