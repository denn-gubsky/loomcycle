package http

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authgate/password"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// brandedLogo is an SVG with a script: served to a page only as an <img>,
// and with a policy that runs no script when it is opened on its own.
const brandedLogo = `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script><rect width="1" height="1"/></svg>`

// brandedClient resolves a config client "loomboard" with a logo and an
// accent, as a config load would.
func brandedClient(t *testing.T) config.AppClient {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "logo.svg"), []byte(brandedLogo), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(p, []byte(`
auth:
  clients:
    loomboard:
      kind: public
      label: Loomboard
      redirect_uris: [https://board.example.com/auth/callback]
      branding: { logo_file: logo.svg, accent: "#1f6feb" }
    plain:
      kind: public
      redirect_uris: [https://plain.example.com/cb]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	cl, ok := c.ResolvedAuth.Client("loomboard")
	if !ok || !cl.Branding.HasLogo() {
		t.Fatalf("branded client = %+v", cl)
	}
	return cl
}

func addConfigClients(s *Server, cls ...config.AppClient) {
	s.cfg().ResolvedAuth.Clients = append(s.cfg().ResolvedAuth.Clients, cls...)
}

func TestOAuthClientLogo_ServesTheConfigLogoWithAnInertPolicy(t *testing.T) {
	f := newGateFixture(t)
	cl := brandedClient(t)
	addConfigClients(f.srv, cl)
	resp, err := f.ts.Client().Get(f.ts.URL + "/v1/_oauth/clients/loomboard/logo")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body bytes.Buffer
	_, _ = body.ReadFrom(resp.Body)
	h := resp.Header
	if resp.StatusCode != http.StatusOK || body.String() != brandedLogo {
		t.Fatalf("logo = %d %q", resp.StatusCode, body.String())
	}
	csp := h.Get("Content-Security-Policy")
	if h.Get("Content-Type") != "image/svg+xml" || h.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(csp, "sandbox") || !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "script-src") ||
		h.Get("ETag") != cl.Branding.LogoETag || h.Get("Cache-Control") != "public, max-age=300" {
		t.Fatalf("headers = %v", h)
	}
	// The ETag answers a revalidation without the bytes.
	req, _ := http.NewRequest(http.MethodGet, f.ts.URL+"/v1/_oauth/clients/loomboard/logo", nil)
	req.Header.Set("If-None-Match", cl.Branding.LogoETag)
	r2, err := f.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != http.StatusNotModified {
		t.Fatalf("revalidation = %d, want 304", r2.StatusCode)
	}
}

// A reload re-reads the logo file even when the yaml did not change: the
// candidate config is loaded whole and always replaces the running one.
func TestReloadConfig_PicksUpAChangedLogoFile(t *testing.T) {
	f := newGateFixture(t)
	dir := t.TempDir()
	logo := filepath.Join(dir, "logo.svg")
	p := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(p, []byte(`
auth:
  clients:
    loomboard:
      kind: public
      redirect_uris: [https://board.example.com/auth/callback]
      branding: { logo_file: logo.svg }
`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := f.srv.cfg().Env
	f.srv.SetConfigReloader(func() (*config.Config, error) {
		c, err := config.Load(p)
		if err == nil {
			c.Env = env
		}
		return c, err
	})
	get := func() (string, string) {
		resp, err := f.ts.Client().Get(f.ts.URL + "/v1/_oauth/clients/loomboard/logo")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		return b.String(), resp.Header.Get("ETag")
	}
	var etags []string
	for _, body := range []string{`<svg xmlns="http://www.w3.org/2000/svg"/>`, `<svg xmlns="http://www.w3.org/2000/svg"><rect/></svg>`} {
		if err := os.WriteFile(logo, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.srv.ReloadConfig(t.Context(), false); err != nil {
			t.Fatalf("reload: %v", err)
		}
		got, etag := get()
		if got != body {
			t.Fatalf("logo after reload = %q, want %q", got, body)
		}
		etags = append(etags, etag)
	}
	if etags[0] == etags[1] {
		t.Fatalf("the ETag did not change with the logo: %v", etags)
	}
}

func TestOAuthClientLogo_IsA404WithoutAConfigLogo(t *testing.T) {
	f := newGateFixture(t)
	plain, err := config.ResolveAppClient("test", "plain", config.AuthClientConfig{Kind: "public", RedirectURIs: []string{"https://plain.example.com/cb"}})
	if err != nil {
		t.Fatal(err)
	}
	addConfigClients(f.srv, plain)
	f.createClientDef(t, "runtimeapp", "acme")
	for _, id := range []string{"plain", "runtimeapp", "nobody"} {
		resp, err := f.ts.Client().Get(f.ts.URL + "/v1/_oauth/clients/" + id + "/logo")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || strings.HasPrefix(resp.Header.Get("Content-Type"), "image/") {
			t.Errorf("%s: logo = %d %s, want a 404", id, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
	}
}

// The login page carries the logo URL and accent only for a valid ?oauth=
// request naming a branded config client.
func TestLoginConfig_CarriesBrandingOnlyForAValidAppRequest(t *testing.T) {
	f := newGateFixture(t)
	addConfigClients(f.srv, brandedClient(t))
	lc := func(oauth url.Values) *struct{ Label, LogoURL, Accent string } {
		q := ""
		if oauth != nil {
			q = "?" + url.Values{"oauth": {oauth.Encode()}}.Encode()
		}
		got := f.srv.loginConfig(httptest.NewRequest(http.MethodGet, "/ui/login-config.json"+q, nil))
		if got.App == nil {
			return nil
		}
		return &struct{ Label, LogoURL, Accent string }{got.App.Label, got.App.LogoURL, got.App.Accent}
	}
	valid := url.Values{"client_id": {"loomboard"}, "redirect_uri": {"https://board.example.com/auth/callback"}}
	if got := lc(valid); got == nil || got.Label != "Loomboard" || got.LogoURL != "/v1/_oauth/clients/loomboard/logo" || got.Accent != "#1f6feb" {
		t.Fatalf("valid request: app = %+v", got)
	}
	if got := lc(nil); got != nil {
		t.Fatalf("no request: app = %+v", got)
	}
	bad := url.Values{"client_id": {"loomboard"}, "redirect_uri": {"https://evil.example/cb"}}
	if got := lc(bad); got != nil {
		t.Fatalf("unregistered redirect: app = %+v", got)
	}
}

// createClientDef registers a runtime client serving tenant (the legacy
// admin's write).
func (f *gateFixture) createClientDef(t *testing.T, name, tenant string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"op": "create", "name": name, "tenant": tenant,
		"client": map[string]any{"kind": "public", "redirect_uris": []string{"https://" + name + ".example.com/cb"}}})
	if code, b := f.call(t, bAdmin, "POST", "/v1/_clientdef", string(body)); code != http.StatusOK {
		t.Fatalf("create clientdef %s: %d %v", name, code, b)
	}
}

func TestClientDef_RefusesABrandingBlock(t *testing.T) {
	f := newGateFixture(t)
	body := `{"op":"create","name":"lookalike","client":{"kind":"public","redirect_uris":["https://x.example.com/cb"],"branding":{"accent":"#1f6feb"}}}`
	code, b := f.call(t, bAdmin, "POST", "/v1/_clientdef", body)
	raw, _ := json.Marshal(b)
	if code == http.StatusOK || !strings.Contains(string(raw), "branding") {
		t.Fatalf("create with branding = %d %s, want a refusal naming branding", code, raw)
	}
}

// An invite or reset may name an app that serves its tenant; the link then
// carries it in the query, the code still in the fragment. An unknown app and
// another tenant's are the same 400.
func TestAuthgateLinks_NameAnAppServingTheirTenant(t *testing.T) {
	f := newGateFixture(t)
	addConfigClients(f.srv, brandedClient(t))
	f.createClientDef(t, "acmeapp", "acme")
	f.createClientDef(t, "otherapp", "other")
	f.addUser(t, "acme", "carol", "isolated")
	f.addLogin(t, "acme", "carol", "local", "carol")

	for _, tc := range []struct{ path, body, page, prefix string }{
		{"/v1/_authgate/local/invites", `{"app":%q}`, "/ui/invite", password.InvitePrefix},
		{"/v1/_authgate/local/resets", `{"subject":"carol","app":%q}`, "/ui/reset", password.ResetPrefix},
	} {
		for _, app := range []string{"loomboard", "acmeapp"} {
			code, b := f.call(t, bAcmeOp, "POST", tc.path, strings.Replace(tc.body, "%q", `"`+app+`"`, 1))
			if code != http.StatusCreated {
				t.Fatalf("%s app=%s: %d %v", tc.path, app, code, b)
			}
			link := b["url"].(string)
			codeOf(t, link, tc.prefix)
			if want := "https://lc.example" + tc.page + "?app=" + app + "#"; !strings.HasPrefix(link, want) {
				t.Fatalf("%s link = %q, want it to start %q", tc.path, link, want)
			}
		}
		for _, app := range []string{"nobody", "otherapp"} {
			code, b := f.call(t, bAcmeOp, "POST", tc.path, strings.Replace(tc.body, "%q", `"`+app+`"`, 1))
			if code != http.StatusBadRequest || b["code"] != "invalid_app" {
				t.Fatalf("%s app=%s: %d %v, want 400 invalid_app", tc.path, app, code, b)
			}
		}
		// Without an app the link is unchanged.
		code, b := f.call(t, bAcmeOp, "POST", tc.path, strings.Replace(tc.body, "%q", `""`, 1))
		if code != http.StatusCreated || strings.Contains(b["url"].(string), "?") {
			t.Fatalf("%s without app: %d %v", tc.path, code, b)
		}
	}
}

// The invite and reset pages ask for the app their link names: the info
// answer carries its public branding, and an unknown app or another tenant's
// is simply no branding, never a refusal.
func TestAuthgateLinkInfo_CarriesTheNamedAppsBranding(t *testing.T) {
	f := newGateFixture(t)
	addConfigClients(f.srv, brandedClient(t))
	f.createClientDef(t, "otherapp", "other")
	f.addUser(t, "acme", "carol", "isolated")
	f.addLogin(t, "acme", "carol", "local", "carol")
	_, inv := f.call(t, bAcmeOp, "POST", "/v1/_authgate/local/invites", `{"app":"loomboard"}`)
	_, rst := f.call(t, bAcmeOp, "POST", "/v1/_authgate/local/resets", `{"subject":"carol","app":"loomboard"}`)
	links := map[string]string{
		"/v1/_auth/invite/info": codeOf(t, inv["url"].(string), password.InvitePrefix),
		"/v1/_auth/reset/info":  codeOf(t, rst["url"].(string), password.ResetPrefix),
	}
	br := f.browser(t)
	for path, code := range links {
		c, info := br.do("POST", path, jsonBody(t, map[string]string{"code": code, "app": "loomboard"}))
		app, _ := info["app"].(map[string]any)
		if c != http.StatusOK || app["label"] != "Loomboard" || app["logo_url"] != "/v1/_oauth/clients/loomboard/logo" || app["accent"] != "#1f6feb" {
			t.Fatalf("%s: %d app = %v", path, c, info["app"])
		}
		for _, other := range []string{"nobody", "otherapp", ""} {
			c, info := br.do("POST", path, jsonBody(t, map[string]string{"code": code, "app": other}))
			if _, has := info["app"]; c != http.StatusOK || has {
				t.Fatalf("%s app=%q: %d %v, want the info with no app", path, other, c, info)
			}
		}
	}
}
