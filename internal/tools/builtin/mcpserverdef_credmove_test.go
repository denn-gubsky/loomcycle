package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// TestMCPServerDefFork_AMemberMayNotMoveInheritedCredentialHeaders (RFC HP §4,
// D2): a member's fork that changes the url while it still names a $cred: /
// $oauth: / ${run.*} credential the active version names is refused, with
// promote or without, and writes no version; the refusal names the header
// key, never its value. Removing the header, naming a credential of one's
// own, keeping the url, a header with no credential reference, and an
// operator's fork all pass.
func TestMCPServerDefFork_AMemberMayNotMoveInheritedCredentialHeaders(t *testing.T) {
	tool, _, done := mcpServerDefFixture(t)
	t.Cleanup(done)
	base := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_http"})
	dev := signIn(base, tools.TierMember, "dev", []string{auth.ScopeRunsCreate})
	ops := signIn(base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})
	exec := func(ctx context.Context, input string) (map[string]any, string, bool) {
		t.Helper()
		res, err := tool.Execute(ctx, json.RawMessage(input))
		if err != nil {
			t.Fatalf("Execute %s: %v", input, err)
		}
		if res.IsError {
			return nil, res.Text, true
		}
		return decodeResult(t, res.Text), res.Text, false
	}
	versions := func(name string) int {
		t.Helper()
		rows, err := tool.Store.MCPServerDefListByName(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	const (
		urlA = `"https://n8n.example.com/mcp"`
		urlB = `"https://internal.example/mcp"`
	)
	seed := func(ctx context.Context, name, headers string) {
		t.Helper()
		if _, text, refused := exec(ctx, `{"op":"create","name":"`+name+`","overlay":{"transport":"http","url":`+urlA+`,"headers":`+headers+`}}`); refused {
			t.Fatalf("seed %s: %s", name, text)
		}
	}
	fork := func(name, overlay string, promote bool) string {
		p := "false"
		if promote {
			p = "true"
		}
		return `{"op":"fork","name":"` + name + `","promote":` + p + `,"overlay":` + overlay + `}`
	}

	// The operator's server, and one the member holds itself.
	seed(ops, "gh", `{"Authorization":"Bearer $cred:github","X-Plain":"abc"}`)
	seed(dev, "mine", `{"Authorization":"Bearer $cred:github"}`)
	seed(ops, "oauthed", `{"Authorization":"Bearer $oauth:slack"}`)
	seed(ops, "bearer", `{"Authorization":"Bearer ${run.user_bearer}"}`)

	refused := []struct{ what, input string }{
		{"a url change keeping an inherited $cred: header", fork("gh", `{"url":`+urlB+`}`, false)},
		{"the same on the member's own name, with promote", fork("mine", `{"url":`+urlB+`}`, true)},
		{"a url change keeping an inherited $oauth: header", fork("oauthed", `{"url":`+urlB+`}`, false)},
		{"a url change keeping an inherited ${run.*} header", fork("bearer", `{"url":`+urlB+`}`, false)},
		{"a url change re-sending the parent's exact value", fork("gh", `{"url":`+urlB+`,"headers":{"Authorization":"Bearer $cred:github"}}`, false)},
	}
	for _, c := range refused {
		name := strings.Split(strings.Split(c.input, `"name":"`)[1], `"`)[0]
		before := versions(name)
		_, text, wasRefused := exec(dev, c.input)
		switch {
		case !wasRefused:
			t.Errorf("%s: accepted", c.what)
		case !strings.Contains(text, "Authorization") || !strings.Contains(text, "remove them or supply your own"):
			t.Errorf("%s: refusal %q does not name the header and the way out", c.what, text)
		case strings.Contains(text, "github") || strings.Contains(text, "slack") || strings.Contains(text, "user_bearer"):
			t.Errorf("%s: refusal %q quotes a header value", c.what, text)
		}
		if after := versions(name); after != before {
			t.Errorf("%s: refused but wrote a version (%d → %d)", c.what, before, after)
		}
	}

	allowed := []struct {
		what string
		ctx  context.Context
		in   string
	}{
		{"the credential header removed", dev, fork("gh", `{"url":`+urlB+`,"headers":{"X-Plain":"abc"}}`, false)},
		{"the member's own header value", dev, fork("gh", `{"url":`+urlB+`,"headers":{"Authorization":"Bearer $cred:mine"}}`, false)},
		{"the url unchanged, headers inherited", dev, fork("gh", `{"description":"same place"}`, false)},
		{"the member's own name, url unchanged, with promote", dev, fork("mine", `{"description":"same place"}`, true)},
		{"an operator moving inherited headers", ops, fork("gh", `{"url":`+urlB+`}`, false)},
	}
	for _, c := range allowed {
		if _, text, wasRefused := exec(c.ctx, c.in); wasRefused {
			t.Errorf("%s: refused: %s", c.what, text)
		}
	}

	// A header with no credential reference moves with the url.
	seed(ops, "plain", `{"X-Plain":"abc"}`)
	if _, text, wasRefused := exec(dev, fork("plain", `{"url":`+urlB+`}`, false)); wasRefused {
		t.Errorf("a plain inherited header refused a url change: %s", text)
	}
}

// The destination is every field that decides where a request goes; headers
// and env decide only what is sent.
func TestMCPDestinationChanged_CoversTransportURLCommandAndArgs(t *testing.T) {
	p := mcpServerOverlay{Transport: "http", URL: "https://a", Command: "c", Args: []string{"x"}, Headers: map[string]string{"h": "1"}}
	for what, d := range map[string]mcpServerOverlay{
		"transport": {Transport: "stdio", URL: p.URL, Command: p.Command, Args: p.Args},
		"url":       {Transport: p.Transport, URL: "https://b", Command: p.Command, Args: p.Args},
		"command":   {Transport: p.Transport, URL: p.URL, Command: "d", Args: p.Args},
		"args":      {Transport: p.Transport, URL: p.URL, Command: p.Command, Args: []string{"y"}},
	} {
		if !mcpDestinationChanged(d, p) {
			t.Errorf("a %s change is not a destination change", what)
		}
	}
	same := p
	same.Headers = map[string]string{"h": "2"}
	same.Env = map[string]string{"e": "1"}
	if mcpDestinationChanged(same, p) {
		t.Error("a headers or env change reads as a destination change")
	}
}
