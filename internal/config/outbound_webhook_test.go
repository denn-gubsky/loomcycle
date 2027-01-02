package config

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func validOutbound() OutboundWebhook {
	return OutboundWebhook{
		URL:  "https://crm.example.com/hooks/alerts/{topic}",
		Auth: OutboundWebhookAuth{Credential: "$cred:crm-token"},
		Params: map[string]OutboundWebhookParam{
			"topic":   {In: "path", Enum: []string{"mentions", "crises"}},
			"urgency": {In: "query", Pattern: "^(low|high)$", Required: ptrBool(false)},
		},
	}
}

func ptrBool(b bool) *bool { return &b }

func TestValidateOutboundWebhook_AcceptsTheRFCExample(t *testing.T) {
	w := validOutbound()
	w.Headers = map[string]string{"X-Source": "loomcycle", "X-Api-Extra": "$cred:extra"}
	w.SigningSecret = "$cred:crm-signing"
	w.BodySchema = json.RawMessage(`{"type":"object","required":["title"],"properties":{"title":{"type":"string"}}}`)
	if err := ValidateOutboundWebhook(w); err != nil {
		t.Fatalf("valid definition refused: %v", err)
	}
	r := w.Resolved()
	if r.Method != "POST" || r.Auth.Kind != OutboundAuthBearer || len(r.Modes) != 2 || r.TimeoutMS != DefaultOutboundTimeoutMS {
		t.Fatalf("defaults not filled: %+v", r)
	}
	// The signing secret is listed with the credentials that are sent: it
	// is held to the same URL rule, or a definition could collect MACs
	// under a key stored for another destination.
	if got := strings.Join(w.CredentialRefs(), ","); got != "crm-signing,crm-token,extra" {
		t.Fatalf("CredentialRefs = %q", got)
	}
}

// Each row is validOutbound with one JSON change, as an author would write it.
func TestValidateOutboundWebhook_RefusesWhatWouldMisdirectOrLeak(t *testing.T) {
	const notHere = "the sender sets this header itself"
	for _, tc := range []struct{ name, change, want string }{
		{"http scheme", `{"url":"http://crm.example.com/hooks/{topic}"}`, "must be an https URL"},
		{"explicit port", `{"url":"https://crm.example.com:8443/hooks/{topic}"}`, "a port is not allowed"},
		{"userinfo", `{"url":"https://u:p@crm.example.com/hooks/{topic}"}`, "user or password"},
		{"query in url", `{"url":"https://crm.example.com/{topic}/hooks?a=b"}`, "a URL with a query"},
		{"percent in url", `{"url":"https://crm.example.com/ho%6fks/{topic}"}`, "percent-encoding"},
		{"dot segment", `{"url":"https://crm.example.com/a/../{topic}"}`, ". or .. path segment"},
		{"uppercase host", `{"url":"https://CRM.example.com/hooks/{topic}"}`, "canonical form"},
		{"placeholder in host", `{"url":"https://{topic}.example.com/hooks"}`, "must be an https URL"},
		{"partial placeholder", `{"url":"https://crm.example.com/hooks/a-{topic}"}`, "a placeholder is a whole path segment"},
		{"undeclared placeholder", `{"url":"https://crm.example.com/{other}/{topic}"}`, `{other} needs a parameter "other"`},
		{"path param not in url", `{"url":"https://crm.example.com/hooks"}`, "no {topic} segment"},
		{"literal credential", `{"auth":{"credential":"sk-live-SECRET"}}`, "auth.credential takes only a stored credential"},
		{"kind without cred", `{"auth":{"kind":"bearer","credential":""}}`, "required with auth.kind bearer"},
		{"none with cred", `{"auth":{"kind":"none"}}`, "auth.kind is none"},
		{"header kind no header", `{"auth":{"kind":"header"}}`, "auth.header: required"},
		{"literal signing secret", `{"signing_secret":"SECRET"}`, "signing_secret takes only a stored credential"},
		{"reserved header", `{"headers":{"X-Loomcycle-Delivery":"x"}}`, notHere},
		{"host header", `{"headers":{"Host":"evil.example"}}`, notHere},
		{"header clashes with auth", `{"headers":{"authorization":"Bearer x"}}`, "auth already sets this header"},
		{"cred inside a value", `{"headers":{"X-K":"Token $cred:extra"}}`, "must be the whole value"},
		{"header newline", `{"headers":{"X-K":"SECRET\r\nX-Evil: b"}}`, "control character"},
		{"optional path param", `{"params":{"topic":{"in":"path","required":false}}}`, "always required"},
		{"enum value not a path", `{"params":{"topic":{"in":"path","enum":["a/b"]}}}`, "params.topic.enum[0]"},
		{"bad pattern", `{"params":{"urgency":{"in":"query","pattern":"("}}}`, "not a valid expression"},
		{"empty modes", `{"modes":[]}`, "an empty list allows nothing"},
		{"unknown mode", `{"modes":["stream"]}`, `"stream" is not one of`},
		{"timeout over ceiling", fmt.Sprintf(`{"timeout_ms":%d}`, MaxOutboundTimeoutMS+1), "timeout_ms"},
		{"schema on GET", `{"method":"GET","body_schema":{"type":"object"}}`, "body_schema: GET sends no body"},
		{"signing on GET", `{"method":"GET","signing_secret":"$cred:s"}`, "signing_secret: the signature is over the body"},
		{"unsupported keyword", `{"body_schema":{"type":"object","oneOf":[]}}`, `unknown field "oneOf"`},
		{"zero rate", `{"rate_limit":{}}`, "rate_limit.requests_per_minute"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := validOutbound()
			if err := json.Unmarshal([]byte(tc.change), &w); err != nil {
				t.Fatal(err)
			}
			err := ValidateOutboundWebhook(w)
			wantError(t, err, tc.want)
			if strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the refusal quotes the literal secret: %v", err)
			}
		})
	}
}

