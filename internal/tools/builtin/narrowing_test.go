package builtin

import (
	"reflect"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// nil callerAllowed → no wrapping; the same instances pass through.
// Critical for the default code path where the request omits
// allowed_hosts entirely.
func TestNarrowHostsNilPassThrough(t *testing.T) {
	original := []tools.Tool{
		&HTTP{HostAllowlist: []string{"a.example"}},
		&Read{},
	}
	out := NarrowHosts(original, nil, "", false)
	if len(out) != 2 {
		t.Fatalf("len = %d, want 2", len(out))
	}
	// Same pointers.
	if out[0] != original[0] || out[1] != original[1] {
		t.Errorf("nil callerAllowed should pass tools through by reference")
	}
}

// What an HTTP tool may reach after the caller's list is applied to the
// operator's. By default the two intersect: the operator's list is the floor, so
// a caller can only shrink it. With a caller-authoritative server the caller's
// list replaces it, in the caller's order, and a caller that names nobody falls
// back to the operator's.
func TestNarrowHosts_CallerListAgainstTheOperators(t *testing.T) {
	for _, tc := range []struct {
		name              string
		operator, private []string
		caller            []string
		authoritative     bool
		want              []string
	}{
		{name: "intersect: a host the operator does not list is dropped",
			operator: []string{"allowed.example"}, caller: []string{"allowed.example", "EVIL.example"},
			want: []string{"allowed.example"}},
		// "*" allows all only in the OPERATOR's list. From a caller it matches
		// nothing there, so it is dropped and the run reaches nobody.
		{name: "intersect: a caller's * does not widen",
			operator: []string{"acme.com"}, caller: []string{"*"}},
		{name: "intersect: a caller narrows the operator's *",
			operator: []string{"*"}, caller: []string{"linkedin.com"}, want: []string{"linkedin.com"}},
		// Empty, not nil: the caller named nobody.
		{name: "intersect: an empty caller list denies all",
			operator: []string{"a.example"}, caller: []string{}},
		// An earlier draft returned the caller's list here, which let a request
		// reach any host of a server whose operator had set none (deny-all).
		{name: "intersect: an operator without a list stays deny-all",
			caller: []string{"evil.example", "anywhere.example"}},
		{name: "intersect: loopback is stripped even when the operator lists it",
			operator: []string{"localhost", "example.com"}, caller: []string{"localhost", "127.0.0.1", "example.com"},
			want: []string{"example.com"}},

		{name: "authoritative: the caller's list replaces the operator's",
			operator: []string{"operator-only.example"}, caller: []string{"caller-wide.example", "another.example"},
			authoritative: true, want: []string{"caller-wide.example", "another.example"}},
		{name: "authoritative: no caller list falls back",
			operator: []string{"operator-only.example"}, authoritative: true, want: []string{"operator-only.example"}},
		// Unlike intersect mode, where an empty list denies all.
		{name: "authoritative: an empty caller list falls back",
			operator: []string{"operator-only.example"}, caller: []string{}, authoritative: true,
			want: []string{"operator-only.example"}},
		{name: "authoritative: loopback is stripped",
			operator: []string{"some.example"}, caller: []string{"localhost", "127.0.0.1", "real.example"},
			authoritative: true, want: []string{"real.example"}},
		{name: "authoritative: a list of loopback only falls back",
			operator: []string{"operator-only.example"}, caller: []string{"localhost", "127.0.0.1"},
			authoritative: true, want: []string{"operator-only.example"}},
		{name: "authoritative: loopback only, and the operator lists nobody",
			caller: []string{"localhost", "127.0.0.1"}, authoritative: true},
		// A consumer on the same host is called back at localhost when the
		// operator opted in to it.
		{name: "authoritative: loopback the operator opted in to is kept",
			private: []string{"localhost", "127.0.0.1"}, caller: []string{"localhost", "127.0.0.1"},
			authoritative: true, want: []string{"localhost", "127.0.0.1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := &HTTP{HostAllowlist: slices.Clone(tc.operator), PrivateHostAllowlist: tc.private}
			got := NarrowHosts([]tools.Tool{op}, tc.caller, "", tc.authoritative)[0].(*HTTP)
			if !slices.Equal(got.HostAllowlist, tc.want) {
				t.Errorf("reaches %v, want %v", got.HostAllowlist, tc.want)
			}
			// The operator's tool is shared by every run.
			if !slices.Equal(op.HostAllowlist, tc.operator) {
				t.Errorf("the operator's own tool was changed to %v", op.HostAllowlist)
			}
		})
	}
}

// Narrowing flows through WebFetch's HTTP backend. WebFetch wraps an
// HTTP; the wrapper must narrow the inner HTTP without sharing state
// with the original.
func TestNarrowHostsWebFetchInheritsNarrowing(t *testing.T) {
	innerOrig := &HTTP{HostAllowlist: []string{"a.example", "b.example"}}
	wf := &WebFetch{HTTP: innerOrig}
	caller := []string{"a.example"}

	out := NarrowHosts([]tools.Tool{wf}, caller, "", false)
	wrapped, ok := out[0].(*WebFetch)
	if !ok {
		t.Fatalf("expected *WebFetch, got %T", out[0])
	}
	if wrapped == wf {
		t.Errorf("WebFetch wrapper should be a value copy, not the same pointer")
	}
	if wrapped.HTTP == innerOrig {
		t.Errorf("inner HTTP should be a value copy, not the same pointer")
	}
	if !reflect.DeepEqual(wrapped.HTTP.HostAllowlist, []string{"a.example"}) {
		t.Errorf("inner allowlist = %v, want [a.example]", wrapped.HTTP.HostAllowlist)
	}
	// Original untouched.
	if !reflect.DeepEqual(innerOrig.HostAllowlist, []string{"a.example", "b.example"}) {
		t.Errorf("original HTTP mutated: %v", innerOrig.HostAllowlist)
	}
}

// WebSearch shows the hosts the run can follow up on, so its operator list is
// the HTTP tool's. A run without an HTTP tool has none, and is shown nothing: a
// caller cannot widen what is not there.
func TestNarrowHosts_WebSearchTakesTheHTTPToolsHosts(t *testing.T) {
	http := &HTTP{HostAllowlist: []string{"x.example", "y.example"}}
	for _, tc := range []struct {
		name, mode, wantMode string
		others               []tools.Tool
		want                 []string
	}{
		{"filtered by default", "", WebSearchFilterDrop, []tools.Tool{http}, []string{"x.example"}},
		{"kept when asked", WebSearchFilterKeep, WebSearchFilterKeep, []tools.Tool{http}, []string{"x.example"}},
		{"no HTTP tool", "", WebSearchFilterDrop, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := &WebSearch{}
			out := NarrowHosts(append(slices.Clone(tc.others), ws), []string{"x.example"}, tc.mode, false)
			got := out[len(out)-1].(*WebSearch)
			if got.AllowedHosts == nil || !slices.Equal(got.AllowedHosts, tc.want) || got.FilterMode != tc.wantMode {
				t.Errorf("hosts %#v mode %q, want %v mode %q", got.AllowedHosts, got.FilterMode, tc.want, tc.wantMode)
			}
			if ws.AllowedHosts != nil {
				t.Errorf("the operator's own tool was changed to %v", ws.AllowedHosts)
			}
		})
	}
}

