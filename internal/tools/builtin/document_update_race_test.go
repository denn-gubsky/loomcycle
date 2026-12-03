package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// beforeBodyWrite runs hook once, just before the first chunk-body write whose
// value contains marker: the moment between update_chunk's revision claim and its
// body write. Later writes never wait for the hook (a sync.Once would hold them until
// it returns, so a matching write by the other writer could never land first).
type beforeBodyWrite struct {
	store.Store
	marker string
	fired  atomic.Bool
	hook   func()
	// fail, when set, is what that write returns instead of writing.
	fail error
}

func (w *beforeBodyWrite) fire(key string, value json.RawMessage) error {
	if strings.HasPrefix(key, chunkBodyKeyPrefix) && strings.Contains(string(value), w.marker) {
		if w.fired.CompareAndSwap(false, true) {
			if w.hook != nil {
				w.hook()
			}
			return w.fail
		}
	}
	return nil
}

func (w *beforeBodyWrite) MemorySet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string, value json.RawMessage, ttl time.Duration) error {
	if err := w.fire(key, value); err != nil {
		return err
	}
	return w.Store.MemorySet(ctx, tenantID, scope, scopeID, key, value, ttl)
}

func (w *beforeBodyWrite) MemorySetProvenance(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string, value json.RawMessage, ttl time.Duration, prov store.MemoryProvenance) error {
	if err := w.fire(key, value); err != nil {
		return err
	}
	return w.Store.MemorySetProvenance(ctx, tenantID, scope, scopeID, key, value, ttl, prov)
}

// TestUpdateChunk_ASecondWriterOnTheNewRevisionNeverLosesItsBody: writer A claims the
// revision, and before A's body lands writer B reads the new revision and updates the
// chunk with it. B's update holds the newest revision, so B's body is the one the
// chunk keeps; A's late body write must not overwrite it (code review 2026-11-29, F-5).
func TestUpdateChunk_ASecondWriterOnTheNewRevisionNeverLosesItsBody(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	assertSecondWriterKeepsItsBody(t, d, ctx)
}

// TestUpdateChunk_ASecondWriterOnTheNewRevisionNeverLosesItsBodyPostgres is the same on
// the Postgres tier, where the transaction and the lease run on another engine.
func TestUpdateChunk_ASecondWriterOnTheNewRevisionNeverLosesItsBodyPostgres(t *testing.T) {
	d, ctx := pgDocumentOrSkip(t)
	assertSecondWriterKeepsItsBody(t, d, ctx)
}

func assertSecondWriterKeepsItsBody(t *testing.T, d *Document, ctx context.Context) {
	t.Helper()
	out, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	if r.IsError {
		t.Fatalf("create_document: %s", r.Text)
	}
	doc, root := out["document_id"].(string), out["root_chunk_id"].(string)
	c, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"parent_id":%q,"title":"s","body":"original"}`, doc, root))
	if r.IsError {
		t.Fatalf("create_chunk: %s", r.Text)
	}
	id := c["id"].(string)
	rev := int(c["revision"].(float64))

	bDone := make(chan string, 1)
	w := &beforeBodyWrite{Store: d.Store, marker: "from writer A"}
	w.hook = func() {
		// Writer B runs beside A: it reads the revision A has just claimed and
		// updates with it. A waits for B to finish, or to be held back, before
		// writing its own body.
		go func() {
			got, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, id))
			if r.IsError {
				bDone <- "get_chunk: " + r.Text
				return
			}
			_, r = docExec(t, d, ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":%d,"body":"from writer B"}`,
				id, int(got["revision"].(float64))))
			if r.IsError {
				bDone <- "update_chunk B: " + r.Text
				return
			}
			bDone <- ""
		}()
		select {
		case msg := <-bDone:
			bDone <- msg
		case <-time.After(500 * time.Millisecond):
		}
	}
	d.Store = w

	_, r = docExec(t, d, ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":%d,"body":"from writer A"}`, id, rev))
	if r.IsError {
		t.Fatalf("update_chunk A: %s", r.Text)
	}
	select {
	case msg := <-bDone:
		if msg != "" {
			t.Fatalf("writer B: %s", msg)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("writer B never finished")
	}

	got, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, id))
	if r.IsError {
		t.Fatalf("get_chunk: %s", r.Text)
	}
	if got["body"] != "from writer B" || int(got["revision"].(float64)) != rev+2 {
		t.Errorf("chunk = revision %v body %q, want revision %d with writer B's body (the newest revision's)",
			got["revision"], got["body"], rev+2)
	}
}
