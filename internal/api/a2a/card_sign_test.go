package a2a

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2aclient/agentcard"
	"github.com/a2aproject/a2a-go/v2/a2acrypto"

	"github.com/denn-gubsky/loomcycle/internal/a2a/sign"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// ecKeyPEM generates a fresh P-256 key and returns it plus its PKCS#8 PEM
// encoding, the shape the signing-key env var holds.
func ecKeyPEM(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// TestSignCardIfConfigured_AllowlistedKeySignsAndVerifies asserts that a
// card whose sign_with_key_env names an ALLOWLISTED var holding a usable
// key is served SIGNED, and the signature verifies via the self-contained
// (embedded-jwk) path the outbound client uses.
func TestSignCardIfConfigured_AllowlistedKeySignsAndVerifies(t *testing.T) {
	key, pemStr := ecKeyPEM(t)
	const envName = "LOOMCYCLE_A2A_SIGNING_KEY"
	t.Setenv(envName, pemStr)

	generated := buildAgentCard(fixtureCard(), "https://agents.example", "", false, true)
	cardCfg := fixtureCard()
	cardCfg.SignWithKeyEnv = envName
	allowlist := map[string]bool{envName: true}

	var logs bytes.Buffer
	signCardIfConfigured(generated, cardCfg, allowlist, captureLogger(&logs))
	traced := logLines(logs.String())

	if len(generated.Signatures) != 2 {
		t.Fatalf("card has %d signatures, want 2 (both ES256 forms)", len(generated.Signatures))
	}
	if err := sign.VerifyCardSelfContained(generated); err != nil {
		t.Fatalf("served signature does not verify: %v", err)
	}
	// Sanity: the signature really is from this key (self-contained verify
	// already proves tamper-evidence; this proves key provenance).
	if err := sign.VerifyCard(generated, &key.PublicKey); err != nil {
		t.Fatalf("served signature does not verify against the signing key: %v", err)
	}
	if len(traced) != 0 {
		t.Errorf("happy-path signing emitted unexpected trace lines: %v", traced)
	}
}

// A PEM with an ML-DSA-65 key beside the P-256 one serves a card with a
// post-quantum signature after the two ES256 ones, all good.
func TestSignCardIfConfigured_AnMLDSAKeyBesideAddsItsSignature(t *testing.T) {
	_, pemStr := ecKeyPEM(t)
	ml, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(ml)
	if err != nil {
		t.Fatal(err)
	}
	const envName = "LOOMCYCLE_A2A_SIGNING_KEY"
	t.Setenv(envName, pemStr+string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})))
	generated := buildAgentCard(fixtureCard(), "https://agents.example", "", false, true)
	cardCfg := fixtureCard()
	cardCfg.SignWithKeyEnv = envName
	var logs bytes.Buffer
	signCardIfConfigured(generated, cardCfg, map[string]bool{envName: true}, captureLogger(&logs))
	if len(generated.Signatures) != 3 || logs.Len() != 0 {
		t.Fatalf("%d signatures, log %q; want 3 and no log", len(generated.Signatures), logs.String())
	}
	if err := sign.VerifyCardSelfContained(generated); err != nil {
		t.Fatal(err)
	}
}

// TestSignCardIfConfigured_UnallowlistedKeyServesUnsignedWithTrace asserts
// the trust-boundary floor: a sign_with_key_env naming a var NOT on the
// operator allowlist leaves the card unsigned and emits a tracing line —
// serving never fails, and a substrate-authored card cannot exfiltrate an
// arbitrary env var into a signature.
func TestSignCardIfConfigured_UnallowlistedKeyServesUnsignedWithTrace(t *testing.T) {
	_, pemStr := ecKeyPEM(t)
	const envName = "SOME_OTHER_KEY"
	t.Setenv(envName, pemStr)

	generated := buildAgentCard(fixtureCard(), "https://agents.example", "", false, true)
	cardCfg := fixtureCard()
	cardCfg.SignWithKeyEnv = envName
	allowlist := map[string]bool{} // envName NOT allowlisted

	var logs bytes.Buffer
	signCardIfConfigured(generated, cardCfg, allowlist, captureLogger(&logs))
	traced := logLines(logs.String())

	if len(generated.Signatures) != 0 {
		t.Fatalf("card was signed despite the key env not being allowlisted")
	}
	if len(traced) != 1 || !strings.Contains(traced[0], "not in allowlist") {
		t.Fatalf("trace = %v, want one 'not in allowlist' line", traced)
	}
	assertSignTraceLine(t, traced[0], envName, strings.Split(pemStr, "\n")[1])
}

// TestSignCardIfConfigured_UnsetEnvServesUnsignedWithTrace asserts an
// allowlisted-but-unset key var leaves the card unsigned + traced rather
// than failing.
func TestSignCardIfConfigured_UnsetEnvServesUnsignedWithTrace(t *testing.T) {
	const envName = "LOOMCYCLE_A2A_SIGNING_KEY"
	t.Setenv(envName, "") // allowlisted but empty

	generated := buildAgentCard(fixtureCard(), "https://agents.example", "", false, true)
	cardCfg := fixtureCard()
	cardCfg.SignWithKeyEnv = envName
	allowlist := map[string]bool{envName: true}

	var logs bytes.Buffer
	signCardIfConfigured(generated, cardCfg, allowlist, captureLogger(&logs))
	traced := logLines(logs.String())

	if len(generated.Signatures) != 0 {
		t.Fatalf("card was signed despite the key env being unset")
	}
	if len(traced) != 1 || !strings.Contains(traced[0], "unset") {
		t.Fatalf("trace = %v, want one 'unset' line", traced)
	}
	assertSignTraceLine(t, traced[0], envName, "")
}

