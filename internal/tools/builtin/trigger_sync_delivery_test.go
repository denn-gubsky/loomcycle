package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// RFC IC P4: a schedule or a webhook with `delivery: sync` syncs a bound
// document instead of starting a run.

const syncScheduleOverlay = `"delivery":"sync","schedule":"*/15 * * * *","document_sync":{"scope":"tenant","under_path":"/kb/handbook","direction":"push"}`

const syncWebhookOverlay = `"enabled":true,"delivery":"sync","document_sync":{"scope":"tenant","document_id":"d1","direction":"pull"},"auth":{"kind":"hmac","signing_secret_env":"LOOMCYCLE_S"}`

func TestScheduleDefTool_SyncDeliveryRoundTripsAndNeedsTheRunsSyncGrant(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()

	// A run without the document_sync grant may not write a trigger that
	// will push as it, off any run.
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"mirror","overlay":{`+syncScheduleOverlay+`}}`))
	if !res.IsError || !strings.Contains(res.Text, "document_sync") {
		t.Fatalf("create without the grant = %v %s, want a refusal naming document_sync", res.IsError, res.Text)
	}
	pullOnly := withDocSync(ctx, "pull")
	if res, _ := tool.Execute(pullOnly, json.RawMessage(`{"op":"create","name":"mirror","overlay":{`+syncScheduleOverlay+`}}`)); !res.IsError {
		t.Fatal("a pull-only run wrote a push trigger")
	}

	granted := withDocSyncGrant(ctx)
	res, _ = tool.Execute(granted, json.RawMessage(`{"op":"create","name":"mirror","overlay":{`+syncScheduleOverlay+`}}`))
	def := storedDefinition(t, tool, granted, res)
	ds, _ := def["document_sync"].(map[string]any)
	if def["delivery"] != "sync" || ds["under_path"] != "/kb/handbook" || ds["direction"] != "push" {
		t.Errorf("delivery/document_sync did not round-trip: %v", def)
	}

	// A fork onto another delivery drops the target.
	res, _ = tool.Execute(granted, json.RawMessage(`{"op":"fork","name":"mirror","overlay":{"delivery":"run","agent":"job-search-batch","prompt":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}}`))
	def = storedDefinition(t, tool, granted, res)
	if _, present := def["document_sync"]; present {
		t.Errorf("a fork onto delivery run kept document_sync: %v", def)
	}
}

func TestScheduleDefTool_SyncDeliveryRefusesRunShapedFieldsAndBadTargets(t *testing.T) {
	for name, tc := range map[string]struct{ overlay, want string }{
		"agent":      {`"delivery":"sync","schedule":"0 * * * *","agent":"a","document_sync":{"scope":"tenant","document_id":"d"}`, "forbids `agent`"},
		"no target":  {`"delivery":"sync","schedule":"0 * * * *"`, "requires document_sync"},
		"two":        {`"delivery":"sync","schedule":"0 * * * *","document_sync":{"scope":"tenant","document_id":"d","under_path":"/kb"}`, "exactly one"},
		"bad scope":  {`"delivery":"sync","schedule":"0 * * * *","document_sync":{"scope":"agent","document_id":"d"}`, "tenant or user"},
		"run target": {`"agent":"job-search-batch","schedule":"0 * * * *","prompt":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}],"document_sync":{"scope":"tenant","document_id":"d"}`, "read only by delivery: sync"},
	} {
		t.Run(name, func(t *testing.T) {
			tool, ctx, cleanup := scheduleDefFixture(t)
			defer cleanup()
			body := `{"op":"create","name":"bad","overlay":{` + tc.overlay + `}}`
			res, _ := tool.Execute(withDocSyncGrant(ctx), json.RawMessage(body))
			if !res.IsError || !strings.Contains(res.Text, tc.want) {
				t.Errorf("create = %v %s, want a refusal mentioning %q", res.IsError, res.Text, tc.want)
			}
		})
	}
}

func TestWebhookDefTool_SyncDeliveryRoundTripsAndRefusesAPayloadTarget(t *testing.T) {
	tool, ctx, cleanup := webhookDefFixture(t)
	defer cleanup()
	if res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"forge","overlay":{`+syncWebhookOverlay+`}}`)); !res.IsError {
		t.Fatal("a run without the document_sync grant wrote a sync webhook")
	}
	granted := withDocSyncGrant(ctx)
	res, _ := tool.Execute(granted, json.RawMessage(`{"op":"create","name":"forge","overlay":{`+syncWebhookOverlay+`}}`))
	def := storedDefinition(t, tool, granted, res)
	if ds, _ := def["document_sync"].(map[string]any); def["delivery"] != "sync" || ds["document_id"] != "d1" {
		t.Errorf("did not round-trip: %v", def)
	}
	wd, ok := lookup.Webhook(granted, tool.Store, tool.Cfg, "", "forge")
	if !ok || wd.DocumentSync == nil || wd.DocumentSync.DocumentID != "d1" {
		t.Errorf("resolved webhook = %+v", wd)
	}
	bad := `{"op":"create","name":"forge2","overlay":{` + syncWebhookOverlay + `,"payload_mapping":{"user_id":"$.sender"}}}`
	if res, _ := tool.Execute(granted, json.RawMessage(bad)); !res.IsError || !strings.Contains(res.Text, "payload_mapping") {
		t.Errorf("payload_mapping on a sync webhook = %v %s, want a refusal", res.IsError, res.Text)
	}
	// A fork onto an agent run clears the sync target.
	res, _ = tool.Execute(granted, json.RawMessage(`{"op":"fork","name":"forge","overlay":{"delivery":"spawn","agent":"intake"}}`))
	def = storedDefinition(t, tool, granted, res)
	if _, present := def["document_sync"]; present || def["agent"] != "intake" {
		t.Errorf("sync → spawn fork = %v, want document_sync cleared", def)
	}
}

