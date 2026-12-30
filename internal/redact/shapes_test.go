package redact

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

const fakePEMBody = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7FAKEFAKEFAKE"

// The fake keys are built so that no literal key shape sits in the source.
var fakeGoogle = "AIza" + strings.Repeat("Fake-", 7)

func fakeStripe(prefix string) string { return prefix + "_live_" + strings.Repeat("Ab1", 8) }

// The value of a secret-named assignment is masked whatever surrounds the
// secret word in the name, and everything else is kept byte for byte.
func TestRedactor_MasksSecretNamedAssignments(t *testing.T) {
	r := New(nil, true)
	for _, tc := range []struct{ in, want string }{
		// The names of the finding.
		{`OPENAI_API_KEY=abc123`, `OPENAI_API_KEY=[redacted]`},
		{`DB_PASSWORD=hunter2`, `DB_PASSWORD=[redacted]`},
		{`client_secret=abc`, `client_secret=[redacted]`},
		{`access_token: abc`, `access_token: [redacted]`},
		{`{"client_secret":"abc","n":1}`, `{"client_secret":"[redacted]","n":1}`},
		{`{"password": "abc"}`, `{"password": "[redacted]"}`},
		// The bare names the rule always covered.
		{`API_KEY=v1 PASSWORD=v2 secret: v3 token=v4`, `API_KEY=[redacted] PASSWORD=[redacted] secret: [redacted] token=[redacted]`},
		{`--api-key=v1`, `--api-key=[redacted]`},
		{`password=12345678`, `password=[redacted]`},
		// Prefixes, suffixes and spellings.
		{`export SECRET_KEY_BASE='a b c'`, `export SECRET_KEY_BASE='[redacted]'`},
		{`API_KEY_2=v1`, `API_KEY_2=[redacted]`},
		{`TOKEN_PROD=v1`, `TOKEN_PROD=[redacted]`},
		{`PGPASSWORD=v1 psql`, `PGPASSWORD=[redacted] psql`},
		{`MYSQL_PWD=v1`, `MYSQL_PWD=[redacted]`},
		{`Server=db;Pwd=v1`, `Server=db;Pwd=[redacted]`},
		{`db_passwd: v1`, `db_passwd: [redacted]`},
		{`clientSecret: "v1"`, `clientSecret: "[redacted]"`},
		{`openaiAPIKey = 'v1'`, `openaiAPIKey = '[redacted]'`},
		{`x-api-key: v1`, `x-api-key: [redacted]`},
		{`spring.datasource.password=v1`, `spring.datasource.password=[redacted]`},
		{`//registry.npmjs.org/:_authToken=v1`, `//registry.npmjs.org/:_authToken=[redacted]`},
		{`password := "v1"`, `password := "[redacted]"`},
		{`'password' => 'v1'`, `'password' => '[redacted]'`},
		// Names that need an opaque value.
		{`STRIPE_KEY=a1b2c3d4e5`, `STRIPE_KEY=[redacted]`},
		{`REDISCLI_AUTH=a1b2c3d4e5`, `REDISCLI_AUTH=[redacted]`},
		{`DB_CREDENTIALS=user:pa55word`, `DB_CREDENTIALS=[redacted]`},
		// A quoted value is masked to its closing quote.
		{`password: "correct horse, battery"`, `password: "[redacted]"`},
		{`{"password":"a\"b c","n":1}`, `{"password":"[redacted]","n":1}`},
		{`{\"password\":\"a b\",\"n\":1}`, `{\"password\":\"[redacted]\",\"n\":1}`},
		{`{"password":"cut off`, `{"password":"[redacted] off`},
		// YAML values on the next line.
		{"password:\n  v1\n", "password:\n  [redacted]\n"},
		{"db_password: |\n  v1\n", "db_password: |\n  [redacted]\n"},
		// A brace, a template or a call does not hide a literal beside or in it.
		{`password={secret9`, `password=[redacted]`},
		{`password={secret9}tail next`, `password=[redacted] next`},
		{`token=$(echo realsecret) next`, `token=[redacted] next`},
		{`token="$(echo "realsecret")" next`, `token="[redacted]" next`},
		{"token=$(echo realsecret\nnext", "token=[redacted]\nnext"},
		{"token=`echo realsecret` next", "token=`[redacted]` next"},
		{`REDISCLI_AUTH=$(echo realsecret)`, `REDISCLI_AUTH=[redacted]`},
		{`token={{x}}realsecret`, `token=[redacted]`},
		{`token={{ x | default('realsecret') }}`, `token=[redacted]`},
		{`token: "{{ x }}realsecret"`, `token: "[redacted]"`},
		{`token=${X}realsecret`, `token=[redacted]`},
		{`token=${X:-real secret}`, `token=[redacted]`},
		{`token=$cred:github/realsecret`, `token=[redacted]`},
		{`token=process.env.X||"realsecret"`, `token=process.env.X||"[redacted]"`},
		{`token = process.env.X || 'realsecret'`, `token = process.env.X || '[redacted]'`},
		{`token=process.env.X+realsecret`, `token=[redacted]`},
		{`token = os.environ.get("X", "realsecret")`, `token = [redacted]`},
		{`token = decode("realsecret")`, `token = [redacted]`},
		// A pair inside the value of another pair.
		{`note: password=v1`, `note: password=[redacted]`},
		{`max_tokens: password=v1`, `max_tokens: password=[redacted]`},
	} {
		got := r.String(tc.in)
		if got != tc.want {
			t.Errorf("String(%q)\n got  %q\n want %q", tc.in, got, tc.want)
		}
		if again := r.String(got); again != got {
			t.Errorf("not idempotent: %q -> %q", got, again)
		}
	}
}

