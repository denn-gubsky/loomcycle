package openmode

import "testing"

func TestHostAllowed_OnlyNamesOfThisServer(t *testing.T) {
	const listen, public = "192.168.1.20:8788", "https://Loomcycle.home.test:8443/base"
	for host, want := range map[string]bool{
		"127.0.0.1":               true,
		"127.0.0.1:8788":          true,
		"127.8.9.10:1":            true,
		"[::1]":                   true,
		"[::1]:8788":              true,
		"::1":                     true,
		"[::ffff:127.0.0.1]:8788": true,
		"localhost":               true,
		"localhost:8788":          true,
		"LOCALHOST:8788":          true,
		"192.168.1.20:9":          true, // the listener's own address
		"loomcycle.home.test":     true, // the public URL's host
		"LOOMCYCLE.home.test:443": true,
		"":                        false,
		":8788":                   false,
		"localhost.":              false, // a trailing dot is another name to a browser
		"localhost.:8788":         false,
		"localhost.evil.com":      false,
		"127.0.0.1.nip.io":        false,
		"127.0.0.1.nip.io:8788":   false,
		"localhost@evil.com":      false,
		// The port is not read, malformed or not. No browser sends userinfo in
		// a Host, so a page cannot produce this one.
		"localhost:8788@evil.com":    true,
		"evil.com@localhost":         false,
		"evil.com":                   false,
		"192.168.1.21:8788":          false,
		"0.0.0.0:8788":               false,
		"[::]:8788":                  false,
		"2130706433":                 false, // 127.0.0.1 as one number
		"127.1":                      false,
		"loomcycle.home.test.evil.x": false,
		"loomcycle:8788":             false, // a container's service name
	} {
		if got := HostAllowed(host, listen, public); got != want {
			t.Errorf("HostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestHostAllowed_ListenAddressAndPublicURL(t *testing.T) {
	for _, c := range []struct {
		host, listen, public string
		want                 bool
	}{
		{"evil.com", "", "", false},
		{"localhost", "", "", true},
		{"loomcycle:8788", ":8788", "", false},
		{"", ":8788", "", false},
		{"loomcycle:8788", "0.0.0.0:8788", "", false},
		{"loomcycle:8788", "0.0.0.0:8788", "http://loomcycle:8787", true},
		{"evil.com", ":8788", "not a url", false},
		{"evil.com", ":8788", "https://localhost@evil.org", false},
	} {
		if got := HostAllowed(c.host, c.listen, c.public); got != c.want {
			t.Errorf("HostAllowed(%q, %q, %q) = %v, want %v", c.host, c.listen, c.public, got, c.want)
		}
	}
}

func TestSameOrigin_RefusesAnotherSitesPage(t *testing.T) {
	for _, c := range []struct {
		name, site string
		origins    []string
		host       string
		want       bool
	}{
		{"no browser headers", "", nil, "127.0.0.1:8788", true},
		{"own page", "same-origin", []string{"http://localhost:8788"}, "localhost:8788", true},
		{"host case", "", []string{"http://LOCALHOST:8788"}, "localhost:8788", true},
		{"address bar", "none", nil, "localhost:8788", true},
		{"default port kept in host", "", []string{"https://loomcycle.home.test"}, "loomcycle.home.test:443", true},
		{"IPv6", "", []string{"http://[::1]:8788"}, "[::1]:8788", true},
		{"cross-site", "cross-site", nil, "localhost:8788", false},
		{"same-site", "same-site", nil, "localhost:8788", false},
		{"foreign origin", "", []string{"https://evil.com"}, "localhost:8788", false},
		{"local origin, another port", "", []string{"http://localhost:3000"}, "localhost:8788", false},
		{"prefix trick", "", []string{"http://localhost.evil.com"}, "localhost", false},
		{"userinfo trick", "", []string{"http://localhost:8788@evil.com"}, "localhost:8788", false},
		{"opaque", "", []string{"null"}, "localhost:8788", false},
		{"empty", "", []string{""}, "localhost:8788", false},
		{"extension", "", []string{"chrome-extension://abc"}, "abc", false},
		{"two origins", "", []string{"http://localhost:8788", "https://evil.com"}, "localhost:8788", false},
	} {
		if got := SameOrigin(c.site, c.origins, c.host); got != c.want {
			t.Errorf("%s: SameOrigin = %v, want %v", c.name, got, c.want)
		}
	}
}