// Non-network tools pass through untouched even when narrowing applies.
func TestNarrowHostsLeavesUnrelatedToolsAlone(t *testing.T) {
	r := &Read{}
	w := &Write{}
	b := &Grep{}
	out := NarrowHosts([]tools.Tool{r, w, b}, []string{"x.example"}, "", false)
	if len(out) != 3 {
		t.Fatalf("len = %d, want 3", len(out))
	}
	if out[0] != r || out[1] != w || out[2] != b {
		t.Errorf("non-network tools must pass through by reference")
	}
}

// ─── StripLocalhostAliases ────────────────────────────────────────────

func TestStripLocalhostAliases(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"nil", nil, nil},
		{"empty", []string{}, []string{}},
		{
			"strips literal localhost",
			[]string{"localhost", "example.com"},
			[]string{"example.com"},
		},
		{
			"strips *.localhost (RFC 6761)",
			[]string{"api.localhost", "service.localhost", "example.com"},
			[]string{"example.com"},
		},
		{
			"case-insensitive + trailing dot",
			[]string{"LOCALHOST", "Example.com.", "Localhost."},
			[]string{"Example.com."},
		},
		{
			"strips IPv4 + IPv6 loopback literals",
			[]string{"127.0.0.1", "::1", "[::1]", "0.0.0.0", "[::]", "good.example"},
			[]string{"good.example"},
		},
		{
			"keeps non-loopback IP literals",
			[]string{"8.8.8.8", "1.1.1.1"},
			[]string{"8.8.8.8", "1.1.1.1"},
		},
		{
			"preserves original casing in output",
			[]string{"Example.COM", "ApI.example.com"},
			[]string{"Example.COM", "ApI.example.com"},
		},
		{
			"strips loopback host:port",
			[]string{"localhost:3000", "127.0.0.1:8080", "[::1]:443", "good.example:443"},
			[]string{"good.example:443"},
		},
		{
			"strips *.localhost:port",
			[]string{"api.localhost:9000", "service.localhost:80"},
			[]string{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripLocalhostAliases(tc.in, nil)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("StripLocalhostAliases(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// Exempt parameter: entries listed there survive the strip even if
// they're loopback. Use case: operator opts in to localhost callbacks
// via LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST; without this exemption,
// caller-supplied "localhost" gets stripped and Phase B agents fail.
func TestStripLocalhostAliasesExempt(t *testing.T) {
	cases := []struct {
		name   string
		in     []string
		exempt []string
		want   []string
	}{
		{
			"localhost on exempt survives",
			[]string{"localhost", "127.0.0.1", "real.example"},
			[]string{"localhost"},
			[]string{"localhost", "real.example"},
		},
		{
			"both loopbacks on exempt survive",
			[]string{"localhost", "127.0.0.1", "::1", "real.example"},
			[]string{"localhost", "127.0.0.1", "::1"},
			[]string{"localhost", "127.0.0.1", "::1", "real.example"},
		},
		{
			"exempt is case-insensitive",
			[]string{"LocalHost", "real.example"},
			[]string{"localhost"},
			[]string{"LocalHost", "real.example"},
		},
		{
			"exempt with trailing dot still matches",
			[]string{"localhost.", "real.example"},
			[]string{"localhost"},
			[]string{"localhost.", "real.example"},
		},
		{
			"exempt only protects what's listed; non-exempt loopback still stripped",
			[]string{"localhost", "127.0.0.1"},
			[]string{"localhost"},
			[]string{"localhost"},
		},
		{
			"empty exempt is identical to nil exempt",
			[]string{"localhost", "real.example"},
			[]string{},
			[]string{"real.example"},
		},
		{
			"exempt that doesn't appear in input is a no-op",
			[]string{"localhost", "real.example"},
			[]string{"127.0.0.1"},
			[]string{"real.example"},
		},
		{
			"a CIDR exempt covering loopback keeps every alias it reaches",
			[]string{"localhost", "127.0.0.1", "app.localhost", "::1", "real.example"},
			[]string{"127.0.0.0/8"},
			[]string{"localhost", "127.0.0.1", "app.localhost", "real.example"},
		},
		{
			"an IPv6 CIDR exempt keeps the IPv6 aliases and localhost",
			[]string{"localhost", "127.0.0.1", "::1", "[::1]"},
			[]string{"::1/128"},
			[]string{"localhost", "::1", "[::1]"},
		},
		{
			"a CIDR exempt that misses loopback strips as before",
			[]string{"localhost", "127.0.0.1", "0.0.0.0", "real.example"},
			[]string{"100.64.0.0/10", "10.0.0.0/8"},
			[]string{"real.example"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripLocalhostAliases(tc.in, tc.exempt)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("StripLocalhostAliases(%v, exempt=%v) = %v, want %v", tc.in, tc.exempt, got, tc.want)
			}
		})
	}
}

// Reviewer-flagged edge case: agent allowed WebFetch but NOT a
// standalone HTTP. WebFetch wraps an inner *HTTP that carries the
// same operator-configured PrivateHostAllowlist. Without unwrapping
// *WebFetch, findHTTPPrivateAllowlist would return nil and Phase B's
// promise breaks for that agent shape (caller-supplied "localhost"
// gets stripped even though the operator opted in).
func TestNarrowHostsWebFetchOnlyHonoursPrivateAllowlist(t *testing.T) {
	innerHTTP := &HTTP{
		HostAllowlist:        nil,
		PrivateHostAllowlist: []string{"localhost"},
	}
	wf := &WebFetch{HTTP: innerHTTP}
	caller := []string{"localhost"}
	out := NarrowHosts([]tools.Tool{wf}, caller, "", true)
	wrapped := out[0].(*WebFetch)
	if wrapped.HTTP == nil {
		t.Fatal("wrapped WebFetch lost its HTTP backend")
	}
	if !reflect.DeepEqual(wrapped.HTTP.HostAllowlist, []string{"localhost"}) {
		t.Errorf("WebFetch-only run should preserve operator-exempt localhost; got %v", wrapped.HTTP.HostAllowlist)
	}
}

// TestNarrowHosts_NarrowsFileTransferBackend: the File tool's download and
// upload go out on an HTTP backend, which a run's caller narrows (or, when
// caller-authoritative, replaces) like the HTTP tool's. Left alone, File
// would reach hosts the caller withheld.
func TestNarrowHosts_NarrowsFileTransferBackend(t *testing.T) {
	orig := &File{HTTP: &HTTP{HostAllowlist: []string{"a.example", "b.example"}}}
	got := NarrowHosts([]tools.Tool{orig}, []string{"a.example"}, "", false)[0].(*File)
	if !reflect.DeepEqual(got.HTTP.HostAllowlist, []string{"a.example"}) {
		t.Errorf("narrowed = %v", got.HTTP.HostAllowlist)
	}
	if len(orig.HTTP.HostAllowlist) != 2 {
		t.Errorf("the shared instance was changed: %v", orig.HTTP.HostAllowlist)
	}
	got = NarrowHosts([]tools.Tool{orig}, []string{"c.example"}, "", true)[0].(*File)
	if !reflect.DeepEqual(got.HTTP.HostAllowlist, []string{"c.example"}) {
		t.Errorf("caller-authoritative = %v", got.HTTP.HostAllowlist)
	}
}
