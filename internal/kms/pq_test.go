package kms

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/mldsa"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha3"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func mldsaKey(t *testing.T, p mldsa.Parameters) *mldsa.PrivateKey {
	t.Helper()
	k, err := mldsa.GenerateKey(p)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func signMu(t *testing.T, k *mldsa.PrivateKey, mu []byte) []byte {
	t.Helper()
	sig, err := k.Sign(nil, mu, crypto.MLDSAMu)
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func signPure(t *testing.T, k *mldsa.PrivateKey, data []byte, ctx string) []byte {
	t.Helper()
	sig, err := k.Sign(nil, data, &mldsa.Options{Context: ctx})
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

// Signing the external mu is signing the message: a plain verifier takes it.
func TestExternalMu_SignsTheMessageItself(t *testing.T) {
	k := mldsaKey(t, mldsa.MLDSA65())
	for _, data := range [][]byte{nil, []byte("report"), bytes.Repeat([]byte("x"), 100_000)} {
		sig := signMu(t, k, externalMu(k.PublicKey(), data))
		if err := mldsa.Verify(k.PublicKey(), data, sig, nil); err != nil {
			t.Errorf("%d bytes: %v", len(data), err)
		}
	}
}

func TestSupports_PostQuantumTypes(t *testing.T) {
	for _, k := range []Kind{KindVault, KindAWS, KindGCP} {
		for _, typ := range []string{MLDSA44, MLDSA65, MLDSA87} {
			if !Supports(k, typ) {
				t.Errorf("%s: %s is not supported", k, typ)
			}
		}
		if got := Supports(k, MLKEM768X25519); got != (k == KindGCP) {
			t.Errorf("%s: mlkem768-x25519 supported = %v", k, got)
		}
		for _, typ := range []string{MLKEM768, MLKEM1024} {
			if got := Supports(k, typ); got != (k == KindAWS) {
				t.Errorf("%s: %s supported = %v", k, typ, got)
			}
		}
		if Supports(k, "mlkem1024-p384") {
			t.Errorf("%s: mlkem1024-p384 is supported", k)
		}
	}
	_, err := New(Ref{Kind: KindAWS, Region: "us-east-1", KeyID: "k", AccessKeyIDCred: "$cred:a", SecretAccessKeyCred: "$cred:s"},
		MLKEM768X25519, Options{Secrets: secretsOf(nil)})
	if !errors.Is(err, ErrUnsupported) {
		t.Errorf("X-Wing on AWS = %v, want ErrUnsupported", err)
	}
}

// pqAWS answers as AWS documents ML-DSA: RAW messages of 1 to 4096 bytes, a
// 64-byte EXTERNAL_MU, no DIGEST.
type pqAWS struct {
	t     *testing.T
	key   *mldsa.PrivateKey
	arn   string
	spec  string
	short bool // answer a signature of the wrong size
	seen  []string
	pubs  int
}

func (f *pqAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "TrentService.") {
	case "DescribeKey":
		reply(map[string]any{"KeyMetadata": map[string]any{"KeySpec": f.spec, "KeyUsage": "SIGN_VERIFY", "KeyState": "Enabled", "Enabled": true}})
	case "GetPublicKey":
		f.pubs++
		der, err := x509.MarshalPKIXPublicKey(f.key.PublicKey())
		if err != nil {
			f.t.Error(err)
		}
		reply(map[string]string{"KeyId": f.arn, "PublicKey": base64.StdEncoding.EncodeToString(der)})
	case "Sign":
		msg, _ := base64.StdEncoding.DecodeString(in["Message"].(string))
		mt, _ := in["MessageType"].(string)
		f.seen = append(f.seen, mt)
		var sig []byte
		switch {
		case in["SigningAlgorithm"] != "ML_DSA_SHAKE_256":
		case mt == "RAW" && len(msg) >= 1 && len(msg) <= 4096:
			sig = signPure(f.t, f.key, msg, "")
		case mt == "EXTERNAL_MU" && len(msg) == 64:
			sig = signMu(f.t, f.key, msg)
		}
		if sig == nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"ValidationException"}`))
			return
		}
		if f.short {
			sig = sig[:100]
		}
		reply(map[string]string{"KeyId": f.arn, "Signature": base64.StdEncoding.EncodeToString(sig)})
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func pqAWSFor(t *testing.T, f *pqAWS, keyType string) Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(Ref{Kind: KindAWS, Region: "eu-west-1", KeyID: "alias/signer", AccessKeyIDCred: "$cred:a", SecretAccessKeyCred: "$cred:s"},
		keyType, Options{AWSEndpoint: srv.URL, Secrets: secretsOf(map[string]string{"$cred:a": "AKIATEST", "$cred:s": "secret-key"})})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestAWS_MLDSASignsDataOfAnySize(t *testing.T) {
	for _, tc := range []struct {
		typ, spec string
		params    mldsa.Parameters
	}{{MLDSA44, "ML_DSA_44", mldsa.MLDSA44()}, {MLDSA65, "ML_DSA_65", mldsa.MLDSA65()}, {MLDSA87, "ML_DSA_87", mldsa.MLDSA87()}} {
		f := &pqAWS{t: t, key: mldsaKey(t, tc.params), arn: "arn:1", spec: tc.spec}
		c := pqAWSFor(t, f, tc.typ)
		ctx := context.Background()
		if info, err := c.Describe(ctx); err != nil || info.KeyType != tc.typ {
			t.Errorf("%s describe = %+v %v", tc.typ, info, err)
		}
		for size, want := range map[int]string{0: "EXTERNAL_MU", 1: "RAW", 4096: "RAW", 4097: "EXTERNAL_MU"} {
			data := bytes.Repeat([]byte("d"), size)
			f.seen = nil
			sig, _, err := c.Sign(ctx, data)
			if err != nil || mldsa.Verify(f.key.PublicKey(), data, sig, nil) != nil {
				t.Fatalf("%s sign %d bytes = %v; want a signature a plain verifier takes", tc.typ, size, err)
			}
			if len(f.seen) != 1 || f.seen[0] != want {
				t.Errorf("%s %d bytes went as %v, want %s", tc.typ, size, f.seen, want)
			}
			if ok, _, err := c.Verify(ctx, data, sig, 0); err != nil || !ok {
				t.Errorf("%s verify = %v %v", tc.typ, ok, err)
			}
			if ok, _, _ := c.Verify(ctx, append(data, 'x'), sig, 0); ok {
				t.Errorf("%s: a signature verified over other data", tc.typ)
			}
		}
	}
}

// An alias moved to another key leaves the cached public key behind; the mu
// made from it is refused, not signed and handed on, and a retry works.
func TestAWS_AMovedAliasDoesNotGiveABadSignature(t *testing.T) {
	f := &pqAWS{t: t, key: mldsaKey(t, mldsa.MLDSA65()), arn: "arn:1", spec: "ML_DSA_65"}
	c := pqAWSFor(t, f, MLDSA65)
	ctx := context.Background()
	big := bytes.Repeat([]byte("d"), 5000)
	if _, _, err := c.Sign(ctx, big); err != nil {
		t.Fatal(err)
	}
	f.key, f.arn = mldsaKey(t, mldsa.MLDSA65()), "arn:2"
	if _, _, err := c.Sign(ctx, big); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("after the alias moved = %v, want ErrUnavailable", err)
	}
	sig, _, err := c.Sign(ctx, big)
	if err != nil || mldsa.Verify(f.key.PublicKey(), big, sig, nil) != nil {
		t.Errorf("the retry = %v, want a signature of the new key", err)
	}
	f.short = true
	if _, _, err := c.Sign(ctx, []byte("x")); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a signature of the wrong size = %v, want ErrUnavailable", err)
	}
}

// A small message is signed without the public key, so it must also notice that
// the alias moved: or verify and public_key go on with the old key for good.
func TestAWS_VerifyFollowsAMovedAlias(t *testing.T) {
	f := &pqAWS{t: t, key: mldsaKey(t, mldsa.MLDSA65()), arn: "arn:1", spec: "ML_DSA_65"}
	c, ctx, data := pqAWSFor(t, f, MLDSA65), context.Background(), []byte("small")
	if _, _, err := c.PublicKey(ctx, 0); err != nil {
		t.Fatal(err)
	}
	f.key, f.arn = mldsaKey(t, mldsa.MLDSA65()), "arn:2"
	sig, _, err := c.Sign(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _, err := c.Verify(ctx, data, sig, 0); err != nil || !ok {
		t.Errorf("our own signature after the alias moved = %v %v", ok, err)
	}
	if _, _, err := c.Sign(ctx, data); err != nil || f.pubs != 2 {
		t.Errorf("read the public key %d times, %v; want once for each key", f.pubs, err)
	}
	f.arn = ""
	if _, _, err := pqAWSFor(t, f, MLDSA65).Sign(ctx, nil); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a mu made with an unnamed key = %v, want ErrUnavailable", err)
	}
}

// pqVault answers as Transit does: type and parameter_set with the key in
// hybrid_public_key (Vault Enterprise), or the set in the type and the key in
// public_key (OpenBao). signCtx is the context it signs with, "" for pure
// ML-DSA as RFC 9964 has it.
type pqVault struct {
	t       *testing.T
	key     *mldsa.PrivateKey
	openBao bool
	pem     bool
	signCtx string
	paths   []string
}

func (f *pqVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.paths = append(f.paths, r.URL.Path)
	var in map[string]string
	_ = json.NewDecoder(r.Body).Decode(&in)
	reply := func(data any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": data}) }
	switch r.URL.Path {
	case "/v1/transit/sign/orders":
		if len(in) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		data, _ := base64.StdEncoding.DecodeString(in["input"])
		reply(map[string]string{"signature": "vault:v1:" + base64.StdEncoding.EncodeToString(signPure(f.t, f.key, data, f.signCtx))})
	case "/v1/transit/keys/orders":
		pub := base64.StdEncoding.EncodeToString(f.key.PublicKey().Bytes())
		if f.pem {
			der, _ := x509.MarshalPKIXPublicKey(f.key.PublicKey())
			pub = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
		}
		if f.openBao {
			reply(map[string]any{"type": "mldsa-65", "latest_version": 1, "min_decryption_version": 1,
				"keys": map[string]any{"1": map[string]string{"public_key": pub}}})
			return
		}
		reply(map[string]any{"type": "ml-dsa", "parameter_set": "65", "latest_version": 1, "min_decryption_version": 1,
			"keys": map[string]any{"1": map[string]string{"name": "ml-dsa-65", "public_key": "", "hybrid_public_key": pub}}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestVault_MLDSAOnVaultAndOpenBao(t *testing.T) {
	for name, f := range map[string]*pqVault{"vault": {}, "vault pem": {pem: true}, "openbao": {openBao: true}} {
		f.t, f.key = t, mldsaKey(t, mldsa.MLDSA65())
		srv := httptest.NewTLSServer(f)
		t.Cleanup(srv.Close)
		client := func(typ string) Client {
			c, err := New(Ref{Kind: KindVault, Address: srv.URL, Key: "orders", TokenCred: "$cred:vt"}, typ,
				Options{HTTPClient: srv.Client(), Secrets: secretsOf(map[string]string{"$cred:vt": "s.vault-token"})})
			if err != nil {
				t.Fatal(err)
			}
			return c
		}
		c, ctx := client(MLDSA65), context.Background()
		if info, err := c.Describe(ctx); err != nil || info.KeyType != MLDSA65 {
			t.Errorf("%s: describe = %+v %v", name, info, err)
		}
		if _, err := client(MLDSA44).Describe(ctx); !errors.Is(err, ErrMismatch) {
			t.Errorf("%s: an ml-dsa-65 key as ml-dsa-44 = %v, want ErrMismatch", name, err)
		}
		sig, v, err := c.Sign(ctx, []byte("report"))
		if err != nil || v != 1 || mldsa.Verify(f.key.PublicKey(), []byte("report"), sig, nil) != nil {
			t.Fatalf("%s: sign = v%d %v", name, v, err)
		}
		if ok, _, err := c.Verify(ctx, []byte("report"), sig, 0); err != nil || !ok {
			t.Errorf("%s: verify = %v %v", name, ok, err)
		}
		// A Vault that signs in any other form is found out at once.
		f.signCtx = "other"
		if _, _, err := c.Sign(ctx, []byte("report")); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: a signature of another form = %v, want ErrUnsupported", name, err)
		}
	}
}

// pqGCP answers as Cloud KMS documents its post-quantum keys: a public key
// only when a format is named, data of at most 64 KiB or a 64-byte mu.
type pqGCP struct {
	t     *testing.T
	alg   string
	sign  *mldsa.PrivateKey
	xwing map[int][]byte // seeds by version
	inner *fakeGCP
	// off are disabled versions: not listed as enabled, no public key, no use.
	off map[int]bool
}

func (f *pqGCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		f.inner.ServeHTTP(w, r)
		return
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	bad := func() { w.WriteHeader(http.StatusBadRequest) }
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	path := strings.TrimPrefix(r.URL.Path, "/v1/"+gcpKey)
	version := 0
	if strings.HasPrefix(path, "/cryptoKeyVersions/") {
		version = int(path[len("/cryptoKeyVersions/")] - '0')
	}
	b64 := base64.StdEncoding
	switch {
	case path == "":
		reply(map[string]any{"purpose": "X", "versionTemplate": map[string]string{"algorithm": f.alg}})
	case path == "/cryptoKeyVersions":
		vs := []map[string]string{}
		for v := 1; v <= 2; v++ {
			if !f.off[v] {
				vs = append(vs, map[string]string{"name": fmt.Sprintf("%s/cryptoKeyVersions/%d", gcpKey, v), "state": "ENABLED"})
			}
		}
		reply(map[string]any{"cryptoKeyVersions": vs})
	case f.off[version]:
		bad()
	case strings.HasSuffix(path, "/publicKey"):
		var raw []byte
		switch format := r.URL.Query().Get("publicKeyFormat"); {
		case f.sign != nil && format == "NIST_PQC":
			raw = f.sign.PublicKey().Bytes()
		case f.xwing != nil && format == "XWING_RAW_BYTES":
			k, _ := hpke.MLKEM768X25519().NewPrivateKey(f.xwing[version])
			raw = k.PublicKey().Bytes()
		default:
			bad()
			return
		}
		reply(map[string]any{"publicKey": map[string]string{"data": b64.EncodeToString(raw)}})
	case strings.HasSuffix(path, ":asymmetricSign"):
		if s, ok := in["data"].(string); ok && in["digest"] == nil {
			if data, _ := b64.DecodeString(s); len(data) >= 1 && len(data) <= 64<<10 {
				reply(map[string]string{"signature": b64.EncodeToString(signPure(f.t, f.sign, data, ""))})
				return
			}
		}
		if d, ok := in["digest"].(map[string]any); ok && in["data"] == nil {
			if s, _ := d["externalMu"].(string); s != "" {
				if mu, _ := b64.DecodeString(s); len(mu) == 64 {
					reply(map[string]string{"signature": b64.EncodeToString(signMu(f.t, f.sign, mu))})
					return
				}
			}
		}
		bad()
	case strings.HasSuffix(path, ":decapsulate"):
		s, _ := in["ciphertext"].(string)
		enc, _ := b64.DecodeString(s)
		seed := f.xwing[version]
		if len(enc) != 1120 || seed == nil {
			bad()
			return
		}
		reply(map[string]string{"sharedSecret": b64.EncodeToString(xwingDecap(f.t, seed, enc))})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// xwingDecap is X-Wing decapsulation from the draft.
func xwingDecap(t *testing.T, seed, enc []byte) []byte {
	t.Helper()
	ex := sha3.SumSHAKE256(seed, 96)
	dk, err := mlkem.NewDecapsulationKey768(ex[:64])
	if err != nil {
		t.Fatal(err)
	}
	ssM, _ := dk.Decapsulate(enc[:1088])
	sk, _ := ecdh.X25519().NewPrivateKey(ex[64:])
	ct, _ := ecdh.X25519().NewPublicKey(enc[1088:])
	ssX, _ := sk.ECDH(ct)
	h := sha3.New256()
	for _, p := range [][]byte{ssM, ssX, enc[1088:], sk.PublicKey().Bytes(), []byte(`\.//^\`)} {
		h.Write(p)
	}
	return h.Sum(nil)
}

func pqGCPFor(t *testing.T, f *pqGCP, keyType string, resource string) Client {
	t.Helper()
	sa, _ := rsa.GenerateKey(rand.Reader, 2048)
	f.inner = &fakeGCP{t: t, saPub: &sa.PublicKey}
	der, _ := x509.MarshalPKCS8PrivateKey(sa)
	saJSON, _ := json.Marshal(map[string]string{"client_email": "svc@p1.iam.gserviceaccount.com",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	f.inner.tokenAt = srv.URL + "/token"
	c, err := New(Ref{Kind: KindGCP, Resource: resource, ServiceAccountCred: "$cred:sa"}, keyType,
		Options{GCPEndpoint: srv.URL, GCPTokenURL: f.inner.tokenAt, Secrets: secretsOf(map[string]string{"$cred:sa": string(saJSON)})})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestGCP_MLDSASignsDataOfAnySize(t *testing.T) {
	for alg, typ := range map[string]string{"PQ_SIGN_ML_DSA_65": MLDSA65, "PQ_SIGN_ML_DSA_87_EXTERNAL_MU": MLDSA87} {
		params, _ := mldsaParams(typ)
		f := &pqGCP{t: t, alg: alg, sign: mldsaKey(t, params)}
		c, ctx := pqGCPFor(t, f, typ, gcpKey), context.Background()
		if info, err := c.Describe(ctx); err != nil || info.KeyType != typ {
			t.Errorf("%s describe = %+v %v", alg, info, err)
		}
		for _, size := range []int{0, 1, 64 << 10, 64<<10 + 1} {
			data := bytes.Repeat([]byte("d"), size)
			sig, v, err := c.Sign(ctx, data)
			if err != nil || v != 2 || mldsa.Verify(f.sign.PublicKey(), data, sig, nil) != nil {
				t.Fatalf("%s sign %d bytes = v%d %v", alg, size, v, err)
			}
			if ok, _, err := c.Verify(ctx, data, sig, 0); err != nil || !ok {
				t.Errorf("%s verify = %v %v", alg, ok, err)
			}
		}
	}
}

func TestGCP_XWingDecapsulatesWithTheNamedVersion(t *testing.T) {
	f := &pqGCP{t: t, alg: "KEM_XWING", xwing: map[int][]byte{1: bytes.Repeat([]byte{1}, 32), 2: bytes.Repeat([]byte{2}, 32)}}
	c, ctx := pqGCPFor(t, f, MLKEM768X25519, gcpKey), context.Background()
	if info, err := c.Describe(ctx); err != nil || info.KeyType != MLKEM768X25519 || !info.Enabled {
		t.Errorf("describe = %+v %v", info, err)
	}
	pub, v, err := c.PublicKey(ctx, 0)
	if err != nil || v != 2 {
		t.Fatalf("public key = v%d %v", v, err)
	}
	enc, _, err := hpke.NewSender(pub.(hpke.PublicKey), hpke.SHAKE256(), hpke.AES256GCM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for ask, want := range map[int]int{0: 2, 1: 1, 2: 2} {
		ss, used, err := c.Decapsulate(ctx, enc, ask)
		if err != nil || used != want || !bytes.Equal(ss, xwingDecap(t, f.xwing[want], enc)) {
			t.Errorf("version %d: used v%d %v", ask, used, err)
		}
	}
	for name, bad := range map[string][]byte{"short": enc[:1119], "empty": nil} {
		if _, _, err := c.Decapsulate(ctx, bad, 0); !errors.Is(err, ErrDecrypt) {
			t.Errorf("%s = %v, want ErrDecrypt", name, err)
		}
	}
	if _, _, err := c.Encrypt(ctx, []byte("x"), nil); !errors.Is(err, ErrUnsupported) {
		t.Errorf("encrypt = %v, want ErrUnsupported: HPKE is the caller's", err)
	}
	pinned := pqGCPFor(t, f, MLKEM768X25519, gcpKey+"/cryptoKeyVersions/1")
	if _, used, err := pinned.Decapsulate(ctx, enc, 0); err != nil || used != 1 {
		t.Errorf("pinned = v%d %v", used, err)
	}
	if _, _, err := pinned.Decapsulate(ctx, enc, 2); !errors.Is(err, ErrDecrypt) {
		t.Errorf("another version under a pin = %v, want ErrDecrypt", err)
	}
}

// What is done with a disabled version is the KMS's refusal, never "did not
// decrypt", and a pin does not go on sealing to a key nobody can open.
func TestGCP_ADisabledVersionIsNamed(t *testing.T) {
	f := &pqGCP{t: t, alg: "KEM_XWING", off: map[int]bool{}, xwing: map[int][]byte{1: bytes.Repeat([]byte{1}, 32), 2: bytes.Repeat([]byte{2}, 32)}}
	g := *f // the same key and states, with a token endpoint of its own
	ctx := context.Background()
	c, pinned := pqGCPFor(t, f, MLKEM768X25519, gcpKey), pqGCPFor(t, &g, MLKEM768X25519, gcpKey+"/cryptoKeyVersions/1")
	if info, err := pinned.Describe(ctx); err != nil || !info.Enabled || info.Version != 1 {
		t.Errorf("describe a pin = %+v %v", info, err)
	}
	if _, _, err := pinned.PublicKey(ctx, 0); err != nil {
		t.Fatal(err)
	}
	f.off[1] = true
	if _, _, err := pinned.PublicKey(ctx, 0); !errors.Is(err, ErrRejected) {
		t.Errorf("the public key of a disabled pin = %v, want ErrRejected", err)
	}
	if _, err := pinned.Describe(ctx); !errors.Is(err, ErrRejected) {
		t.Errorf("describe a disabled pin = %v, want ErrRejected", err)
	}
	if _, _, err := c.Decapsulate(ctx, make([]byte, 1120), 1); !errors.Is(err, ErrRejected) {
		t.Errorf("decapsulate with a disabled version = %v, want ErrRejected", err)
	}
	if vs, err := c.DecapsulationVersions(ctx); err != nil || len(vs) != 1 || vs[0] != 2 {
		t.Errorf("versions = %v %v, want the enabled one", vs, err)
	}
	f.off[2] = true
	if _, err := c.DecapsulationVersions(ctx); !errors.Is(err, ErrRejected) {
		t.Errorf("versions with none enabled = %v, want ErrRejected", err)
	}
	if info, err := c.Describe(ctx); err == nil && info.Enabled {
		t.Errorf("describe with none enabled = %+v, want it not enabled", info)
	}
}

// A signature under a pin stops verifying once its version is disabled.
func TestGCP_ADisabledPinVerifiesNothing(t *testing.T) {
	f := &pqGCP{t: t, alg: "PQ_SIGN_ML_DSA_65", sign: mldsaKey(t, mldsa.MLDSA65())}
	c, ctx, data := pqGCPFor(t, f, MLDSA65, gcpKey+"/cryptoKeyVersions/1"), context.Background(), []byte("d")
	sig, _, err := c.Sign(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _, err := c.Verify(ctx, data, sig, 0); err != nil || !ok {
		t.Fatalf("verify = %v %v", ok, err)
	}
	f.off = map[int]bool{1: true}
	if ok, _, err := c.Verify(ctx, data, sig, 0); err != nil || ok {
		t.Errorf("verify under a disabled pin = %v %v, want false", ok, err)
	}
}
