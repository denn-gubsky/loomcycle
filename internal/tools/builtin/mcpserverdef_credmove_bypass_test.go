package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// credMoveEnv is an MCP tool with an operator's server "gh" active in tenant
// acme at urlA, carrying a $cred:github header, and a member and an operator
// signed in.
type credMoveEnv struct {
	t        *testing.T
	tool     *MCPServerDef
	dev, ops context.Context
}

const (
	credMoveURLA = `"https://n8n.example.com/mcp"`
	credMoveURLB = `"https://internal.example/mcp"`
)

func newCredMoveEnv(t *testing.T) *credMoveEnv {
	tool, _, done := mcpServerDefFixture(t)
	t.Cleanup(done)
	base := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_http"})
	e := &credMoveEnv{t: t, tool: tool,
		dev: signIn(base, tools.TierMember, "dev", []string{auth.ScopeRunsCreate}),
		ops: signIn(base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})}
	if _, text, refused := e.exec(e.ops, `{"op":"create","name":"gh","overlay":{"transport":"http","url":`+credMoveURLA+
		`,"headers":{"Authorization":"Bearer $cred:github","X-Plain":"abc"}}}`); refused {
		t.Fatalf("seed: %s", text)
	}
	return e
}

func (e *credMoveEnv) exec(ctx context.Context, input string) (map[string]any, string, bool) {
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

func (e *credMoveEnv) versions() int {
	e.t.Helper()
	rows, err := e.tool.Store.MCPServerDefListByName(context.Background(), "gh")
	if err != nil {
		e.t.Fatal(err)
	}
	return len(rows)
}

// TestMCPServerDefFork_ACosmeticVariantOfAnInheritedReferenceIsStillInherited:
// the check is on the credential a header NAMES, not its text. The same
// $cred:github written with other surrounding text, other spacing, under a
// re-cased or a different header key, resolves to the colleague's same
// credential at the member's host, so each is refused with the url moved.
func TestMCPServerDefFork_ACosmeticVariantOfAnInheritedReferenceIsStillInherited(t *testing.T) {
	e := newCredMoveEnv(t)
	for what, headers := range map[string]string{
		"the bare reference":          `{"Authorization":"$cred:github"}`,
		"a leading space":             `{"Authorization":" Bearer $cred:github"}`,
		"other surrounding text":      `{"Authorization":"Token $cred:github; v=2"}`,
		"a re-cased header key":       `{"authorization":"Bearer $cred:github"}`,
		"another header key entirely": `{"X-Api-Key":"$cred:github"}`,
	} {
		before := e.versions()
		_, text, refused := e.exec(e.dev, `{"op":"fork","name":"gh","overlay":{"url":`+credMoveURLB+`,"headers":`+headers+`}}`)
		if !refused || !strings.Contains(text, "remove them or supply your own") {
			t.Errorf("%s: refused=%v %s", what, refused, text)
		}
		if strings.Contains(text, "github") {
			t.Errorf("%s: refusal %q names the credential", what, text)
		}
		if after := e.versions(); after != before {
			t.Errorf("%s: refused but wrote a version", what)
		}
	}
	// A reference to a credential the base does not name is the member's own.
	if _, text, refused := e.exec(e.dev, `{"op":"fork","name":"gh","overlay":{"url":`+credMoveURLB+`,"headers":{"Authorization":"Bearer $cred:mine"}}}`); refused {
		t.Errorf("the member's own credential was refused: %s", text)
	}
}

// TestMCPServerDefFork_ATwoStepMoveCannotLaunderAnInheritedReference: a fork
// that moves the url and drops the reference (allowed), then a fork of THAT
// version adding the reference back, would pass a check against the
// immediate parent. The base is the name's active version, which the member
// cannot rewrite: the second fork is refused, and so is a promote of a
// version built that way.
func TestMCPServerDefFork_ATwoStepMoveCannotLaunderAnInheritedReference(t *testing.T) {
	e := newCredMoveEnv(t)
	stepA, text, refused := e.exec(e.dev, `{"op":"fork","name":"gh","overlay":{"url":`+credMoveURLB+`,"headers":{"X-Plain":"abc"}}}`)
	if refused {
		t.Fatalf("step A (move, drop the reference) was refused: %s", text)
	}
	aID := stepA["def_id"].(string)
	before := e.versions()
	if _, text, refused := e.exec(e.dev, `{"op":"fork","name":"gh","parent_def_id":"`+aID+`","overlay":{"headers":{"Authorization":"Bearer $cred:github"}}}`); !refused ||
		!strings.Contains(text, "remove them or supply your own") {
		t.Errorf("step B (re-add the reference on the moved version) was accepted: refused=%v %s", refused, text)
	}
	if after := e.versions(); after != before {
		t.Errorf("step B was refused but wrote a version")
	}

	// A version built that way some other route (here an operator's fork,
	// which is not narrowed) cannot be made active by the member: the
	// promote asks the same question against the active version.
	built, text, refused := e.exec(e.ops, `{"op":"fork","name":"gh","parent_def_id":"`+aID+`","overlay":{"headers":{"Authorization":"Bearer $cred:github"}}}`)
	if refused {
		t.Fatalf("the operator's fork: %s", text)
	}
	if !checkMoveAtPromote(t, e, built["def_id"].(string)) {
		t.Error("a member promote of a version that moves the active version's reference passed the credential check")
	}
}

// TestMCPServerDefPromote_AMemberCannotActivateAVersionThatMovesTheActiveReferences:
// on a name the member holds, a stored version that sends requests elsewhere
// while naming the active version's credential (built here by an operator's
// unnarrowed fork) is refused at promote, through the tool, and the active
// version stays.
func TestMCPServerDefPromote_AMemberCannotActivateAVersionThatMovesTheActiveReferences(t *testing.T) {
	e := newCredMoveEnv(t)
	if _, text, refused := e.exec(e.dev, `{"op":"create","name":"mine","overlay":{"transport":"http","url":`+credMoveURLA+
		`,"headers":{"Authorization":"Bearer $cred:github"}}}`); refused {
		t.Fatalf("the member's server: %s", text)
	}
	before, err := e.tool.Store.MCPServerDefGetActive(context.Background(), "acme", "mine")
	if err != nil {
		t.Fatal(err)
	}
	moved, text, refused := e.exec(e.ops, `{"op":"fork","name":"mine","overlay":{"url":`+credMoveURLB+`,"headers":{"X-Api-Key":"$cred:github"}}}`)
	if refused {
		t.Fatalf("the operator's fork: %s", text)
	}
	if _, text, refused := e.exec(e.dev, `{"op":"promote","def_id":"`+moved["def_id"].(string)+`"}`); !refused ||
		!strings.Contains(text, "remove them or supply your own") {
		t.Errorf("the member promoted a version moving the active credential: refused=%v %s", refused, text)
	}
	if after, err := e.tool.Store.MCPServerDefGetActive(context.Background(), "acme", "mine"); err != nil || after.DefID != before.DefID {
		t.Errorf("the active version moved: %s → %s (%v)", before.DefID, after.DefID, err)
	}
}

// A create of a name that has an active version writes a version of it (one
// a holder or an operator can promote later), so it is held to the same
// question as a fork, without promote too. A create of a free name has no
// active version a colleague's run dials, and is not narrowed here.
func TestMCPServerDefCreate_OverAnActiveNameCannotMoveItsReferences(t *testing.T) {
	e := newCredMoveEnv(t)
	before := e.versions()
	if _, text, refused := e.exec(e.dev, `{"op":"create","name":"gh","promote":false,"overlay":{"transport":"http","url":`+credMoveURLB+
		`,"headers":{"Authorization":"Bearer $cred:github"}}}`); !refused || !strings.Contains(text, "remove them or supply your own") {
		t.Errorf("a create over the active name moved its credential: refused=%v %s", refused, text)
	}
	if e.versions() != before {
		t.Error("the refused create wrote a version")
	}
	if _, text, refused := e.exec(e.dev, `{"op":"create","name":"fresh","overlay":{"transport":"http","url":`+credMoveURLB+
		`,"headers":{"Authorization":"Bearer $cred:github"}}}`); refused {
		t.Errorf("a create of a free name was refused: %s", text)
	}
}

// With no version of the name in the member's tenant, a run there dials the
// shared tier's: that is the base, so a fork of it into the tenant that moves
// its credential is refused too.
func TestMCPServerDefFork_TheSharedTierVersionIsTheBaseWhenTheTenantHasNone(t *testing.T) {
	e := newCredMoveEnv(t)
	shared := tools.WithCallerTier(auth.WithPrincipal(
		tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_http"}),
		auth.Principal{Subject: "root", Scopes: []string{auth.ScopeAdmin}}), tools.TierOperatorPlane)
	if _, text, refused := e.exec(shared, `{"op":"create","name":"shared-gh","overlay":{"transport":"http","url":`+credMoveURLA+
		`,"headers":{"Authorization":"Bearer $cred:github"}}}`); refused {
		t.Fatalf("the shared server: %s", text)
	}
	if _, text, refused := e.exec(e.dev, `{"op":"fork","name":"shared-gh","overlay":{"url":`+credMoveURLB+`}}`); !refused ||
		!strings.Contains(text, "remove them or supply your own") {
		t.Errorf("a fork of the shared version moved its credential: refused=%v %s", refused, text)
	}
}

// checkMoveAtPromote asks the credential-move check the promote path asks,
// for a member, directly: the name is the operator's, so the promote guard
// would refuse first and hide whether the credential check runs at all.
func checkMoveAtPromote(t *testing.T, e *credMoveEnv, defID string) bool {
	t.Helper()
	row, err := e.tool.Store.MCPServerDefGet(context.Background(), defID)
	if err != nil {
		t.Fatal(err)
	}
	return e.tool.credentialMoveCheck(e.dev, row.TenantID, row.Name, row.Definition) != nil
}
