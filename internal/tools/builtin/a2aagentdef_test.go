package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// a2aAgentDefFixture builds an A2AAgentDef tool over in-memory SQLite +
// a stub Config with one yaml template (a remote peer reached by
// agent_card_url).
func a2aAgentDefFixture(t *testing.T) (*A2AAgentDef, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	cfg := &config.Config{
		A2AAgents: map[string]config.A2AAgent{
			"peer-jobs": {
				AgentCardURL:   "https://peer.example/.well-known/agent-card.json",
				Auth:           config.A2AAgentAuth{Scheme: "http", BearerCredentialRef: "peer-token"},
				ExpectedSkills: []config.A2AExpectedSkill{{ID: "search", Required: true}},
			},
		},
	}
	tool := &A2AAgentDef{
		Store:               s,
		Cfg:                 cfg,
		MaxDefinitionBytes:  131072,
		MaxDescriptionBytes: 8192,
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "a2a-orchestrator")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test"})
	// Off a run, as the operator: whom the promote guard lets through is
	// def_guard_trigger_families_test.go's subject.
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
	ctx = tools.WithA2AAgentDefPolicy(ctx, tools.A2AAgentDefPolicyValue{
		Scopes:   []string{"any"},
		SelfName: "a2a-orchestrator",
	})
	return tool, ctx, func() { _ = s.Close() }
}

// A peer is reached one way: by its agent card, or by an endpoint with a
// binding.
func TestA2AAgentDefTool_CreateRefusesAPeerThatCannotBeReached(t *testing.T) {
	tool, ctx, cleanup := a2aAgentDefFixture(t)
	defer cleanup()
	wantCreatesRefused(t, tool, ctx, []badOverlay{
		{"both ways at once", `{"agent_card_url":"https://x.example","endpoint":"https://y.example","binding":"jsonrpc"}`, "exactly one"},
		{"neither way", `{"auth":{"scheme":"http"}}`, "neither"},
		{"endpoint without binding", `{"endpoint":"https://peer.example/a2a"}`, "binding required"},
		{"unknown binding", `{"endpoint":"https://peer.example/a2a","binding":"soap"}`, "unknown binding"},
		{"unknown auth scheme", `{"agent_card_url":"https://x.example","auth":{"scheme":"basic"}}`, "auth.scheme"},
		{"malformed credential ref", `{"agent_card_url":"https://x.example","auth":{"bearer_credential_ref":"has spaces"}}`, "bearer_credential_ref"},
		// The gRPC binding dials outside the SSRF-blocking dialer, so the
		// definition is where a literal private address is stopped. Which
		// spellings hide one is TestRequireSafeGRPCEndpoint's subject.
		{"grpc to the metadata address", `{"endpoint":"169.254.169.254:50051","binding":"grpc"}`, "private/loopback/link-local"},
		{"grpc to loopback", `{"endpoint":"dns:///[::1]:50051","binding":"grpc"}`, "private/loopback/link-local"},
		{"grpc to a LAN address", `{"endpoint":"grpc://192.168.1.10:50051","binding":"grpc"}`, "private/loopback/link-local"},
	})
	for _, overlay := range []string{
		`{"endpoint":"https://peer.example/a2a","binding":"jsonrpc"}`,
		`{"endpoint":"peer.example:50051","binding":"grpc"}`,
	} {
		mustDef(t, tool, ctx, createInput("ok", overlay))
	}
}

