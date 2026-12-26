package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/cryptoops"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func genKey(t *testing.T, cd *CredentialDef, ctx context.Context, scope, name, keyType string) map[string]any {
	t.Helper()
	out, res := credExec(t, cd, ctx, `{"op":"generate","scope":"`+scope+`","name":"`+name+`","key_type":"`+keyType+`"}`)
	mustOK(t, "generate "+name, res)
	return out
}

func quoted(s string) string { b, _ := json.Marshal(s); return string(b) }

// A hybrid key seals an envelope by default, bound to its context, and also a
// JWE; a stranger with its public JWK can encrypt to it.
func TestCrypto_HybridKeySealsAnEnvelopeWithContextAndAJWE(t *testing.T) {
	for _, kt := range []string{"mlkem768-x25519", "mlkem1024-p384"} {
		c, cd, ctx := cryptoFixture(t, "tenant")
		if out := genKey(t, cd, ctx, "tenant", "vault", kt); out["warning"] != nil || out["quantum_vulnerable"] != nil {
			t.Errorf("%s: a warning on a post-quantum key: %v", kt, out)
		}
		out, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"vault","plaintext":"card","context":"rec:1"}`)
		mustOK(t, "encrypt", res)
		ct := out["ciphertext"].(string)
		if !strings.HasPrefix(ct, "lcx1:kt:vault:1:") {
			t.Fatalf("%s: %.40s, want an envelope", kt, ct)
		}
		out, res = cryptoExec(t, c, ctx, `{"op":"decrypt","ciphertext":"`+ct+`","context":"rec:1"}`)
		mustOK(t, "decrypt", res)
		if out["plaintext"] != "card" {
			t.Errorf("decrypt = %v", out)
		}
		if _, res := cryptoExec(t, c, ctx, `{"op":"decrypt","ciphertext":"`+ct+`","context":"rec:2"}`); !res.IsError || !strings.Contains(res.Text, "did not decrypt") {
			t.Errorf("%s: another context: %s", kt, res.Text)
		}

		// Rotation: the old envelope opens, and rewrap moves it.
		_, res = credExec(t, cd, ctx, `{"op":"rotate","scope":"tenant","name":"vault"}`)
		mustOK(t, "rotate", res)
		out, res = cryptoExec(t, c, ctx, `{"op":"rewrap","ciphertext":"`+ct+`","context":"rec:1"}`)
		mustOK(t, "rewrap", res)
		if !strings.HasPrefix(out["ciphertext"].(string), "lcx1:kt:vault:2:") {
			t.Errorf("rewrap = %.40v", out["ciphertext"])
		}

		out, res = cryptoExec(t, c, ctx, `{"op":"public_key","key":"vault"}`)
		mustOK(t, "public_key", res)
		jwk := out["jwk"].(map[string]any)
		if out["pem"] != nil || jwk["kty"] != "AKP" || jwk["use"] != "enc" || jwk["kid"] != "vault.v2" || !strings.HasPrefix(jwk["alg"].(string), "HPKE-") {
			t.Errorf("%s: public_key = pem %v, jwk alg %v kty %v", kt, out["pem"], jwk["alg"], jwk["kty"])
		}
		jb, _ := json.Marshal(jwk)
		noScope := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Crypto = tools.CryptoPolicyValue{} })
		out, res = cryptoExec(t, c, noScope, `{"op":"encrypt","public_key":`+quoted(string(jb))+`,"plaintext":"from a stranger"}`)
		mustOK(t, "encrypt to the public key", res)
		tok := out["ciphertext"].(string)
		if out["format"] != "jwe" || !cryptoops.IsJWE(tok) {
			t.Errorf("format = %v", out["format"])
		}
		out, res = cryptoExec(t, c, ctx, `{"op":"decrypt","key":"vault","ciphertext":"`+tok+`"}`)
		mustOK(t, "decrypt the stranger's", res)
		if out["plaintext"] != "from a stranger" {
			t.Errorf("decrypt = %v", out)
		}
		out, res = cryptoExec(t, c, ctx, `{"op":"encrypt","key":"vault","plaintext":"x","format":"jwe"}`)
		mustOK(t, "encrypt as jwe", res)
		if cryptoops.JWEKid(out["ciphertext"].(string)) != "vault.v2" {
			t.Error("the JWE does not name its key version")
		}
	}
}

// rewrap with to_key moves data off an old key: every old recipient type and a
// symmetric key, without the plaintext in the result.
func TestCrypto_RewrapToKeyMovesDataToAnotherKey(t *testing.T) {
	c, cd, ctx := cryptoFixture(t, "tenant")
	genKey(t, cd, ctx, "tenant", "new", "mlkem768-x25519")
	for _, kt := range []string{"x25519", "rsa-oaep-2048", "aes-256-gcm"} {
		old := "old-" + kt
		genKey(t, cd, ctx, "tenant", old, kt)
		ctxArg := ""
		if kt == "aes-256-gcm" {
			ctxArg = `,"context":"rec:1"`
		}
		out, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"`+old+`","plaintext":"the secret"`+ctxArg+`}`)
		mustOK(t, "encrypt", res)
		out, res = cryptoExec(t, c, ctx, `{"op":"rewrap","key":"`+old+`","ciphertext":"`+out["ciphertext"].(string)+`","context":"rec:1","to_key":"new"}`)
		mustOK(t, "rewrap "+kt, res)
		if strings.Contains(res.Text, "the secret") || out["plaintext"] != nil {
			t.Errorf("%s: the plaintext is in the result", kt)
		}
		ct := out["ciphertext"].(string)
		if !strings.HasPrefix(ct, "lcx1:kt:new:1:") || out["from_key"] != old || out["from_version"] != 1.0 || out["key"] != "new" {
			t.Errorf("%s: rewrap = %v from %v v%v", kt, out["key"], out["from_key"], out["from_version"])
		}
		// The context binds the new ciphertext, for a JWE (which had none) too.
		if _, res := cryptoExec(t, c, ctx, `{"op":"decrypt","ciphertext":"`+ct+`"}`); !res.IsError {
			t.Errorf("%s: opened without its context", kt)
		}
		out, res = cryptoExec(t, c, ctx, `{"op":"decrypt","ciphertext":"`+ct+`","context":"rec:1"}`)
		mustOK(t, "decrypt "+kt, res)
		if out["plaintext"] != "the secret" {
			t.Errorf("%s: decrypt = %v", kt, out)
		}
	}
	// An x25519 or RSA key now also rewraps to its own current version.
	out, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"old-x25519","plaintext":"again"}`)
	mustOK(t, "encrypt", res)
	_, res = credExec(t, cd, ctx, `{"op":"rotate","scope":"tenant","name":"old-x25519"}`)
	mustOK(t, "rotate", res)
	out, res = cryptoExec(t, c, ctx, `{"op":"rewrap","key":"old-x25519","ciphertext":"`+out["ciphertext"].(string)+`"}`)
	mustOK(t, "rewrap in place", res)
	if out["from_version"] != 1.0 || out["key_version"] != 2.0 || out["format"] != "jwe" {
		t.Errorf("rewrap in place = %v", out)
	}
}

func TestCrypto_RewrapToKeyNeedsBothKeys(t *testing.T) {
	c, cd, ctx := cryptoFixture(t, "tenant", "user")
	genKey(t, cd, ctx, "tenant", "old", "x25519")
	genKey(t, cd, ctx, "user", "mine", "mlkem768-x25519")
	genKey(t, cd, ctx, "tenant", "signer", "ed25519")
	out, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"old","plaintext":"the secret"}`)
	mustOK(t, "encrypt", res)
	call := `{"op":"rewrap","key":"old","ciphertext":"` + out["ciphertext"].(string) + `","to_key":"%"}`
	to := func(name string) string { return strings.Replace(call, "%", name, 1) }
	sink := &recSink{}
	c.Audit = sink
	only := func(scope string) context.Context {
		return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Crypto = tools.CryptoPolicyValue{Scopes: []string{scope}} })
	}
	for name, tc := range map[string]struct {
		ctx  context.Context
		body string
	}{
		"only the old key's scope":  {only("tenant"), to("mine")},
		"only the new key's scope":  {only("user"), to("mine")},
		"a key that cannot encrypt": {ctx, to("signer")},
		"no such key":               {ctx, to("nope")},
		"to_key on decrypt":         {ctx, strings.Replace(to("mine"), `"rewrap"`, `"decrypt"`, 1)},
		"to_key_scope alone":        {ctx, `{"op":"rewrap","key":"old","ciphertext":"x","to_key_scope":"user"}`},
	} {
		if _, res := cryptoExec(t, c, tc.ctx, tc.body); !res.IsError || strings.Contains(res.Text, "the secret") {
			t.Errorf("%s: %s, want a refusal", name, res.Text)
		}
	}
	// A refused to_key is named in the audit log, and a key that did open its
	// ciphertext is not recorded as refused because the other one was.
	for body, want := range map[string]string{
		to("nope"):   "rewrap old refused,rewrap_to nope refused",
		to("signer"): "rewrap old refused,rewrap_to signer refused",
		strings.Replace(to("old"), `"to_key"`, `"context":"c","to_key"`, 1): "rewrap old ok,rewrap_to old refused",
	} {
		sink.events = nil
		cryptoExec(t, c, ctx, body)
		var got []string
		for _, ev := range sink.events {
			got = append(got, ev.CryptoOp+" "+ev.TargetName+" "+ev.CryptoOutcome)
		}
		sort.Strings(got)
		if strings.Join(got, ",") != want {
			t.Errorf("audit = %v, want %s", got, want)
		}
	}
	sink.events = nil
	_, res = cryptoExec(t, c, ctx, to("mine"))
	mustOK(t, "rewrap with both", res)
	if len(sink.events) != 2 {
		t.Fatalf("%d audit events, want one per key", len(sink.events))
	}
	names := map[string]string{}
	for _, ev := range sink.events {
		names[ev.CryptoOp] = ev.TargetName + "/" + ev.CryptoScope
		if b, _ := json.Marshal(ev); strings.Contains(string(b), "the secret") || strings.Contains(string(b), "dGhlIHNlY3JldA") {
			t.Error("the audit record carries the plaintext")
		}
	}
	if names["rewrap"] != "old/tenant" || names["rewrap_to"] != "mine/user" {
		t.Errorf("audit = %v", names)
	}
}

