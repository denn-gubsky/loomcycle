package webhook

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// fakeDocSync records the syncs a sync delivery asks for.
type fakeDocSync struct {
	mu    sync.Mutex
	calls []runner.DocumentSyncInput
	done  chan struct{}
}

func (f *fakeDocSync) SyncDocument(_ context.Context, in runner.DocumentSyncInput) (runner.DocumentSyncOutcome, error) {
	f.mu.Lock()
	f.calls = append(f.calls, in)
	f.mu.Unlock()
	f.done <- struct{}{}
	return runner.DocumentSyncOutcome{OK: true}, nil
}

func syncHook() config.Webhook {
	h := teamHook()
	h.Delivery, h.Team, h.Vars = "sync", "", nil
	h.OperatorKeyRestricted, h.Isolated = false, false
	h.DocumentSync = &config.TriggerDocumentSync{Scope: "tenant", UnderPath: "/kb/handbook", Direction: "pull"}
	h.ACLOwner = &authz.SubjectRef{TenantID: "acme", Subject: "alice", Class: "member"}
	return h
}

func newSyncReceiver(t *testing.T, wh config.Webhook, ds runner.DocumentSyncer) *Receiver {
	t.Helper()
	rec, _ := newTeamReceiver(t, wh, nil, nil)
	rec.docSync = ds
	return rec
}

// A verified delivery is answered 202 and syncs the definition's target as its
// author, in its tenant. The body names nothing the sync reads.
func TestReceiver_SyncDelivery_SyncsTheDefinitionsTargetAsItsAuthor(t *testing.T) {
	fs := &fakeDocSync{done: make(chan struct{}, 1)}
	rec := newSyncReceiver(t, syncHook(), fs)
	body := []byte(`{"tenant_id":"evil","document_sync":{"scope":"user","document_id":"other"},"ref":"refs/heads/main"}`)
	code, resp := signedTeamPost(rec, body, "d-1")
	if code != http.StatusAccepted || resp["delivery"] != "sync" {
		t.Fatalf("answer = %d %v, want 202 delivery sync", code, resp)
	}
	select {
	case <-fs.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sync never ran")
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	in := fs.calls[0]
	if in.TenantID != "acme" || in.Scope != "tenant" || in.UnderPath != "/kb/handbook" || in.DocumentID != "" ||
		in.Direction != "pull" || in.ACLOwner == nil || in.ACLOwner.Subject != "alice" {
		t.Errorf("sync input = %+v, want only the definition's target, tenant and author", in)
	}
}

// An unsigned delivery syncs nothing; with no syncer wired the delivery is
// refused 503.
func TestReceiver_SyncDelivery_AnUnsignedDeliveryOrNoSyncerSyncsNothing(t *testing.T) {
	fs := &fakeDocSync{done: make(chan struct{}, 1)}
	rec := newSyncReceiver(t, syncHook(), fs)
	if w := doPost(rec, "pr", []byte(`{}`), http.Header{}); w.Code == http.StatusAccepted {
		t.Errorf("an unsigned delivery was accepted: %d", w.Code)
	}
	if len(fs.calls) != 0 {
		t.Errorf("an unsigned delivery synced: %v", fs.calls)
	}
	none := newSyncReceiver(t, syncHook(), nil)
	if code, _ := signedTeamPost(none, []byte(`{}`), "d-2"); code != http.StatusServiceUnavailable {
		t.Errorf("no syncer: answer %d, want 503", code)
	}
}

// Security review (P4, finding 1): only a yaml webhook may sync with no
// recorded author; a runtime def with none syncs nothing.
func TestSyncDeliveryAuthor_ARuntimeDefNeedsAnAuthor(t *testing.T) {
	h := syncHook()
	if err := syncDeliveryAuthor(h, false); err != nil {
		t.Errorf("a runtime def with an author: %v", err)
	}
	h.ACLOwner = nil
	if err := syncDeliveryAuthor(h, true); err != nil {
		t.Errorf("a yaml def with no author: %v", err)
	}
	if err := syncDeliveryAuthor(h, false); err == nil {
		t.Error("a runtime def with no author was allowed to sync")
	}
}
