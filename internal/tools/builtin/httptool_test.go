package builtin

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

func httpGet(t *testing.T, h *HTTP, ctx context.Context, url string) tools.Result {
	t.Helper()
	return execDef(t, h, ctx, string(mustMarshal(t, map[string]string{"method": "GET", "url": url})))
}

// Two layers guard a request. The name layer admits a host on the operator's
// list ("*" is any host) or granted to this one call by a permitted Pre-hook
// (ExtraAllowedHosts, set as loop.dispatchOneTool does). The dial layer then
// refuses an address that is private, unless the operator exempted that host;
// neither "*" nor a hook's grant lifts it. Redirects pass both layers again.
func TestHTTP_WhichHostsAreReached(t *testing.T) {
	reached := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		reached++
		fmt.Fprint(w, "hello from server")
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/to-localhost", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), http.StatusFound)
	})
	mux.HandleFunc("/to-attacker", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://attacker.example/", http.StatusFound)
	})
	const loopback = "127.0.0.1" // the test server's host

	for _, tc := range []struct {
		rule    string
		tool    HTTP
		grant   []string
		url     string // a path is on the test server
		refused string // "": the server answers
	}{
		{"a host on the list", HTTP{HostAllowlist: []string{loopback}, AllowPrivateIPs: true}, nil, "/", ""},
		{"* admits a host on no list", HTTP{HostAllowlist: []string{"*"}, AllowPrivateIPs: true}, nil, "/", ""},
		// An agent calling back to its app's API on localhost. AllowPrivateIPs
		// is for tests only; this exemption is the operator's.
		{"a private host the operator exempted", HTTP{HostAllowlist: []string{loopback}, PrivateHostAllowlist: []string{loopback}}, nil, "/", ""},
		{"a host the hook granted", HTTP{HostAllowlist: []string{"other.example"}, PrivateHostAllowlist: []string{loopback}}, []string{loopback}, "/", ""},
		// The empty-list guard refused before it looked at the grant, so
		// hooks.permit_host_widen was dead for an operator whose hosts all
		// come from a hook.
		{"a grant serves an empty list", HTTP{PrivateHostAllowlist: []string{loopback}}, []string{loopback}, "/", ""},
		// One grant covers the whole call, its redirects included.
		{"a redirect to a granted host", HTTP{HostAllowlist: []string{loopback}, PrivateHostAllowlist: []string{loopback, "localhost"}}, []string{"localhost"}, "/to-localhost", ""},

		{"an empty list refuses every host", HTTP{}, nil, "https://example.com", "empty host allowlist"},
		// Refused before any DNS lookup, so a name an attacker controls is
		// never resolved. No grant is not a grant of everything.
		{"a host on no list", HTTP{HostAllowlist: []string{"good.example"}}, nil, "https://attacker.example/", `host "attacker.example" not in allowlist`},
		{"a grant for another host, with an empty list", HTTP{PrivateHostAllowlist: []string{loopback}}, []string{"granted.example"}, "/", `host "127.0.0.1" not in allowlist`},
		{"a scheme other than http", HTTP{HostAllowlist: []string{"example"}}, nil, "file:///etc/passwd", "scheme must be http"},

		{"a listed host at a private address", HTTP{HostAllowlist: []string{"localhost"}}, nil, "http://localhost:1/", "no public addresses"},
		{"* does not lift the address guard", HTTP{HostAllowlist: []string{"*"}}, nil, "http://localhost:1/", "no public addresses"},
		{"a grant does not lift the address guard", HTTP{HostAllowlist: []string{"other.example"}}, []string{"localhost"}, "http://localhost:1/", "no public addresses"},
		// The host passes the name layer, so the dial layer must read the
		// exemptions and not HostAllowlist.
		{"an exemption for another host", HTTP{HostAllowlist: []string{loopback}, PrivateHostAllowlist: []string{"some.unrelated.host"}}, nil, "/", "no public addresses"},

		// Else an allowed host could send the model to an internal URL.
		{"a redirect to a host on no list", HTTP{HostAllowlist: []string{loopback}, AllowPrivateIPs: true}, nil, "/to-attacker", `redirect host "attacker.example" not in allowlist`},
		{"a redirect to a host not in the grant", HTTP{HostAllowlist: []string{loopback}, AllowPrivateIPs: true}, []string{"acme.com"}, "/to-attacker", `redirect host "attacker.example" not in allowlist`},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			reached = 0
			url := tc.url
			if strings.HasPrefix(url, "/") {
				url = srv.URL + url
			}
			ctx := tools.WithExtraAllowedHosts(authz.WithMode(context.Background(), authz.ModeCompat), tc.grant)
			res := httpGet(t, &tc.tool, ctx, url)
			if tc.refused != "" {
				wantRefused(t, res, url, tc.refused)
				if reached != 0 {
					t.Error("the refused call reached the server")
				}
				return
			}
			wantInText(t, res, []string{"-> 200", "hello from server"}, nil)
		})
	}
}

