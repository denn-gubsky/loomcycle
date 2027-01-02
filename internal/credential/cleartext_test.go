package credential

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// privateHosts is a private-host allowlist with an exact name, a suffix-style
// entry, an IP range and a single address.
var privateHosts = CleartextPolicy{Allowlist: []string{"forge-mcp", "internal", ".corp.example", "10.20.0.0/16", "fd00::/8"}}

// RFC IG Q1/Q2: an http entry is placed only for a host the private-host
// allowlist names exactly, or an IP literal inside one of its ranges; a
// refused entry names its host.
func TestNormalizeAllowedURLsFor_AdmitsHTTPOnlyToAQualifyingHost(t *testing.T) {
	for raw, want := range map[string]string{
		"http://forge-mcp/mcp":        "http://forge-mcp/mcp",
		"http://FORGE-MCP:80/mcp/":    "http://forge-mcp/mcp", // case, default port, trailing slash
		"http://forge-mcp:8080/mcp":   "http://forge-mcp:8080/mcp",
		"http://10.20.3.4/x":          "http://10.20.3.4/x",
		"http://[fd00::1]:9000/x":     "http://[fd00::1]:9000/x",
		"http://internal/x":           "http://internal/x", // the entry itself is an exact name
		"https://anything.example/ok": "https://anything.example/ok",
	} {
		got, err := NormalizeAllowedURLsFor(urls(raw), privateHosts)
		if err != nil {
			t.Errorf("%s refused: %v", raw, err)
			continue
		}
		if (*got)[0] != want {
			t.Errorf("%s canonical = %q, want %q", raw, (*got)[0], want)
		}
	}
	for raw, host := range map[string]string{
		"http://other-mcp/mcp":       "other-mcp",
		"http://git.internal/x":      "git.internal",      // a suffix entry does not qualify
		"http://git.corp.example/x":  "git.corp.example",  // nor one written with a dot
		"http://forge-mcp.evil.io/x": "forge-mcp.evil.io", // a name is not a prefix match either
		"http://10.21.0.1/x":         "10.21.0.1",         // outside the range
		"http://8.8.8.8/x":           "8.8.8.8",
	} {
		_, err := NormalizeAllowedURLsFor(urls(raw), privateHosts)
		if err == nil {
			t.Errorf("%s accepted, want it refused", raw)
			continue
		}
		if !strings.Contains(err.Error(), "LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST") || !strings.Contains(err.Error(), `"`+host+`"`) ||
			!strings.HasPrefix(err.Error(), "allowed_urls[0]: ") {
			t.Errorf("%s refused with %q, want the place, the list and the host named", raw, err)
		}
	}
}

func TestNormalizeAllowedURLsFor_CIDROnlyAdmitsOnlyAnIPLiteral(t *testing.T) {
	p := CleartextPolicy{Allowlist: []string{"10.20.0.0/16"}, CIDROnly: true}
	if _, err := NormalizeAllowedURLsFor(urls("http://10.20.0.9/mcp"), p); err != nil {
		t.Errorf("an IP literal in the range was refused: %v", err)
	}
	// forge-mcp is on the list as a name, but cidr_only never trusts one.
	p.Allowlist = append(p.Allowlist, "forge-mcp")
	_, err := NormalizeAllowedURLsFor(urls("http://forge-mcp/mcp"), p)
	if err == nil || !strings.Contains(err.Error(), `"forge-mcp" is a host name`) || !strings.Contains(err.Error(), "cidr_only") {
		t.Errorf("a name under cidr_only = %v, want it refused, naming the mode", err)
	}
}

// Without a policy (the operator's own route and webhook URLs, an engine built
// without one) http stays refused as before.
func TestNormalizeAllowedURLs_WithoutAPolicyStaysHTTPSOnly(t *testing.T) {
	if _, err := NormalizeAllowedURLs(urls("http://forge-mcp/mcp")); err == nil || !strings.Contains(err.Error(), "only https") {
		t.Errorf("http without a policy = %v, want the https-only refusal", err)
	}
	if _, err := NormalizeAllowedURLsFor(urls("http://forge-mcp/mcp"), CleartextPolicy{}); err == nil {
		t.Error("http under an empty allowlist was accepted")
	}
}

func TestURLAllowedFor_HTTPAndHTTPSNeverCoverEachOther(t *testing.T) {
	httpList, _ := NormalizeAllowedURLsFor(urls("http://forge-mcp/mcp"), privateHosts)
	httpsList, _ := NormalizeAllowedURLsFor(urls("https://forge-mcp/mcp"), privateHosts)
	for _, c := range []struct {
		list   *[]string
		target string
		want   bool
	}{
		{httpList, "http://forge-mcp/mcp", true},
		{httpList, "http://forge-mcp:80/mcp/tools", true},
		{httpList, "https://forge-mcp/mcp", false},
		{httpList, "http://forge-mcp:443/mcp", false},
		{httpsList, "https://forge-mcp/mcp", true},
		{httpsList, "http://forge-mcp/mcp", false},
	} {
		if got := URLAllowedFor(c.list, c.target, privateHosts); got != c.want {
			t.Errorf("list %v: URLAllowedFor(%q) = %v, want %v", *c.list, c.target, got, c.want)
		}
	}
}

