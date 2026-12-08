package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// The login page an app sign-in lands on offers only the gates the app
// accepts, and says which; without allowed_gates, or without ?oauth=, its
// config is what it always was.
func TestLoginConfig_AnAppsAllowedGatesFilterTheGatesAndAreNamed(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.s.cfg().ResolvedAuth.Gates = append(f.s.cfg().ResolvedAuth.Gates, config.AuthGate{Name: "paste", Kind: "token", Label: "Access token"})
	lcOf := func(oauth string) map[string]any {
		t.Helper()
		path := "/ui/login-config.json"
		if oauth != "" {
			path += "?" + url.Values{"oauth": {oauth}}.Encode()
		}
		lc := f.s.loginConfig(httptest.NewRequest(http.MethodGet, path, nil))
		b, err := json.Marshal(map[string]any{"gates": lc.Gates, "app": lc.App})
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		_ = json.Unmarshal(b, &out)
		return out
	}
	gateNames := func(lc map[string]any) []string {
		var names []string
		for _, g := range lc["gates"].([]any) {
			names = append(names, g.(map[string]any)["name"].(string))
		}
		return names
	}
	q := appAuthorizeParams().Encode()

	plain, before := lcOf(""), lcOf(q)
	if !reflect.DeepEqual(gateNames(plain), []string{"google", "paste"}) {
		t.Fatalf("plain gates = %v", gateNames(plain))
	}
	if !reflect.DeepEqual(gateNames(before), gateNames(plain)) {
		t.Fatalf("an app with every gate changed the gates: %v", gateNames(before))
	}
	if _, has := before["app"].(map[string]any)["allowed_gates"]; has {
		t.Fatalf("an app with every gate named allowed_gates: %v", before["app"])
	}

	f.s.cfg().ResolvedAuth.Clients[0].AllowedGates = []string{"google", "entra"}
	narrowed := lcOf(q)
	if !reflect.DeepEqual(gateNames(narrowed), []string{"google"}) {
		t.Fatalf("allowed gates = %v", gateNames(narrowed))
	}
	if g, _ := narrowed["app"].(map[string]any)["allowed_gates"].([]any); len(g) != 2 || g[0] != "google" || g[1] != "entra" {
		t.Fatalf("app = %v", narrowed["app"])
	}
	// Without ?oauth= the page is the Web UI's own: every gate.
	if !reflect.DeepEqual(lcOf(""), plain) {
		t.Fatalf("plain config changed: %v", lcOf(""))
	}
}