func TestRedactor_LeavesNonSecretAssignmentsAlone(t *testing.T) {
	r := New(nil, true)
	for _, in := range []string{
		// Counts and switches.
		`tokens: 1500`, `max_tokens=4096`, `token_count: 12`, `{"input_tokens":1500,"output_tokens":20}`,
		`password_hint_shown=true`, `password_enabled: yes`, `token=true`, `"password": null`, `maxTokens: 8192`,
		// Words that only contain a secret word.
		`secretary: Alice`, `tokenizer=bpe`, `author: Bob`, `authority=example.com`, `monkey=banana`, `keyboard: us`,
		// A name about the secret, not the secret.
		`token_type=bearer`, `bearer_token_env: GITHUB_PAT`, `token_url=https://idp.example.com/t`,
		`password_file=/run/secrets/db`, `access_token_expires_in: 3600`,
		`token_endpoint_auth_method: client_secret_basic`, `secretKeyRef: db-login`,
		// Lookup keys, cursors and modes.
		`key: value`, `primary_key=id12345678`, `CACHE_KEY=v1-abc12345`, `idempotency_key: 0f1e2d3c4b5a`,
		`next_page_token: CAUQAA`, `eos_token: </s>`, `auth: oauth2`, `basic_auth: enabled`,
		`credential: github-pat`, `SSH_KEY=/home/me/.ssh/id_ed25519`, `PWD=/Users/me/work`,
		// References.
		`secret: $cred:github`, `API_KEY=${OPENAI_API_KEY}`, `API_KEY=$OPENAI_API_KEY`,
		`token: ${{ secrets.GITHUB_TOKEN }}`, `apiKey: process.env.API_KEY`, `password: "{{ db_password }}"`,
		// Code, schemas and nested structure.
		`{\"password\":{\"type\":\"string\"}}`, `password: { type: String }`, `token = os.environ["X"]`,
		`f(token=${X}); g()`, `token := os.Getenv("X")`, `accessToken = getToken()`, `if password == other {`,
		`password: string;`, `{"password":{"type":"string"}}`,
		"clientSecret:\n    name: db-login\n", `token = ""`,
	} {
		if got := r.String(in); got != in {
			t.Errorf("changed %q -> %q", in, got)
		}
	}
}