// Every send judges http against the allowlist as it is now: an entry stored
// while its host was listed stops covering anything once the host is gone.
func TestURLAllowedFor_AHostTakenOffTheListIsRefused(t *testing.T) {
	list, err := NormalizeAllowedURLsFor(urls("http://forge-mcp/mcp"), privateHosts)
	if err != nil {
		t.Fatal(err)
	}
	if !URLAllowedFor(list, "http://forge-mcp/mcp", privateHosts) {
		t.Fatal("the listed host was refused")
	}
	if URLAllowedFor(list, "http://forge-mcp/mcp", CleartextPolicy{Allowlist: []string{"10.20.0.0/16"}}) {
		t.Error("a send to a host taken off the list was allowed")
	}
	if URLAllowed(list, "http://forge-mcp/mcp") {
		t.Error("the https-only rule allowed an http send")
	}
}

// An https entry is sealed with the secret (boundURLs), so its canonical bytes
// must not change: a stored credential would stop opening.
func TestCanonicalURL_HTTPSEntriesAreByteIdenticalUnderAPolicy(t *testing.T) {
	in := []string{
		"https://GitHub.com:443/acme/app.git/",
		"https://[2001:db8::5]:8080/repo",
		"https://forge-mcp/mcp",
		"https://h.example",
	}
	want := []string{
		"https://[2001:db8::5]:8080/repo",
		"https://forge-mcp/mcp",
		"https://github.com/acme/app",
		"https://h.example",
	}
	plain, err := NormalizeAllowedURLs(&in)
	if err != nil {
		t.Fatal(err)
	}
	withPolicy, err := NormalizeAllowedURLsFor(&in, privateHosts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*plain, want) || !reflect.DeepEqual(*withPolicy, want) {
		t.Fatalf("canonical = %q / %q, want %q", *plain, *withPolicy, want)
	}
	const sealed = "urls\x1ehttps://[2001:db8::5]:8080/repo\x1ehttps://forge-mcp/mcp\x1ehttps://github.com/acme/app\x1ehttps://h.example"
	if got := string(boundURLs(withPolicy)); got != sealed {
		t.Errorf("boundURLs = %q, want %q", got, sealed)
	}
}

func newPolicyEngine(t *testing.T, p CleartextPolicy) (*Engine, teststore.Store) {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer, err := NewSealer(testKey(1), "")
	if err != nil {
		t.Fatal(err)
	}
	return NewEngine(st, sealer, WithCleartextPolicy(p)), st
}

// The engine applies the rule at the send: a restricted credential for an
// http URL resolves while the host is listed and pins the request as
// cleartext; after the operator takes the host off the list, the same stored
// credential is refused.
func TestEngine_ResolveForHTTPFollowsTheAllowlistAsItIsNow(t *testing.T) {
	e, st := newPolicyEngine(t, privateHosts)
	ctx := context.Background()
	list, err := e.NormalizeAllowedURLs(urls("http://forge-mcp/mcp"))
	if err != nil {
		t.Fatalf("placement: %v", err)
	}
	if _, err := e.PutInline(ctx, Identity{TenantID: "t", Scope: "tenant", Name: "forge"}, "tok", nil, list, nil); err != nil {
		t.Fatal(err)
	}
	pctx := netguard.WithCleartextPinnable(ctx)
	res, found, err := e.ResolveFor(pctx, "t", "", "", "forge", "http://forge-mcp/mcp")
	if err != nil || !found || res.Value != "tok" {
		t.Fatalf("ResolveFor while listed = %v %v %v", res.Value, found, err)
	}
	if !netguard.Pinned(pctx) {
		t.Error("the request was not pinned")
	}
	if found, usable, err := e.HasKeyFor(ctx, "t", "", "", "forge", "http://forge-mcp/mcp"); !found || !usable || err != nil {
		t.Errorf("HasKeyFor while listed = %v %v %v", found, usable, err)
	}

	later := NewEngine(st, e.sealer, WithCleartextPolicy(CleartextPolicy{Allowlist: []string{"10.0.0.0/8"}}))
	_, _, err = later.ResolveFor(netguard.WithCleartextPinnable(ctx), "t", "", "", "forge", "http://forge-mcp/mcp")
	if !errors.Is(err, ErrURLNotAllowed) {
		t.Errorf("ResolveFor after the host was taken off = %v, want ErrURLNotAllowed", err)
	}
	if _, usable, _ := later.HasKeyFor(ctx, "t", "", "", "forge", "http://forge-mcp/mcp"); usable {
		t.Error("HasKeyFor after the host was taken off reported it usable")
	}
}

// A caller whose context is only pinnable (the tenant telemetry exporter,
// which resolves with a throwaway context and exports with its own; every
// sender but the MCP HTTP client) is refused an http credential: nothing
// would check where its send connects.
func TestEngine_ResolveForHTTPNeedsACleartextPinnableContext(t *testing.T) {
	e, _ := newPolicyEngine(t, privateHosts)
	ctx := context.Background()
	list, err := e.NormalizeAllowedURLs(urls("http://forge-mcp/mcp", "https://forge.example/x"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PutInline(ctx, Identity{TenantID: "t", Scope: "tenant", Name: "forge"}, "tok", nil, list, nil); err != nil {
		t.Fatal(err)
	}
	pctx := netguard.WithPinnable(ctx)
	if _, _, err := e.ResolveFor(pctx, "t", "", "", "forge", "http://forge-mcp/mcp"); !errors.Is(err, ErrCleartextNotHere) {
		t.Fatalf("ResolveFor http on a plain pinnable context = %v, want ErrCleartextNotHere", err)
	}
	if netguard.Pinned(pctx) {
		t.Error("the refused resolve pinned the context")
	}
	if _, found, err := e.ResolveFor(pctx, "t", "", "", "forge", "https://forge.example/x"); err != nil || !found {
		t.Errorf("ResolveFor https on the same context = %v %v, want it resolved", found, err)
	}
}
