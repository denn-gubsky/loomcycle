package kms

import (
	"bytes"
	"crypto"
	"crypto/hpke"
	"crypto/mlkem"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// kemAWS answers as AWS documents an ML-KEM key: a DER public key, and
// Decapsulate, which refuses a ciphertext only for its length.
type kemAWS struct {
	key   crypto.Decapsulator
	spec  string
	oid   int    // the last arc of the key's algorithm
	state string // "", or the key state it is in
	fail  string // when set, Decapsulate answers this error type
	short bool   // answer a secret of the wrong size
	pubs  int
}

func spki(t testing.TB, oid int, params asn1.RawValue, raw []byte) []byte {
	t.Helper()
	der, err := asn1.Marshal(struct {
		Algorithm pkix.AlgorithmIdentifier
		Key       asn1.BitString
	}{pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 4, oid}, Parameters: params},
		asn1.BitString{Bytes: raw, BitLength: 8 * len(raw)}})
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func (f *kemAWS) client(t *testing.T, keyType string) Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		refuse := func(typ string) {
			w.WriteHeader(http.StatusBadRequest)
			reply(map[string]string{"__type": typ})
		}
		// AWS's table of key states: a disabled key still gives its public half.
		op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "TrentService.")
		switch {
		case f.state == "PendingDeletion" && op != "DescribeKey":
			refuse("KMSInvalidStateException")
			return
		case f.state == "Disabled" && op == "Decapsulate":
			refuse("DisabledException")
			return
		case f.fail != "" && op == "Decapsulate":
			refuse(f.fail)
			return
		}
		switch op {
		case "DescribeKey":
			reply(map[string]any{"KeyMetadata": map[string]any{"KeySpec": f.spec, "KeyUsage": "ENCAPSULATE_DECAPSULATE", "KeyState": "Enabled", "Enabled": true}})
		case "GetPublicKey":
			f.pubs++
			reply(map[string]string{"KeyId": "arn:k", "PublicKey": base64.StdEncoding.EncodeToString(spki(t, f.oid, asn1.RawValue{}, f.key.Encapsulator().Bytes()))})
		case "Decapsulate":
			ct, _ := in["SharedSecretCiphertextBlob"].(string)
			enc, _ := base64.StdEncoding.DecodeString(ct)
			secret, err := f.key.Decapsulate(enc)
			switch {
			case in["EncapsulationAlgorithm"] != "ML_KEM" || in["KeyId"] != "alias/inbox":
				refuse("ValidationException")
			case err != nil:
				refuse("InvalidCiphertextException")
			default:
				if f.short {
					secret = secret[:16]
				}
				reply(map[string]string{"KeyId": "arn:k", "EncapsulationAlgorithm": "ML_KEM", "SharedSecret": base64.StdEncoding.EncodeToString(secret)})
			}
		default:
			refuse("UnsupportedOperationException")
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New(Ref{Kind: KindAWS, Region: "us-east-1", KeyID: "alias/inbox", AccessKeyIDCred: "$cred:a", SecretAccessKeyCred: "$cred:s"},
		keyType, Options{Secrets: secretsOf(map[string]string{"$cred:a": "AKID", "$cred:s": "secret"}), AWSEndpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newKEMAWS(t *testing.T, keyType string) *kemAWS {
	t.Helper()
	if keyType == MLKEM1024 {
		k, err := mlkem.GenerateKey1024()
		if err != nil {
			t.Fatal(err)
		}
		return &kemAWS{key: k, spec: "ML_KEM_1024", oid: 3}
	}
	k, err := mlkem.GenerateKey768()
	if err != nil {
		t.Fatal(err)
	}
	return &kemAWS{key: k, spec: "ML_KEM_768", oid: 2}
}

func TestAWS_MLKEMDecapsulatesWhatItsPublicKeySealed(t *testing.T) {
	for _, typ := range []string{MLKEM768, MLKEM1024} {
		f := newKEMAWS(t, typ)
		c := f.client(t, typ)
		info, err := c.Describe(t.Context())
		if err != nil || !info.Enabled || info.KeyType != typ || strings.Join(info.Ops, ",") != "encrypt,decrypt,rewrap,public_key" {
			t.Errorf("%s: describe = %+v, %v", typ, info, err)
		}
		pub, _, err := c.PublicKey(t.Context(), 0)
		if err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
		if !bytes.Equal(pub.(hpke.PublicKey).Bytes(), f.key.Encapsulator().Bytes()) {
			t.Errorf("%s: another public key", typ)
		}
		secret, enc := f.key.Encapsulator().Encapsulate()
		if vs, err := c.DecapsulationVersions(t.Context()); err != nil || len(vs) != 1 || vs[0] != 0 {
			t.Errorf("%s: versions = %v, %v", typ, vs, err)
		}
		if got, v, err := c.Decapsulate(t.Context(), enc, 0); err != nil || v != 0 || !bytes.Equal(got, secret) {
			t.Errorf("%s: decapsulate = %v", typ, err)
		}
		if _, _, err := c.Decapsulate(t.Context(), enc, 2); !errors.Is(err, ErrDecrypt) {
			t.Errorf("%s: a version AWS does not have = %v", typ, err)
		}
		if _, _, err := c.Decapsulate(t.Context(), enc[1:], 0); !errors.Is(err, ErrDecrypt) {
			t.Errorf("%s: a short ciphertext = %v", typ, err)
		}
		if _, _, err := c.Encrypt(t.Context(), []byte("x"), nil); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: Encrypt = %v", typ, err)
		}
		f.short = true
		if _, _, err := c.Decapsulate(t.Context(), enc, 0); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: a short secret = %v", typ, err)
		}
		// What AWS refuses for another reason is named, not taken for a wrong
		// ciphertext.
		f.state = "Disabled"
		if _, _, err := c.Decapsulate(t.Context(), enc, 0); !errors.Is(err, ErrRejected) {
			t.Errorf("%s: a disabled key = %v", typ, err)
		}
		f.state, f.fail = "", "ValidationException"
		if _, _, err := c.Decapsulate(t.Context(), enc, 0); err == nil || errors.Is(err, ErrDecrypt) {
			t.Errorf("%s: a request AWS does not take = %v", typ, err)
		}
	}
	f := newKEMAWS(t, MLKEM1024)
	if _, err := f.client(t, MLKEM768).Describe(t.Context()); !errors.Is(err, ErrMismatch) {
		t.Errorf("a 1024 key named as 768 = %v", err)
	}
	if _, _, err := f.client(t, MLKEM768).PublicKey(t.Context(), 0); !errors.Is(err, ErrMismatch) {
		t.Errorf("its public key = %v", err)
	}
	// ML-KEM is for KEM keys only.
	if _, _, err := newKEMAWS(t, MLKEM768).client(t, AES256GCM).Decapsulate(t.Context(), make([]byte, 1088), 0); !errors.Is(err, ErrUnsupported) {
		t.Errorf("an AES key decapsulates: %v", err)
	}
}

// Data sealed under a key that is to be deleted, or one an alias no longer names,
// could not be opened, so encrypting asks AWS for the key each time.
func TestAWS_AnMLKEMPublicKeyIsNotCached(t *testing.T) {
	f := newKEMAWS(t, MLKEM768)
	c := f.client(t, MLKEM768)
	if _, _, err := c.PublicKey(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	f.key = newKEMAWS(t, MLKEM768).key // the alias moved
	pub, _, err := c.PublicKey(t.Context(), 0)
	if err != nil || !bytes.Equal(pub.(hpke.PublicKey).Bytes(), f.key.Encapsulator().Bytes()) {
		t.Errorf("after the alias moved: the old key, or %v", err)
	}
	f.state = "PendingDeletion"
	if _, _, err := c.PublicKey(t.Context(), 0); !errors.Is(err, ErrRejected) {
		t.Errorf("the public half of a key to be deleted = %v, want ErrRejected", err)
	}
	if f.pubs != 2 {
		t.Errorf("AWS gave the key %d times, want 2", f.pubs)
	}
}

func TestMLKEMPublic_TakesOnlyTheRFC9935Form(t *testing.T) {
	raw := newKEMAWS(t, MLKEM768).key.Encapsulator().Bytes()
	good := spki(t, 2, asn1.RawValue{}, raw)
	if _, err := mlkemPublic(MLKEM768, good); err != nil {
		t.Fatal(err)
	}
	for name, der := range map[string][]byte{
		"the 1024 algorithm": spki(t, 3, asn1.RawValue{}, raw),
		"parameters":         spki(t, 2, asn1.NullRawValue, raw),
		"a short key":        spki(t, 2, asn1.RawValue{}, raw[1:]),
		"trailing bytes":     append(bytes.Clone(good), 0),
		"not DER":            []byte("x"),
		"nothing":            nil,
	} {
		if _, err := mlkemPublic(MLKEM768, der); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
