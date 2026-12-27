package builtin

import (
	"crypto/mlkem"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// An ML-KEM key in AWS KMS works as a hybrid one does, under the strictest
// policy, and AWS sees neither the data nor its context.
func TestCryptoKMS_AnAWSMLKEMKeyEncryptsAndDecrypts(t *testing.T) {
	c, cd, ctx, _, _ := kmsFixture(t, "tenant")
	dk, err := mlkem.GenerateKey768()
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	var sent strings.Builder
	state := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		raw, _ := json.Marshal(in)
		sent.Write(raw)
		reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "TrentService.")
		calls = append(calls, op)
		// AWS's table of key states: a disabled key still gives its public half.
		if state == "PendingDeletion" || state == "Disabled" && op == "Decapsulate" {
			w.WriteHeader(http.StatusBadRequest)
			reply(map[string]string{"__type": map[string]string{"Disabled": "DisabledException", "PendingDeletion": "KMSInvalidStateException"}[state]})
			return
		}
		switch op {
		case "DescribeKey":
			reply(map[string]any{"KeyMetadata": map[string]any{"KeySpec": "ML_KEM_768", "KeyUsage": "ENCAPSULATE_DECAPSULATE", "KeyState": "Enabled", "Enabled": true}})
		case "GetPublicKey":
			pub := dk.EncapsulationKey().Bytes()
			der, _ := asn1.Marshal(struct {
				Algorithm pkix.AlgorithmIdentifier
				Key       asn1.BitString
			}{pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 4, 2}}, asn1.BitString{Bytes: pub, BitLength: 8 * len(pub)}})
			reply(map[string]string{"KeyId": "arn:k", "PublicKey": base64.StdEncoding.EncodeToString(der)})
		case "Decapsulate":
			ct, _ := in["SharedSecretCiphertextBlob"].(string)
			enc, _ := base64.StdEncoding.DecodeString(ct)
			secret, err := dk.Decapsulate(enc)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				reply(map[string]string{"__type": "InvalidCiphertextException"})
				return
			}
			reply(map[string]string{"KeyId": "arn:k", "SharedSecret": base64.StdEncoding.EncodeToString(secret)})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	c.KMS.AWSEndpoint = srv.URL
	for _, name := range []string{"akid", "sak"} {
		mustOK(t, "store "+name, second(credExec(t, cd, ctx, `{"op":"create","scope":"tenant","name":"`+name+`","value":"v-`+name+`"}`)))
	}
	c.PostQuantum, cd.PostQuantum = config.PostQuantumRequire, config.PostQuantumRequire
	external := `"backend":"aws_kms","external":{"region":"eu-west-1","key_id":"k","access_key_id":"$cred:akid","secret_access_key":"$cred:sak"}`
	out, res := credExec(t, cd, ctx, `{"op":"create","usage":"crypto","scope":"tenant","name":"inbox","key_type":"mlkem768",`+external+`}`)
	mustOK(t, "create", res)
	if out["warning"] != nil || out["quantum_vulnerable"] == true {
		t.Errorf("a post-quantum key is marked: %v", out)
	}

	for format, context := range map[string]string{"envelope": `,"context":"acct:9"`, "raw": `,"context":"acct:9"`, "jwe": ""} {
		calls = nil
		out, res := cryptoExec(t, c, ctx, `{"op":"encrypt","key":"inbox","plaintext":"iban-1","format":"`+format+`"`+context+`}`)
		mustOK(t, "encrypt "+format, res)
		if strings.Join(calls, ",") != "GetPublicKey" {
			t.Errorf("encrypting called %v", calls)
		}
		ct := out["ciphertext"].(string)
		for _, op := range []string{"decrypt", "rewrap"} {
			out, res = cryptoExec(t, c, ctx, `{"op":"`+op+`","key":"inbox","ciphertext":"`+ct+`"`+context+`}`)
			mustOK(t, op+" "+format, res)
			if op == "rewrap" {
				_, res = cryptoExec(t, c, ctx, `{"op":"decrypt","key":"inbox","ciphertext":"`+out["ciphertext"].(string)+`"`+context+`}`)
				mustOK(t, "decrypt the rewrapped "+format, res)
			} else if out["plaintext"] != "iban-1" {
				t.Errorf("%s = %v", format, out)
			}
		}
		if format != "envelope" {
			continue
		}
		for name, call := range map[string]string{
			"another context": `{"op":"decrypt","ciphertext":"` + ct + `","context":"acct:10"}`,
			"another version": `{"op":"decrypt","ciphertext":"` + strings.Replace(ct, ":0:", ":7:", 1) + `","context":"acct:9"}`,
			"cut short":       `{"op":"decrypt","key":"inbox","ciphertext":"AAAA"}`,
		} {
			if _, res := cryptoExec(t, c, ctx, call); !res.IsError || !strings.Contains(res.Text, "did not decrypt") {
				t.Errorf("%s = %s, want \"did not decrypt\"", name, res.Text)
			}
		}
		dec, enc := `{"op":"decrypt","ciphertext":"`+ct+`","context":"acct:9"}`, `{"op":"encrypt","key":"inbox","plaintext":"x"}`
		for _, tc := range []struct{ state, call string }{{"Disabled", dec}, {"PendingDeletion", dec}, {"PendingDeletion", enc}} {
			state = tc.state
			if _, res := cryptoExec(t, c, ctx, tc.call); !res.IsError || strings.Contains(res.Text, "did not decrypt") {
				t.Errorf("%s, %.30s = %s, want AWS's refusal", tc.state, tc.call, res.Text)
			}
		}
		state = ""
	}
	if s := sent.String(); strings.Contains(s, "iban") || strings.Contains(s, "acct") || strings.Contains(s, base64.StdEncoding.EncodeToString([]byte("iban-1"))) {
		t.Error("AWS was sent the data or its context")
	}

	// Data moves to it from another key, and away again.
	mustOK(t, "generate", second(credExec(t, cd, ctx, `{"op":"generate","scope":"tenant","name":"local","key_type":"mlkem768-x25519"}`)))
	out, res = cryptoExec(t, c, ctx, `{"op":"encrypt","key":"local","plaintext":"moved"}`)
	mustOK(t, "encrypt under the local key", res)
	for _, to := range []string{"inbox", "local"} {
		out, res = cryptoExec(t, c, ctx, `{"op":"rewrap","to_key":"`+to+`","ciphertext":"`+out["ciphertext"].(string)+`"}`)
		mustOK(t, "rewrap to "+to, res)
		dec, res := cryptoExec(t, c, ctx, `{"op":"decrypt","ciphertext":"`+out["ciphertext"].(string)+`"}`)
		mustOK(t, "decrypt under "+to, res)
		if dec["plaintext"] != "moved" {
			t.Errorf("moved to %s = %v", to, dec)
		}
	}

	out, res = cryptoExec(t, c, ctx, `{"op":"public_key","key":"inbox"}`)
	mustOK(t, "public_key", res)
	if jwk := out["jwk"].(map[string]any); jwk["alg"] != "HPKE-12" || jwk["use"] != "enc" || out["pem"] != nil {
		t.Errorf("public_key = %v", out)
	}
}