// The guard itself, not the name layer before it, is what stops the dial: a
// change to hostAllowed cannot hide a missing guard here. "localhost" resolves
// only to loopback addresses on every standard system.
func TestHTTPDialContext_RefusesAHostWithOnlyPrivateAddresses(t *testing.T) {
	for rule, h := range map[string]*HTTP{
		"no exemptions":                 {HostAllowlist: []string{"localhost"}},
		"an exemption for another host": {HostAllowlist: []string{"localhost", "127.0.0.1"}, PrivateHostAllowlist: []string{"my-app"}},
	} {
		t.Run(rule, func(t *testing.T) {
			if _, err := h.dialContext(context.Background(), "tcp", "localhost:1"); err == nil || !strings.Contains(err.Error(), "no public addresses") {
				t.Errorf("dial error = %v, want no public addresses", err)
			}
		})
	}
}

// HostAllowlist and PrivateHostAllowlist are both read this way: an entry also
// covers its subdomains, from a dot on.
func TestHostAllowed(t *testing.T) {
	for _, tc := range []struct {
		host  string
		list  []string
		allow bool
	}{
		{"example.com", []string{"example.com"}, true},
		{"api.example.com", []string{"example.com"}, true},
		{"evilexample.com", []string{"example.com"}, false},
		{"example.com.evil", []string{"example.com"}, false},
		{"EXAMPLE.COM", []string{"example.com"}, true},
		{"example.com", nil, false},
		{"", []string{"example.com"}, false},
		// "*" (LOOMCYCLE_HTTP_HOST_ALLOWLIST=*) is a sentinel for any host,
		// not a suffix, but a call without a host stays refused.
		{"anything.example.com", []string{"*"}, true},
		{"deep.sub.domain.io", []string{"*"}, true},
		{"random.tld", []string{"foo.com", "*"}, true},
		{"", []string{"*"}, false},
	} {
		t.Run(tc.host+"/"+strings.Join(tc.list, ","), func(t *testing.T) {
			if got := hostAllowed(tc.host, tc.list); got != tc.allow {
				t.Errorf("hostAllowed(%q, %v) = %v, want %v", tc.host, tc.list, got, tc.allow)
			}
		})
	}
}

func TestIsPrivateIP(t *testing.T) {
	cases := []struct {
		ip      string
		private bool
	}{
		{"127.0.0.1", true},
		{"10.0.0.1", true},
		{"192.168.1.1", true},
		{"172.16.0.1", true},
		{"169.254.169.254", true}, // EC2/GCP metadata
		{"0.0.0.0", true},
		{"::1", true},
		{"fe80::1", true},
		{"fc00::1", true},
		{"8.8.8.8", false},
		{"1.1.1.1", false},
		{"2606:4700:4700::1111", false}, // Cloudflare public DNS v6
	}
	for _, tc := range cases {
		t.Run(tc.ip, func(t *testing.T) {
			if got := isPrivateIP(net.ParseIP(tc.ip)); got != tc.private {
				t.Errorf("isPrivateIP(%s) = %v, want %v", tc.ip, got, tc.private)
			}
		})
	}
}

// A hostile server must not fill the model's context window.
func TestHTTP_LongResponseIsCutAtTheLimitAndSaysSo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, strings.Repeat("x", 300<<10))
	}))
	defer srv.Close()
	for _, tc := range []struct {
		rule       string
		max, bytes int64
	}{
		{"the operator's limit", 100, 100},
		// WebFetch reads far more per call; the HTTP tool must not inherit that.
		{"256 KiB without one", 0, 256 << 10},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			h := &HTTP{HostAllowlist: []string{mustHost(t, srv.URL)}, AllowPrivateIPs: true, MaxResponseBytes: tc.max}
			res := httpGet(t, h, context.Background(), srv.URL)
			_, body, _ := strings.Cut(res.Text, "\n\n")
			text, note, _ := strings.Cut(body, "\n")
			if res.IsError || int64(len(text)) != tc.bytes || !strings.Contains(note, fmt.Sprintf("[truncated at %d bytes]", tc.bytes)) {
				t.Errorf("error %v, %d bytes of body, then %q; want %d and a note that says so", res.IsError, len(text), note, tc.bytes)
			}
		})
	}
}