type recSink struct{ events []audit.Event }

func (r *recSink) Record(ev audit.Event) error { r.events = append(r.events, ev); return nil }

func TestPostQuantumPolicy_WarnAllowRequire(t *testing.T) {
	c, cd, ctx := cryptoFixture(t, "tenant")
	// The zero value warns.
	out := genKey(t, cd, ctx, "tenant", "rsa", "rsa-oaep-2048")
	if w, _ := out["warning"].(string); !strings.Contains(w, "mlkem768-x25519") || out["quantum_vulnerable"] != true {
		t.Errorf("generate rsa = %v", out)
	}
	if out := genKey(t, cd, ctx, "tenant", "sig", "ed25519"); !strings.Contains(out["warning"].(string), "ml-dsa-65") || out["quantum_vulnerable"] != true {
		t.Errorf("generate ed25519 = %v: want its replacement named", out)
	}
	genKey(t, cd, ctx, "tenant", "aes", "aes-256-gcm")
	genKey(t, cd, ctx, "tenant", "pq", "mlkem768-x25519")
	out, res := credExec(t, cd, ctx, `{"op":"list","scope":"tenant"}`)
	mustOK(t, "list", res)
	marked := map[string]bool{}
	for _, r := range out["credentials"].([]any) {
		m := r.(map[string]any)
		marked[m["name"].(string)] = m["quantum_vulnerable"] == true
	}
	if !marked["rsa"] || !marked["sig"] || marked["aes"] || marked["pq"] {
		t.Errorf("list marks %v", marked)
	}
	cd.PostQuantum = config.PostQuantumAllow
	if out := genKey(t, cd, ctx, "tenant", "x1", "x25519"); out["warning"] != nil {
		t.Errorf("allow warned: %v", out["warning"])
	}

	enc, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"rsa","plaintext":"kept"}`)
	mustOK(t, "encrypt", res)
	ct := enc["ciphertext"].(string)
	sig, res := cryptoExec(t, c, ctx, `{"op":"sign","key":"sig","data":"d"}`)
	mustOK(t, "sign", res)
	pub, res := cryptoExec(t, c, ctx, `{"op":"public_key","key":"x1"}`)
	mustOK(t, "public_key", res)

	c.PostQuantum, cd.PostQuantum = config.PostQuantumRequire, config.PostQuantumRequire
	for name, body := range map[string]string{
		"generate": `{"op":"generate","scope":"tenant","name":"n1","key_type":"x25519"}`,
		"create":   `{"op":"create","usage":"crypto","scope":"tenant","name":"n2","key_type":"x25519","key_encoding":"hex","value":"` + strings.Repeat("11", 32) + `"}`,
		"rotate":   `{"op":"rotate","scope":"tenant","name":"rsa"}`,
	} {
		if _, res := credExec(t, cd, ctx, body); !res.IsError || !strings.Contains(res.Text, "post-quantum") {
			t.Errorf("%s: %s, want a refusal", name, res.Text)
		}
	}
	for name, body := range map[string]string{
		"encrypt":             `{"op":"encrypt","key":"rsa","plaintext":"x"}`,
		"encrypt to a public": `{"op":"encrypt","public_key":` + quoted(pub["pem"].(string)) + `,"plaintext":"x"}`,
		"sign":                `{"op":"sign","key":"sig","data":"d"}`,
		"rewrap in place":     `{"op":"rewrap","key":"rsa","ciphertext":"` + ct + `"}`,
		"rewrap to an old":    `{"op":"rewrap","key":"rsa","ciphertext":"` + ct + `","to_key":"x1"}`,
	} {
		if _, res := cryptoExec(t, c, ctx, body); !res.IsError || !strings.Contains(res.Text, "post-quantum") {
			t.Errorf("%s: %s, want a refusal", name, res.Text)
		}
	}
	// What is there stays readable, and can move.
	for name, body := range map[string]string{
		"decrypt":       `{"op":"decrypt","key":"rsa","ciphertext":"` + ct + `"}`,
		"verify":        `{"op":"verify","key":"sig","data":"d","signature":"` + sig["signature"].(string) + `"}`,
		"rewrap to new": `{"op":"rewrap","key":"rsa","ciphertext":"` + ct + `","to_key":"pq"}`,
	} {
		_, res := cryptoExec(t, c, ctx, body)
		mustOK(t, name, res)
	}
	genKey(t, cd, ctx, "tenant", "aes2", "aes-256-gcm")
}

// A ciphertext made with an ordinary credential, or with a key a KMS holds,
// moves to a held key the same way. The other direction works too: to a key in
// the KMS.
func TestCrypto_RewrapToKeyFromACredentialAndAKMSKey(t *testing.T) {
	c, cd, ctx, f, addr := kmsFixture(t, "tenant")
	genKey(t, cd, ctx, "tenant", "new", "mlkem768-x25519")
	_, res := credExec(t, cd, ctx, `{"op":"create","scope":"tenant","name":"partner","value":"a-shared-secret-of-some-length"}`)
	mustOK(t, "create cred", res)
	mustOK(t, "create kms aes", second(credExec(t, cd, ctx, vaultKeyBody("k-aes", "aes-256-gcm", addr, "orders"))))
	mustOK(t, "create kms rsa", second(credExec(t, cd, ctx, vaultKeyBody("k-rsa", "rsa-oaep-2048", addr, "inbox"))))
	for name, tc := range map[string]struct{ key, context, rewrapKey string }{
		"cred":    {`"cred":"partner","key_type":"aes-256-gcm","derive":true`, `,"context":"rec:1"`, `"cred":"partner","key_type":"aes-256-gcm","derive":true`},
		"kms aes": {`"key":"k-aes"`, `,"context":"rec:1"`, `"key":"k-aes"`},
		"kms rsa": {`"key":"k-rsa"`, ``, `"key":"k-rsa"`},
	} {
		out, res := cryptoExec(t, c, ctx, `{"op":"encrypt",`+tc.key+`,"plaintext":"the secret"`+tc.context+`}`)
		mustOK(t, "encrypt "+name, res)
		out, res = cryptoExec(t, c, ctx, `{"op":"rewrap",`+tc.rewrapKey+`,"ciphertext":"`+out["ciphertext"].(string)+`","context":"rec:1","to_key":"new"}`)
		mustOK(t, "rewrap "+name, res)
		if strings.Contains(res.Text, "the secret") {
			t.Errorf("%s: the plaintext is in the result", name)
		}
		moved := out["ciphertext"].(string)
		out, res = cryptoExec(t, c, ctx, `{"op":"decrypt","ciphertext":"`+moved+`","context":"rec:1"}`)
		mustOK(t, "decrypt "+name, res)
		if out["plaintext"] != "the secret" || !strings.HasPrefix(moved, "lcx1:kt:new:") {
			t.Errorf("%s: %v from %.30s", name, out, moved)
		}
		out, res = cryptoExec(t, c, ctx, `{"op":"rewrap","ciphertext":"`+moved+`","context":"rec:1","to_key":"k-aes"}`)
		mustOK(t, "rewrap back "+name, res)
		if ct := out["ciphertext"].(string); !strings.HasPrefix(ct, "lcx1:kt:k-aes:") {
			t.Errorf("%s: moved into the KMS as %.30s", name, ct)
		}
	}

	// A KMS's RSA key rotates in place too, now that a recipient key rewraps.
	out, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"k-rsa","plaintext":"x"}`)
	mustOK(t, "encrypt", res)
	f.rotate("inbox")
	out, res = cryptoExec(t, c, ctx, `{"op":"rewrap","key":"k-rsa","ciphertext":"`+out["ciphertext"].(string)+`"}`)
	mustOK(t, "rewrap in place", res)
	if out["from_version"] != 1.0 || out["key_version"] != 2.0 {
		t.Errorf("rewrap in place = %v", out)
	}
}