// A trigger's sync acts as its author: the author's own rights on the
// document are asked, as for the author's own op=sync.
func TestDocumentSyncDocument_ATriggerActsAsItsAuthor(t *testing.T) {
	e, _ := newSyncPushEnv(t)
	allowAll := authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "sync"}, Resources: []string{"document:user"}}
	set := func(rules ...authz.Rule) *authz.Effective {
		eff := aclSet(t, rules...)
		eff.Subject.Class = "member"
		return eff
	}
	e.ctx = userDocCtx(e.ctx, set(allowAll))
	docID := e.bindPushed(t, "trig", "push", false)
	head := e.docsHead(t)
	e.setBody(t, docID, "Two", "from a trigger")

	author := &authz.SubjectRef{TenantID: "tnt", Subject: "u1", Class: "member"}
	e.d.SubjectACL = func(context.Context, authz.Subject) (*authz.Effective, error) {
		return set(allowAll, denyRule("sync", "document:user")), nil
	}
	out, err := e.d.SyncDocument(context.Background(), runner.DocumentSyncInput{TenantID: "tnt", Scope: "user", DocumentID: docID, ACLOwner: author})
	if err != nil {
		t.Fatal(err)
	}
	if out.OK || e.docsHead(t) != head {
		t.Fatalf("an author denied sync synced: %+v", out)
	}
	e.d.SubjectACL = func(context.Context, authz.Subject) (*authz.Effective, error) { return set(allowAll), nil }
	out, err = e.d.SyncDocument(context.Background(), runner.DocumentSyncInput{TenantID: "tnt", Scope: "user", DocumentID: docID, ACLOwner: author})
	if err != nil || !out.OK {
		t.Fatalf("sync as the author = %+v %v", out, err)
	}
	if !strings.Contains(remoteFile(t, e.f, "docs", "notes/trig.md"), "from a trigger") {
		t.Error("the trigger's sync did not push the edit")
	}
}
