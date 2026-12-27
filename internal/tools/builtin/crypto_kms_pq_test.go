package builtin

import (
	"bytes"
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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

const xwingResource = "projects/p1/locations/global/keyRings/r/cryptoKeys/k"

// xwingKMS is Cloud KMS with one KEM_XWING key: it publishes public keys and
// decapsulates, and nothing else.
type xwingKMS struct {
	mu     sync.Mutex
	seeds  [][]byte // version n is seeds[n-1]
	status int      // when set, decapsulate answers it
	decaps int
}

func (f *xwingKMS) rotate() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seeds = append(f.seeds, randBytes(32))
}

func (f *xwingKMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if r.URL.Path == "/token" {
		reply(map[string]any{"access_token": "ya29.token", "expires_in": 3600})
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1/"+xwingResource)
	var version int
	_, _ = fmt.Sscanf(path, "/cryptoKeyVersions/%d", &version)
	switch {
	case path == "":
		reply(map[string]any{"versionTemplate": map[string]string{"algorithm": "KEM_XWING"}})
	case path == "/cryptoKeyVersions":
		var vs []map[string]string
		for i := range f.seeds {
			vs = append(vs, map[string]string{"name": fmt.Sprintf("%s/cryptoKeyVersions/%d", xwingResource, i+1), "state": "ENABLED"})
		}
		reply(map[string]any{"cryptoKeyVersions": vs})
	case version < 1 || version > len(f.seeds):
		w.WriteHeader(http.StatusNotFound)
	case strings.HasSuffix(path, "/publicKey") && r.URL.Query().Get("publicKeyFormat") == "XWING_RAW_BYTES":
		k, _ := hpke.MLKEM768X25519().NewPrivateKey(f.seeds[version-1])
		reply(map[string]any{"publicKey": map[string]string{"data": base64.StdEncoding.EncodeToString(k.PublicKey().Bytes())}})
	case strings.HasSuffix(path, ":decapsulate"):
		f.decaps++
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		enc, _ := base64.StdEncoding.DecodeString(in["ciphertext"])
		if len(enc) != 1120 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ex := sha3.SumSHAKE256(f.seeds[version-1], 96)
		dk, _ := mlkem.NewDecapsulationKey768(ex[:64])
		ssM, _ := dk.Decapsulate(enc[:1088])
		sk, _ := ecdh.X25519().NewPrivateKey(ex[64:])
		ct, _ := ecdh.X25519().NewPublicKey(enc[1088:])
		ssX, _ := sk.ECDH(ct)
		h := sha3.New256()
		for _, p := range [][]byte{ssM, ssX, enc[1088:], sk.PublicKey().Bytes(), []byte(`\.//^\`)} {
			h.Write(p)
		}
		reply(map[string]string{"sharedSecret": base64.StdEncoding.EncodeToString(h.Sum(nil))})
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

// A key Google holds as X-Wing does everything a held mlkem768-x25519 key
// does, under the strictest policy, and the KMS is asked only to decapsulate.
func TestCryptoKMS_AnXWingKeyWorksAsAHeldOne(t *testing.T) {
	c, cd, ctx, _, _ := kmsFixture(t, "tenant")
	f := &xwingKMS{}
	f.rotate()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c.KMS.GCPEndpoint, c.KMS.GCPTokenURL = srv.URL, srv.URL+"/token"
	sa, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(sa)
	saJSON, _ := json.Marshal(map[string]string{"client_email": "svc@p1.iam.gserviceaccount.com",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))})
	body, _ := json.Marshal(map[string]string{"op": "create", "scope": "tenant", "name": "sa", "value": string(saJSON)})
	mustOK(t, "store the service account", second(credExec(t, cd, ctx, string(body))))
	c.PostQuantum, cd.PostQuantum = config.PostQuantumRequire, config.PostQuantumRequire
	out, res := credExec(t, cd, ctx, `{"op":"create","usage":"crypto","scope":"tenant","name":"inbox","key_type":"mlkem768-x25519","backend":"gcp_kms",`+
		`"external":{"key":"`+xwingResource+`","service_account":"$cred:sa"}}`)
	mustOK(t, "create", res)
	if out["warning"] != nil {
		t.Errorf("a post-quantum key warns: %v", out["warning"])
	}

	encrypt := func(extra string) string {
		t.Helper()
		out, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"inbox","plaintext":"iban"`+extra+`}`)
		mustOK(t, "encrypt "+extra, res)
		return out["ciphertext"].(string)
	}
	envelope, raw, jwe := encrypt(`,"context":"acct:9"`), encrypt(`,"context":"acct:9","format":"raw"`), encrypt(`,"format":"jwe"`)
	if !strings.HasPrefix(envelope, "lcx1:kt:inbox:1:") || strings.Count(jwe, ".") != 4 {
		t.Errorf("envelope %.30s, jwe %.30s", envelope, jwe)
	}
	if f.decaps != 0 {
		t.Errorf("encrypting decapsulated %d times", f.decaps)
	}
	forms := map[string]struct{ in, context string }{
		"envelope": {`"ciphertext":"` + envelope + `"`, `,"context":"acct:9"`},
		"raw":      {`"key":"inbox","ciphertext":"` + raw + `"`, `,"context":"acct:9"`},
		"jwe":      {`"key":"inbox","ciphertext":"` + jwe + `"`, ``},
	}
	f.rotate() // the raw form names no version, so both are tried
	for name, tc := range forms {
		out, res := cryptoExec(t, c, ctx, `{"op":"decrypt",`+tc.in+tc.context+`}`)
		mustOK(t, "decrypt "+name, res)
		if out["plaintext"] != "iban" || out["key_version"] != 1.0 {
			t.Errorf("%s = %v", name, out)
		}
		out, res = cryptoExec(t, c, ctx, `{"op":"rewrap",`+tc.in+tc.context+`}`)
		mustOK(t, "rewrap "+name, res)
		if out["from_version"] != 1.0 || out["key_version"] != 2.0 {
			t.Errorf("rewrap %s = %v", name, out)
		}
		moved := out["ciphertext"].(string)
		out, res = cryptoExec(t, c, ctx, `{"op":"decrypt","key":"inbox","ciphertext":"`+moved+`"`+tc.context+`}`)
		mustOK(t, "decrypt the rewrapped "+name, res)
		if out["plaintext"] != "iban" || out["key_version"] != 2.0 {
			t.Errorf("rewrapped %s = %v", name, out)
		}
	}

	for name, call := range map[string]string{
		"another context": `{"op":"decrypt","ciphertext":"` + envelope + `","context":"acct:10"}`,
		"another version": `{"op":"decrypt","ciphertext":"` + strings.Replace(envelope, ":1:", ":2:", 1) + `","context":"acct:9"}`,
		// Whoever made the ciphertext chose the version it names.
		"no such version":        `{"op":"decrypt","ciphertext":"` + strings.Replace(envelope, ":1:", ":99:", 1) + `","context":"acct:9"}`,
		"no such version in kid": `{"op":"decrypt","key":"inbox","ciphertext":"` + withKid(t, jwe, "inbox.v99") + `"}`,
		"cut short":              `{"op":"decrypt","key":"inbox","ciphertext":"` + base64.StdEncoding.EncodeToString(make([]byte, 100)) + `"}`,
	} {
		if _, res := cryptoExec(t, c, ctx, call); !res.IsError || !strings.Contains(res.Text, "did not decrypt") {
			t.Errorf("%s = %s, want \"did not decrypt\"", name, res.Text)
		}
	}
	if _, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"inbox","plaintext":"x","format":"jwe","context":"c"}`); !res.IsError {
		t.Error("a JWE took a context")
	}
	if _, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"inbox","plaintext":"x","format":"pem"}`); !res.IsError {
		t.Error("encrypt took an unknown format")
	}
	if _, res := cryptoExec(t, c, ctx, `{"op":"decrypt","key":"inbox","ciphertext":"`+jwe+`","context":"c"}`); !res.IsError || strings.Contains(res.Text, "did not decrypt") {
		t.Errorf("decrypt a JWE with a context = %s, want the context refused", res.Text)
	}
	// 400 is what a disabled key version answers.
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusBadRequest} {
		f.status = status
		if _, res := cryptoExec(t, c, ctx, `{"op":"decrypt","ciphertext":"`+envelope+`","context":"acct:9"}`); !res.IsError || strings.Contains(res.Text, "did not decrypt") {
			t.Errorf("a KMS that answers %d = %s, want it named, not a wrong ciphertext", status, res.Text)
		}
	}
	f.status = 0

	// The audit record names the version each call used.
	sink := &recSink{}
	c.Audit = sink
	encrypt("")
	_, res = cryptoExec(t, c, ctx, `{"op":"decrypt",`+forms["envelope"].in+forms["envelope"].context+`}`)
	mustOK(t, "decrypt", res)
	_, res = cryptoExec(t, c, ctx, `{"op":"rewrap",`+forms["envelope"].in+forms["envelope"].context+`}`)
	mustOK(t, "rewrap", res)
	var used []string
	for _, ev := range sink.events {
		used = append(used, fmt.Sprintf("%s %d %s", ev.CryptoOp, ev.CryptoVersion, ev.CryptoOutcome))
	}
	if got := strings.Join(used, ", "); got != "encrypt 2 ok, decrypt 1 ok, rewrap 2 ok" {
		t.Errorf("audit = %s", got)
	}

	// The published JWK is one anyone can encrypt to, and a later rotation does
	// not strand what they made, though their token need not name a version.
	out, res = cryptoExec(t, c, ctx, `{"op":"public_key","key":"inbox"}`)
	mustOK(t, "public_key", res)
	delete(out["jwk"].(map[string]any), "kid")
	jwk, _ := json.Marshal(out["jwk"])
	call, _ := json.Marshal(map[string]any{"op": "encrypt", "public_key": string(jwk), "plaintext": "from outside"})
	out, res = cryptoExec(t, c, ctx, string(call))
	mustOK(t, "encrypt to the public key", res)
	f.rotate()
	out, res = cryptoExec(t, c, ctx, `{"op":"decrypt","key":"inbox","ciphertext":"`+out["ciphertext"].(string)+`"}`)
	mustOK(t, "decrypt a stranger's", res)
	if out["plaintext"] != "from outside" {
		t.Errorf("a stranger's JWE = %v", out)
	}
}

