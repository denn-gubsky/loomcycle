package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A promoted team whose entry is a Starter is walked by the subscription sweep
// with no caller on ctx, so the active pointer records the promoter's
// confinement for those walks. Every way of setting the pointer — create's
// default promote, fork with promote, op=promote — must capture it, from the
// same two sources a schedule's author is read from.

// activePromoter reads the capture on (tenant, name)'s active pointer.
func activePromoter(t *testing.T, st store.Store, tenant, name string) *store.TeamDefPromoter {
	t.Helper()
	names, err := st.TeamDefListNames(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if n.TenantID == tenant && n.Name == name {
			if n.ActiveDefID == "" {
				t.Fatalf("team %s/%s has no active pointer", tenant, name)
			}
			return n.ActivePromoter
		}
	}
	t.Fatalf("team %s/%s not listed", tenant, name)
	return nil
}

func TestTeamDef_EveryPromoteCapturesThePromotersConfinement(t *testing.T) {
	// The tenant's own operator authors each team unpromoted; the case under
	// test is only ever the PROMOTER.
	author := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_author", TenantID: "acme"})
	paths := map[string]func(t *testing.T, tool *TeamDef, promoter context.Context, name string){
		"create": func(t *testing.T, tool *TeamDef, promoter context.Context, name string) {
			createTeam(t, tool, promoter, name, validTeamGraph) // create promotes by default
		},
		"fork": func(t *testing.T, tool *TeamDef, promoter context.Context, name string) {
			res, _ := tool.Execute(author, json.RawMessage(`{"op":"create","name":"`+name+`","promote":false,"overlay":`+validTeamGraph+`}`))
			if res.IsError {
				t.Fatalf("create: %s", res.Text)
			}
			parent, _ := decodeResult(t, res.Text)["def_id"].(string)
			if res, _ := tool.Execute(promoter, json.RawMessage(`{"op":"fork","name":"`+name+`","parent_def_id":"`+parent+`","promote":true,"description":"v2"}`)); res.IsError {
				t.Fatalf("fork: %s", res.Text)
			}
		},
		"promote": func(t *testing.T, tool *TeamDef, promoter context.Context, name string) {
			res, _ := tool.Execute(author, json.RawMessage(`{"op":"create","name":"`+name+`","promote":false,"overlay":`+validTeamGraph+`}`))
			if res.IsError {
				t.Fatalf("create: %s", res.Text)
			}
			defID, _ := decodeResult(t, res.Text)["def_id"].(string)
			if res, _ := tool.Execute(promoter, json.RawMessage(`{"op":"promote","def_id":"`+defID+`"}`)); res.IsError {
				t.Fatalf("promote: %s", res.Text)
			}
		},
	}
	for path, promote := range paths {
		for _, c := range authorCtxCases() {
			t.Run(path+"/"+c.name, func(t *testing.T) {
				tool, _, cleanup := teamDefFixture(t)
				defer cleanup()
				tool.OperatorKeyGate = func() bool { return true }

				promote(t, tool, c.apply(authz.WithMode(context.Background(), authz.ModeCompat)), "armed")
				got := activePromoter(t, tool.Store, "acme", "armed")
				want := store.TeamDefPromoter{OperatorKeyRestricted: c.wantRestricted, Isolated: c.wantIsolated}
				if got == nil || bitsOf(*got) != want {
					t.Errorf("captured %+v, want %+v", got, want)
				}
				// The promoter is also whose access-control set binds the
				// walks: the live principal off-run; nobody in open mode or a
				// run with no set on its policy.
				wantOwner := ""
				if c.principal != nil {
					wantOwner = c.principal.Subject
				}
				if got != nil && (ownerSubject(got) != wantOwner || got.ACLOwnerUnrecorded) {
					t.Errorf("recorded acl owner %+v (unrecorded %v), want subject %q", got.ACLOwner, got.ACLOwnerUnrecorded, wantOwner)
				}
			})
		}
	}
}

