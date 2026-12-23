package webhookout

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

const (
	hookDef   = `{"url":"https://flows.example.com","url_credential":"$cred:hook"}`
	hookSig   = "aB3-SECRET_signature-value"
	hookQuery = "api-version=2016-06-01&sp=%2Ftriggers%2Fmanual%2Frun&sv=1.0&sig=" + hookSig
	hookPath  = "/workflows/0123456789abcdef/triggers/manual/paths/invoke"
	hookURL   = "https://flows.example.com:443" + hookPath + "?" + hookQuery
)

func hookCreds(value string, urls ...string) *fakeCreds {
	return &fakeCreds{rows: map[string]credential.Resolved{"tenant//hook": cred(value, urls...)}}
}

func TestAttempt_SendsToTheURLTheCredentialHoldsByteForByte(t *testing.T) {
	// Through a real server: what matters is the request line on the wire.
	var line string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { line = r.RequestURI }))
	defer srv.Close()
	s, _ := sender(hookCreds(hookURL, "https://flows.example.com"), func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "flows.example.com" {
			t.Errorf("host %q", r.URL.Host)
		}
		out := r.Clone(r.Context())
		out.Body, _ = r.GetBody() // the capture read the first copy
		out.URL.Scheme, out.URL.Host = "http", strings.TrimPrefix(srv.URL, "http://")
		return http.DefaultTransport.RoundTrip(out)
	})
	resp, err := s.Attempt(context.Background(), Request{Row: row(hookDef), Body: json.RawMessage(`{"title":"hi"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != 200 || line != hookPath+"?"+hookQuery {
		t.Fatalf("status %d, request line %q", resp.Status, line)
	}
}

func TestAttempt_ASecretURLOutsideItsBoundsIsRefusedBeforeAnythingIsSent(t *testing.T) {
	slack := `{"url":"https://hooks.example.com/services","url_credential":"$cred:hook"}`
	for name, tc := range map[string]struct {
		def   string
		creds *fakeCreds
		want  string
	}{
		"another host":            {hookDef, hookCreds("https://evil.example.com/in?sig="+hookSig, "https://flows.example.com", "https://evil.example.com"), "not under the definition's url"},
		"a sibling path":          {slack, hookCreds("https://hooks.example.com/services-"+hookSig, "https://hooks.example.com"), "not under the definition's url"},
		"allowed_urls exclude it": {hookDef, hookCreds(hookURL, "https://flows.example.com/other"), "does not cover this webhook's URL"},
		"not a URL":               {hookDef, hookCreds(hookSig, "https://flows.example.com"), "not a plain https URL"},
		"unrestricted":            {hookDef, &fakeCreds{rows: map[string]credential.Resolved{"tenant//hook": {Value: hookURL}}}, "not restricted to URLs"},
		"missing":                 {hookDef, &fakeCreds{}, "not found"},
		"auth stored for elsewhere": {`{"url":"https://flows.example.com","url_credential":"$cred:hook","auth":{"credential":"$cred:tok"}}`, &fakeCreds{rows: map[string]credential.Resolved{
			"tenant//hook": cred(hookURL, "https://flows.example.com"), "tenant//tok": cred("tok-SECRET", "https://flows.example.com/other"),
		}}, "does not cover this webhook's URL"},
	} {
		t.Run(name, func(t *testing.T) {
			s, got := sender(tc.creds, nil)
			_, err := s.Attempt(context.Background(), Request{Row: row(tc.def)})
			wantRefusal(t, err, tc.want)
			if len(*got) != 0 {
				t.Fatal("a request was sent")
			}
			if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "evil") {
				t.Fatalf("the refusal quotes the value: %v", err)
			}
		})
	}
}

func TestAttempt_MasksASecretURLAndEachPartEchoedAlone(t *testing.T) {
	sentURL := strings.Replace(hookURL, ":443", "", 1)
	slackPath := "T0000/B0000/xoxSECRETtokenxoxSECRET"
	slackDef := `{"url":"https://hooks.example.com/services","url_credential":"$cred:hook"}`
	slackURL := "https://hooks.example.com/services/" + slackPath
	for name, tc := range map[string]struct{ def, value, echo, leak string }{
		"the stored URL":      {hookDef, hookURL, "at " + hookURL + " end", hookSig},
		"the URL as sent":     {hookDef, hookURL, "at " + sentURL + " end", hookSig},
		"the query":           {hookDef, hookURL, "at " + hookQuery + " end", hookSig},
		"sig alone":           {hookDef, hookURL, "at " + hookSig + " end", hookSig},
		"the path":            {hookDef, hookURL, "at " + hookPath + " end", "0123456789abcdef"},
		"a decoded value":     {hookDef, "https://flows.example.com/in?sig=ab%2FSECRET%2Bcd", "at ab/SECRET+cd end", "SECRET"},
		"a key with no value": {hookDef, "https://flows.example.com/in?bareSECRETkey", "at bareSECRETkey end", "SECRET"},
		"a path secret":       {slackDef, slackURL, "at " + slackPath + " end", "SECRET"},
		"its last segment":    {slackDef, slackURL, "at xoxSECRETtokenxoxSECRET end", "SECRET"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := sender(hookCreds(tc.value, "https://flows.example.com", "https://hooks.example.com"), func(*http.Request) (*http.Response, error) {
				return reply(302, tc.echo, "Location", "/x?"+tc.echo), nil
			})
			resp, err := s.Attempt(context.Background(), Request{Row: row(tc.def)})
			if err != nil {
				t.Fatal(err)
			}
			for _, out := range []string{resp.Body, resp.Headers["Location"]} {
				if strings.Contains(out, tc.leak) || !strings.Contains(out, Redacted) {
					t.Errorf("not masked: %q", out)
				}
			}
			if !strings.HasPrefix(resp.Body, "at ") || !strings.HasSuffix(resp.Body, " end") {
				t.Errorf("masked more than the secret: %q", resp.Body)
			}
		})
	}
}

func TestAttempt_RegistersASecretURLsLongPartsAndNoOrdinaryWord(t *testing.T) {
	s, _ := sender(hookCreds(hookURL, "https://flows.example.com"), nil)
	var registered []string
	s.Register = func(_ context.Context, _, v string) { registered = append(registered, v) }
	if _, err := s.Attempt(context.Background(), Request{Row: row(hookDef)}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{hookURL, strings.Replace(hookURL, ":443", "", 1), hookQuery, hookSig} {
		if !slices.Contains(registered, want) {
			t.Errorf("not registered: %q", want)
		}
	}
	// Registered values are masked in every transcript of the tenant.
	for _, word := range []string{"1.0", "2016-06-01", "workflows", "triggers", "invoke"} {
		if slices.Contains(registered, word) {
			t.Errorf("%q would be masked wherever it appears", word)
		}
	}
}

func TestAttempt_ATransportErrorNeverHoldsTheSecretURL(t *testing.T) {
	s, _ := sender(hookCreds(hookURL, "https://flows.example.com"), func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("dial " + r.URL.String() + ": connection refused")
	})
	_, err := s.Attempt(context.Background(), Request{Row: row(hookDef)})
	if err == nil || err.Error() != "flows.example.com could not be reached" {
		t.Fatalf("got %v", err)
	}
	s, _ = sender(hookCreds(hookURL, "https://flows.example.com"), func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	_, err = s.Attempt(context.Background(), Request{Row: row(`{"url":"https://flows.example.com","url_credential":"$cred:hook","timeout_ms":20}`)})
	if err == nil || err.Error() != "the request to flows.example.com timed out" {
		t.Fatalf("got %v", err)
	}
}

func TestOutbox_AReplacedSecretURLIsUsedByTheNextAttempt(t *testing.T) {
	f := newOutboxFixture(t, hookDef)
	creds := hookCreds(hookURL, "https://flows.example.com")
	var urls []string
	f.box.cfg.Sender, _ = sender(creds, func(r *http.Request) (*http.Response, error) {
		urls = append(urls, r.URL.String())
		return reply(503, "echo "+r.URL.String()), nil
	})
	f.box.Process(context.Background(), f.queue(t, func(d *store.OutboundDelivery) {}))
	const next = "https://flows.example.com/workflows/new?sig=another-SECRET-signature"
	creds.rows["tenant//hook"] = cred(next, "https://flows.example.com")
	f.now = f.now.Add(2 * time.Hour)
	f.box.Process(context.Background(), f.claim(t))
	if len(urls) != 2 || urls[1] != next {
		t.Fatalf("requested %q", urls)
	}
	stored, _ := json.Marshal(f.st.get("whd_1"))
	lines, _ := json.Marshal(f.lines)
	if strings.Contains(string(stored)+string(lines), "SECRET") {
		t.Fatalf("the delivery record or the audit holds the secret: %s %s", stored, lines)
	}
}