// withKid is a JWE with its header's kid replaced.
func withKid(t *testing.T, tok, kid string) string {
	t.Helper()
	head, rest, _ := strings.Cut(tok, ".")
	raw, err := base64.RawURLEncoding.DecodeString(head)
	var h map[string]any
	if err != nil || json.Unmarshal(raw, &h) != nil {
		t.Fatalf("header %q", head)
	}
	h["kid"] = kid
	raw, _ = json.Marshal(h)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + rest
}

// An ml-dsa key in Transit signs raw and as a JWS, and a key outside the KMS
// checks both by the public key alone.
func TestCryptoKMS_AnMLDSAKeySignsAndVerifies(t *testing.T) {
	c, cd, ctx, f, addr := kmsFixture(t, "tenant")
	k, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	f.keys["pq"] = &transitKey{typ: "ml-dsa", ml: k, latest: 1, minDecr: 1}
	c.PostQuantum, cd.PostQuantum = config.PostQuantumRequire, config.PostQuantumRequire
	mustOK(t, "create", second(credExec(t, cd, ctx, vaultKeyBody("pq", "ml-dsa-65", addr, "pq"))))

	out, res := cryptoExec(t, c, ctx, `{"op":"public_key","key":"pq"}`)
	mustOK(t, "public_key", res)
	pub, _ := json.Marshal(out["pem"])
	out, res = cryptoExec(t, c, ctx, `{"op":"sign","key":"pq","data":"report"}`)
	mustOK(t, "sign", res)
	sig, _ := base64.StdEncoding.DecodeString(out["signature"].(string))
	if mldsa.Verify(k.PublicKey(), []byte("report"), sig, nil) != nil {
		t.Error("the raw signature is not pure ML-DSA")
	}
	for _, by := range []string{`"key":"pq"`, `"public_key":` + string(pub)} {
		out, res = cryptoExec(t, c, ctx, `{"op":"verify",`+by+`,"data":"report","signature":"`+base64.StdEncoding.EncodeToString(sig)+`"}`)
		mustOK(t, "verify", res)
		if out["valid"] != true {
			t.Errorf("verify by %.20s = %v", by, out)
		}
	}
	out, res = cryptoExec(t, c, ctx, `{"op":"sign","key":"pq","data":"{\"a\":1}","format":"jws"}`)
	mustOK(t, "sign jws", res)
	tok := out["signature"].(string)
	header, _ := base64.RawURLEncoding.DecodeString(strings.SplitN(tok, ".", 2)[0])
	if !bytes.Contains(header, []byte(`"alg":"ML-DSA-65"`)) {
		t.Errorf("header = %s", header)
	}
	for _, by := range []string{`"key":"pq"`, `"public_key":` + string(pub)} {
		out, res = cryptoExec(t, c, ctx, `{"op":"verify",`+by+`,"signature":"`+tok+`"}`)
		mustOK(t, "verify jws", res)
		if out["valid"] != true || out["payload"] != `{"a":1}` {
			t.Errorf("jws by %.20s = %v", by, out)
		}
	}
}

