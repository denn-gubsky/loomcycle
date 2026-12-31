package redact

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// leafOnlyBytes is a frozen copy of Bytes from before ToolInput: what Bytes must
// still equal, and the baseline ToolInput must never mask less than.
func leafOnlyBytes(r *Redactor, b []byte) []byte {
	var walk func(v any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case string:
			return r.String(t)
		case map[string]any:
			for k, val := range t {
				t[k] = walk(val)
			}
		case []any:
			for i, val := range t {
				t[i] = walk(val)
			}
		}
		return v
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return b
	}
	out, err := json.Marshal(walk(v))
	if err != nil {
		return b
	}
	return out
}

func mustMarshal(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRedactor_ToolInputMasksSecretNamedMembers(t *testing.T) {
	r := New(map[string]string{"DEPLOY_VALUE": "envheldvalue77"}, true)
	for _, tc := range []struct{ in, want string }{
		{`{"password":"hunter2"}`, `{"password":"[redacted]"}`},
		{`{"config":{"api_key":"v1"}}`, `{"config":{"api_key":"[redacted]"}}`},
		{`{"headers":{"Authorization":"Bearer abc"}}`, `{"headers":{"Authorization":"Bearer [redacted]"}}`},
		{`{"headers":{"authorization":"Basic dTpw"}}`, `{"headers":{"authorization":"Basic [redacted]"}}`},
		{`{"AUTHORIZATION":"token abc"}`, `{"AUTHORIZATION":"token [redacted]"}`},
		{`{"Proxy-Authorization":"bearer  a b, c"}`, `{"Proxy-Authorization":"bearer  [redacted]"}`},
		{`{"Authorization":"Digest username=\"u\", response=\"r\""}`, `{"Authorization":"Digest [redacted]"}`},
		{`{"Authorization":["Bearer abc","raw"]}`, `{"Authorization":["Bearer [redacted]","[redacted]"]}`},
		{`{"Authorization":"abc"}`, `{"Authorization":"[redacted]"}`},
		{`{"Authorization":"hunter2 rest"}`, `{"Authorization":"[redacted]"}`},
		{`{"Authorization":"Bearer "}`, `{"Authorization":"[redacted]"}`},
		{`{"X-Api-Key":"v1"}`, `{"X-Api-Key":"[redacted]"}`},
		{`{"x-api-key":"Bearer v1"}`, `{"x-api-key":"[redacted]"}`},
		{`{"client_secret":"v1"}`, `{"client_secret":"[redacted]"}`},
		{`{"accessToken":"v1"}`, `{"accessToken":"[redacted]"}`},
		{`{"PassWord":"v1","APIkey":"v2"}`, `{"APIkey":"[redacted]","PassWord":"[redacted]"}`},
		{`{"DB_PASSWORD":"a pass phrase, with \"quotes\""}`, `{"DB_PASSWORD":"[redacted]"}`},
		{`{"apiKey":"v1","apikey":"v2","api-key":"v3","secret":"v4","token":"v5"}`,
			`{"api-key":"[redacted]","apiKey":"[redacted]","apikey":"[redacted]","secret":"[redacted]","token":"[redacted]"}`},
		{`{"user.password":"v1"}`, `{"user.password":"[redacted]"}`},
		{`[{"a":[{"passphrase":"v1"}]}]`, `[{"a":[{"passphrase":"[redacted]"}]}]`},
		{`{"token":["v1",["v2",3,null,true]]}`, `{"token":["[redacted]",["[redacted]",3,null,true]]}`},
		// An object is judged by its own names, wherever it stands.
		{`{"secret":[{"name":"db","token":"v1"}]}`, `{"secret":[{"name":"db","token":"[redacted]"}]}`},
		// No exemption by the look of a value, bar what is complete.
		{`{"token":"$cred:tg/real"}`, `{"token":"[redacted]"}`},
		{`{"token":"${API_TOKEN}real"}`, `{"token":"[redacted]"}`},
		{`{"token":"x${API_TOKEN}"}`, `{"token":"[redacted]"}`},
		{`{"token":"${A}${B}"}`, `{"token":"[redacted]"}`},
		{`{"token":"${}"}`, `{"token":"[redacted]"}`},
		{`{"token":"${API_TOKEN"}`, `{"token":"[redacted]"}`},
		{`{"Authorization":"Bearer ${run.user_bearer:-realsecret}"}`, `{"Authorization":"Bearer [redacted]"}`},
		{`{"Authorization":"Bearer ${run.credentials.jira}x"}`, `{"Authorization":"Bearer [redacted]"}`},
		{`{"X-Api-Key":"****"}`, `{"X-Api-Key":"[redacted]"}`},
		// Not descriptor words: the last word of a real credential's name.
		{`{"token_auth":"v1","password_hash":"v2"}`, `{"password_hash":"[redacted]","token_auth":"[redacted]"}`},
		{`{"field_password":"v1","symbolToken":"v2"}`, `{"field_password":"[redacted]","symbolToken":"[redacted]"}`},
		{`{"token":"[redacted] real"}`, `{"token":"[redacted]"}`},
		{`{"token":"x envheldvalue77"}`, `{"token":"[redacted]"}`},
		{`{"token":"real ****x"}`, `{"token":"[redacted]"}`},
		{`{"password":"true"}`, `{"password":"[redacted]"}`},
	} {
		in := []byte(tc.in)
		got := string(r.ToolInput(in))
		if got != tc.want {
			t.Errorf("ToolInput(%s)\n got  %s\n want %s", tc.in, got, tc.want)
		}
		if string(in) != tc.in {
			t.Errorf("the input itself changed: %s", in)
		}
		if again := string(r.ToolInput([]byte(got))); again != got {
			t.Errorf("not idempotent: %s -> %s", got, again)
		}
	}
}

// keptMembers hold no secret by name or by value.
var keptMembers = []string{
	`"max_tokens":"4096"`, `"maxTokens":"1"`, `"max_token":"1"`, `"min_token":"1"`, `"input_tokens":"5"`,
	`"next_page_token":"CAUQAA"`, `"nextPageToken":"CAUQAA"`, `"nextToken":"a"`, `"next-token":"a"`, `"$skiptoken":"RFNwd"`,
	`"@odata.deltaToken":"a"`, `"syncToken":"a"`, `"continuation_token":"a"`, `"pagination_token":"a"`, `"cursor_token":"a"`, `"resumeToken":"a"`,
	`"token_type":"bearer"`, `"password_env":"DB_PW"`, `"bearer_token_env":"PAT"`, `"token_count":"1"`, `"token_usage":"1"`,
	`"token_limit":"1"`, `"token_limits":"1"`, `"token_budget":"1"`, `"token_suffix":"ab12"`, `"token_url":"https://idp.example.com/t"`,
	`"token_uri":"x"`, `"token_endpoint":"x"`, `"password_file":"/run/x"`, `"token_path":"/x"`, `"secret_name":"db"`, `"token_id":"7"`,
	`"password_hint":"blue"`, `"password_hint_shown":"yes"`, `"password_enabled":"yes"`, `"token_expires_in":"3"`, `"token_created_at":"1"`,
	`"secretary":"Alice"`, `"tokenizer":"bpe"`, `"key":"value"`, `"primary_key":"id1"`, `"cache_key":"v1"`, `"PWD":"/work"`, `"":"x"`,
	`"password":null`, `"secret":true`, `"token":12`, `"password":""`, `"token":[]`, `"password":{"type":"string"}`,
	`"token":"$cred:tg"`, `"Authorization":"$cred:tg"`, `"Authorization":"Bearer $cred:tg"`,
	`"token":"[redacted]"`, `"token":"[redacted:DEPLOY_VALUE]"`, `"token":"[redacted-jwt]"`, `"Authorization":"Bearer [redacted:credential]"`,
	`"token":"${API_TOKEN}"`, `"Authorization":"${run.user_bearer}"`, `"Authorization":"Bearer ${run.credentials.jira}"`,
	// One row for each word of memberDescriptorWords.
	`"secret_arn":"arn:aws:x"`, `"password_field":"#pw"`, `"passwordSelector":"input"`, `"password_policy":"strict"`,
	`"token_symbol":"ETH"`, `"tokenAddress":"0xabc"`,
}

func TestRedactor_ToolInputLeavesOtherMembersAlone(t *testing.T) {
	r := New(nil, true)
	for _, m := range keptMembers {
		for _, format := range []string{`{%s}`, `{"a":[{%s}]}`} {
			in := fmt.Sprintf(format, m)
			if got := string(r.ToolInput([]byte(in))); got != in {
				t.Errorf("changed %s -> %s", in, got)
			}
		}
	}
}

// An exact tier's marker says which secret it was, so a name does not replace it.
func TestRedactor_ToolInputKeepsAnExactMarker(t *testing.T) {
	r := New(map[string]string{"DEPLOY_VALUE": "envheldvalue77"}, true)
	r.RegisterOperator("Bearer runtimevalue")
	got := string(r.ToolInput([]byte(`{"token":"envheldvalue77","Authorization":"Bearer envheldvalue77","authorization":"Bearer runtimevalue"}`)))
	if want := `{"Authorization":"Bearer [redacted:DEPLOY_VALUE]","authorization":"[redacted:credential]","token":"[redacted:DEPLOY_VALUE]"}`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Bytes stores what the runtime reads back and works with (a run's result, a
// hook's metadata, a session's state, a poll child's answer), so it never
// judges a member's name: its output is the old one, byte for byte.
func TestRedactor_BytesJudgesNoName(t *testing.T) {
	r := New(map[string]string{"DEPLOY_VALUE": "envheldvalue77"}, true).WithSignedURLParams()
	docs := []string{
		`{"final_text":"done","structured":{"token_symbol":"ETH","password_policy":"strict","token":"abc"}}`,
		`{"approval_token":"abc","password":["a","b"],"n":1}`,
		`{"session_token":"abc","token":"cursor","headers":{"Authorization":"Bearer abc"}}`,
		`{"api_key":"envheldvalue77","note":"password=v1"}`,
	}
	for _, m := range keptMembers {
		docs = append(docs, `{`+m+`}`)
	}
	for _, in := range docs {
		if got, was := string(r.Bytes([]byte(in))), string(leafOnlyBytes(r, []byte(in))); got != was {
			t.Errorf("Bytes(%s)\n got %s\n was %s", in, got, was)
		}
	}
	if got := string(r.Bytes([]byte(docs[2]))); !strings.Contains(got, `"session_token":"abc"`) || !strings.Contains(got, `"Bearer abc"`) {
		t.Errorf("a member lost its value: %s", got)
	}
}

// The text rules mask a name ending in one of memberDescriptorWords, and
// still do.
func TestRedactor_MemberDescriptorWordsLeaveTheTextRulesAlone(t *testing.T) {
	r := New(nil, true)
	for word := range memberDescriptorWords {
		if got, want := r.String("db_password_"+word+"=v1"), "db_password_"+word+"=[redacted]"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	if got, want := r.String("token: ${API_TOKEN}"), "token: [redacted]}"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// With the pattern tier off only exact values are masked, by name neither.
func TestRedactor_ToolInputJudgesNoNameWithPatternsOff(t *testing.T) {
	r := New(map[string]string{"DEPLOY_VALUE": "envheldvalue77"}, false)
	in := `{"Authorization":"Bearer abc","password":"hunter2"}`
	if got := string(r.ToolInput([]byte(in))); got != in {
		t.Errorf("changed %s -> %s", in, got)
	}
}

// Without a secret-named member the output is the old one byte for byte, what
// the walk has always rewritten (key order, numbers, escapes) included.
func TestRedactor_ToolInputWithoutSecretMembersComesOutAsBefore(t *testing.T) {
	r := New(map[string]string{"DEPLOY_VALUE": "envheldvalue77"}, true)
	for _, in := range []string{
		`{"b":1,"a":2}`, `{ "n" : 1.50, "big":12345678901234567890, "e":1e3 }`, `{"h":"<a & b>","u":"\u00e9\u2028"}`,
		`{"command":"DB_PASSWORD=v1 ./run --x envheldvalue77"}`, `{"body":"{\"password\":\"v1\"}"}`, `{"a":1,"a":2}`,
		`"password"`, `["password","hunter2"]`, `[]`, `{}`, `null`, `12`, `not json`, `{"password":"x"`, `{"name":"password","value":"x"}`,
		`{"type":"object","properties":{"password":{"type":"string"}},"required":["password"]}`,
	} {
		if got, was := string(r.ToolInput([]byte(in))), string(leafOnlyBytes(r, []byte(in))); got != was {
			t.Errorf("ToolInput(%s)\n got %s\n was %s", in, got, was)
		}
	}
}

// Over every pair of name and value, the new output reveals no text the old
// one hid.
func TestRedactor_ToolInputNeverMasksLessThanBefore(t *testing.T) {
	r := New(map[string]string{"DEPLOY_VALUE": "envheldvalue77", "HEADER_VALUE": "Bearer envheader"}, true)
	names := []string{"password", "Authorization", "Proxy-Authorization", "client_secret", "next_token", "note", "max_tokens"}
	values := []string{
		"", "REALsecret9", "Bearer REALsecret9", "Basic REALsecret9", "sk-abcdefghijklmnopqrs rest", "Bearer sk-abcdefghijklmnopqrs",
		"envheldvalue77", "x envheldvalue77 y", "Bearer envheader", "Bearer envheader2", "password=REALsecret9", "Authorization: Bearer REALsecret9",
		"$cred:tg", "Bearer $cred:tg", "$cred:envheldvalue77", "****", "Bearer ****", "[redacted]", "https://h/x?token=REALsecret9&page=2",
		"-----BEGIN PRIVATE KEY-----\n" + fakePEMBody + "\n-----END PRIVATE KEY-----", "token " + fakeGoogle, fakeStripe("sk"),
	}
	for _, name := range names {
		for _, value := range values {
			for _, v := range []any{value, []any{value, value}, map[string]any{"x": value}} {
				in := mustMarshal(t, map[string]any{name: v})
				got, was := r.ToolInput(in), leafOnlyBytes(r, in)
				if !json.Valid(got) || !keeps(string(got), string(was)) {
					t.Errorf("reveals more than before:\n in  %s\n was %s\n got %s", in, was, got)
				}
			}
		}
	}
}

// Random documents mixing both kinds of member: the shape survives, no planted
// secret does, and a member with an ordinary name keeps its value.
func TestRedactor_ToolInputRandomDocuments(t *testing.T) {
	r := New(nil, true)
	secretNames := []string{"password", "client_secret", "accessToken", "X-Api-Key", "Authorization", "proxy-authorization", "PGPASSWORD", "token"}
	plainNames := []string{"nextPageToken", "$skiptoken", "token_type", "password_env", "max_tokens", "token_usage", "url", "note", "é"}
	rng := rand.New(rand.NewSource(1))
	n := 0
	secret := func() string {
		n++
		return []string{"", "Bearer ", "a \"b\" ", "<&\n"}[rng.Intn(4)] + fmt.Sprintf("PLANTED%d", n)
	}
	// gen returns a value and what masking must make of it.
	var gen func(depth int, secretName bool) (in, want any)
	gen = func(depth int, secretName bool) (any, any) {
		switch k := rng.Intn(8); {
		case k == 0:
			return nil, nil
		case k == 1:
			return rng.Intn(2) == 0, false // want is compared by shape only
		case k == 2:
			f := float64(rng.Intn(1000))
			return f, f
		case k == 3 && depth > 0:
			var in, want []any
			for range rng.Intn(4) {
				a, b := gen(depth-1, secretName)
				in, want = append(in, a), append(want, b)
			}
			return in, want
		case k <= 5 && depth > 0:
			in, want := map[string]any{}, map[string]any{}
			for range rng.Intn(5) {
				names, isSecret := plainNames, rng.Intn(2) == 0
				if isSecret {
					names = secretNames
				}
				name := names[rng.Intn(len(names))]
				in[name], want[name] = gen(depth-1, isSecret)
			}
			return in, want
		case secretName:
			return secret(), "PLANTED"
		default:
			s := fmt.Sprintf("plain %d <&>", rng.Intn(1000))
			return s, s
		}
	}
	var same func(path string, got, want any)
	same = func(path string, got, want any) {
		switch w := want.(type) {
		case map[string]any:
			g, ok := got.(map[string]any)
			if !ok || len(g) != len(w) {
				t.Fatalf("%s: got %v, want the members of %v", path, got, want)
			}
			for k := range w {
				same(path+"/"+k, g[k], w[k])
			}
		case []any:
			g, _ := got.([]any)
			if len(g) != len(w) {
				t.Fatalf("%s: got %v, want %d elements", path, got, len(w))
			}
			for i := range w {
				same(path+"/"+fmt.Sprint(i), g[i], w[i])
			}
		case bool:
			if _, ok := got.(bool); !ok {
				t.Fatalf("%s: got %v, want a bool", path, got)
			}
		case string:
			if s, _ := got.(string); w == "PLANTED" && !strings.HasSuffix(s, "[redacted]") || w != "PLANTED" && s != w {
				t.Fatalf("%s: got %q, want %q", path, got, w)
			}
		default:
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: got %v, want %v", path, got, want)
			}
		}
	}
	for range 3000 {
		v, want := gen(5, false)
		in := mustMarshal(t, v)
		out := r.ToolInput(in)
		var got any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("no longer JSON: %v\n in  %s\n got %s", err, in, out)
		}
		if strings.Contains(string(out), "PLANTED") || !keeps(string(out), string(leafOnlyBytes(r, in))) {
			t.Fatalf("a secret survived:\n in  %s\n got %s", in, out)
		}
		// A nil list is null on the wire; read want back the same way.
		var w any
		if err := json.Unmarshal(mustMarshal(t, want), &w); err != nil {
			t.Fatal(err)
		}
		same("", got, w)
	}
	if n == 0 {
		t.Fatal("no secret was planted")
	}
}

// bigDocs are the documents whose cost must stay near the old walk's.
func bigDocs(size int) map[string]string {
	repeat := func(unit string) string { return "[" + strings.Repeat(unit+",", size/(len(unit)+1)) + "0]" }
	return map[string]string{
		"secret members": repeat(`{"id":1,"password":"hunter2","headers":{"Authorization":"Bearer abc"},"note":"some words here"}`),
		"plain members":  repeat(`{"id":1,"title":"a report","next_page_token":"CAUQAA","note":"some words here"}`),
		"one long name":  `{"` + strings.Repeat("token_", size/6) + `":"x"}`,
		"one long value": `{"password":"` + strings.Repeat("hunter2 ", size/8) + `"}`,
	}
}

func TestRedactor_ToolInputLargeAndDeepDocuments(t *testing.T) {
	r := New(nil, true)
	// encoding/json refuses to decode past 10000 levels, so the walk never
	// recurses further; such a document is returned as it came, as before.
	for _, depth := range []int{9_000, 20_000} {
		for _, pair := range [][2]string{{`[`, `]`}, {`{"token":`, `}`}} {
			in := strings.Repeat(pair[0], depth) + `"v1"` + strings.Repeat(pair[1], depth)
			got := string(r.ToolInput([]byte(in)))
			want := in
			if depth < 10_000 && pair[0] != "[" {
				want = strings.Replace(in, `"v1"`, `"[redacted]"`, 1)
			}
			if got != want {
				t.Errorf("depth %d of %s: wrong output", depth, pair[0])
			}
		}
	}
	for name, doc := range bigDocs(2 << 20) {
		in := []byte(doc)
		began := time.Now()
		out := r.ToolInput(in)
		took := time.Since(began)
		if !json.Valid(out) || strings.Contains(string(out), "hunter2") {
			t.Errorf("%s: a wrong document came out", name)
		}
		if took > time.Minute && os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" {
			t.Errorf("%s: 2 MiB took %s", name, took)
		}
	}
}

func BenchmarkToolInput(b *testing.B) {
	r := New(nil, true)
	for name, doc := range bigDocs(16 << 20) {
		in := []byte(doc)
		for walk, f := range map[string]func([]byte) []byte{
			"before": func(in []byte) []byte { return leafOnlyBytes(r, in) }, "now": r.ToolInput,
		} {
			b.Run(name+"/"+walk, func(b *testing.B) {
				b.SetBytes(int64(len(in)))
				for range b.N {
					f(in)
				}
			})
		}
	}
}
