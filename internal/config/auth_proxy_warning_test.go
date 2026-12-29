package config

import (
	"net/netip"
	"strings"
	"testing"
)

func proxyWarningConfig(publicURL string, kinds ...string) *Config {
	c := &Config{}
	c.Env.PublicURL = publicURL
	c.Env.ListenAddr = "0.0.0.0:8787"
	for _, k := range kinds {
		c.ResolvedAuth.Gates = append(c.ResolvedAuth.Gates, AuthGate{Name: "g-" + k, Kind: k})
	}
	return c
}

// Every gate kind that signs somebody in limits attempts by client address, so
// each one draws the warning behind an unlisted proxy.
func TestProxyThrottleWarning_NamesEveryGateKindLimitedByAddress(t *testing.T) {
	for _, k := range []string{AuthGateKindToken, AuthGateKindPassword, AuthGateKindAWSIAM, AuthGateKindExternal,
		AuthGateKindOIDC, AuthGateKindOAuth, AuthGateKindPasskey, AuthGateKindDevice, AuthGateKindHeader} {
		w := proxyWarningConfig("https://lc.example", k).ProxyThrottleWarning()
		if !strings.Contains(w, k+" gate") || !strings.Contains(w, "auth.trusted_proxies") {
			t.Errorf("kind %s: warning = %q", k, w)
		}
	}
	for _, kinds := range [][]string{nil, {AuthGateKindSCIM}} {
		if w := proxyWarningConfig("https://lc.example", kinds...).ProxyThrottleWarning(); w != "" {
			t.Errorf("kinds %v limit nothing by address, yet: %s", kinds, w)
		}
	}
}

// With no gate listed the token sign-in still takes a hand-set secret, whose
// wrong bearers are counted by address.
func TestProxyThrottleWarning_CoversAHandSetSecretWithNoGate(t *testing.T) {
	legacy := proxyWarningConfig("https://lc.example")
	legacy.Env.AuthToken = "legacy-secret-value"
	principal := proxyWarningConfig("https://lc.example")
	principal.Principals = map[string]PrincipalDef{"alice": {}}
	for name, c := range map[string]*Config{"legacy": legacy, "principal": principal} {
		w := c.ProxyThrottleWarning()
		if !strings.Contains(w, "hand-set bearer secrets") {
			t.Errorf("%s: warning = %q", name, w)
		}
		if strings.Contains(w, "legacy-secret-value") {
			t.Errorf("%s: the warning holds the secret", name)
		}
	}
}

// An https public URL is one sign of a proxy, not the only one.
func TestProxyThrottleWarning_ReadsEachSignOfAProxy(t *testing.T) {
	for _, c := range []struct {
		name, public, listen, kind string
		proxies                    []netip.Prefix
		want                       bool
	}{
		{"https", "https://lc.example", "0.0.0.0:8787", AuthGateKindOIDC, nil, true},
		{"upper-case scheme", "HTTPS://lc.example", "0.0.0.0:8787", AuthGateKindOIDC, nil, true},
		{"loopback listener, another public host", "http://lc.lan", "127.0.0.1:8787", AuthGateKindPassword, nil, true},
		{"a header gate, no public URL", "", "0.0.0.0:8787", AuthGateKindHeader, nil, true},
		{"plain local server", "http://127.0.0.1:8787", "127.0.0.1:8787", AuthGateKindPassword, nil, false},
		{"localhost, IPv6 listener", "http://localhost:8787", "[::1]:8787", AuthGateKindPassword, nil, false},
		{"direct plain http", "http://lc.lan:8787", "0.0.0.0:8787", AuthGateKindPassword, nil, false},
		{"no public URL", "", "127.0.0.1:8787", AuthGateKindPassword, nil, false},
		{"the proxy is listed", "https://lc.example", "0.0.0.0:8787", AuthGateKindOIDC,
			[]netip.Prefix{netip.MustParsePrefix("10.0.0.2/32")}, false},
	} {
		cfg := proxyWarningConfig(c.public, c.kind)
		cfg.Env.ListenAddr = c.listen
		cfg.ResolvedAuth.TrustedProxies = c.proxies
		if w := cfg.ProxyThrottleWarning(); (w != "") != c.want {
			t.Errorf("%s: warning = %q, want one: %v", c.name, w, c.want)
		}
	}
}
