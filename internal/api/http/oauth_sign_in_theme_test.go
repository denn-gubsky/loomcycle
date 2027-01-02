package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authgate/password"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// An app names the theme of its sign-in page (ui_theme) and a config client
// gives it colours per theme (RFC JJ).

func themed(v string) func(url.Values) {
	return func(q url.Values) { q.Set("ui_theme", v) }
}

// loginAppAt is the `app` of the login page's config for the login page at loc
// (a /ui/login URL), as the page would ask for it; nil when there is none.
func loginAppAt(t *testing.T, s *Server, loc string) map[string]any {
	t.Helper()
	u, err := url.Parse(loc)
	if err != nil || u.Path != "/ui/login" {
		t.Fatalf("not the login page: %q", loc)
	}
	path := "/ui/login-config.json?" + url.Values{"oauth": {u.Query().Get("oauth")}}.Encode()
	raw, err := json.Marshal(s.loginConfig(httptest.NewRequest(http.MethodGet, path, nil)).App)
	if err != nil {
		t.Fatal(err)
	}
	var app map[string]any
	_ = json.Unmarshal(raw, &app)
	return app
}

func TestOAuthAuthorize_UIThemeReachesTheLoginPage(t *testing.T) {
	f := newAppFixture(t, "tenant")
	for _, theme := range []string{"light", "dark"} {
		rec := f.authorize(t, appAuthorizeParams(themed(theme)), false)
		if app := loginAppAt(t, f.s, rec.Header().Get("Location")); app["ui_theme"] != theme {
			t.Errorf("%s: app = %v", theme, app)
		}
	}
	// Anything else is ignored, never an error.
	for _, theme := range []string{"", "Dark", "sepia", "dark light", `"><script>`} {
		rec := f.authorize(t, appAuthorizeParams(themed(theme)), false)
		app := loginAppAt(t, f.s, rec.Header().Get("Location"))
		if _, has := app["ui_theme"]; app == nil || has {
			t.Errorf("%q: app = %v, want it with no theme", theme, app)
		}
	}
}

// A browser with a session gets its code as before: the theme is only for a
// page that is shown.
func TestOAuthAuthorize_UIThemeDoesNotStopACode(t *testing.T) {
	f := newAppFixture(t, "tenant")
	loc, _ := url.Parse(f.authorize(t, appAuthorizeParams(themed("dark")), true).Header().Get("Location"))
	if loc.Query().Get("code") == "" || loc.Query().Has("ui_theme") {
		t.Fatalf("authorize went to %s", loc)
	}
}

// A sign-in a gate refuses comes back to a login page that still knows the
// app, so its theme stands and a second try still ends in the app.
func TestOIDCLogin_ARefusalKeepsTheAppRequestAndItsTheme(t *testing.T) {
	f, af := newHintFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionKnown}, nil)
	q := appAuthorizeParams(themed("light"))
	page := af.authorize(t, q, false).Header().Get("Location")
	rec, _, _ := f.login(t, "?"+url.Values{"return_to": {page}}.Encode())
	if code := loginErrorCode(t, rec); code != "login_failed" {
		t.Fatalf("error = %q", code)
	}
	loc := rec.Header().Get("Location")
	if app := loginAppAt(t, f.s, loc); app["label"] != "board" || app["ui_theme"] != "light" {
		t.Fatalf("%s: app = %v", loc, app)
	}
	u, _ := url.Parse(loc)
	if got, _ := url.ParseQuery(u.Query().Get("oauth")); !reflect.DeepEqual(got, q) {
		t.Fatalf("the app request changed on the way: %v", got)
	}
}

// Only loomcycle's own login page hands a request on; any other destination
// comes back as it did, with the error and the gate alone.
func TestOIDCLogin_ARefusalOfAPlainSignInNamesNoApp(t *testing.T) {
	f := newOIDCFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionKnown}, nil)
	for _, back := range []string{"", "/ui/runs", "/ui/account?oauth=client_id%3Dboard", "https://app.example/after"} {
		rec, _, _ := f.login(t, "?"+url.Values{"return_to": {back}}.Encode())
		if loc := rec.Header().Get("Location"); loc != "/ui/login?error=login_failed&gate=idp" {
			t.Errorf("return_to %q: refused to %q", back, loc)
		}
	}
}