// TestSignCardIfConfigured_NoKeyConfiguredServesUnsignedSilently asserts a
// card with no sign_with_key_env is served unsigned with NO trace line
// (unsigned by design is not a warnable condition).
func TestSignCardIfConfigured_NoKeyConfiguredServesUnsignedSilently(t *testing.T) {
	generated := buildAgentCard(fixtureCard(), "https://agents.example", "", false, true)
	cardCfg := fixtureCard() // SignWithKeyEnv == ""

	var logs bytes.Buffer
	signCardIfConfigured(generated, cardCfg, map[string]bool{}, captureLogger(&logs))
	traced := logLines(logs.String())

	if len(generated.Signatures) != 0 {
		t.Fatalf("card was signed with no key configured")
	}
	if len(traced) != 0 {
		t.Errorf("unsigned-by-design should be silent; got trace %v", traced)
	}
}

// TestSignCardIfConfigured_MalformedKeyServesUnsignedWithTrace asserts a
// malformed key env value is tolerated: card served unsigned + traced,
// never a 500.
func TestSignCardIfConfigured_MalformedKeyServesUnsignedWithTrace(t *testing.T) {
	const envName = "LOOMCYCLE_A2A_SIGNING_KEY"
	const badPEM = "-----BEGIN PRIVATE KEY-----\nnot a key\n-----END PRIVATE KEY-----"
	t.Setenv(envName, badPEM)

	generated := buildAgentCard(fixtureCard(), "https://agents.example", "", false, true)
	cardCfg := fixtureCard()
	cardCfg.SignWithKeyEnv = envName

	var logs bytes.Buffer
	signCardIfConfigured(generated, cardCfg, map[string]bool{envName: true}, captureLogger(&logs))
	traced := logLines(logs.String())

	if len(generated.Signatures) != 0 {
		t.Fatalf("card was signed with a malformed key")
	}
	if len(traced) != 1 || !strings.Contains(traced[0], "failed to parse") {
		t.Fatalf("trace = %v, want one 'failed to parse' line", traced)
	}
	assertSignTraceLine(t, traced[0], envName, "not a key")
	if !strings.Contains(traced[0], "err=") {
		t.Errorf("parse-failure trace carries no err attr: %s", traced[0])
	}
}

// captureLogger returns a text-format logger writing every level to w.
func captureLogger(w *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// logLines splits captured log output into its non-empty lines.
func logLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// assertSignTraceLine checks an unsigned-card trace is a WARN naming the
// signing-key env var (env=<name>) and never carrying the key value.
// keyFragment is a single-line slice of the env value (the text handler
// escapes newlines, so a multi-line PEM would never match verbatim).
func assertSignTraceLine(t *testing.T, line, envName, keyFragment string) {
	t.Helper()
	if !strings.Contains(line, "level=WARN") {
		t.Errorf("trace not at WARN: %s", line)
	}
	if !strings.Contains(line, "env="+envName) {
		t.Errorf("trace missing env=%s: %s", envName, line)
	}
	if keyFragment != "" && strings.Contains(line, keyFragment) {
		t.Errorf("trace leaks the signing key value: %s", line)
	}
}

// The A2A Go library checks the card as served, bytes and all, the way a peer
// that uses it does: over HTTP, with the signer's key known under its kid.
func TestWriteCard_TheGoA2ALibraryVerifiesIt(t *testing.T) {
	key, pemStr := ecKeyPEM(t)
	const envName = "LOOMCYCLE_A2A_SIGNING_KEY"
	t.Setenv(envName, pemStr)
	cardCfg := fixtureCard()
	cardCfg.SignWithKeyEnv = envName
	generated := buildAgentCard(cardCfg, "https://agents.example", "", false, true)
	signCardIfConfigured(generated, cardCfg, map[string]bool{envName: true}, nil)
	body, err := json.Marshal(generated)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(body []byte, pub *ecdsa.PublicKey) error {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
		defer srv.Close()
		r := agentcard.NewResolver(srv.Client())
		r.Verifier = a2acrypto.NewVerifier(a2acrypto.VerifierConfig{KeyResolver: a2acrypto.KeyResolverFunc(
			func(context.Context, string) (crypto.PublicKey, error) { return pub, nil })})
		_, err := r.Resolve(t.Context(), srv.URL)
		return err
	}
	if err := resolve(body, &key.PublicKey); err != nil {
		t.Fatalf("the A2A library refuses the card: %v", err)
	}
	if resolve(bytes.Replace(body, []byte("loomcycle-fleet"), []byte("spoofed-fleet"), 1), &key.PublicKey) == nil {
		t.Fatal("the A2A library accepts a changed card, so this test proves nothing")
	}
}

// An empty value in the card is one the A2A libraries canonicalize differently.
func TestBuildAgentCard_HasNoEmptyValue(t *testing.T) {
	cardCfg := config.A2AServerCard{Name: "bare", ExposedAgents: []config.A2AExposedAgent{
		{AgentName: "writer", SkillID: "write"},
		{AgentName: "reader", SkillID: "read", Tags: []string{""}, InputModes: []string{""}, OutputModes: []string{"text/plain", ""}},
		{AgentName: "not-served"},
	}}
	raw, err := json.Marshal(buildAgentCard(cardCfg, "https://agents.example", "", false, true))
	if err != nil {
		t.Fatal(err)
	}
	for _, empty := range []string{`""`, "null", "[]", "{}"} {
		if strings.Contains(string(raw), ":"+empty) || strings.Contains(string(raw), "["+empty) || strings.Contains(string(raw), ","+empty) {
			t.Errorf("the card holds %s: %s", empty, raw)
		}
	}
	if strings.Contains(string(raw), "not-served") {
		t.Errorf("the card offers a skill the server does not route: %s", raw)
	}
}