func TestRedactor_MasksCommonSecretShapes(t *testing.T) {
	r := New(nil, true)
	pem := "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,0A1B\n\n" +
		fakePEMBody + "\n" + fakePEMBody + "\nabc=\n-----END RSA PRIVATE KEY-----"
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJmYWtlIn0.FAKEsignature-_0123456789-"
	for _, tc := range []struct{ name, in, want string }{
		{"basic", `curl -H "Authorization: Basic dXNlcjpwYXNz" u`, `curl -H "Authorization: Basic [redacted]" u`},
		{"proxy basic", `Proxy-Authorization: basic dXNlcjpwYXNz`, `Proxy-Authorization: basic [redacted]`},
		{"json header", `{"Authorization":"Bearer abc.def"}`, `{"Authorization":"Bearer [redacted]"}`},
		{"escaped json header", `{\"Authorization\":\"Basic YTpi\"}`, `{\"Authorization\":\"Basic [redacted]\"}`},
		{"go header map", `map[Authorization:[Bearer abc]]`, `map[Authorization:[Bearer [redacted]]]`},
		{"json header without a scheme", `{"Authorization": "abc123"}`, `{"Authorization": "[redacted]"}`},
		{"pem", "a\n" + pem + "\nb", "a\n[redacted-private-key]\nb"},
		{"pem escaped", `"k":"` + strings.ReplaceAll(pem, "\n", `\n`) + `\n"`, `"k":"[redacted-private-key]\n"`},
		{"pem pkcs8", "-----BEGIN PRIVATE KEY-----\n" + fakePEMBody + "\n-----END PRIVATE KEY-----", "[redacted-private-key]"},
		{"pem pgp", "-----BEGIN PGP PRIVATE KEY BLOCK-----\nVersion: GnuPG v2 (GNU/Linux)\n\n" + fakePEMBody +
			"\n-----END PGP PRIVATE KEY BLOCK-----", "[redacted-private-key]"},
		{"pem cut off", "-----BEGIN EC PRIVATE KEY-----\n" + fakePEMBody + "\nthe rest is gone", "[redacted-private-key]\nthe rest is gone"},
		{"jwt", "sent " + jwt + " ok", "sent [redacted-jwt] ok"},
		{"google", "k " + fakeGoogle + " ok", "k [redacted-google-key] ok"},
		{"stripe secret", "k " + fakeStripe("sk") + " ok", "k [redacted-stripe-key] ok"},
		{"stripe restricted", "k " + fakeStripe("rk") + " ok", "k [redacted-stripe-key] ok"},
		{"aws", "k AKIAIOSFODNN7EXAMPLE ok", "k [redacted-aws-key] ok"},
		{"slack", "k xoxp-123456789012-abcdef ok", "k [redacted-slack] ok"},
	} {
		got := r.String(tc.in)
		if got != tc.want {
			t.Errorf("%s:\n got  %q\n want %q", tc.name, got, tc.want)
		}
		if again := r.String(got); again != got {
			t.Errorf("%s: not idempotent: %q -> %q", tc.name, got, again)
		}
	}
}

func TestRedactor_LeavesNearMissShapesAlone(t *testing.T) {
	r := New(nil, true)
	for _, in := range []string{
		"Basic understanding of HTTP", "Authorization: Basic", `WWW-Authenticate: Basic realm="x"`,
		`"Authorization": "Bearer ${TOKEN}"`, `f"Authorization: Bearer {tok}"`,
		"-----BEGIN CERTIFICATE-----\n" + fakePEMBody + "\n-----END CERTIFICATE-----",
		"-----BEGIN PUBLIC KEY-----\n" + fakePEMBody + "\n-----END PUBLIC KEY-----",
		"a file starting with -----BEGIN PRIVATE KEY----- is a key",
		"eyJhbGciOiJIUzI1NiJ9 alone", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJmYWtlIn0", "eyJ.a.b",
		"AIzaShort", "sk_live_short", "sk_test_mode", "task_live_" + strings.Repeat("a", 24),
		"AKIASHORT", "xoxb-short",
	} {
		if got := r.String(in); got != in {
			t.Errorf("changed %q -> %q", in, got)
		}
	}
}