func TestHTTPRejectsOversizedRequestBody(t *testing.T) {
	h := &HTTP{HostAllowlist: []string{"x.example"}, MaxRequestBytes: 8}
	wantCallsRefused(t, h, context.Background(), []refusedCall{
		{"over the limit", `{"method":"POST","url":"https://x.example/","body":"this is much more than eight bytes"}`, "request body exceeds 8 bytes"},
	})
}

func mustHost(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	return u.Hostname()
}

// TestHostAllowedExtras_LeadingDotSuffix unit-tests the matcher
// semantics: dotless entries are exact-match; leading-dot entries
// are suffix-match. This is intentionally stricter than the
// operator allowlist's hostAllowed() which is suffix-match always.
func TestHostAllowedExtras_LeadingDotSuffix(t *testing.T) {
	cases := []struct {
		host    string
		extras  []string
		want    bool
		comment string
	}{
		// Dotless: exact match only.
		{"acme.com", []string{"acme.com"}, true, "exact"},
		{"careers.acme.com", []string{"acme.com"}, false, "subdomain of dotless entry should NOT match"},
		{"acme.co", []string{"acme.com"}, false, "different host"},
		// Leading-dot: suffix-match including the bare anchor.
		{"acme.com", []string{".acme.com"}, true, "anchor of leading-dot matches"},
		{"careers.acme.com", []string{".acme.com"}, true, "subdomain of leading-dot matches"},
		{"evilacme.com", []string{".acme.com"}, false, "non-dot-boundary suffix must NOT match"},
		// Empty / edge cases.
		{"acme.com", []string{}, false, "empty extras"},
		{"acme.com", nil, false, "nil extras"},
		{"acme.com", []string{"", "."}, false, "empty + bare-dot entries are no-ops"},
		// Trailing dot on host (FQDN form) normalised.
		{"acme.com.", []string{"acme.com"}, true, "trailing-dot host normalises"},
		// Case-insensitivity.
		{"ACME.COM", []string{"acme.com"}, true, "case-insensitive host"},
		{"acme.com", []string{"ACME.COM"}, true, "case-insensitive entry"},
		// Empty host never matches.
		{"", []string{"acme.com"}, false, "empty host"},
	}
	for _, tc := range cases {
		t.Run(tc.comment, func(t *testing.T) {
			got := hostAllowedExtras(tc.host, tc.extras)
			if got != tc.want {
				t.Errorf("hostAllowedExtras(%q, %v) = %v, want %v (%s)",
					tc.host, tc.extras, got, tc.want, tc.comment)
			}
		})
	}
}