func TestOutboundWebhook_CoverURLIsThePrefixBeforeTheFirstPlaceholder(t *testing.T) {
	for url, want := range map[string]string{
		"https://crm.example.com/hooks/alerts/{topic}":   "https://crm.example.com/hooks/alerts",
		"https://crm.example.com/{topic}/alerts":         "https://crm.example.com",
		"https://crm.example.com/hooks/alerts/":          "https://crm.example.com/hooks/alerts",
		"https://crm.example.com":                        "https://crm.example.com",
		"https://crm.example.com/a/{topic}/b/{urgency}/": "https://crm.example.com/a",
	} {
		if got := (OutboundWebhook{URL: url}).CoverURL(); got != want {
			t.Errorf("CoverURL(%q) = %q, want %q", url, got, want)
		}
	}
}

func rawParams(t *testing.T, s string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestOutboundWebhook_BuildURLFillsOnlyDeclaredSlots(t *testing.T) {
	w := validOutbound()
	base, query, err := w.BuildURL(rawParams(t, `{"topic":"mentions","urgency":"high"}`))
	if err != nil {
		t.Fatal(err)
	}
	if base != "https://crm.example.com/hooks/alerts/mentions" || query != "urgency=high" {
		t.Fatalf("got %q ? %q", base, query)
	}
	// The optional query parameter may be left out; the base is unchanged.
	base, query, err = w.BuildURL(rawParams(t, `{"topic":"crises"}`))
	if err != nil || base != "https://crm.example.com/hooks/alerts/crises" || query != "" {
		t.Fatalf("got %q ? %q, %v", base, query, err)
	}
}

func TestOutboundWebhook_BuildURLRefusesValuesThatWouldLeaveTheSlot(t *testing.T) {
	w := OutboundWebhook{
		URL: "https://crm.example.com/hooks/{id}",
		Params: map[string]OutboundWebhookParam{
			"id": {In: "path"},
			"n":  {In: "query", Type: "integer", Required: ptrBool(false)},
		},
	}
	const pathValue = "a path value may hold only letters"
	for params, want := range map[string]string{
		`{}`:                      "params.id: required",
		`{"id":null}`:             "params.id: required",
		`{"id":"a","extra":"b"}`:  `"extra" is not a parameter`,
		`{"id":"a/b"}`:            pathValue,
		`{"id":".."}`:             pathValue,
		`{"id":"a%2Fb"}`:          pathValue,
		`{"id":"a?x=1"}`:          pathValue,
		`{"id":"a#b"}`:            pathValue,
		`{"id":"a@evil.example"}`: pathValue,
		`{"id":""}`:               "may not be empty",
		`{"id":{"a":1}}`:          "must be a string, a number or a boolean",
		`{"id":["a"]}`:            "must be a string, a number or a boolean",
		`{"id":true}`:             "params.id: must be a string",
		`{"id":"a","n":"x"}`:      "params.n: must be an integer",
		`{"id":"a","n":1.5}`:      "params.n: must be an integer",
		`{"id":"` + strings.Repeat("a", maxOutboundPathParamLen+1) + `"}`: "longer than",
	} {
		t.Run(params[:min(len(params), 30)], func(t *testing.T) {
			_, _, err := w.BuildURL(rawParams(t, params))
			wantError(t, err, want)
		})
	}
	// A query value is escaped, never able to add a second parameter.
	w.Params["q"] = OutboundWebhookParam{In: "query", Required: ptrBool(false)}
	_, query, err := w.BuildURL(rawParams(t, `{"id":"a","q":"x&admin=1 #f"}`))
	if err != nil {
		t.Fatal(err)
	}
	if query != "q=x%26admin%3D1+%23f" {
		t.Fatalf("query = %q", query)
	}
}

func TestValidateBody_HoldsABodyToTheSchema(t *testing.T) {
	schema := json.RawMessage(`{
		"type":"object","required":["title","score"],"additionalProperties":false,
		"properties":{
			"title":{"type":"string","minLength":1,"maxLength":10},
			"score":{"type":"integer","minimum":0,"maximum":100},
			"tags":{"type":"array","maxItems":2,"items":{"type":"string","enum":["a","b"]}},
			"kind":{"enum":["x",1,true,null]}
		}}`)
	if err := CheckBodySchema(schema); err != nil {
		t.Fatal(err)
	}
	ok := []string{
		`{"title":"hi","score":5}`,
		`{"title":"hi","score":5.0,"tags":["a","b"],"kind":1.0}`,
		`{"title":"hi","score":0,"kind":null}`,
	}
	for _, b := range ok {
		if err := ValidateBody(schema, json.RawMessage(b)); err != nil {
			t.Errorf("%s refused: %v", b, err)
		}
	}
	for b, want := range map[string]string{
		`[]`:                                            "$ must be an object",
		`{"title":"hi"}`:                                "$.score is required",
		`{"title":"","score":1}`:                        "$.title is shorter",
		`{"title":"hi","score":1.5}`:                    "$.score must be an integer",
		`{"title":"hi","score":101}`:                    "$.score is above 100",
		`{"title":"hi","score":1,"SECRET":1}`:           "a field the schema does not declare",
		`{"title":"hi","score":1,"tags":["a","b","a"]}`: "$.tags has more than 2 items",
		`{"title":"hi","score":1,"tags":["SECRET"]}`:    "$.tags[0] is not one of",
		`{"title":"hi","score":1,"kind":"y"}`:           "$.kind is not one of",
		`{"title":"hi","score":1} {}`:                   "more than one JSON value",
		`not json`:                                      "not valid JSON",
	} {
		t.Run(b, func(t *testing.T) {
			err := ValidateBody(schema, json.RawMessage(b))
			wantError(t, err, want)
			if strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the refusal quotes the body: %v", err)
			}
		})
	}
	if err := ValidateBody(nil, json.RawMessage(`anything`)); err != nil {
		t.Errorf("no schema must accept every body: %v", err)
	}
}