// coloredClient resolves the config client "acme-app" with colours for both
// themes, as a config load would.
func coloredClient(t *testing.T) config.AppClient {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte(`
auth:
  clients:
    acme-app:
      kind: public
      label: Acme
      redirect_uris: [https://app.acme.example/cb]
      branding:
        light: { accent: "#0f0e9f", background: "#eff2f4", surface: "#ffffff", text: "#282828" }
        dark: { accent: "#4c60d8", background: "#0e1120", surface: "#181c2f", text: "#e4e7f0" }
`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	cl, _ := c.ResolvedAuth.Client("acme-app")
	return cl
}

func checkAcmeColors(t *testing.T, app map[string]any) {
	t.Helper()
	colors, _ := app["colors"].(map[string]any)
	dark, _ := colors["dark"].(map[string]any)
	light, _ := colors["light"].(map[string]any)
	if dark["background"] != "#0e1120" || dark["accent_text"] != "#ffffff" || light["surface"] != "#ffffff" || light["link"] != "#0f0e9f" {
		t.Fatalf("app = %v", app)
	}
	for _, c := range []map[string]any{dark, light} {
		for _, k := range []string{"accent", "accent_text", "background", "surface", "text", "muted", "border", "link"} {
			if v, _ := c[k].(string); len(v) != 7 {
				t.Errorf("%s = %v", k, c[k])
			}
		}
	}
}

func TestLoginConfig_CarriesAConfigClientsColours(t *testing.T) {
	f := newAppFixture(t, "tenant")
	addConfigClients(f.s, coloredClient(t))
	q := url.Values{"client_id": {"acme-app"}, "redirect_uri": {"https://app.acme.example/cb"}, "ui_theme": {"dark"}}
	app := loginAppAt(t, f.s, "/ui/login?"+url.Values{"oauth": {q.Encode()}}.Encode())
	if app["ui_theme"] != "dark" {
		t.Fatalf("app = %v", app)
	}
	checkAcmeColors(t, app)
	// A client without colours carries no colours key at all.
	plain := loginAppAt(t, f.s, "/ui/login?"+url.Values{"oauth": {appAuthorizeParams().Encode()}}.Encode())
	if _, has := plain["colors"]; plain == nil || has {
		t.Fatalf("plain app = %v", plain)
	}
}

// A runtime client may name the theme, one of loomcycle's own two, and gets no
// colours.
func TestLoginConfig_ARuntimeClientGetsItsThemeAndNoColours(t *testing.T) {
	f := newGateFixture(t)
	f.createClientDef(t, "runtimeapp", "acme")
	q := url.Values{"client_id": {"runtimeapp"}, "redirect_uri": {"https://runtimeapp.example.com/cb"}, "ui_theme": {"dark"}}
	app := loginAppAt(t, f.srv, "/ui/login?"+url.Values{"oauth": {q.Encode()}}.Encode())
	if _, has := app["colors"]; app["ui_theme"] != "dark" || has {
		t.Fatalf("app = %v", app)
	}
}

func TestClientDef_RefusesColourBlocks(t *testing.T) {
	f := newGateFixture(t)
	body := `{"op":"create","name":"lookalike","client":{"kind":"public","redirect_uris":["https://x.example.com/cb"],
		"branding":{"dark":{"accent":"#4c60d8","background":"#0e1120","surface":"#181c2f","text":"#e4e7f0"}}}}`
	code, b := f.call(t, bAdmin, "POST", "/v1/_clientdef", body)
	raw, _ := json.Marshal(b)
	if code == http.StatusOK || !strings.Contains(string(raw), "branding") {
		t.Fatalf("create with colours = %d %s", code, raw)
	}
}

func TestAuthgateLinkInfo_CarriesTheNamedAppsColours(t *testing.T) {
	f := newGateFixture(t)
	addConfigClients(f.srv, coloredClient(t))
	_, inv := f.call(t, bAcmeOp, "POST", "/v1/_authgate/local/invites", `{"app":"acme-app"}`)
	code := codeOf(t, inv["url"].(string), password.InvitePrefix)
	c, info := f.browser(t).do("POST", "/v1/_auth/invite/info", jsonBody(t, map[string]string{"code": code, "app": "acme-app"}))
	app, _ := info["app"].(map[string]any)
	if c != http.StatusOK {
		t.Fatalf("info = %d %v", c, info)
	}
	checkAcmeColors(t, app)
}

func TestAuthgateResetInfo_CarriesTheNamedAppsColours(t *testing.T) {
	f := newGateFixture(t)
	addConfigClients(f.srv, coloredClient(t))
	f.addUser(t, "acme", "carol", "isolated")
	f.addLogin(t, "acme", "carol", "local", "carol")
	_, res := f.call(t, bAcmeOp, "POST", "/v1/_authgate/local/resets", `{"subject":"carol","app":"acme-app"}`)
	code := codeOf(t, res["url"].(string), password.ResetPrefix)
	c, info := f.browser(t).do("POST", "/v1/_auth/reset/info", jsonBody(t, map[string]string{"code": code, "app": "acme-app"}))
	app, _ := info["app"].(map[string]any)
	if c != http.StatusOK {
		t.Fatalf("info = %d %v", c, info)
	}
	checkAcmeColors(t, app)
}

// An external gate's sign-in refused after its login state was read comes
// back to a login page that still knows the app and its theme.
func TestExternalLogin_ARefusalKeepsTheAppRequestAndItsTheme(t *testing.T) {
	g := newExtGate(t, "hr", acmeMap(), config.AuthExternalGate{CallbackURL: "https://gate.example/login"})
	f := extFixture(t, g)
	f.createClientDef(t, "runtimeapp", "acme")
	q := url.Values{"client_id": {"runtimeapp"}, "redirect_uri": {"https://runtimeapp.example.com/cb"}, "ui_theme": {"dark"}}
	hc := browserFor(t, f)
	code, state := beginLogin(t, f, hc, "hr", "/ui/login?"+url.Values{"oauth": {q.Encode()}}.Encode())
	if code != http.StatusSeeOther || state == "" || strings.HasPrefix(state, "error:") {
		t.Fatalf("begin: %d %q", code, state)
	}
	// The assertion names another login, so the gate's answer is refused.
	resp := completeLogin(t, f, hc, "hr", state, g.sign(t, "login", map[string]any{"login_state": "another"}, nil))
	if !refusedToLoginPage(resp) {
		t.Fatalf("complete: %d to %q, want a refusal", resp.StatusCode, resp.Header.Get("Location"))
	}
	loc := resp.Header.Get("Location")
	if app := loginAppAt(t, f.srv, loc); app["label"] != "runtimeapp" || app["ui_theme"] != "dark" {
		t.Fatalf("%s: app = %v", loc, app)
	}
}
