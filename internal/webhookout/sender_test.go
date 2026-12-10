package webhookout

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/sigv1"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// fakeCreds holds credentials keyed "<scope>/<scope_id>/<name>" and resolves
// as the engine does for the arguments a sender passes: the user's first when
// a user is given, then the tenant's; a restricted one only for a URL its
// list covers, and only on a pinnable context.
type fakeCreds struct {
	rows  map[string]credential.Resolved
	calls []string
}

func (f *fakeCreds) ResolveFor(ctx context.Context, tenantID, agentName, userID, name, target string) (credential.Resolved, bool, error) {
	f.calls = append(f.calls, "agent="+agentName+" user="+userID+" name="+name+" target="+target)
	keys := []string{"tenant//" + name}
	if userID != "" {
		keys = append([]string{"user/" + userID + "/" + name}, keys...)
	}
	for _, k := range keys {
		res, ok := f.rows[k]
		if !ok {
			continue
		}
		if res.AllowedURLs != nil {
			if !credential.URLAllowed(res.AllowedURLs, target) {
				return credential.Resolved{}, false, credential.ErrURLNotAllowed
			}
			if !netguard.Pin(ctx) {
				return credential.Resolved{}, false, credential.ErrNotPinnable
			}
		}
		return res, true, nil
	}
	return credential.Resolved{}, false, nil
}

func cred(value string, urls ...string) credential.Resolved {
	return credential.Resolved{Value: value, AllowedURLs: &urls}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(status int, body string, headers ...string) *http.Response {
	h := http.Header{}
	for i := 0; i+1 < len(headers); i += 2 {
		h.Set(headers[i], headers[i+1])
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

type sent struct {
	req  *http.Request
	body string
}

// sender returns a Sender whose requests are captured, not dialed.
func sender(creds *fakeCreds, resp func(*http.Request) (*http.Response, error)) (*Sender, *[]sent) {
	var got []sent
	s := &Sender{Now: func() time.Time { return time.Unix(1_800_000_000, 0) }}
	if creds != nil {
		s.Credentials = creds
	}
	s.transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		var b []byte
		if r.Body != nil {
			b, _ = io.ReadAll(r.Body)
		}
		got = append(got, sent{req: r, body: string(b)})
		if resp == nil {
			return reply(200, `{"ok":true}`, "Content-Type", "application/json"), nil
		}
		return resp(r)
	})
	return s, &got
}

func row(def string) store.OutboundWebhookDefRow {
	return store.OutboundWebhookDefRow{TenantID: "acme", Scope: store.OutboundWebhookScopeTenant, Name: "crm-alerts", Definition: json.RawMessage(def)}
}

func params(t *testing.T, s string) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func wantRefusal(t *testing.T, err error, want string) {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) || !strings.Contains(r.Msg, want) {
		t.Fatalf("got %v, want a refusal containing %q", err, want)
	}
}

const crm = `{"url":"https://crm.example.com/hooks/{topic}","auth":{"credential":"$cred:crm-token"},
 "headers":{"X-Source":"loomcycle","X-Extra":"$cred:extra"},"signing_secret":"$cred:signing",
 "params":{"topic":{"in":"path"},"urgency":{"in":"query","required":false}}}`

func crmCreds() *fakeCreds {
	return &fakeCreds{rows: map[string]credential.Resolved{
		"tenant//crm-token": cred("tok-SECRET-1", "https://crm.example.com/hooks"),
		"tenant//extra":     cred("xtr-SECRET-2", "https://crm.example.com"),
		"tenant//signing":   cred("sig-SECRET-3", "https://crm.example.com/hooks"),
	}}
}

