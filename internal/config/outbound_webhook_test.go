package config

import (
	"encoding/json"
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

func TestValidateOutboundWebhook_RefusesWhatWouldMisdirectOrLeak(t *testing.T) {
	cases := map[string]func(*OutboundWebhook){
		"http scheme":            func(w *OutboundWebhook) { w.URL = "http://crm.example.com/hooks/{topic}" },
		"explicit port":          func(w *OutboundWebhook) { w.URL = "https://crm.example.com:8443/hooks/{topic}" },
		"userinfo":               func(w *OutboundWebhook) { w.URL = "https://u:p@crm.example.com/hooks/{topic}" },
		"query in url":           func(w *OutboundWebhook) { w.URL = "https://crm.example.com/hooks/{topic}?a=b" },
		"percent in url":         func(w *OutboundWebhook) { w.URL = "https://crm.example.com/ho%6fks/{topic}" },
		"dot segment":            func(w *OutboundWebhook) { w.URL = "https://crm.example.com/a/../{topic}" },
		"uppercase host":         func(w *OutboundWebhook) { w.URL = "https://CRM.example.com/hooks/{topic}" },
		"placeholder in host":    func(w *OutboundWebhook) { w.URL = "https://{topic}.example.com/hooks" },
		"partial placeholder":    func(w *OutboundWebhook) { w.URL = "https://crm.example.com/hooks/a-{topic}" },
		"undeclared placeholder": func(w *OutboundWebhook) { w.URL = "https://crm.example.com/{other}/{topic}" },
		"path param not in url":  func(w *OutboundWebhook) { w.URL = "https://crm.example.com/hooks" },
		"literal credential":     func(w *OutboundWebhook) { w.Auth.Credential = "sk-live-123" },
		"kind without cred":      func(w *OutboundWebhook) { w.Auth = OutboundWebhookAuth{Kind: "bearer"} },
		"none with cred":         func(w *OutboundWebhook) { w.Auth.Kind = "none" },
		"header kind no header":  func(w *OutboundWebhook) { w.Auth.Kind = "header" },
		"literal signing secret": func(w *OutboundWebhook) { w.SigningSecret = "shh" },
		"reserved header":        func(w *OutboundWebhook) { w.Headers = map[string]string{"X-Loomcycle-Delivery": "x"} },
		"host header":            func(w *OutboundWebhook) { w.Headers = map[string]string{"Host": "evil.example"} },
		"header clashes w/ auth": func(w *OutboundWebhook) { w.Headers = map[string]string{"authorization": "Bearer x"} },
		"cred inside a value":    func(w *OutboundWebhook) { w.Headers = map[string]string{"X-K": "Token $cred:extra"} },
		"header newline":         func(w *OutboundWebhook) { w.Headers = map[string]string{"X-K": "a\r\nX-Evil: b"} },
		"optional path param":    func(w *OutboundWebhook) { p := w.Params["topic"]; p.Required = ptrBool(false); w.Params["topic"] = p },
		"enum value not a path":  func(w *OutboundWebhook) { p := w.Params["topic"]; p.Enum = []string{"a/b"}; w.Params["topic"] = p },
		"bad pattern":            func(w *OutboundWebhook) { p := w.Params["urgency"]; p.Pattern = "("; w.Params["urgency"] = p },
		"empty modes":            func(w *OutboundWebhook) { w.Modes = []string{} },
		"unknown mode":           func(w *OutboundWebhook) { w.Modes = []string{"stream"} },
		"timeout over ceiling":   func(w *OutboundWebhook) { w.TimeoutMS = MaxOutboundTimeoutMS + 1 },
		"schema on GET":          func(w *OutboundWebhook) { w.Method = "GET"; w.BodySchema = json.RawMessage(`{"type":"object"}`) },
		"signing on GET":         func(w *OutboundWebhook) { w.Method = "GET"; w.SigningSecret = "$cred:s" },
		"unsupported keyword":    func(w *OutboundWebhook) { w.BodySchema = json.RawMessage(`{"type":"object","oneOf":[]}`) },
		"zero rate":              func(w *OutboundWebhook) { w.RateLimit = &WebhookRateLimit{} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			w := validOutbound()
			mutate(&w)
			if err := ValidateOutboundWebhook(w); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestValidateOutboundWebhook_NeverQuotesALiteralSecret(t *testing.T) {
	for _, mutate := range []func(*OutboundWebhook){
		func(w *OutboundWebhook) { w.Auth.Credential = "sk-live-SECRETVALUE" },
		func(w *OutboundWebhook) { w.SigningSecret = "sk-live-SECRETVALUE" },
		func(w *OutboundWebhook) { w.Headers = map[string]string{"X-K": "sk-live-SECRETVALUE\n"} },
	} {
		w := validOutbound()
		mutate(&w)
		err := ValidateOutboundWebhook(w)
		if err == nil {
			t.Fatal("accepted")
		}
		if strings.Contains(err.Error(), "SECRETVALUE") {
			t.Fatalf("the refusal quotes the value: %v", err)
		}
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
	for name, params := range map[string]string{
		"missing required":   `{}`,
		"null required":      `{"id":null}`,
		"undeclared":         `{"id":"a","extra":"b"}`,
		"slash":              `{"id":"a/b"}`,
		"dotdot":             `{"id":".."}`,
		"percent":            `{"id":"a%2Fb"}`,
		"query in path":      `{"id":"a?x=1"}`,
		"fragment":           `{"id":"a#b"}`,
		"at sign":            `{"id":"a@evil.example"}`,
		"empty":              `{"id":""}`,
		"object":             `{"id":{"a":1}}`,
		"array":              `{"id":["a"]}`,
		"bool for string":    `{"id":true}`,
		"string for integer": `{"id":"a","n":"x"}`,
		"float for integer":  `{"id":"a","n":1.5}`,
		"too long":           `{"id":"` + strings.Repeat("a", maxOutboundPathParamLen+1) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if base, query, err := w.BuildURL(rawParams(t, params)); err == nil {
				t.Fatalf("accepted: %q ? %q", base, query)
			}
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
	bad := []string{
		`[]`, `{"title":"hi"}`, `{"title":"","score":1}`, `{"title":"hi","score":1.5}`,
		`{"title":"hi","score":101}`, `{"title":"hi","score":1,"extra":1}`,
		`{"title":"hi","score":1,"tags":["a","b","a"]}`, `{"title":"hi","score":1,"tags":["c"]}`,
		`{"title":"hi","score":1,"kind":"y"}`, `{"title":"hi","score":1} {}`, `not json`,
	}
	for _, b := range bad {
		if err := ValidateBody(schema, json.RawMessage(b)); err == nil {
			t.Errorf("%s accepted", b)
		}
	}
	if err := ValidateBody(nil, json.RawMessage(`anything`)); err != nil {
		t.Errorf("no schema must accept every body: %v", err)
	}
}

func TestValidateBody_NeverQuotesTheBody(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"a":{"type":"string","enum":["x"]}}}`)
	for _, b := range []string{`{"SECRETKEY":1}`, `{"a":"SECRETVALUE"}`} {
		err := ValidateBody(schema, json.RawMessage(b))
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", b, err)
		}
	}
}

func TestCheckBodySchema_RefusesWhatItWouldNotEnforce(t *testing.T) {
	deep := strings.Repeat(`{"items":`, maxBodySchemaDepth+1) + `{}` + strings.Repeat(`}`, maxBodySchemaDepth+1)
	for _, s := range []string{
		`{"$ref":"#/x"}`, `{"type":"object","patternProperties":{}}`, `{"type":"strng"}`,
		`{"type":["string","null"]}`, `{"format":"email"}`, `{"enum":[{"a":1}]}`, `{"minLength":-1}`,
		`{"additionalProperties":false,"required":["a"]}`, deep, `{} {}`,
	} {
		if err := CheckBodySchema(json.RawMessage(s)); err == nil {
			t.Errorf("%s accepted", s)
		}
	}
}

func TestValidateBody_RefusesABodyTwoParsersWouldReadDifferently(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"to":{"enum":["ops"]},"n":{"type":"object"}}}`)
	for name, b := range map[string]string{
		"duplicate key":        `{"to":"attacker","to":"ops"}`,
		"nested duplicate key": `{"to":"ops","n":{"a":1,"a":2}}`,
		"duplicate in array":   `{"to":"ops","n":{"l":[{"k":1,"k":2}]}}`,
		"invalid utf-8":        "{\"to\":\"ops\",\"x\":\"\xff\"}",
		"two values":           `{"to":"ops"} {"to":"attacker"}`,
		"keys differ by case":  `{"To":"attacker","to":"ops"}`,
		"kelvin sign key":      "{\"to\":\"ops\",\"k\":1,\"\u212a\":2}",
		"lone surrogate value": `{"to":"ops","x":"\ud800"}`,
		"lone surrogate key":   `{"to":"ops","\udc00":1}`,
		// A replacement character written elsewhere must not excuse one.
		"lone surrogate beside a literal U+FFFD": "{\"to\":\"ops\",\"r\":\"" + "\ufffd" + "\",\"x\":\"\\ud800\"}",
		"high then high":                         `{"to":"ops","x":"\ud83d\ud83d"}`,
		"high then text":                         `{"to":"ops","x":"\ud83dab"}`,
		"low first":                              `{"to":"ops","x":"\ude00\ud83d"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateBody(schema, json.RawMessage(b)); err == nil {
				t.Fatal("accepted")
			}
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

func TestValidateOutboundWebhooks_HostsAreBareNamesListedOnce(t *testing.T) {
	if err := validateOutboundWebhooks(OutboundWebhooksConfig{Hosts: []string{"example.com", "hooks.slack.com"}}); err != nil {
		t.Fatal(err)
	}
	for _, hosts := range [][]string{
		{"https://example.com"}, {"example.com:443"}, {"example.com/path"}, {"Example.com"}, {"example.com", "example.com"}, {""},
	} {
		if err := validateOutboundWebhooks(OutboundWebhooksConfig{Hosts: hosts}); err == nil {
			t.Errorf("%v accepted", hosts)
		}
	}
}

func TestValidateOutboundWebhooks_PrivateHostAllowlistIsCheckedLikeTheOthers(t *testing.T) {
	if err := validateOutboundWebhooks(OutboundWebhooksConfig{PrivateHostAllowlist: []string{"hooks.internal", "10.1.0.0/16"}}); err != nil {
		t.Fatal(err)
	}
	if err := validateOutboundWebhooks(OutboundWebhooksConfig{PrivateHostAllowlist: []string{"10.1.0.0/99"}}); err == nil {
		t.Fatal("a malformed range was accepted")
	}
}
