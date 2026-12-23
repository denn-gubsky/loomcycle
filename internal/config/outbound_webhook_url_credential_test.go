package config

import (
	"strings"
	"testing"
)

const teamsURL = "https://flows.example.com:443/workflows/0123456789abcdef/triggers/manual/paths/invoke?api-version=2016-06-01&sp=%2Ftriggers%2Fmanual%2Frun&sv=1.0&sig=aB3-SECRET_signature-value"

func TestValidateOutboundWebhook_URLCredentialIsAWholeReferenceAndStandsAlone(t *testing.T) {
	ok := OutboundWebhook{URL: "https://flows.example.com", URLCredential: "$cred:people-hook-1"}
	if err := ValidateOutboundWebhook(ok); err != nil {
		t.Fatal(err)
	}
	if refs := ok.CredentialRefs(); len(refs) != 1 || refs[0] != "people-hook-1" {
		t.Fatalf("CredentialRefs = %v", refs)
	}
	for name, tc := range map[string]struct {
		edit func(*OutboundWebhook)
		want string
	}{
		"a literal":       {func(w *OutboundWebhook) { w.URLCredential = teamsURL }, "takes only a stored credential"},
		"a partial value": {func(w *OutboundWebhook) { w.URLCredential = "https://h/$cred:x" }, "takes only a stored credential"},
		"a query param": {func(w *OutboundWebhook) {
			w.Params = map[string]OutboundWebhookParam{"q": {In: "query"}}
		}, "params are not allowed"},
		"a placeholder": {func(w *OutboundWebhook) {
			w.URL = "https://flows.example.com/{t}"
			w.Params = map[string]OutboundWebhookParam{"t": {In: "path"}}
		}, "no {placeholder}"},
	} {
		w := ok
		tc.edit(&w)
		err := ValidateOutboundWebhook(w)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: the refusal quotes the literal: %v", name, err)
		}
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
