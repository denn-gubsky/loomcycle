package redact

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// oldRules is a frozen copy of the pattern tier of v1.197.0, the baseline that
// a Redactor must never mask less than.
var oldRules = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?i)(Authorization[ \t]*:[ \t]*(?:token|Bearer)[ \t]+)[^\s"',}\[\]\\]+`), "${1}[redacted]"},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9][A-Za-z0-9_-]{15,}\b`), "[redacted-key]"},
	{regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`), "[redacted-aws-key]"},
	{regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`), "[redacted-slack]"},
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}\b`), "[redacted-token]"},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{50,}\b`), "[redacted-token]"},
	{regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}\b`), "[redacted-token]"},
	{regexp.MustCompile(`(?i)\b(api[_-]?key|secret|token|password)\b([ \t]*["']?[ \t]*[:=](?:[ \t]*\r?\n[ \t]+|[ \t]*)["']?)[^\s"',}\[\]\\]+`), "${1}${2}[redacted]"},
}

func oldString(s string) string {
	for _, p := range oldRules {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

const fakePEMBody = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7FAKEFAKEFAKE"

// The fake keys are built so that no literal key shape sits in the source.
var fakeGoogle = "AIza" + strings.Repeat("Fake-", 7)

func fakeStripe(prefix string) string { return prefix + "_live_" + strings.Repeat("Ab1", 8) }

var markerRe = regexp.MustCompile(`\[redacted[^\]]*\]`)

// keeps reports whether the text a leaves unmasked is, in order, also text b
// leaves unmasked.
func keeps(a, b string) bool {
	a, b = markerRe.ReplaceAllString(a, ""), markerRe.ReplaceAllString(b, "")
	i := 0
	for j := 0; i < len(a) && j < len(b); j++ {
		if a[i] == b[j] {
			i++
		}
	}
	return i == len(a)
}

// The redactor never reveals more than the v1.197.0 one did: over every
// combination of what stands before a secret name, the name, the separator,
// what begins the value and what follows it.
func TestRedactor_NeverMasksLessThanTheOldRules(t *testing.T) {
	const secret = "REALsecret9"
	names := []string{"password", "token", "next-token", "DB_PASSWORD", "Authorization: Bearer", "Authorization: Basic"}
	before := []string{"", `{"a":"`, "?", "`", `5" `, "max_tokens: "}
	separators := []string{"=", ": ", " = ", " := ", "==", " => ", `: "`, `="`, `='`, `": "`, `":`, `\": \"`, ":\n  ", `=\`, "=`", " "}
	starts := []string{"", "$", "${", "${A}", "{", "{{x}}", "<", "$(echo ", "f(", "a.", "&", "&a=", "/", "-", "#", "|", `\$`, `\`, ":", "=", "!", "%", "~",
		"-----BEGIN PRIVATE KEY-----\n", "eyJabcdefgh.abcdefgh.", "sk-abcdefghijklmnopqrs-", "process.env.X||"}
	after := []string{"", " x", `"`, `","n":1}`, "'", "}", ")", "; y", `\n`, "\n", "`", ":", "&b=2", ".x"}
	r := New(nil, true)
	for _, name := range names {
		for _, sep := range separators {
			for _, pre := range before {
				for _, start := range starts {
					for _, end := range after {
						in := pre + name + sep + start + secret + end
						was, got := oldString(in), r.String(in)
						if !keeps(got, was) || strings.Contains(got, secret) && !strings.Contains(was, secret) {
							t.Fatalf("reveals more than before:\n in  %q\n was %q\n got %q", in, was, got)
						}
					}
				}
			}
		}
	}
}

// Text with a secret word but no secret comes out as it did before, bytes the
// old rule already changed included.
func TestRedactor_StructureComesOutAsBefore(t *testing.T) {
	r := New(nil, true)
	for _, in := range []string{
		`{"prompt":"Enter password:","default":"x"}`, `{"prompt":"Enter db_password:","default":"x"}`,
		`{"prompt":"Enter clientSecret:","default":"x"}`, `{\"prompt\":\"Enter db_password:\",\"default\":\"x\"}`,
		`The field "Password:" sits next to the "Login" button`, `The field "DB_PASSWORD:" sits next to the "Login" button`,
		`{"content":"PASSWORD=\nDB_HOST=localhost\nPORT=1\n"}`, `{"content":"DB_PASSWORD=\nOPENAI_API_KEY=\nPORT=1\n"}`,
		`{"url":"https://h/x?token=\u0026page=2"}`, `{"url":"https://h/x?access_token=\u0026page=2"}`, `https://h/x?access_token=&page=2`,
		`{"client_secret":{"type":"string"},"access_token":null,"db_password":["a"],"refresh_token":true}`,
		`{"access_token": 12, "client_secret":""}`, "DB_PASSWORD=\nDB_HOST=localhost\n", "db_password:\nnext: 1",
		`password: string;`, `token := os.Getenv("X")`, `max_tokens=4096`,
	} {
		if got, was := r.String(in), oldString(in); got != was {
			t.Errorf("String(%q)\n got  %q\n want %q", in, got, was)
		}
	}
}

func TestRedactor_MasksLongSecretNames(t *testing.T) {
	r := New(nil, true)
	for _, tc := range []struct{ in, want string }{
		// The names of the finding.
		{`OPENAI_API_KEY=abc123`, `OPENAI_API_KEY=[redacted]`},
		{`DB_PASSWORD=hunter2`, `DB_PASSWORD=[redacted]`},
		{`client_secret=abc`, `client_secret=[redacted]`},
		{`access_token: abc`, `access_token: [redacted]`},
		{`{"client_secret":"abc","n":1}`, `{"client_secret":"[redacted]","n":1}`},
		// Prefixes, suffixes and spellings.
		{`export SECRET_KEY_BASE='abc'`, `export SECRET_KEY_BASE='[redacted]'`},
		{`API_KEY_2=v1`, `API_KEY_2=[redacted]`},
		{`TOKEN_PROD=v1`, `TOKEN_PROD=[redacted]`},
		{`PGPASSWORD=v1 psql`, `PGPASSWORD=[redacted] psql`},
		{`MYSQL_PWD=v1`, `MYSQL_PWD=[redacted]`},
		{`db_passwd: v1`, `db_passwd: [redacted]`},
		{`KEY_PASSPHRASE=v1`, `KEY_PASSPHRASE=[redacted]`},
		{`clientSecret: "v1"`, `clientSecret: "[redacted]"`},
		{`openaiAPIKey = 'v1'`, `openaiAPIKey = '[redacted]'`},
		{`aws_secret_access_key = v1`, `aws_secret_access_key = [redacted]`},
		{`//registry.npmjs.org/:_authToken=v1`, `//registry.npmjs.org/:_authToken=[redacted]`},
		{`DB_PASSWORD=12345678`, `DB_PASSWORD=[redacted]`},
		{"db_password:\n  v1\n", "db_password:\n  [redacted]\n"},
		{`dbPassword := "v1"`, `dbPassword := "[redacted]"`},
		{`'db_password' => 'v1'`, `'db_password' => '[redacted]'`},
		// A skipped name does not consume the pair after it.
		{`max_tokens: db_password=v1`, `max_tokens: db_password=[redacted]`},
		{`token_count: db_password=v1`, `token_count: db_password=[redacted]`},
		// No exemption by the look of a value.
		{`bot_token=$cred:tg/realsecret`, `bot_token=[redacted]`},
		{`bot_token=$cred:`, `bot_token=[redacted]`},
		{`DB_PASSWORD={secret`, `DB_PASSWORD=[redacted]`},
		{`DB_PASSWORD=$ecret`, `DB_PASSWORD=[redacted]`},
		{`DB_PASSWORD=true`, `DB_PASSWORD=[redacted]`},
	} {
		got := r.String(tc.in)
		if got != tc.want {
			t.Errorf("String(%q)\n got  %q\n want %q", tc.in, got, tc.want)
		}
		if again := r.String(got); again != got {
			t.Errorf("not idempotent: %q -> %q", got, again)
		}
	}
	// A tool input: the string leaf holds the command.
	if got := string(r.Bytes([]byte(`{"command":"DB_PASSWORD=v1 ./run"}`))); got != `{"command":"DB_PASSWORD=[redacted] ./run"}` {
		t.Errorf("Bytes: %s", got)
	}
}

// One row for each excluded word, and words that only contain a secret one.
func TestRedactor_LeavesNamesThatHoldNoSecretAlone(t *testing.T) {
	r := New(nil, true)
	for _, in := range []string{
		`tokens: 1500`, `max_tokens=4096`, `{"input_tokens":1500,"output_tokens":20}`, `maxTokens: 8192`,
		`max_token: 5`, `min_token: 5`, `next_page_token: CAUQAA`, `nextToken: CAUQAA`, `continuation_token: CAUQAA`,
		`token_count: 12`, `bearer_token_env: GITHUB_PAT`, `token_type=bearer`, `token_url=https://idp.example.com/t`,
		`token_uri=x`, `token_endpoint=x`, `password_file=/run/secrets/db`, `token_path=/x`, `secret_name=db`, `token_id=7`,
		`token_usage: 12`, `token_limit=4096`, `token_limits: 1`, `token_budget: 5000`, `token_suffix: ab12`,
		`{"bot_token":"$cred:tg"}`, `bot_token=$cred:tg`, `password_hint=blue`, `password_hint_shown=true`, `password_enabled: yes`, `access_token_expires_in: 3600`, `token_created_at: 1`,
		`secretary: Alice`, `tokenizer=bpe`, `monkey=banana`, `keyboard: us`, `key: value`, `primary_key=id1`, `cache_key: v1`,
		`PWD=/Users/me/work`, `OLDPWD=/tmp`,
	} {
		if got := r.String(in); got != in {
			t.Errorf("changed %q -> %q", in, got)
		}
	}
}

// Paging and sync cursors come out exactly as with the old rules: a model that
// cannot read one cannot ask for the next page.
func TestRedactor_LeavesCursorsAsBefore(t *testing.T) {
	r := New(nil, true)
	for _, in := range []string{
		`X-Ms-Continuationtoken: abc123`, `x-ms-continuation-token: abc123`,
		`{"@odata.nextLink":"https://graph.microsoft.com/v1.0/users?$top=5&$skiptoken=RFNwdAIAAQ"}`,
		`{"@odata.deltaLink":"https://graph.microsoft.com/v1.0/users/delta?$deltatoken=RFNwdAIAAQ"}`,
		`{"nextSyncToken":"CPDAlvWDx70C","syncToken":"abc"}`, `"PaginationToken": "abc"`, `pagination_token=abc`,
		`{"resumeToken":"abc"}`, `resume_token: abc`, `cursor_token: abc`, `nexttoken=abc`, `pagetoken=abc`, `{"nextPageToken":"abc"}`,
		`delta_token: abc`, `skip_token: abc`,
	} {
		if got, was := r.String(in), oldString(in); got != was {
			t.Errorf("String(%q)\n got  %q\n want %q", in, got, was)
		}
	}
	// The hyphen form was masked before, and one other word is no cursor.
	if got := r.String(`X-Bot-Token: abc bottoken=abc`); got != `X-Bot-Token: [redacted] bottoken=[redacted]` {
		t.Errorf("a token that is no cursor was kept: %q", got)
	}
}

func TestRedactor_MasksCommonSecretShapes(t *testing.T) {
	r := New(nil, true)
	pem := "-----BEGIN RSA PRIVATE KEY-----\nProc-Type: 4,ENCRYPTED\nDEK-Info: AES-128-CBC,0A1B\n\n" +
		fakePEMBody + "\n" + fakePEMBody + "\nabc=\n-----END RSA PRIVATE KEY-----"
	for _, tc := range []struct{ name, in, want string }{
		{"basic", `curl -H "Authorization: Basic dXNlcjpwYXNz" u`, `curl -H "Authorization: Basic [redacted]" u`},
		{"proxy basic", `Proxy-Authorization: basic dXNlcjpwYXNz`, `Proxy-Authorization: basic [redacted]`},
		{"pem", "a\n" + pem + "\nb", "a\n[redacted-private-key]\nb"},
		{"pem escaped", `"k":"` + strings.ReplaceAll(pem, "\n", `\n`) + `\n"`, `"k":"[redacted-private-key]\n"`},
		{"pem under a secret name", `{"secret":"` + strings.ReplaceAll(pem, "\n", `\n`) + `"}`, `{"secret":"[redacted-private-key]"}`},
		{"pem under a long name", `DB_SECRET="` + pem + `"`, `DB_SECRET="[redacted-private-key]"`},
		{"pem pgp", "-----BEGIN PGP PRIVATE KEY BLOCK-----\nVersion: GnuPG v2 (GNU/Linux)\n\n" + fakePEMBody +
			"\n-----END PGP PRIVATE KEY BLOCK-----", "[redacted-private-key]"},
		{"pem cut off", "-----BEGIN EC PRIVATE KEY-----\n" + fakePEMBody + "\nthe rest is gone", "[redacted-private-key]\nthe rest is gone"},
		{"jwt", "sent eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJmYWtlIn0.FAKEsignature-_0123456789- ok", "sent [redacted-jwt] ok"},
		{"google", "k " + fakeGoogle + " ok", "k [redacted-google-key] ok"},
		{"stripe secret", "k " + fakeStripe("sk") + " ok", "k [redacted-stripe-key] ok"},
		{"stripe restricted", "k " + fakeStripe("rk") + " ok", "k [redacted-stripe-key] ok"},
	} {
		got := r.String(tc.in)
		if got != tc.want {
			t.Errorf("%s:\n got  %q\n want %q", tc.name, got, tc.want)
		}
		if again := r.String(got); again != got {
			t.Errorf("%s: not idempotent: %q -> %q", tc.name, got, again)
		}
	}
	for _, in := range []string{
		"Basic understanding of HTTP", "Authorization: Basic", `WWW-Authenticate: Basic realm="x"`,
		"-----BEGIN CERTIFICATE-----\n" + fakePEMBody + "\n-----END CERTIFICATE-----",
		"-----BEGIN PUBLIC KEY-----\n" + fakePEMBody + "\n-----END PUBLIC KEY-----",
		"a file starting with -----BEGIN PRIVATE KEY----- is a key",
		"eyJhbGciOiJIUzI1NiJ9 alone", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJmYWtlIn0", "eyJ.a.b",
		"AIzaShort", "sk_live_short", "sk_test_mode", "task_live_" + strings.Repeat("a", 24),
	} {
		if got := r.String(in); got != in {
			t.Errorf("changed %q -> %q", in, got)
		}
	}
}

// The added rules leave the two users of MatchesPattern as they were.
func TestMatchesPattern_AnswersByTheOldRules(t *testing.T) {
	for _, s := range []string{`GITHUB_TOKEN: opaque`, `Authorization: Basic dXNlcjpwYXNz`, `token=abc`, fakeGoogle, "x"} {
		if got, want := MatchesPattern(s), oldString(s) != s; got != want {
			t.Errorf("MatchesPattern(%q) = %v, want %v", s, got, want)
		}
	}
}

// Masking a string value under a long name leaves a JSON document valid.
func TestRedactor_LongNamesKeepJSONValid(t *testing.T) {
	r := New(nil, true)
	for _, name := range []string{"DB_PASSWORD", "client_secret", "accessToken"} {
		for _, v := range []string{`""`, `null`, `true`, `-1.5e3`, `{}`, `[]`, `{"a":"b"}`, `["a b",2]`, `"x"`, `"a\"b"`, `"\\"`, `"\n"`, `"\u0026"`, `"$(x"`} {
			for _, format := range []string{`{"NAME":VALUE,"n":"x"}`, "{\n  \"NAME\": VALUE,\n  \"n\": 1\n}", `[{"q":"NAME:","NAME" : VALUE}]`, `{"q":"NAME=\nB=1","z":"NAME= "}`} {
				doc := strings.NewReplacer("NAME", name, "VALUE", v).Replace(format)
				if got := r.String(doc); !json.Valid([]byte(doc)) || !json.Valid([]byte(got)) {
					t.Errorf("no longer JSON:\n in  %s\n got %s", doc, got)
				}
			}
		}
	}
}

// Text built to make a rule rescan its tail for every match stays linear.
func TestRedactor_HostileTextStaysLinear(t *testing.T) {
	r := New(nil, true)
	for _, unit := range []string{
		"-----BEGIN PRIVATE KEY-----\n" + fakePEMBody + "\n", "-----BEGIN PRIVATE KEY-----", "[redacted] PRIVATE KEY-----", "eyJeyJabcdefgh.",
		"db_password=", `db_password="`, "token_count=", "token_count:\n ", "access_token=&", `"db_password":{`, `"db_password":1`, "token_", "key", "_", ":", " ",
	} {
		s := strings.Repeat(unit, 1<<18/len(unit))
		began := time.Now()
		r.String(s)
		if took := time.Since(began); took > 10*time.Second && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
			t.Errorf("256 KiB of %q took %s", unit, took)
		}
	}
}