// TestHTTPTool_RedactsCredentialBearingResponseHeaders: a response header that
// carries a credential (a session cookie, a minted token, an API key) must not
// reach the model, which could repeat it into a transcript, a memory or another
// request. The header NAME stays, so the model still sees a cookie was set;
// pagination, rate-limit and challenge headers stay readable.
func TestHTTPTool_RedactsCredentialBearingResponseHeaders(t *testing.T) {
	const secret = "s3cr3t-value"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Add("Set-Cookie", "sid="+secret+"; HttpOnly")
		h.Add("Set-Cookie", "csrf="+secret)
		h.Set("Set-Cookie2", "legacy="+secret)
		h.Set("Authorization", "Bearer "+secret)
		h.Set("Proxy-Authorization", "Basic "+secret)
		h.Set("X-Auth-Token", secret)
		h.Set("X-Api-Key", secret)
		h.Set("X-Api_key", secret)
		h.Set("X-Session-Id", secret)
		h.Set("X-Client-Secret", secret)
		h.Set("X-Credential", secret)
		h.Set("X-Password-Hint", secret)
		h.Set("X-Upstream-Session", secret)
		h.Set("X-Authorization", secret)
		h.Set("X-AuthToken", secret)
		h.Set("X-Authentication-Info", secret)
		h.Set("X-Session-Page", secret)
		h.Set("Page-Api-Key", secret)
		h.Set("Cursor-Secret", secret)
		h.Set("X-Access-Token-Cursor", secret)
		h.Set("X-Access-Page-Token", secret)
		h.Set("Ocp-Apim-Subscription-Key", secret)
		h.Set("X-Access-Key", secret)
		h.Set("X-Jwt-Assertion", secret)
		h.Set("X-Bearer", secret)
		h.Set("x-ms-continuationtoken", "ct-1")
		h.Set("Next-Page-Token", "np-1")
		h.Set("X-Next-Page-Token", "np-2")
		h.Set("X-Page-Cursor", "cur-1")
		h.Set("X-OAuth-Scopes", "repo, user")
		h.Set("X-Accepted-OAuth-Scopes", "repo")
		h.Set("Access-Control-Allow-Credentials", "true")
		h.Set("X-Author", "octocat")
		h.Set("X-RateLimit-Remaining", "42")
		h.Set("Link", `<https://api.example/items?page=2>; rel="next"`)
		h.Set("WWW-Authenticate", `Bearer realm="api"`)
		h.Set("Proxy-Authenticate", `Basic realm="proxy"`)
		h.Set("ETag", `"v1"`)
		h.Set("X-Request-Id", "req-7")
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	host := mustHost(t, srv.URL)
	h := &HTTP{HostAllowlist: []string{host}, AllowPrivateIPs: true}
	res := httpGet(t, h, context.Background(), srv.URL)
	if res.IsError {
		t.Fatalf("unexpected error: %q", res.Text)
	}
	if strings.Contains(res.Text, secret) {
		t.Errorf("a credential-bearing header value reached the tool result:\n%s", res.Text)
	}
	for _, name := range []string{"Set-Cookie", "Set-Cookie2", "Authorization", "Proxy-Authorization",
		"X-Auth-Token", "X-Api-Key", "X-Api_key", "X-Session-Id", "X-Client-Secret", "X-Credential", "X-Password-Hint",
		"X-Upstream-Session", "X-Authorization", "X-Authtoken", "X-Authentication-Info",
		// A pagination word does not lift a credential word beside it.
		"X-Session-Page", "Page-Api-Key", "Cursor-Secret",
		// Only a whole pagination-token name is lifted, never a credential
		// with a pagination word in it.
		"X-Access-Token-Cursor", "X-Access-Page-Token",
		"Ocp-Apim-Subscription-Key", "X-Access-Key", "X-Jwt-Assertion", "X-Bearer"} {
		if !strings.Contains(res.Text, "\n"+name+": [redacted]\n") {
			t.Errorf("header %s: want its name kept with a [redacted] value; got:\n%s", name, res.Text)
		}
	}
	for _, line := range []string{
		"X-Ratelimit-Remaining: 42",
		`Link: <https://api.example/items?page=2>; rel="next"`,
		`Www-Authenticate: Bearer realm="api"`,
		`Proxy-Authenticate: Basic realm="proxy"`,
		`Etag: "v1"`,
		"X-Request-Id: req-7",
		// Pagination cursors and scope listings name a token or auth but
		// are what an agent paging an API needs.
		"X-Ms-Continuationtoken: ct-1",
		"Next-Page-Token: np-1",
		"X-Next-Page-Token: np-2",
		"X-Page-Cursor: cur-1",
		"X-Oauth-Scopes: repo, user",
		"X-Accepted-Oauth-Scopes: repo",
		"Access-Control-Allow-Credentials: true",
		"X-Author: octocat",
	} {
		if !strings.Contains(res.Text, "\n"+line+"\n") {
			t.Errorf("want readable header line %q; got:\n%s", line, res.Text)
		}
	}
	if !strings.HasSuffix(res.Text, "\n\nok") {
		t.Errorf("body not separated from the headers by a blank line; got:\n%s", res.Text)
	}
}

// TestHTTPTool_ResponseHeadersInSortedOrder: the header block is in name
// order, so the same response renders to the same text every time (a
// transcript diff or a cached prompt does not churn on map order).
func TestHTTPTool_ResponseHeadersInSortedOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, n := range []string{"X-K", "X-B", "X-H", "X-A", "X-J", "X-C", "X-G", "X-D", "X-I", "X-E", "X-F"} {
			w.Header().Set(n, "v")
		}
		fmt.Fprint(w, "ok")
	}))
	defer srv.Close()

	host := mustHost(t, srv.URL)
	h := &HTTP{HostAllowlist: []string{host}, AllowPrivateIPs: true}
	res := httpGet(t, h, context.Background(), srv.URL)
	if res.IsError {
		t.Fatalf("unexpected error: %q", res.Text)
	}
	head, _, _ := strings.Cut(res.Text, "\n\n")
	lines := strings.Split(head, "\n")[1:] // drop the status line
	var names []string
	for _, l := range lines {
		name, _, _ := strings.Cut(l, ":")
		names = append(names, name)
	}
	if !slices.IsSorted(names) {
		t.Errorf("header lines not in name order: %v", names)
	}
}
