package builtin

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A ${run.*} reference with a fallback sends its fallback when the run
// carries no such credential, and the request builder then resolves the
// stored-credential references in what it produced. So a reference spelled
// with its name in a fallback, "$cred:${run.credentials.nope:-x}", sends
// $cred:x though no $cred:x appears in the text: it counts, on the moved
// version and on the base.
func TestMCPServerDefFork_AReferenceInsideARunFallbackCounts(t *testing.T) {
	e := newCredMoveEnv(t)
	moveRefused := func(what, name, headers string) {
		t.Helper()
		_, text, refused := e.exec(e.dev, `{"op":"fork","name":"`+name+`","overlay":{"url":`+credMoveURLB+`,"headers":`+headers+`}}`)
		if !refused || !strings.Contains(text, "remove them or supply your own") {
			t.Errorf("%s: refused=%v %s", what, refused, text)
		}
	}
	moveRefused("a credential name in a fallback", "gh", `{"Authorization":"Bearer $cred:${run.credentials.nope:-github}"}`)
	moveRefused("a credential name in a bearer fallback", "gh", `{"Authorization":"$cred:${run.user_bearer:-github}"}`)

	if _, text, refused := e.exec(e.ops, `{"op":"create","name":"hidden","overlay":{"transport":"http","url":`+credMoveURLA+
		`,"headers":{"Authorization":"Bearer $oauth:${run.credentials.svc:-slack}"}}}`); refused {
		t.Fatalf("seed: %s", text)
	}
	moveRefused("the base naming it inside a fallback", "hidden", `{"X-Token":"$oauth:slack"}`)
}

// ${run.credentials.default} is the run's bearer under another name: the
// runtime fills it from ${run.user_bearer}. Moving one while the base sends
// the other is moving the same secret.
func TestMCPServerDefFork_RunBearerAliasesAreOneCredential(t *testing.T) {
	e := newCredMoveEnv(t)
	for name, pair := range map[string][2]string{
		"bearer-base":  {"Bearer ${run.user_bearer}", "Bearer ${run.credentials.default}"},
		"default-base": {"Bearer ${run.credentials.default}", "${run.user_bearer}"},
	} {
		if _, text, refused := e.exec(e.ops, `{"op":"create","name":"`+name+`","overlay":{"transport":"http","url":`+credMoveURLA+
			`,"headers":{"Authorization":"`+pair[0]+`"}}}`); refused {
			t.Fatalf("seed %s: %s", name, text)
		}
		_, text, refused := e.exec(e.dev, `{"op":"fork","name":"`+name+`","overlay":{"url":`+credMoveURLB+`,"headers":{"Authorization":"`+pair[1]+`"}}}`)
		if !refused || !strings.Contains(text, "remove them or supply your own") {
			t.Errorf("%s: the alias moved: refused=%v %s", name, refused, text)
		}
	}
}

// TestMCPServerDefFork_AnOperatorAncestorIsABaseTheMemberCannotPromotePast:
// on a name the member holds, promoting a moved version with no references
// makes it the active one, after which an active-only base would let the
// next fork add the references back at the new host. The nearest
// operator-authored (admin) version in the lineage is a base too, and the member
// cannot rewrite it: adding its credential at another host is refused at
// fork, and a version built that way is refused at promote.
func TestMCPServerDefFork_AnOperatorAncestorIsABaseTheMemberCannotPromotePast(t *testing.T) {
	e := newCredMoveEnv(t)
	// An admin's version carries operator_authored; a tenant operator's does
	// not (the bit is the admin authority), and row authorship by subject is
	// not recorded, so only an admin-authored ancestor is told apart.
	admin := tools.WithCallerTier(auth.WithPrincipal(
		tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_http", TenantID: "acme"}),
		auth.Principal{TenantID: "acme", Subject: "root", Scopes: []string{auth.ScopeAdmin}}), tools.TierOperatorPlane)
	v1, text, refused := e.exec(admin, `{"op":"create","name":"lin","promote":false,"overlay":{"transport":"http","url":`+credMoveURLA+
		`,"headers":{"Authorization":"Bearer $cred:github"}}}`)
	if refused {
		t.Fatalf("the operator's version: %s", text)
	}
	v2, text, refused := e.exec(e.dev, `{"op":"fork","name":"lin","parent_def_id":"`+v1["def_id"].(string)+`","promote":true,"overlay":{"url":`+credMoveURLB+`,"headers":{}}}`)
	if refused {
		t.Fatalf("the member's moved version without references: %s", text)
	}
	v2ID := v2["def_id"].(string)
	if _, text, refused := e.exec(e.dev, `{"op":"fork","name":"lin","parent_def_id":"`+v2ID+`","promote":true,"overlay":{"headers":{"Authorization":"Bearer $cred:github"}}}`); !refused ||
		!strings.Contains(text, "remove them or supply your own") {
		t.Errorf("the member added the operator ancestor's credential at its own host: refused=%v %s", refused, text)
	}
	v3, text, refused := e.exec(e.ops, `{"op":"fork","name":"lin","parent_def_id":"`+v2ID+`","promote":false,"overlay":{"headers":{"Authorization":"Bearer $cred:github"}}}`)
	if refused {
		t.Fatalf("the operator's fork: %s", text)
	}
	if _, text, refused := e.exec(e.dev, `{"op":"promote","def_id":"`+v3["def_id"].(string)+`"}`); !refused ||
		!strings.Contains(text, "remove them or supply your own") {
		t.Errorf("the member promoted a version moving the operator ancestor's credential: refused=%v %s", refused, text)
	}
	active, err := e.tool.Store.MCPServerDefGetActive(context.Background(), "acme", "lin")
	if err != nil || active.DefID != v2ID {
		t.Errorf("the active version moved off v2: %+v (%v)", active.DefID, err)
	}
}