// Bytes sees a decoded member, whose value alone has no recognisable shape.
func TestRedactor_BytesMasksSecretNamedMembers(t *testing.T) {
	in := `{"password":"abc","nested":[{"clientSecret":"a b"}],"headers":{"Authorization":"Basic YTpi","X-Api-Key":"v1"},` +
		`"max_tokens":4096,"secret":"$cred:github","credential":"github-pat","token_count":"12","note":"hello"}`
	want := `{"password":"[redacted]","nested":[{"clientSecret":"[redacted]"}],"headers":{"Authorization":"Basic [redacted]","X-Api-Key":"[redacted]"},` +
		`"max_tokens":4096,"secret":"$cred:github","credential":"github-pat","token_count":"12","note":"hello"}`
	r := New(nil, true)
	canon := func(s string) string {
		var v any
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatalf("invalid JSON %q: %v", s, err)
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	if got := string(r.Bytes([]byte(in))); got != canon(want) {
		t.Errorf("Bytes\n got  %s\n want %s", got, canon(want))
	}
	// An exact tier's named marker says more than the member's name does.
	named := New(map[string]string{"X_TOKEN": "knownvalue1234"}, true)
	if got := string(named.Bytes([]byte(`{"token":"knownvalue1234"}`))); got != `{"token":"[redacted:X_TOKEN]"}` {
		t.Errorf("the named marker was lost: %s", got)
	}
	// Names are judged by the pattern tier only.
	if got := string(New(map[string]string{"X_TOKEN": "knownvalue1234"}, false).Bytes([]byte(`{"password":"abc"}`))); got != `{"password":"abc"}` {
		t.Errorf("a member was masked with patterns off: %s", got)
	}
}

// Text built to make a rule rescan its tail for every match stays linear.
func TestRedactor_HostileTextStaysLinear(t *testing.T) {
	r := New(nil, true)
	for _, unit := range []string{
		"-----BEGIN PRIVATE KEY-----\n" + fakePEMBody + "\n", "-----BEGIN PRIVATE KEY-----", "eyJeyJabcdefgh.", "password=", `password="`,
		"pwd=/", "x_auth=/", "x_auth=x://", "token=$(", "token={{", "token={", "token=${", "token=$X", `token=f("`, `token="$(`,
		"token==", "token= {", "X_KEY=", "token:\n #", "authorization=", "token=process.env.X||", `token=\\\"`,
		`x_auth="`, `password=\"`, "a", "_", ":", " ", "password:\n ", `\`, "token='$(",
	} {
		s := strings.Repeat(unit, 1<<18/len(unit))
		began := time.Now()
		r.String(s)
		if took := time.Since(began); took > 10*time.Second && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
			t.Errorf("256 KiB of %q took %s", unit, took)
		}
	}
}

// The scan alone, on a larger text and against a tighter bound: a value that
// is rejected must not be read to its end at every delimiter inside it. A
// quadratic scan of this text takes minutes.
func TestMaskAssignments_RejectedValuesStayLinear(t *testing.T) {
	for _, unit := range []string{"pwd=/", "x_auth=/", "x_auth=x://", "authorization=", "token={ ", "token=$(", "token={{"} {
		s := strings.Repeat(unit, 4<<20/len(unit))
		began := time.Now()
		maskAssignments(s)
		if took := time.Since(began); took > 30*time.Second && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
			t.Errorf("4 MiB of %q took %s", unit, took)
		}
	}
}
