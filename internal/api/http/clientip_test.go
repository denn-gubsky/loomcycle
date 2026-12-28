package http

import (
	"bytes"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// IPv6 is throttled per /64, IPv4 per address, a v4-in-v6 address as its
// v4 self.
func TestThrottleSourceKey_GroupsIPv6ByThe64(t *testing.T) {
	a := throttleSourceKey("2001:db8:1:2:aaaa::1")
	if b := throttleSourceKey("2001:db8:1:2:ffff:ffff:ffff:ffff"); a != b {
		t.Errorf("two addresses of one /64 throttle apart: %s %s", a, b)
	}
	if c := throttleSourceKey("2001:db8:1:3::1"); a == c {
		t.Errorf("two /64s share a bucket: %s", c)
	}
	if throttleSourceKey("::ffff:192.0.2.7") != throttleSourceKey("192.0.2.7") || throttleSourceKey("192.0.2.7") == throttleSourceKey("192.0.2.8") {
		t.Error("IPv4 is not per address (unmapped)")
	}
}

func TestSourceIP_TrustsOnlyAConfiguredProxysWord(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("127.0.0.1/32")}
	cf := config.AuthPolicy{TrustedProxies: proxies, ClientIPHeader: "Cf-Connecting-Ip"}
	xff := config.AuthPolicy{TrustedProxies: proxies}
	none := config.AuthPolicy{}
	cases := []struct {
		name   string
		policy config.AuthPolicy
		peer   string
		hdr    map[string][]string
		want   string
	}{
		{"no proxies: the peer, whatever it says", none, "203.0.113.9:1234", map[string][]string{"X-Forwarded-For": {"1.1.1.1"}, "Cf-Connecting-Ip": {"1.1.1.1"}}, "203.0.113.9"},
		{"untrusted peer spoofing the client header", cf, "203.0.113.9:1234", map[string][]string{"Cf-Connecting-Ip": {"1.1.1.1"}}, "203.0.113.9"},
		{"untrusted peer spoofing X-Forwarded-For", xff, "203.0.113.9:1234", map[string][]string{"X-Forwarded-For": {"1.1.1.1"}}, "203.0.113.9"},
		{"trusted proxy's client header", cf, "10.1.2.3:1234", map[string][]string{"Cf-Connecting-Ip": {"198.51.100.7"}}, "198.51.100.7"},
		{"trusted proxy, header sent twice", cf, "10.1.2.3:1234", map[string][]string{"Cf-Connecting-Ip": {"198.51.100.7", "1.1.1.1"}}, "10.1.2.3"},
		{"trusted proxy, header not an address", cf, "10.1.2.3:1234", map[string][]string{"Cf-Connecting-Ip": {"1.1.1.1, 2.2.2.2"}}, "10.1.2.3"},
		{"X-Forwarded-For: right-most hop that is not a proxy", xff, "127.0.0.1:1234", map[string][]string{"X-Forwarded-For": {"6.6.6.6, 198.51.100.7, 10.9.9.9"}}, "198.51.100.7"},
		{"X-Forwarded-For across two header lines", xff, "127.0.0.1:1234", map[string][]string{"X-Forwarded-For": {"6.6.6.6", "198.51.100.8"}}, "198.51.100.8"},
		{"X-Forwarded-For with a malformed hop", xff, "127.0.0.1:1234", map[string][]string{"X-Forwarded-For": {"198.51.100.7, junk"}}, "127.0.0.1"},
		{"trusted proxy with no header", xff, "127.0.0.1:1234", nil, "127.0.0.1"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("POST", "/", nil)
		r.RemoteAddr = c.peer
		for k, vs := range c.hdr {
			for _, v := range vs {
				r.Header.Add(k, v)
			}
		}
		if got := sourceIP(c.policy, r); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A forwarding header from a peer that auth.trusted_proxies does not list is
// the sign of a proxy missing from the list. It is logged with the setting and
// the peer, not again for every request, and never with the header's value.
func TestClientSource_WarnsOfAForwardingHeaderFromAnUnlistedPeer(t *testing.T) {
	listed := []netip.Prefix{netip.MustParsePrefix("10.0.0.2/32")}
	for _, c := range []struct {
		name, peer, header string
		proxies            []netip.Prefix
		want               bool
	}{
		{"X-Forwarded-For, no list", "10.0.0.2:1", "X-Forwarded-For", nil, true},
		{"Forwarded, no list", "10.0.0.2:1", "Forwarded", nil, true},
		{"X-Real-IP, no list", "10.0.0.2:1", "X-Real-IP", nil, true},
		{"a list without this peer", "10.0.0.3:1", "X-Forwarded-For", listed, true},
		{"a listed peer", "10.0.0.2:1", "X-Forwarded-For", listed, false},
		{"no header", "10.0.0.2:1", "", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })
			s, _, _ := sessionTestServer(t, "legacy")
			s.cfg().ResolvedAuth.TrustedProxies = c.proxies
			for range 3 {
				r := httptest.NewRequest("GET", "/v1/_me", nil)
				r.RemoteAddr = c.peer
				if c.header != "" {
					r.Header.Set(c.header, "198.51.100.77")
				}
				r.Header.Set("Authorization", "Bearer legacy")
				rec := httptest.NewRecorder()
				s.Mux().ServeHTTP(rec, r)
				if rec.Code != http.StatusOK {
					t.Fatalf("request = %d %s", rec.Code, rec.Body)
				}
			}
			want := 0
			if c.want {
				want = 1
			}
			if got := strings.Count(buf.String(), "setting=auth.trusted_proxies"); got != want {
				t.Fatalf("%d warnings, want %d:\n%s", got, want, buf.String())
			}
			if c.want && !strings.Contains(buf.String(), "peer="+strings.TrimSuffix(c.peer, ":1")) {
				t.Errorf("the peer is not named:\n%s", buf.String())
			}
			if strings.Contains(buf.String(), "198.51.100.77") {
				t.Errorf("the header's value is logged:\n%s", buf.String())
			}
		})
	}
}