func TestCryptoKMS_APostQuantumTypeIsRefusedByName(t *testing.T) {
	_, cd, ctx, _, addr := kmsFixture(t, "tenant")
	for _, kt := range []string{"mlkem768-x25519", "ml-dsa-65"} {
		_, res := credExec(t, cd, ctx, vaultKeyBody("x", kt, addr, "orders"))
		if !res.IsError || !strings.Contains(res.Text, "cannot be held in a KMS") {
			t.Errorf("%s: %s, want a refusal naming the type", kt, res.Text)
		}
	}

	cd.PostQuantum = config.PostQuantumRequire
	if _, res := credExec(t, cd, ctx, vaultKeyBody("y", "rsa-oaep-2048", addr, "inbox")); !res.IsError || !strings.Contains(res.Text, "post-quantum") || !strings.Contains(res.Error.Description, "without backend") {
		t.Errorf("a KMS's RSA key under require: %s", res.Text)
	}
}

// OpenSSL's default ML-DSA file is refused with the way to convert it.
func TestCredentialDef_AnMLDSAImportSaysWhatItTakes(t *testing.T) {
	_, cd, ctx := signCtx(t, t.TempDir(), "tenant")
	_, res := credExec(t, cd, ctx, `{"op":"create","usage":"crypto","scope":"tenant","name":"x","key_type":"ml-dsa-65","value":"-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----"}`)
	if !res.IsError || !strings.Contains(res.Error.Description, "output_formats=seed-only") {
		t.Errorf("import: %s %+v", res.Text, res.Error)
	}
}

