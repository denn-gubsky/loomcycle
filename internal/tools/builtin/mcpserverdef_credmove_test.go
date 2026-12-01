package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// credDestEnv is an MCP tool with a tenant operator's server "gh" active in
// tenant acme at credDestURLA, carrying a $cred:github header, and callers
// signed in: the member dev, a colleague carol, the tenant operator ops and an
// admin.
type credDestEnv struct {
	t                     *testing.T
	tool                  *MCPServerDef
	dev, carol, ops, root context.Context
}

const (
	credDestURLA      = `"https://n8n.example.com/mcp"`
	credDestURLB      = `"https://internal.example/mcp"`
	credDestRefusal   = "an operator must set that destination first"
	credDestStaticURL = "https://internal.example/static"
)

func newCredDestEnv(t *testing.T) *credDestEnv {
	tool, _, done := mcpServerDefFixture(t)
	t.Cleanup(done)
	tool.Cfg.MCPServers["static-gh"] = config.MCPServer{Transport: "http", URL: credDestStaticURL}
	base := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_http"})
	member := []string{auth.ScopeRunsCreate}
	e := &credDestEnv{t: t, tool: tool,
		dev:   signIn(base, tools.TierMember, "dev", member),
		carol: signIn(base, tools.TierMember, "carol", member),
		ops:   signIn(base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant}),
		root:  signIn(base, tools.TierOperatorPlane, "root", []string{auth.ScopeAdmin}),
	}
	e.mustOK(e.ops, `{"op":"create","name":"gh","overlay":{"transport":"http","url":`+credDestURLA+
		`,"headers":{"Authorization":"Bearer $cred:github","X-Plain":"abc"}}}`)
	return e
}

func (e *credDestEnv) exec(ctx context.Context, input string) (map[string]any, string, bool) {
	e.t.Helper()
	res, err := e.tool.Execute(ctx, json.RawMessage(input))
	if err != nil {
		e.t.Fatalf("Execute %s: %v", input, err)
	}
	if res.IsError {
		return nil, res.Text, true
	}
	return decodeResult(e.t, res.Text), res.Text, false
}

func (e *credDestEnv) mustOK(ctx context.Context, input string) map[string]any {
	e.t.Helper()
	out, text, refused := e.exec(ctx, input)
	if refused {
		e.t.Fatalf("%s: %s", input, text)
	}
	return out
}

func (e *credDestEnv) versions(name string) int {
	e.t.Helper()
	rows, err := e.tool.Store.MCPServerDefListByName(context.Background(), name)
	if err != nil {
		e.t.Fatal(err)
	}
	return len(rows)
}

// wantRefused asserts the D5 refusal, that it names no value or credential,
// and that it wrote no version of name.
func (e *credDestEnv) wantRefused(what string, ctx context.Context, name, input string, secrets ...string) {
	e.t.Helper()
	before := e.versions(name)
	_, text, refused := e.exec(ctx, input)
	if !refused || !strings.Contains(text, credDestRefusal) {
		e.t.Errorf("%s: refused=%v %s", what, refused, text)
	}
	for _, s := range secrets {
		if strings.Contains(text, s) {
			e.t.Errorf("%s: refusal %q names %q", what, text, s)
		}
	}
	if after := e.versions(name); after != before {
		e.t.Errorf("%s: refused but wrote a version (%d → %d)", what, before, after)
	}
}

func (e *credDestEnv) wantAllowed(what string, ctx context.Context, input string) {
	e.t.Helper()
	if _, text, refused := e.exec(ctx, input); refused {
		e.t.Errorf("%s: refused: %s", what, text)
	}
}

func credDestFork(name, overlay string, promote bool) string {
	p := "false"
	if promote {
		p = "true"
	}
	return `{"op":"fork","name":"` + name + `","promote":` + p + `,"overlay":` + overlay + `}`
}

func credDestCreate(name, url, headers string, promote bool) string {
	p := "false"
	if promote {
		p = "true"
	}
	return `{"op":"create","name":"` + name + `","promote":` + p + `,"overlay":{"transport":"http","url":` + url + `,"headers":` + headers + `}}`
}