func TestCheckBodySchema_RefusesWhatItWouldNotEnforce(t *testing.T) {
	deep := strings.Repeat(`{"items":`, maxBodySchemaDepth+1) + `{}` + strings.Repeat(`}`, maxBodySchemaDepth+1)
	for schema, want := range map[string]string{
		`{"$ref":"#/x"}`: `unknown field "$ref"`,
		`{"type":"object","patternProperties":{}}`:        `unknown field "patternProperties"`,
		`{"type":"strng"}`:                                `"strng" is not one of`,
		`{"type":["string","null"]}`:                      "cannot unmarshal array",
		`{"format":"email"}`:                              `unknown field "format"`,
		`{"enum":[{"a":1}]}`:                              "$.enum[0]",
		`{"minLength":-1}`:                                "$.minLength: may not be negative",
		`{"additionalProperties":false,"required":["a"]}`: `"a" is required but not a property`,
		deep:    "nested deeper",
		`{} {}`: "more than one JSON value",
	} {
		t.Run(schema[:min(len(schema), 40)], func(t *testing.T) {
			wantError(t, CheckBodySchema(json.RawMessage(schema)), want)
		})
	}
}

func TestValidateBody_RefusesABodyTwoParsersWouldReadDifferently(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"to":{"enum":["ops"]},"n":{"type":"object"}}}`)
	const (
		twice     = "the same key twice"
		surrogate = "not half of a pair"
	)
	for _, tc := range []struct{ name, body, want string }{
		{"duplicate key", `{"to":"attacker","to":"ops"}`, twice},
		{"nested duplicate key", `{"to":"ops","n":{"a":1,"a":2}}`, twice},
		{"duplicate in array", `{"to":"ops","n":{"l":[{"k":1,"k":2}]}}`, twice},
		{"keys differ by case", `{"To":"attacker","to":"ops"}`, twice},
		{"kelvin sign key", "{\"to\":\"ops\",\"k\":1,\"\u212a\":2}", twice},
		{"invalid utf-8", "{\"to\":\"ops\",\"x\":\"\xff\"}", "not valid UTF-8"},
		{"two values", `{"to":"ops"} {"to":"attacker"}`, "more than one JSON value"},
		{"lone surrogate value", `{"to":"ops","x":"\ud800"}`, surrogate},
		{"lone surrogate key", `{"to":"ops","\udc00":1}`, surrogate},
		// A replacement character written elsewhere must not excuse one.
		{"lone surrogate beside a literal U+FFFD", "{\"to\":\"ops\",\"r\":\"\ufffd\",\"x\":\"\\ud800\"}", surrogate},
		{"high then high", `{"to":"ops","x":"\ud83d\ud83d"}`, surrogate},
		{"high then text", `{"to":"ops","x":"\ud83dab"}`, surrogate},
		{"low first", `{"to":"ops","x":"\ude00\ud83d"}`, surrogate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantError(t, ValidateBody(schema, json.RawMessage(tc.body)), tc.want)
		})
	}
	// The same key in two different objects, and a key equal to a value, are
	// not duplicates.
	for _, b := range []string{
		`{"to":"ops","n":{"to":"x","l":[{"to":1},{"to":2}],"k":"to"}}`,
		`{"to":"ops","n":{"a":{"a":{"a":[]}},"b":"a"}}`,
		`[]`, `"s"`, `1`,
		// A surrogate pair, and a replacement character written as itself.
		`{"emoji":"\ud83d\ude00"}`, "{\"r\":\"\ufffd\"}",
		// An escaped backslash followed by text that looks like an escape.
		`{"p":"C:\\ud800"}`, `{"p":"\\\\\ud83d\ude00"}`,
	} {
		if err := CheckBodyUnambiguous(json.RawMessage(b)); err != nil {
			t.Errorf("%s refused: %v", b, err)
		}
	}
}

// outbound_webhooks.hosts takes bare host names, each once; the private
// allowlist takes what the other private host allowlists take.
func TestValidateOutboundWebhooks_Hosts(t *testing.T) {
	ok := OutboundWebhooksConfig{Hosts: []string{"example.com", "hooks.slack.com"}, PrivateHostAllowlist: []string{"hooks.internal", "10.1.0.0/16"}}
	if err := validateOutboundWebhooks(ok); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"https://example.com", "example.com:443", "example.com/path", "Example.com", ""} {
		t.Run(host, func(t *testing.T) {
			wantError(t, validateOutboundWebhooks(OutboundWebhooksConfig{Hosts: []string{host}}), "hosts[0]", "not a bare host name")
		})
	}
	wantError(t, validateOutboundWebhooks(OutboundWebhooksConfig{Hosts: []string{"example.com", "example.com"}}), "hosts[1]", "listed twice")
	wantError(t, validateOutboundWebhooks(OutboundWebhooksConfig{PrivateHostAllowlist: []string{"10.1.0.0/99"}}), "private_host_allowlist", "10.1.0.0/99")
}

const teamsURL = "https://flows.example.com:443/workflows/0123456789abcdef/triggers/manual/paths/invoke?api-version=2016-06-01&sp=%2Ftriggers%2Fmanual%2Frun&sv=1.0&sig=aB3-SECRET_signature-value"

func TestValidateOutboundWebhook_URLCredentialIsAWholeReferenceAndStandsAlone(t *testing.T) {
	ok := OutboundWebhook{URL: "https://flows.example.com", URLCredential: "$cred:people-hook-1"}
	if err := ValidateOutboundWebhook(ok); err != nil {
		t.Fatal(err)
	}
	if refs := ok.CredentialRefs(); len(refs) != 1 || refs[0] != "people-hook-1" {
		t.Fatalf("CredentialRefs = %v", refs)
	}
	for name, tc := range map[string]struct{ change, want string }{
		"a literal":       {`{"url_credential":"` + teamsURL + `"}`, "takes only a stored credential"},
		"a partial value": {`{"url_credential":"https://h/$cred:x"}`, "takes only a stored credential"},
		"a query param":   {`{"params":{"q":{"in":"query"}}}`, "params are not allowed"},
		"a placeholder":   {`{"url":"https://flows.example.com/{t}","params":{"t":{"in":"path"}}}`, "no {placeholder}"},
	} {
		t.Run(name, func(t *testing.T) {
			w := ok
			if err := json.Unmarshal([]byte(tc.change), &w); err != nil {
				t.Fatal(err)
			}
			err := ValidateOutboundWebhook(w)
			wantError(t, err, tc.want)
			if strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the refusal quotes the literal: %v", err)
			}
		})
	}
}

func TestOutboundWebhook_SecretURLKeepsTheQueryAsStored(t *testing.T) {
	w := OutboundWebhook{URL: "https://flows.example.com"}
	base, query, err := w.SecretURL(teamsURL)
	if err != nil {
		t.Fatal(err)
	}
	if base != "https://flows.example.com/workflows/0123456789abcdef/triggers/manual/paths/invoke" {
		t.Errorf("base = %q", base)
	}
	if query != teamsURL[strings.Index(teamsURL, "?"):] {
		t.Errorf("query = %q", query)
	}
	// At the ceiling, and one past it.
	long := "https://flows.example.com/in?sig="
	if _, _, err := w.SecretURL(long + strings.Repeat("s", maxOutboundSecretURLLen-len(long))); err != nil {
		t.Errorf("a value of %d characters: %v", maxOutboundSecretURLLen, err)
	}
	if _, _, err := w.SecretURL(long + strings.Repeat("s", maxOutboundSecretURLLen-len(long)+1)); err == nil {
		t.Error("a value past the ceiling was accepted")
	}
}

func TestOutboundWebhook_SecretURLRefusesWhatLeavesThePublicURL(t *testing.T) {
	w := OutboundWebhook{URL: "https://hooks.example.com/services"}
	for _, v := range []string{
		"https://hooks.example.com/services/T0/B0/x", "https://HOOKS.example.com:443/services/T0", "https://hooks.example.com/services?k=v",
	} {
		if _, _, err := w.SecretURL(v); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
	for _, v := range []string{
		"", "SECRET", "http://hooks.example.com/services/SECRET", "//hooks.example.com/services/SECRET",
		"https://evil.example.com/services/SECRET", "https://hooks.example.com.evil.com/services/SECRET",
		"https://hooks.example.com:8443/services/SECRET", "https://hooks.example.com@evil.com/services/SECRET",
		"https://SECRET@hooks.example.com/services/x", "https://hooks.example.com/services-SECRET", "https://hooks.example.com/SECRET",
		"https://hooks.example.com/services/../SECRET", "https://hooks.example.com/services/%2e%2e/SECRET", "https://hooks.example.com/services//SECRET",
		"https://hooks.example.com/services/SECRET#f", "https://hooks.example.com/services/SECRET\n", "https://hooks.example.com/services/SECRET?a=\r\nX: y",
		"https://hooks.example.com\\@evil.com/services/SECRET", "https://evil.com?https://hooks.example.com/services/SECRET",
	} {
		_, _, err := w.SecretURL(v)
		if err == nil {
			t.Errorf("%q was accepted", v)
		} else if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "evil") {
			t.Errorf("%q: the refusal quotes the value: %v", v, err)
		}
	}
}

func TestDropDefaultPort_TouchesOnlyTheHostsDefaultPort(t *testing.T) {
	for in, want := range map[string]string{
		"https://h.example.com:443":        "https://h.example.com",
		"https://h.example.com:443/a:443":  "https://h.example.com/a:443",
		"https://h.example.com:443?a=:443": "https://h.example.com?a=:443",
		"https://h.example.com:8443/a":     "https://h.example.com:8443/a",
		"http://h.example.com:443/a":       "http://h.example.com:443/a",
	} {
		if got := DropDefaultPort(in); got != want {
			t.Errorf("DropDefaultPort(%q) = %q, want %q", in, got, want)
		}
	}
}