// ML-KEM alone is for AWS KMS and nothing else.
func TestCryptoKMS_MLKEMAloneIsOnlyForAWS(t *testing.T) {
	c, cd, ctx, _, addr := kmsFixture(t, "tenant")
	value := base64.StdEncoding.EncodeToString(make([]byte, 64))
	for name, body := range map[string]string{
		"generate": `{"op":"generate","scope":"tenant","name":"x","key_type":"mlkem768"}`,
		"import":   `{"op":"create","usage":"crypto","scope":"tenant","name":"x","key_type":"mlkem768","value":"` + value + `"}`,
	} {
		if _, res := credExec(t, cd, ctx, body); !res.IsError || !strings.Contains(res.Text, "AWS KMS") {
			t.Errorf("%s = %s, want it refused with the reason", name, res.Text)
		}
	}
	if _, res := credExec(t, cd, ctx, vaultKeyBody("x", "mlkem768", addr, "orders")); !res.IsError || !strings.Contains(res.Text, "does not support") {
		t.Errorf("in Vault = %s", res.Text)
	}
	mustOK(t, "store a credential", second(credExec(t, cd, ctx, `{"op":"create","scope":"tenant","name":"plain","value":"`+value+`"}`)))
	if _, res := cryptoExec(t, c, ctx, `{"op":"encrypt","cred":"plain","key_type":"mlkem768","plaintext":"x"}`); !res.IsError || !strings.Contains(res.Text, "AWS KMS") {
		t.Errorf("a credential as the key = %s", res.Text)
	}
	if n := kmsReplacementNote("aws_kms", "rsa-oaep-2048"); !strings.Contains(n, "use mlkem768,") || !strings.Contains(n, "without backend") {
		t.Errorf("the advice for an RSA key in AWS = %q", n)
	}
	if n := kmsReplacementNote("vault", "rsa-oaep-2048"); strings.Contains(n, "mlkem768,") {
		t.Errorf("the advice for one in Vault = %q", n)
	}
}