// A gRPC target is not a URL, so the check has to find the address wherever
// grpc-go reads one: behind userinfo, as a dns resolver authority, in an
// ipv4:/ipv6: list, behind passthrough, percent-encoded. All but three refusal
// rows were accepted when the check took only the text after the last '/'; the
// three (upper-case scheme, passthrough, CGNAT) pin that the reshaped parser
// still refuses what the old one did.
func TestRequireSafeGRPCEndpoint_RefusesUserinfoSocketsAndHiddenPrivateAddresses(t *testing.T) {
	for _, c := range []struct {
		target string
		reason string // what the refusal must say
	}{
		{"dns:///u:p@10.0.0.1:443", "userinfo"},
		{"dns:///user@169.254.169.254:443", "userinfo"},
		{"dns:///svc:it's-secret@peer.example:443", "userinfo"}, // a public host does not excuse it
		{"svc@10.0.0.1:443", "userinfo"},
		{"dns://svc:qtok@8.8.8.8/peer.example:443", "userinfo"},
		{"dns:///u%40169.254.169.254:443", "userinfo"},       // grpc-go decodes %40 to @
		{"dns://10.0.0.53/peer.example:443", "10.0.0.53"},    // private resolver authority
		{"dns:10.0.0.1:443", "10.0.0.1"},                     // opaque dns form
		{"DNS:///169.254.169.254:443", "169.254.169.254"},    // scheme is case-insensitive
		{"ipv4:8.8.8.8:443,10.0.0.1:443", "10.0.0.1"},        // any list entry
		{"ipv6:[2001:4860::1]:443,[fe80::1]:443", "fe80::1"}, // any list entry
		{"ipv6:::1", "::1"},
		{"passthrough:///169.254.169.254:80", "169.254.169.254"},
		{"dns:///%31%30.0.0.1:443", "10.0.0.1"}, // percent-encoded literal
		{"[fe80::1%25eth0]:443", "fe80::1"},
		{"100.100.100.200:80", "100.100.100.200"}, // Alibaba metadata, CGNAT
		{"unix:///var/run/docker.sock", "unix socket"},
		{"unix:relative.sock", "unix socket"},
		{"unix-abstract:name", "unix socket"},
		{"passthrough:///unix:/var/run/docker.sock", "unix socket"},
	} {
		err := requireSafeGRPCEndpoint("endpoint", c.target)
		if err == nil {
			t.Errorf("%q: accepted, want a refusal naming %q", c.target, c.reason)
			continue
		}
		if !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%q: refusal %q does not name %q", c.target, err, c.reason)
		}
		assertNoURLSecret(t, c.target, err.Error())
		if strings.Contains(c.reason, "userinfo") && strings.Contains(err.Error(), "u:p") {
			t.Errorf("%q: refusal echoes the userinfo: %s", c.target, err)
		}
	}

	for _, target := range []string{
		"peer.example:50051",
		"dns:///peer.example:443",
		"dns://8.8.8.8/peer.example:443",
		"passthrough:///peer.example:443",
		"ipv4:8.8.8.8:443,1.1.1.1:443",
		"ipv6:[2001:4860:4860::8888]:443",
		"8.8.8.8:443",
		"https://peer.example/a2a",
		"myunix.example:443",
	} {
		if err := requireSafeGRPCEndpoint("endpoint", target); err != nil {
			t.Errorf("%q: refused a public target: %v", target, err)
		}
	}
}

// TestA2AAgentDefTool_ForkFlipsReachabilityMode verifies the overlay
// can flip a peer from card-URL to direct endpoint without leaving the
// stale agent_card_url that would trip the both-set validation refusal.
func TestA2AAgentDefTool_ForkFlipsReachabilityMode(t *testing.T) {
	tool, ctx, cleanup := a2aAgentDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"peer-jobs","overlay":{"endpoint":"https://peer.example/a2a","binding":"grpc"}}`))
	if res.IsError {
		t.Fatalf("fork flip: %s", res.Text)
	}
	def := decodeResult(t, res.Text)["definition"].(map[string]any)
	if _, ok := def["agent_card_url"]; ok {
		t.Errorf("agent_card_url should be cleared after flipping to endpoint; got %v", def["agent_card_url"])
	}
	if def["binding"] != "grpc" {
		t.Errorf("binding = %v, want grpc", def["binding"])
	}
}