// The advice to replace an old key names a type the same KMS has, or says to
// let loomcycle hold the key when it has none.
func TestCryptoKMS_ReplacementAdviceFitsTheKMS(t *testing.T) {
	_, cd, ctx, _, addr := kmsFixture(t, "tenant")
	for _, tc := range []struct {
		typ, key string
		note     bool
	}{{"ecdsa-p256", "signer", false}, {"rsa-oaep-2048", "inbox", true}} {
		cd.PostQuantum = config.PostQuantumWarn
		out, res := credExec(t, cd, ctx, vaultKeyBody("w-"+tc.key, tc.typ, addr, tc.key))
		mustOK(t, "create "+tc.typ, res)
		if w, _ := out["warning"].(string); w == "" || strings.Contains(w, "without backend") != tc.note {
			t.Errorf("%s warning = %q, note wanted: %v", tc.typ, w, tc.note)
		}
		cd.PostQuantum = config.PostQuantumRequire
		if _, res := credExec(t, cd, ctx, vaultKeyBody("r-"+tc.key, tc.typ, addr, tc.key)); !res.IsError || strings.Contains(res.Error.Description, "without backend") != tc.note {
			t.Errorf("%s under require = %s %+v, note wanted: %v", tc.typ, res.Text, res.Error, tc.note)
		}
	}
	cd.PostQuantum = config.PostQuantumWarn
	for typ, want := range map[string]string{"mlkem768-x25519": "does not support", "mlkem1024-p384": "cannot be held in a KMS"} {
		if _, res := credExec(t, cd, ctx, vaultKeyBody("x", typ, addr, "orders")); !res.IsError || !strings.Contains(res.Text, want) {
			t.Errorf("%s in Vault = %s, want %q", typ, res.Text, want)
		}
	}
}