// With the deployment gate off nobody is denied the operator's key, so a
// promote by a principal who would be restricted under the gate captures no
// operator-key restriction; its isolation, which has no gate, still holds.
func TestTeamDef_PromoteCaptureFollowsTheOperatorKeyGate(t *testing.T) {
	restricted := authorCtxCases()[2] // restricted principal off-run
	for _, gateOn := range []bool{false, true} {
		tool, _, cleanup := teamDefFixture(t)
		tool.OperatorKeyGate = func() bool { return gateOn }
		createTeam(t, tool, restricted.apply(authz.WithMode(context.Background(), authz.ModeCompat)), "armed", validTeamGraph)
		got := activePromoter(t, tool.Store, "acme", "armed")
		want := store.TeamDefPromoter{OperatorKeyRestricted: gateOn, Isolated: true}
		if got == nil || bitsOf(*got) != want {
			t.Errorf("gate on=%v: captured %+v, want %+v", gateOn, got, want)
		}
		cleanup()
	}
}

// The capture is authority, not content: promoting — by a confined caller or
// not — leaves the def's content hash exactly as authored.
func TestTeamDef_PromoteLeavesTheContentHashUnchanged(t *testing.T) {
	tool, _, cleanup := teamDefFixture(t)
	defer cleanup()
	tool.OperatorKeyGate = func() bool { return true }
	author := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_author", TenantID: "acme"})
	for i, c := range authorCtxCases()[:3] { // the confined promoters
		// A team each: one subject's run does not promote over another's.
		name := fmt.Sprintf("hashed-%d", i)
		res, _ := tool.Execute(author, json.RawMessage(`{"op":"create","name":"`+name+`","promote":false,"overlay":`+validTeamGraph+`}`))
		if res.IsError {
			t.Fatalf("create: %s", res.Text)
		}
		created := decodeResult(t, res.Text)
		defID, _ := created["def_id"].(string)
		before, _ := created["content_sha256"].(string)

		if res, _ := tool.Execute(c.apply(authz.WithMode(context.Background(), authz.ModeCompat)), json.RawMessage(`{"op":"promote","def_id":"`+defID+`"}`)); res.IsError {
			t.Fatalf("promote (%s): %s", c.name, res.Text)
		}
		row, err := tool.Store.TeamDefGet(context.Background(), defID)
		if err != nil {
			t.Fatal(err)
		}
		if row.ContentSHA256 != before || before == "" {
			t.Errorf("after a promote by %s: content_sha256 = %q, want the authored %q", c.name, row.ContentSHA256, before)
		}
		if got := activePromoter(t, tool.Store, "acme", name); got == nil || !got.OperatorKeyRestricted || !got.Isolated {
			t.Errorf("the promote by %s did not capture a confined promoter: %+v", c.name, got)
		}
	}
}

// bitsOf is the promoter's two confinement bits alone, comparable with ==.
func bitsOf(p store.TeamDefPromoter) store.TeamDefPromoter {
	return store.TeamDefPromoter{OperatorKeyRestricted: p.OperatorKeyRestricted, Isolated: p.Isolated}
}

func ownerSubject(p *store.TeamDefPromoter) string {
	if p.ACLOwner == nil {
		return ""
	}
	return p.ACLOwner.Subject
}

// Inside a run, the owner a promote records is the run's ORIGINATING caller —
// the set on its policy, which a resumed run carries with no principal —
// exactly as a schedule a run authors records it, never the principal of
// whatever token the tool call arrived under.
func TestTeamDef_PromoteInARunRecordsTheRunsCallerAsACLOwner(t *testing.T) {
	tool, _, cleanup := teamDefFixture(t)
	defer cleanup()
	loose := auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeTenant}}
	caller := &authz.Effective{Subject: authz.Subject{TenantID: "acme", ID: "carol", TokenDefID: "def_carol", Class: "member"}}
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_run", TenantID: "acme"})
	ctx = auth.WithPrincipal(ctx, loose)
	ctx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.ACL = caller })
	createTeam(t, tool, ctx, "armed", validTeamGraph)
	got := activePromoter(t, tool.Store, "acme", "armed")
	want := authz.SubjectRef{TenantID: "acme", Subject: "carol", TokenDefID: "def_carol", Class: "member"}
	if got == nil || got.ACLOwner == nil || !got.ACLOwner.Same(want) || got.ACLOwnerUnrecorded {
		t.Errorf("recorded promoter %+v, want acl owner %+v", got, want)
	}
}