// gRPC reads a forwarded client address only from a peer in
// auth.grpc_trusted_proxies, never from one the HTTP list trusts: an HTTP
// proxy that overwrites X-Forwarded-For passes gRPC metadata through, so a
// client behind it could name any address (RFC FY Part E).
func TestGRPCClientIP_TrustsOnlyTheGRPCProxyList(t *testing.T) {
	md := func(string) []string { return []string{"198.51.100.9"} }
	peer := netip.MustParseAddr("10.1.2.3")
	for _, c := range []struct {
		name       string
		http, grpc []netip.Prefix
		want       string
	}{
		{"no gRPC proxies: the peer", nil, nil, "10.1.2.3"},
		{"peer in the HTTP list only: the peer", []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, nil, "10.1.2.3"},
		{"peer in the gRPC list: the forwarded client", nil, []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, "198.51.100.9"},
	} {
		cfg := makeBaseConfig()
		cfg.ResolvedAuth.TrustedProxies, cfg.ResolvedAuth.GRPCTrustedProxies = c.http, c.grpc
		srv := New(cfg, &stubResolver{}, nil, nil, nil)
		if got := srv.GRPCClientIP(peer, md); !got.Equal(net.ParseIP(c.want)) {
			t.Errorf("%s: %v, want %s", c.name, got, c.want)
		}
	}
}

// A link-local peer comes with a zone (fe80::1%en0), which net.ParseIP
// refuses: the address must survive without it, or every limit keyed on it is
// skipped.
func TestClientIP_AZonedPeerKeepsItsAddress(t *testing.T) {
	s, _ := tokenAuthServer(t, throttleTestLegacy)
	want := net.ParseIP("fe80::1")
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "[fe80::1%en0]:4242"
	if got := s.RequestClientIP(r); !got.Equal(want) {
		t.Errorf("RequestClientIP = %v, want %v", got, want)
	}
	if got := s.GRPCClientIP(netip.MustParseAddr("fe80::1%en0"), func(string) []string { return nil }); !got.Equal(want) {
		t.Errorf("GRPCClientIP = %v, want %v", got, want)
	}
}