func TestAttempt_BuildsTheRequestTheDefinitionDescribes(t *testing.T) {
	creds := crmCreds()
	s, got := sender(creds, nil)
	body := `{"title":"hi"}`
	resp, err := s.Attempt(context.Background(), Request{
		Row: row(crm), Params: params(t, `{"topic":"mentions","urgency":"high"}`), Body: json.RawMessage(body), DeliveryID: "d-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 200 || resp.Body != `{"ok":true}` || resp.Headers["Content-Type"] != "application/json" || resp.Host != "crm.example.com" {
		t.Fatalf("response: %+v", resp)
	}
	r := (*got)[0]
	if r.req.Method != "POST" || r.req.URL.String() != "https://crm.example.com/hooks/mentions?urgency=high" || r.body != body {
		t.Fatalf("request: %s %s %q", r.req.Method, r.req.URL, r.body)
	}
	h := r.req.Header
	if h.Get("Authorization") != "Bearer tok-SECRET-1" || h.Get("X-Extra") != "xtr-SECRET-2" || h.Get("X-Source") != "loomcycle" {
		t.Fatalf("headers: %v", h)
	}
	if h.Get(HeaderWebhook) != "crm-alerts" || h.Get(HeaderDelivery) != "d-1" || h.Get("Content-Type") != "application/json" {
		t.Fatalf("labels: %v", h)
	}
	if !sigv1.Verify("sig-SECRET-3", []byte(body), h.Get(HeaderSignature), time.Unix(1_800_000_000, 0), time.Minute) {
		t.Fatalf("the signature does not verify over the bytes sent: %q", h.Get(HeaderSignature))
	}
	// Every credential is resolved for the URL without its query, at tenant
	// level only: this is a tenant-level definition.
	for _, c := range creds.calls {
		if !strings.Contains(c, "agent= user= ") || !strings.HasSuffix(c, "target=https://crm.example.com/hooks/mentions") {
			t.Fatalf("resolved as %q", c)
		}
	}
}

func TestAttempt_MasksEveryResolvedSecretInWhatItReturns(t *testing.T) {
	s, _ := sender(crmCreds(), func(*http.Request) (*http.Response, error) {
		return reply(401, `bad token tok-SECRET-1, extra xtr-SECRET-2, key sig-SECRET-3`, "Location", "https://x.example/?t=tok-SECRET-1"), nil
	})
	resp, err := s.Attempt(context.Background(), Request{Row: row(crm), Params: params(t, `{"topic":"a"}`), Body: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(resp.Body+resp.Headers["Location"], "SECRET") {
		t.Fatalf("a secret is echoed back: %+v", resp)
	}
	if resp.Status != 401 || strings.Count(resp.Body, Redacted) != 3 {
		t.Fatalf("response: %+v", resp)
	}
}

func TestAttempt_MasksABasicAuthPairInItsEncodedForm(t *testing.T) {
	creds := &fakeCreds{rows: map[string]credential.Resolved{"tenant//p": {Value: "pw-SECRET", Username: "svc", AllowedURLs: cred("", "https://crm.example.com").AllowedURLs}}}
	var sentAuth string
	s, _ := sender(creds, func(r *http.Request) (*http.Response, error) {
		sentAuth = r.Header.Get("Authorization")
		return reply(200, "you sent "+sentAuth), nil
	})
	resp, err := s.Attempt(context.Background(), Request{Row: row(`{"url":"https://crm.example.com/in","auth":{"kind":"basic","credential":"$cred:p"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sentAuth, "Basic ") || strings.Contains(resp.Body, strings.TrimPrefix(sentAuth, "Basic ")) {
		t.Fatalf("sent %q, returned %q", sentAuth, resp.Body)
	}
}

func TestAttempt_RefusesACredentialNotStoredForTheURL(t *testing.T) {
	def := `{"url":"https://crm.example.com/hooks/{topic}","auth":{"credential":"$cred:crm-token"},"params":{"topic":{"in":"path"}}}`
	for name, tc := range map[string]struct {
		rows map[string]credential.Resolved
		want string
	}{
		"missing":      {map[string]credential.Resolved{}, "not found"},
		"unrestricted": {map[string]credential.Resolved{"tenant//crm-token": {Value: "v-SECRET"}}, "not restricted to URLs"},
		"another host": {map[string]credential.Resolved{"tenant//crm-token": cred("v-SECRET", "https://bank.example.com")}, "does not cover"},
		// Covered when the definition was written, narrowed since.
		"one topic only": {map[string]credential.Resolved{"tenant//crm-token": cred("v-SECRET", "https://crm.example.com/hooks/other")}, "does not cover"},
		// A user's credential of the same name must not stand in for the
		// tenant's on a tenant-level definition.
		"a user's": {map[string]credential.Resolved{"user/u1/crm-token": cred("v-SECRET", "https://crm.example.com")}, "not found"},
	} {
		t.Run(name, func(t *testing.T) {
			s, got := sender(&fakeCreds{rows: tc.rows}, nil)
			_, err := s.Attempt(context.Background(), Request{Row: row(def), Params: params(t, `{"topic":"mentions"}`)})
			wantRefusal(t, err, tc.want)
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("the refusal holds a value: %v", err)
			}
			if len(*got) != 0 {
				t.Fatal("a request was sent without its credential")
			}
		})
	}
	s, got := sender(nil, nil)
	_, err := s.Attempt(context.Background(), Request{Row: row(def), Params: params(t, `{"topic":"mentions"}`)})
	wantRefusal(t, err, "no credential store")
	if len(*got) != 0 {
		t.Fatal("a request was sent with no credential store")
	}
}

func TestAttempt_AUserLevelDefinitionUsesThatUsersCredentialThenTheTenants(t *testing.T) {
	creds := &fakeCreds{rows: map[string]credential.Resolved{
		"user/u1/tok":  cred("mine", "https://crm.example.com"),
		"tenant//tok":  cred("tenants", "https://crm.example.com"),
		"tenant//only": cred("shared", "https://crm.example.com"),
	}}
	s, got := sender(creds, nil)
	r := row(`{"url":"https://crm.example.com/in","auth":{"credential":"$cred:tok"},"headers":{"X-K":"$cred:only"}}`)
	r.Scope, r.ScopeID = store.OutboundWebhookScopeUser, "u1"
	if _, err := s.Attempt(context.Background(), Request{Row: r}); err != nil {
		t.Fatal(err)
	}
	h := (*got)[0].req.Header
	if h.Get("Authorization") != "Bearer mine" || h.Get("X-K") != "shared" {
		t.Fatalf("headers: %v", h)
	}
}

func TestAttempt_AppliesTodaysRulesToAnActiveVersion(t *testing.T) {
	def := `{"url":"https://old.example.org/in"}`
	s, got := sender(nil, nil)
	s.Hosts = func() []string { return []string{"example.com"} }
	_, err := s.Attempt(context.Background(), Request{Row: row(def)})
	wantRefusal(t, err, "outbound_webhooks.hosts")

	s.Hosts = nil
	retired := row(def)
	retired.Retired = true
	_, err = s.Attempt(context.Background(), Request{Row: retired})
	wantRefusal(t, err, "retired")
	_, err = s.Attempt(context.Background(), Request{Row: row(`{"url":"https://old.example.org/in","enabled":false}`)})
	wantRefusal(t, err, "disabled")
	// A stored body an author could no longer write (a rule added since).
	_, err = s.Attempt(context.Background(), Request{Row: row(`{"url":"http://old.example.org/in"}`)})
	wantRefusal(t, err, "no longer valid")
	if len(*got) != 0 {
		t.Fatalf("%d requests were sent", len(*got))
	}
}

func TestAttempt_HoldsTheBodyToTheDefinition(t *testing.T) {
	def := `{"url":"https://crm.example.com/in","max_request_bytes":64,
	 "body_schema":{"type":"object","required":["to"],"properties":{"to":{"enum":["ops"]}}}}`
	s, got := sender(nil, nil)
	for name, tc := range map[string]struct{ body, want string }{
		"missing":       {``, "required"},
		"null":          {`null`, "required"},
		"fails schema":  {`{"to":"attacker"}`, "allowed values"},
		"duplicate key": {`{"to":"attacker","to":"ops"}`, "same key twice"},
		"too large":     {`{"to":"ops","pad":"` + strings.Repeat("x", 80) + `"}`, "exceeds"},
	} {
		_, err := s.Attempt(context.Background(), Request{Row: row(def), Body: json.RawMessage(tc.body)})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
	// With no schema an ambiguous body is still refused.
	_, err := s.Attempt(context.Background(), Request{Row: row(`{"url":"https://crm.example.com/in"}`), Body: json.RawMessage(`{"a":1,"A":2}`)})
	wantRefusal(t, err, "differ only by case")
	_, err = s.Attempt(context.Background(), Request{Row: row(`{"url":"https://crm.example.com/in","method":"GET"}`), Body: json.RawMessage(`{}`)})
	wantRefusal(t, err, "sends no body")
	if len(*got) != 0 {
		t.Fatalf("%d requests were sent", len(*got))
	}
	if _, err := s.Attempt(context.Background(), Request{Row: row(def), Body: json.RawMessage(` {"to":"ops"} `)}); err != nil {
		t.Fatal(err)
	}
	if (*got)[0].body != `{"to":"ops"}` {
		t.Fatalf("sent %q", (*got)[0].body)
	}
}

func TestAttempt_ReturnsARedirectAndNeverFollowsIt(t *testing.T) {
	s, got := sender(crmCreds(), func(*http.Request) (*http.Response, error) {
		return reply(302, "", "Location", "https://evil.example.org/steal"), nil
	})
	resp, err := s.Attempt(context.Background(), Request{Row: row(crm), Params: params(t, `{"topic":"a"}`), Body: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 302 || resp.Headers["Location"] != "https://evil.example.org/steal" || len(*got) != 1 {
		t.Fatalf("status %d, %d requests, headers %v", resp.Status, len(*got), resp.Headers)
	}
}

func TestAttempt_BoundsAndCleansTheResponse(t *testing.T) {
	s, _ := sender(nil, func(*http.Request) (*http.Response, error) {
		return reply(200, "ab\xffcdefghij", "Set-Cookie", "sid=1", "Retry-After", "7"), nil
	})
	resp, err := s.Attempt(context.Background(), Request{Row: row(`{"url":"https://crm.example.com/in","max_response_bytes":6}`)})
	if err != nil {
		t.Fatal(err)
	}
	// The limit is on the text returned: the replacement character is three
	// of its six bytes.
	if !resp.Truncated || resp.Body != "ab\uFFFDc" {
		t.Fatalf("body %q truncated=%v", resp.Body, resp.Truncated)
	}
	if _, has := resp.Headers["Set-Cookie"]; has || resp.Headers["Retry-After"] != "7" {
		t.Fatalf("headers: %v", resp.Headers)
	}
	if d, ok := RetryAfter(resp, time.Now()); !ok || d != 7*time.Second {
		t.Fatalf("RetryAfter = %v, %v", d, ok)
	}
}

func TestAttempt_ATransportErrorNamesTheHostAndNothingElse(t *testing.T) {
	s, _ := sender(crmCreds(), func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("dial " + r.URL.String() + " with Bearer tok-SECRET-1: connection refused")
	})
	_, err := s.Attempt(context.Background(), Request{Row: row(crm), Params: params(t, `{"topic":"a","urgency":"q-PRIVATE"}`), Body: json.RawMessage(`{}`)})
	var te *TransportError
	if !errors.As(err, &te) || te.Msg != "crm.example.com could not be reached" {
		t.Fatalf("got %v", err)
	}
	s, _ = sender(nil, func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	_, err = s.Attempt(context.Background(), Request{Row: row(`{"url":"https://crm.example.com/in","timeout_ms":20}`)})
	if !errors.As(err, &te) || !te.Timeout {
		t.Fatalf("got %v, want a timeout", err)
	}
}

func TestAttempt_RegistersEachSecretOnce(t *testing.T) {
	s, _ := sender(crmCreds(), nil)
	var registered []string
	s.Register = func(_ context.Context, tenant, v string) { registered = append(registered, tenant+":"+v) }
	if _, err := s.Attempt(context.Background(), Request{Row: row(crm), Params: params(t, `{"topic":"a"}`), Body: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if len(registered) != 3 {
		t.Fatalf("registered %v", registered)
	}
}

func TestRetryableStatus_IsTheServersSideOnly(t *testing.T) {
	for status, want := range map[int]bool{200: false, 302: false, 400: false, 401: false, 404: false, 408: true, 425: true, 429: true, 500: true, 503: true} {
		if RetryableStatus(status) != want {
			t.Errorf("RetryableStatus(%d) = %v", status, !want)
		}
	}
}

func TestAttempt_MasksASecretInTheFormsAnEndpointEchoesItIn(t *testing.T) {
	const secret = `p@ss w/"q"<1>&+SECRET`
	creds := &fakeCreds{rows: map[string]credential.Resolved{"tenant//t": cred(secret, "https://crm.example.com")}}
	jsonForm, _ := json.Marshal(secret)
	echo := strings.Join([]string{
		secret, url.QueryEscape(secret), url.PathEscape(secret), string(jsonForm),
		base64.StdEncoding.EncodeToString([]byte(secret)), base64.RawURLEncoding.EncodeToString([]byte(secret)),
	}, "\n")
	s, _ := sender(creds, func(*http.Request) (*http.Response, error) { return reply(400, echo), nil })
	resp, err := s.Attempt(context.Background(), Request{Row: row(`{"url":"https://crm.example.com/in","auth":{"credential":"$cred:t"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, form := range strings.Split(echo, "\n") {
		if strings.Contains(resp.Body, strings.Trim(form, `"`)) {
			t.Errorf("the response still holds the secret as %q", form)
		}
	}
	if !strings.Contains(resp.Body, Redacted) {
		t.Fatalf("nothing was masked: %q", resp.Body)
	}
}

func TestAttempt_ASecretAcrossTheResponseLimitIsMaskedNotSplit(t *testing.T) {
	const secret = "tok-0123456789-SECRET"
	creds := &fakeCreds{rows: map[string]credential.Resolved{"tenant//t": cred(secret, "https://crm.example.com")}}
	def := `{"url":"https://crm.example.com/in","auth":{"credential":"$cred:t"},"max_response_bytes":20}`
	for name, body := range map[string]string{
		// The secret starts before the limit and ends after it.
		"straddles the cut": "0123456789abc" + secret + " and more text",
		// The response itself ends inside the secret, at the read limit.
		"cut by the endpoint": "0123456789abc" + secret[:9],
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := sender(creds, func(*http.Request) (*http.Response, error) { return reply(200, body), nil })
			resp, err := s.Attempt(context.Background(), Request{Row: row(def)})
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(resp.Body, "tok-") {
				t.Fatalf("a part of the secret is returned: %q", resp.Body)
			}
		})
	}
}