// TestMCPServerDefCredentialDestination_RefsGoOnlyWhereAnOperatorSent (RFC HP
// D5): a member's version carrying a run-identity credential reference to a
// destination no operator set for the name is refused — inherited or written,
// in every spelling — with promote or without, writing no version. The same
// references to the operator's destination pass, as does any url with no
// reference, and the operator plane is not narrowed.
func TestMCPServerDefCredentialDestination_RefsGoOnlyWhereAnOperatorSent(t *testing.T) {
	e := newCredDestEnv(t)
	for what, overlay := range map[string]string{
		"the inherited header, url moved": `{"url":` + credDestURLB + `}`,
		"the bare reference":              `{"url":` + credDestURLB + `,"headers":{"Authorization":"$cred:github"}}`,
		"other surrounding text":          `{"url":` + credDestURLB + `,"headers":{"Authorization":" Token $cred:github; v=2"}}`,
		"a re-cased key":                  `{"url":` + credDestURLB + `,"headers":{"authorization":"Bearer $cred:github"}}`,
		"another key":                     `{"url":` + credDestURLB + `,"headers":{"X-Api-Key":"$cred:github"}}`,
		"the member's own credential":     `{"url":` + credDestURLB + `,"headers":{"Authorization":"Bearer $cred:mine"}}`,
		"an $oauth: reference":            `{"url":` + credDestURLB + `,"headers":{"Authorization":"Bearer $oauth:slack"}}`,
		"a $ghapp: reference":             `{"url":` + credDestURLB + `,"headers":{"Authorization":"Bearer $ghapp:bot"}}`,
		"the run's bearer":                `{"url":` + credDestURLB + `,"headers":{"Authorization":"Bearer ${run.user_bearer}"}}`,
		"the bearer's default alias":      `{"url":` + credDestURLB + `,"headers":{"Authorization":"Bearer ${run.credentials.default}"}}`,
		"a run credential":                `{"url":` + credDestURLB + `,"headers":{"Authorization":"Bearer ${run.credentials.jobs}"}}`,
		"a name only a fallback supplies": `{"url":` + credDestURLB + `,"headers":{"Authorization":"Bearer $cred:${run.credentials.n:-github}"}}`,
		"a transport change keeping it":   `{"transport":"streamable-http"}`,
	} {
		e.wantRefused(what, e.dev, "gh", credDestFork("gh", overlay, false), "github", "slack", "mine", "bot", "user_bearer")
	}
	e.wantRefused("with promote too", e.dev, "gh", credDestFork("gh", `{"url":`+credDestURLB+`}`, true))

	e.wantAllowed("references to the operator's destination", e.dev, credDestFork("gh", `{"headers":{"Authorization":"Bearer $cred:mine"}}`, false))
	e.wantAllowed("the references removed, url moved", e.dev, credDestFork("gh", `{"url":`+credDestURLB+`,"headers":{"X-Plain":"abc"}}`, false))
	e.wantAllowed("the operator moving them", e.ops, credDestFork("gh", `{"url":`+credDestURLB+`}`, false))
}

// The tenant operator's destination counts though its version carries no
// operator_authored bit (that bit is the admin authority): the active
// version's recorded promoter class is operator (RFC HP D5).
func TestMCPServerDefCredentialDestination_ATenantOperatorsActiveVersionCounts(t *testing.T) {
	e := newCredDestEnv(t)
	active, err := e.tool.Store.MCPServerDefGetActive(context.Background(), "acme", "gh")
	if err != nil {
		t.Fatal(err)
	}
	if definitionOperatorAuthored(active.Definition) {
		t.Fatal("fixture: the tenant operator's version carries operator_authored; this test needs one that does not")
	}
	if active.ActivePromoter == nil || active.ActivePromoter.Class != store.DefPromoterOperator {
		t.Fatalf("fixture: promoter %+v, want class operator", active.ActivePromoter)
	}
	e.wantAllowed("references to the tenant operator's destination", e.dev, credDestFork("gh", `{"headers":{"X-Api-Key":"$oauth:slack"}}`, false))
}

// An admin-authored version of the name counts even when it is not active, as
// does a static yaml server of the name; a colleague member's destination does
// not, nor does a destination no operator set for a brand-new name.
func TestMCPServerDefCredentialDestination_WhoseDestinationCounts(t *testing.T) {
	e := newCredDestEnv(t)
	refs := `{"Authorization":"Bearer $cred:github"}`

	// An admin's inactive version sanctions its destination for the name.
	e.mustOK(e.root, credDestCreate("adm", credDestURLB, `{}`, false))
	e.wantAllowed("the admin version's destination", e.dev, credDestCreate("adm", credDestURLB, refs, false))
	e.wantRefused("another destination of that name", e.dev, "adm", credDestCreate("adm", credDestURLA, refs, false))

	// Another tenant's admin version of the name does not.
	other := tools.WithCallerTier(auth.WithPrincipal(
		tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_http", TenantID: "other"}),
		auth.Principal{TenantID: "other", Subject: "root", Scopes: []string{auth.ScopeAdmin}}), tools.TierOperatorPlane)
	e.mustOK(other, credDestCreate("elsewhere", credDestURLB, `{}`, false))
	e.wantRefused("another tenant's operator destination", e.dev, "elsewhere", credDestCreate("elsewhere", credDestURLB, refs, false))

	// A static yaml server of the name sanctions its destination.
	e.wantAllowed("the static server's destination", e.dev, credDestCreate("static-gh", `"`+credDestStaticURL+`"`, refs, false))
	e.wantRefused("another destination of the static name", e.dev, "static-gh", credDestCreate("static-gh", credDestURLA, refs, false))

	// A colleague member's active server does not.
	e.mustOK(e.carol, credDestCreate("col", credDestURLB, `{}`, true))
	e.wantRefused("a colleague member's destination", e.dev, "col", credDestFork("col", `{"headers":`+refs+`}`, false))

	// A brand-new name has no destination an operator set.
	e.wantRefused("a brand-new name with references", e.dev, "fresh", credDestCreate("fresh", credDestURLB, refs, true))
	e.wantRefused("a brand-new name with references, no promote", e.dev, "fresh", credDestCreate("fresh", credDestURLB, refs, false))
	e.wantAllowed("a brand-new name with no references", e.dev, credDestCreate("fresh", credDestURLB, `{"X-Plain":"abc"}`, true))
}

