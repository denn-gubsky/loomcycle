package erasure_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

const outboundPlane = "outbound_webhook_deliveries"

// enqueueDelivery queues one delivery of user in tenant and, unless state is
// queued, settles it there.
func enqueueDelivery(t *testing.T, st store.Store, tenant, user, id, state string) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	_, created, err := st.OutboundDeliveryEnqueue(ctx, store.OutboundDelivery{
		DeliveryID: id, TenantID: tenant, UserID: user, RunID: "run-" + id, RootRunID: "run-" + id,
		Name: "crm", Scope: store.OutboundWebhookScopeTenant, DefID: "owd-1", Mode: store.OutboundDeliveryModeSend,
		Body: json.RawMessage(`{"note":"about ` + user + `"}`), MaxAttempts: 3,
		NextAttemptAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour),
	}, 0)
	if err != nil || !created {
		t.Fatalf("enqueue %s: %v %v", id, created, err)
	}
	if state == store.OutboundDeliveryQueued {
		return
	}
	rows, err := st.OutboundDeliveryClaim(ctx, now, now, 100, store.OutboundDeliveryShare{})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.DeliveryID != id {
			continue
		}
		if ok, err := st.OutboundDeliverySettle(ctx, id, r.LeaseToken, store.OutboundDeliverySettlement{State: state, Attempts: 1}); err != nil || !ok {
			t.Fatalf("settle %s: %v %v", id, ok, err)
		}
		return
	}
	t.Fatalf("%s was not claimed", id)
}

// RFC HX P3: an outbound webhook delivery keeps the run's user and a body an
// agent wrote on that user's behalf, and outlives the run. A subject's
// erasure reports them, deletes nothing on a dry run, and deletes the
// subject's rows in that tenant in every state, a queued one included, so
// it is never sent; another user's and another tenant's stay.
func TestService_ErasesTheSubjectsOutboundWebhookDeliveries(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	for id, state := range map[string]string{
		"od-queued": store.OutboundDeliveryQueued, "od-delivered": store.OutboundDeliveryDelivered,
		"od-failed": store.OutboundDeliveryFailed, "od-dead": store.OutboundDeliveryDead,
	} {
		enqueueDelivery(t, s.Store, "acme", "alice", id, state)
	}
	enqueueDelivery(t, s.Store, "acme", "bob", "od-bob", store.OutboundDeliveryQueued)
	enqueueDelivery(t, s.Store, "globex", "alice", "od-globex", store.OutboundDeliveryQueued)

	rep, err := s.Report(ctx, "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.Tier2.Counts[outboundPlane]; got != 4 {
		t.Errorf("report %s = %d, want 4 (errors %v)", outboundPlane, got, rep.Errors)
	}
	dry, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.Deleted[outboundPlane] != 4 {
		t.Errorf("dry run counts %d, want 4 (errors %v)", dry.Deleted[outboundPlane], dry.Errors)
	}
	if n, _ := s.Store.OutboundDeliveryCountForUser(ctx, "acme", "alice"); n != 4 {
		t.Fatalf("a dry run deleted deliveries: %d left, want 4", n)
	}
	res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted[outboundPlane] != 4 {
		t.Errorf("erasure deleted %d, want 4 (errors %v)", res.Deleted[outboundPlane], res.Errors)
	}
	if !strings.Contains(res.Retained[outboundPlane+"_sent"], "receiver") {
		t.Errorf("the erasure does not account for bodies already sent: %q", res.Retained[outboundPlane+"_sent"])
	}
	for _, id := range []string{"od-queued", "od-delivered", "od-failed", "od-dead"} {
		if _, err := s.Store.OutboundDeliveryGet(ctx, "acme", id); err == nil {
			t.Errorf("%s survived the erasure", id)
		}
	}
	if _, err := s.Store.OutboundDeliveryGet(ctx, "acme", "od-bob"); err != nil {
		t.Errorf("another user's delivery was erased: %v", err)
	}
	if _, err := s.Store.OutboundDeliveryGet(ctx, "globex", "od-globex"); err != nil {
		t.Errorf("another tenant's delivery was erased: %v", err)
	}
}

// A subject with no deliveries still has the plane examined: zero, present,
// and no error, so "found none" never reads as "never looked".
func TestService_OutboundWebhookDeliveriesAreZeroForASubjectWithNone(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	rep, err := s.Report(ctx, "acme", "nobody")
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := rep.Tier2.Counts[outboundPlane]; !ok || got != 0 || len(rep.Errors) != 0 {
		t.Errorf("report %s = %d (present %v), errors %v; want 0, present, none", outboundPlane, got, ok, rep.Errors)
	}
	for _, dry := range []bool{true, false} {
		res, err := s.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "nobody", DryRun: dry, Confirm: "nobody"})
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := res.Deleted[outboundPlane]; !ok || got != 0 || len(res.Errors) != 0 {
			t.Errorf("dry=%v: deleted %s = %d (present %v), errors %v", dry, outboundPlane, got, ok, res.Errors)
		}
		if _, ok := res.Retained[outboundPlane+"_sent"]; ok {
			t.Errorf("dry=%v: a note about sent bodies for a subject with none", dry)
		}
	}
}
