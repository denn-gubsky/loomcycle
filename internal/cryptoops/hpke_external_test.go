package cryptoops

import (
	"bytes"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha3"
	"errors"
	"testing"
)

// xwingDecapsulate is X-Wing decapsulation written out from the draft
// (draft-connolly-cfrg-xwing-kem §5), standing in for the KMS.
func xwingDecapsulate(t *testing.T, seed []byte) Decapsulate {
	t.Helper()
	ex := sha3.SumSHAKE256(seed, 96)
	dk, err := mlkem.NewDecapsulationKey768(ex[:64])
	if err != nil {
		t.Fatal(err)
	}
	sk, err := ecdh.X25519().NewPrivateKey(ex[64:])
	if err != nil {
		t.Fatal(err)
	}
	return func(enc []byte) ([]byte, error) {
		ssM, err := dk.Decapsulate(enc[:1088])
		if err != nil {
			return nil, nil
		}
		ct, err := ecdh.X25519().NewPublicKey(enc[1088:])
		if err != nil {
			return nil, nil
		}
		ssX, err := sk.ECDH(ct)
		if err != nil {
			return nil, nil
		}
		h := sha3.New256()
		for _, p := range [][]byte{ssM, ssX, enc[1088:], sk.PublicKey().Bytes(), []byte(`\.//^\`)} {
			h.Write(p)
		}
		return h.Sum(nil), nil
	}
}

// What is sealed to the public half opens the same with the seed (crypto/hpke)
// and with only the decapsulated secret, and the other way round.
func TestHybridExternal_AgreesWithTheHeldKey(t *testing.T) {
	seed := make([]byte, hybridSeedSize)
	_, _ = rand.Read(seed)
	pub, err := PublicKeyOf(MLKEM768X25519, seed)
	if err != nil {
		t.Fatal(err)
	}
	decap := xwingDecapsulate(t, seed)
	aad := []byte("aad")
	for _, size := range []int{0, 1, 5000} {
		pt := bytes.Repeat([]byte("p"), size)
		held, err := Seal(MLKEM768X25519, seed, pt, aad)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := OpenDecapsulated(MLKEM768X25519, held, aad, decap); err != nil || !bytes.Equal(got, pt) {
			t.Fatalf("%d bytes: a held key's envelope through a decapsulation = %v", size, err)
		}
		sealed, err := SealTo(MLKEM768X25519, pub, pt, aad)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := Open(MLKEM768X25519, seed, sealed, aad); err != nil || !bytes.Equal(got, pt) {
			t.Fatalf("%d bytes: SealTo opened with the seed = %v", size, err)
		}
		tok, err := EncryptJWETo(MLKEM768X25519, pub, pt, "k.v3")
		if err != nil {
			t.Fatal(err)
		}
		got, kid, ok, err := DecryptJWEDecapsulated(MLKEM768X25519, tok, decap)
		if err != nil || !ok || kid != "k.v3" || !bytes.Equal(got, pt) {
			t.Fatalf("%d bytes: a JWE through a decapsulation = %v %v kid %q", size, ok, err, kid)
		}
	}
}

func TestHybridExternal_EveryChangeFailsAlikeAndAKMSFailureDoesNot(t *testing.T) {
	seed := make([]byte, hybridSeedSize)
	_, _ = rand.Read(seed)
	pub, _ := PublicKeyOf(MLKEM768X25519, seed)
	decap := xwingDecapsulate(t, seed)
	sealed, err := SealTo(MLKEM768X25519, pub, []byte("secret"), []byte("aad"))
	if err != nil {
		t.Fatal(err)
	}
	flip := func(i int) []byte {
		b := bytes.Clone(sealed)
		b[i] ^= 1
		return b
	}
	for name, b := range map[string][]byte{
		"ml-kem part": flip(5), "x25519 part": flip(1090), "ciphertext": flip(1121), "tag": flip(len(sealed) - 1),
		"short": sealed[:1000], "no ciphertext": sealed[:1120], "empty": nil,
	} {
		if _, err := OpenDecapsulated(MLKEM768X25519, b, []byte("aad"), decap); err != ErrDecrypt {
			t.Errorf("%s = %v, want ErrDecrypt", name, err)
		}
	}
	if _, err := OpenDecapsulated(MLKEM768X25519, sealed, []byte("other"), decap); err != ErrDecrypt {
		t.Errorf("other associated data = %v, want ErrDecrypt", err)
	}
	for name, ss := range map[string][]byte{"refused": nil, "short": make([]byte, 16)} {
		if _, err := OpenDecapsulated(MLKEM768X25519, sealed, []byte("aad"), func([]byte) ([]byte, error) { return ss, nil }); err != ErrDecrypt {
			t.Errorf("%s secret = %v, want ErrDecrypt", name, err)
		}
	}
	down := errors.New("kms down")
	failing := func([]byte) ([]byte, error) { return nil, down }
	if _, err := OpenDecapsulated(MLKEM768X25519, sealed, []byte("aad"), failing); err != down {
		t.Errorf("a KMS failure = %v, want it as is", err)
	}
	tok, _ := EncryptJWETo(MLKEM768X25519, pub, []byte("x"), "")
	if _, _, ok, err := DecryptJWEDecapsulated(MLKEM768X25519, tok, failing); ok || err != down {
		t.Errorf("a KMS failure on a JWE = %v %v, want it as is", ok, err)
	}
	// An envelope's ciphertext does not open as a JWE's or the reverse: the
	// HPKE info differs.
	if _, err := openHPKEWith(MLKEM768X25519, nil, []byte("aad"), sealed[:1120], sealed[1120:], decap); err != ErrDecrypt {
		t.Errorf("an envelope opened without its info: %v", err)
	}
	for _, k := range []KeyType{X25519, AES256GCM, MLKEM1024P384} {
		if _, err := SealTo(k, pub, nil, nil); err == nil {
			t.Errorf("SealTo as %s took an X-Wing key", k)
		}
	}
}

// The other hybrid's schedule is the same but for the KEM id.
func TestHPKEKeyAndNonce_SeparatesTheKEMs(t *testing.T) {
	ss := make([]byte, 32)
	a, _ := hpkeKeyAndNonce(hpke.MLKEM768X25519().ID(), ss, nil)
	b, _ := hpkeKeyAndNonce(hpke.MLKEM1024P384().ID(), ss, nil)
	if bytes.Equal(a, b) {
		t.Error("two KEMs gave one key")
	}
}