// Whatever encrypt writes at the size cap, decrypt and rewrap read back, from
// a file as from the call itself.
func TestCrypto_ACiphertextAtTheCapIsReadBack(t *testing.T) {
	root := t.TempDir()
	c, cd, ctx := signCtx(t, root, "tenant")
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Tools = append(rp.Tools, "Read", "Write")
	})
	c.MaxBytes = 4096
	want := bytes.Repeat([]byte("x"), c.MaxBytes)
	if err := os.WriteFile(filepath.Join(root, "in"), want, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, kt := range []string{"aes-256-gcm", "mlkem768-x25519", "mlkem1024-p384"} {
		genKey(t, cd, ctx, "tenant", kt, kt)
		for _, format := range []string{"envelope", "raw", "jwe"} {
			for _, body := range []string{
				`{"op":"encrypt","key":"` + kt + `","format":"` + format + `","from":"volume:in","to":"volume:ct"}`,
				`{"op":"decrypt","key":"` + kt + `","format":"` + format + `","from":"volume:ct","to":"volume:out"}`,
			} {
				if _, res := cryptoExec(t, c, ctx, body); res.IsError {
					t.Fatalf("%s: %s", body, res.Text)
				}
			}
			if got, err := os.ReadFile(filepath.Join(root, "out")); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s %s: read back %d bytes, %v", kt, format, len(got), err)
			}
			if err := os.Remove(filepath.Join(root, "out")); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// An ML-DSA key signs raw and as a JWS under require, and whoever has its
// public half, as PEM or JWK, verifies both without holding a key.
func TestCrypto_MLDSAKeySignsUnderRequire(t *testing.T) {
	c, cd, ctx := cryptoFixture(t, "tenant")
	c.PostQuantum, cd.PostQuantum = config.PostQuantumRequire, config.PostQuantumRequire
	_, _, noScope := cryptoFixture(t)
	for _, kt := range []string{"ml-dsa-44", "ml-dsa-65", "ml-dsa-87"} {
		if out := genKey(t, cd, ctx, "tenant", "s", kt); out["warning"] != nil || out["quantum_vulnerable"] != nil {
			t.Errorf("%s: a warning on a post-quantum key: %v", kt, out)
		}
		pub, res := cryptoExec(t, c, ctx, `{"op":"public_key","key":"s"}`)
		mustOK(t, "public_key", res)
		jwk := pub["jwk"].(map[string]any)
		if jwk["kty"] != "AKP" || jwk["use"] != "sig" || jwk["alg"] != strings.ToUpper(kt) || jwk["kid"] != "s.v1" {
			t.Errorf("%s: jwk alg %v use %v kid %v", kt, jwk["alg"], jwk["use"], jwk["kid"])
		}
		jwkText, _ := json.Marshal(jwk)
		for _, format := range []string{"raw", "jws"} {
			out, res := cryptoExec(t, c, ctx, `{"op":"sign","key":"s","data":"report","format":"`+format+`"}`)
			mustOK(t, "sign", res)
			sig, data := out["signature"].(string), `"data":"report",`
			if format == "jws" {
				data = ""
			}
			for who, key := range map[string]string{"held": `"key":"s"`, "pem": `"public_key":` + quoted(pub["pem"].(string)), "jwk": `"public_key":` + quoted(string(jwkText))} {
				vctx := ctx
				if who != "held" {
					vctx = noScope
				}
				got, res := cryptoExec(t, c, vctx, `{"op":"verify",`+data+key+`,"signature":"`+sig+`"}`)
				mustOK(t, "verify", res)
				if got["valid"] != true || (format == "jws" && got["payload"] != "report") {
					t.Errorf("%s %s with the %s key: %v", kt, format, who, got)
				}
			}
			if format == "raw" {
				if got, _ := cryptoExec(t, c, ctx, `{"op":"verify","data":"rep0rt","key":"s","signature":"`+sig+`"}`); got["valid"] != false {
					t.Errorf("%s: other data verifies", kt)
				}
			}
		}
		if _, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"s","plaintext":"x"}`); !res.IsError {
			t.Errorf("%s: a signing key encrypts", kt)
		}
		for _, body := range []string{`{"op":"set_min_version","scope":"tenant","name":"s","min_version":2}`, `{"op":"delete","scope":"tenant","name":"s"}`} {
			_, res := credExec(t, cd, ctx, body)
			mustOK(t, body, res)
		}
	}
}