// A version built where the member could not write it (here an operator's
// unnarrowed fork of the member's own name) is refused at promote: the
// promote asks the same question, and the active version stays.
func TestMCPServerDefCredentialDestination_ThePromoteAsksAgain(t *testing.T) {
	e := newCredDestEnv(t)
	e.mustOK(e.dev, credDestCreate("mine", credDestURLA, `{}`, true))
	before, err := e.tool.Store.MCPServerDefGetActive(context.Background(), "acme", "mine")
	if err != nil {
		t.Fatal(err)
	}
	built := e.mustOK(e.ops, credDestFork("mine", `{"url":`+credDestURLB+`,"headers":{"Authorization":"Bearer $cred:github"}}`, false))
	_, text, refused := e.exec(e.dev, `{"op":"promote","def_id":"`+built["def_id"].(string)+`"}`)
	if !refused || !strings.Contains(text, credDestRefusal) {
		t.Errorf("the member promoted a version sending references to no operator's destination: refused=%v %s", refused, text)
	}
	if after, err := e.tool.Store.MCPServerDefGetActive(context.Background(), "acme", "mine"); err != nil || after.DefID != before.DefID {
		t.Errorf("the active version moved: %s → %s (%v)", before.DefID, after.DefID, err)
	}
}

// listFaultStore fails the version listing the sanctioned set reads.
type listFaultStore struct{ store.Store }

func (listFaultStore) MCPServerDefListByName(context.Context, string) ([]store.MCPServerDefRow, error) {
	return nil, errors.New("store unavailable")
}

// A store fault refuses: the check does not pass when the set could not be
// read.
func TestMCPServerDefCredentialDestination_AStoreFaultRefuses(t *testing.T) {
	e := newCredDestEnv(t)
	e.tool.Store = listFaultStore{e.tool.Store}
	if _, _, refused := e.exec(e.dev, credDestFork("gh", `{"headers":{"Authorization":"Bearer $cred:mine"}}`, false)); !refused {
		t.Error("a member's version with references passed while the destinations could not be read")
	}
}

// The destination is every field that decides where a request goes, after env
// expansion; headers and env decide only what is sent.
func TestMCPDestination_KeysTransportURLCommandAndArgs(t *testing.T) {
	t.Setenv("LOOMCYCLE_HP_TEST_HOST", "a.example")
	p := mcpServerOverlay{Transport: "http", URL: "https://a.example/mcp", Headers: map[string]string{"h": "1"}}
	for what, d := range map[string]mcpServerOverlay{
		"transport": {Transport: "streamable-http", URL: p.URL},
		"url":       {Transport: "http", URL: "https://b.example/mcp"},
	} {
		if mcpDestination(d) == mcpDestination(p) {
			t.Errorf("a %s change keeps the destination", what)
		}
	}
	same := mcpServerOverlay{Transport: "http", URL: "https://${LOOMCYCLE_HP_TEST_HOST}/mcp", Headers: map[string]string{"h": "2"}, Env: map[string]string{"e": "1"}}
	if mcpDestination(same) != mcpDestination(p) {
		t.Error("an env-expanded url, or a headers or env change, reads as another destination")
	}
	s := mcpServerOverlay{Transport: "stdio", Command: "c", Args: []string{"x"}}
	for what, d := range map[string]mcpServerOverlay{
		"command": {Transport: "stdio", Command: "d", Args: s.Args},
		"args":    {Transport: "stdio", Command: "c", Args: []string{"y"}},
		"split":   {Transport: "stdio", Command: "c", Args: []string{"", "x"}},
	} {
		if mcpDestination(d) == mcpDestination(s) {
			t.Errorf("a stdio %s change keeps the destination", what)
		}
	}
}
