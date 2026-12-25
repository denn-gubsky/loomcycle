package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// What a run that acts as its user, held to its webhook author's rules too
// (act_as_user), leaves behind to start later is held to both.

// heldAuthor is the set of the webhook's author, "ops".
func heldAuthor(t *testing.T, rules ...authz.Rule) *authz.Effective {
	t.Helper()
	if len(rules) == 0 {
		rules = []authz.Rule{denyRule("invoke", "tool:Bash")}
	}
	eff := aclSet(t, rules...)
	eff.Subject.ID, eff.Subject.Class = "ops", "member"
	return eff
}

// withHeldSet is ctx as withAuthorSet makes it, held to heldAuthor.
func withHeldSet(t *testing.T, ctx context.Context) context.Context {
	t.Helper()
	ctx = withAuthorSet(t, ctx)
	return tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.ACL = p.ACL.Within(heldAuthor(t)) })
}

func assertHeldToOps(t *testing.T, what string, ref *authz.SubjectRef) {
	t.Helper()
	if ref == nil || ref.Subject != "u1" || len(ref.HeldTo) != 1 || ref.HeldTo[0].Subject != "ops" || ref.HeldTo[0].Class != "member" {
		t.Errorf("%s records %+v, want u1 held to ops", what, ref)
	}
}

func TestHeldRun_ItsDefinitionsRecordBothSubjects(t *testing.T) {
	storedOwner := func(def map[string]any) *authz.SubjectRef {
		b, _ := json.Marshal(def["acl_owner"])
		var ref *authz.SubjectRef
		_ = json.Unmarshal(b, &ref)
		return ref
	}
	t.Run("schedule", func(t *testing.T) {
		tool, ctx, cleanup := scheduleDefFixture(t)
		defer cleanup()
		ctx = withDocSyncGrant(withHeldSet(t, ctx))
		for _, call := range []string{
			`{"op":"create","name":"m","overlay":{` + syncScheduleOverlay + `}}`,
			`{"op":"fork","name":"m","overlay":{"schedule":"5 * * * *"}}`,
		} {
			res, _ := tool.Execute(ctx, json.RawMessage(call))
			assertHeldToOps(t, call, storedOwner(storedDefinition(t, tool, ctx, res)))
		}
	})
	t.Run("webhook", func(t *testing.T) {
		tool, ctx, cleanup := webhookDefFixture(t)
		defer cleanup()
		ctx = withDocSyncGrant(withHeldSet(t, ctx))
		for _, call := range []string{
			`{"op":"create","name":"w","overlay":{` + syncWebhookOverlay + `}}`,
			`{"op":"fork","name":"w","overlay":{"enabled":false}}`,
		} {
			res, _ := tool.Execute(ctx, json.RawMessage(call))
			assertHeldToOps(t, call, storedOwner(storedDefinition(t, tool, ctx, res)))
		}
		wd, ok := lookup.Webhook(ctx, tool.Store, tool.Cfg, "", "w")
		if !ok {
			t.Fatal("the webhook does not resolve")
		}
		assertHeldToOps(t, "the resolved webhook", wd.ACLOwner)
	})
	t.Run("team subscription", func(t *testing.T) {
		tool, _, cleanup := teamDefFixture(t)
		defer cleanup()
		ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{AgentID: "a_run", TenantID: "tnt"})
		ctx = withHeldSet(t, ctx)
		createTeam(t, tool, ctx, "armed", validTeamGraph)
		p := activePromoter(t, tool.Store, "tnt", "armed")
		if p == nil {
			t.Fatal("no promoter recorded")
		}
		assertHeldToOps(t, "the active pointer", p.ACLOwner)
	})
}

// A trigger's sync asks the rules of those its author is held to as well.
func TestDocumentSyncDocument_ATriggerIsHeldToWhomItsAuthorIs(t *testing.T) {
	e, _ := newSyncPushEnv(t)
	allowAll := authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "sync"}, Resources: []string{"document:user"}}
	mine := aclSet(t, allowAll)
	mine.Subject.Class = "member"
	e.ctx = userDocCtx(e.ctx, mine)
	docID := e.bindPushed(t, "held", "push", false)
	head := e.docsHead(t)
	e.setBody(t, docID, "Two", "from a held trigger")
	e.d.SubjectACL = func(_ context.Context, s authz.Subject) (*authz.Effective, error) {
		if s.ID == "ops" {
			return heldAuthor(t, allowAll, denyRule("sync", "document:user")), nil
		}
		return mine, nil
	}
	target := SyncTarget{TenantID: "tnt", Scope: "user", DocumentID: docID, Actor: &authz.SubjectRef{TenantID: "tnt", Subject: "u1", Class: "member",
		HeldTo: []authz.SubjectRef{{TenantID: "tnt", Subject: "ops", Class: "member"}}}}
	if out, err := e.d.SyncFromTrigger(context.Background(), target); err != nil || !out.IsError || e.docsHead(t) != head {
		t.Fatalf("a sync its author's ceiling denies ran: %+v %v", out, err)
	}
	target.Actor.HeldTo = nil
	if out, err := e.d.SyncFromTrigger(context.Background(), target); err != nil || out.IsError {
		t.Fatalf("fixture: the same sync held to nobody = %+v %v", out, err)
	}
}

// A binding records one subject, so a held run makes none: its later syncs
// would run without the author's rules.
func TestHeldRun_BindsNoDocument(t *testing.T) {
	syncBindingBothTiers(t, func(t *testing.T, d *Document, ctx context.Context, _ *atomic.Int64) {
		docID := syncNewDoc(t, d, ctx, "Local", "/kb/local")
		allow := authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "sync"}, Resources: []string{"document:*"}}
		mine := aclSet(t, allow)
		bind := fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/r"}`, docID)
		held := tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.ACL = mine.Within(heldAuthor(t, allow)) })
		if res, _ := d.Execute(held, json.RawMessage(bind)); !res.IsError || !strings.Contains(res.Text, "held to its webhook author") {
			t.Errorf("a held run's set_remote = %v %s, want a refusal", res.IsError, res.Text)
		}
		syncDo(t, d, tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.ACL = mine }), bind)
	})
}
