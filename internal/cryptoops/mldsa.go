package cryptoops

import (
	"crypto"
	"crypto/mldsa"
	"fmt"
)

// The post-quantum signature types (RFC JD): ML-DSA (FIPS 204), with the JOSE
// names of RFC 9964. The private key is the 32-byte seed. The FIPS 204 context
// string is empty, as RFC 9964 §5 requires, in the raw form too: a raw
// signature is what any other ML-DSA implementation makes by default.

// IsMLDSA reports whether k is a post-quantum signature type.
func (k KeyType) IsMLDSA() bool {
	_, ok := k.mldsaParams()
	return ok
}

func (k KeyType) mldsaParams() (mldsa.Parameters, bool) {
	switch k {
	case MLDSA44:
		return mldsa.MLDSA44(), true
	case MLDSA65:
		return mldsa.MLDSA65(), true
	case MLDSA87:
		return mldsa.MLDSA87(), true
	}
	return mldsa.Parameters{}, false
}

// mldsaTypeOf is the type of an ML-DSA public key, or "" for none this package
// offers.
func mldsaTypeOf(pub *mldsa.PublicKey) KeyType {
	switch pub.Parameters() {
	case mldsa.MLDSA44():
		return MLDSA44
	case mldsa.MLDSA65():
		return MLDSA65
	case mldsa.MLDSA87():
		return MLDSA87
	}
	return ""
}

// mldsaTypeByAlg is the type a JOSE "alg" names, or "".
func mldsaTypeByAlg(alg string) KeyType {
	for _, k := range []KeyType{MLDSA44, MLDSA65, MLDSA87} {
		if a, err := jwsAlg(k); err == nil && a == alg {
			return k
		}
	}
	return ""
}

func mldsaPrivate(k KeyType, seed []byte) (*mldsa.PrivateKey, error) {
	params, ok := k.mldsaParams()
	if !ok {
		return nil, unknownType(k)
	}
	if len(seed) != mldsa.PrivateKeySize {
		return nil, fmt.Errorf("cryptoops: %s key must be the %d-byte seed, got %d bytes", k, mldsa.PrivateKeySize, len(seed))
	}
	return mldsa.NewPrivateKey(params, seed)
}

func signMLDSA(k KeyType, seed, data []byte) ([]byte, error) {
	priv, err := mldsaPrivate(k, seed)
	if err != nil {
		return nil, err
	}
	return priv.Sign(nil, data, &mldsa.Options{})
}

func verifyMLDSA(k KeyType, pub crypto.PublicKey, data, sig []byte) bool {
	pk, ok := pub.(*mldsa.PublicKey)
	if !ok || !publicMatches(k, pk) {
		return false
	}
	return mldsa.Verify(pk, data, sig, nil) == nil
}
