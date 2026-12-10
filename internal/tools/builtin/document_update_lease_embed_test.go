package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

// blockOnTextEmbedder holds an Embed call whose text contains block until gate
// is closed, and says when one is held. Every other call runs at once.
type blockOnTextEmbedder struct {
	providers.Embedder
	block   string
	gate    chan struct{}
	entered chan struct{}
	held    atomic.Bool
}

func (e *blockOnTextEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	for _, t := range texts {
		if strings.Contains(t, e.block) && e.held.CompareAndSwap(false, true) {
			close(e.entered)
			<-e.gate
		}
	}
	return e.Embedder.Embed(ctx, texts)
}

// F-9: update_chunk embedded the new body while it still held the chunk's
// update lease (30 s). A slow embedder (a cold local model) let the lease lapse
// mid-update, so a second update could claim the next revision under the
// first. The embed now runs after the lease is released: while the first
// update's embed is held, a second update of the same chunk goes through at
// once, and the stored vector ends on the newest body.
func TestUpdateChunk_EmbedRunsAfterTheUpdateLeaseIsReleased(t *testing.T) {
	d, vs, ctx := mermaidDocFixture(t, "alpha", "beta")
	_, ids := indexDoc(t, d, ctx)
	id := ids["install"]
	emb := &blockOnTextEmbedder{Embedder: d.Embedder, block: "alpha slow body",
		gate: make(chan struct{}), entered: make(chan struct{})}
	d.Embedder = emb
	defer func() {
		select {
		case <-emb.gate:
		default:
			close(emb.gate)
		}
	}()

	rev := chunkRevision(t, d, ctx, id)
	first := make(chan string, 1)
	go func() {
		b, _ := json.Marshal(map[string]any{"op": "update_chunk", "id": id, "revision": rev, "body": "alpha slow body"})
		r, err := d.Execute(ctx, b)
		if err != nil {
			first <- err.Error()
			return
		}
		first <- r.Text
	}()
	select {
	case <-emb.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first update never reached the embedder")
	}

	// The first update's embed is held, and stays held until this update
	// returns. With the embed under the lease, this update waited out the lease
	// wait and failed busy; with the embed after the release it goes through.
	// No wall-clock bound is asserted.
	b, _ := json.Marshal(map[string]any{"op": "update_chunk", "id": id, "revision": rev + 1, "body": "beta newest body"})
	r, err := d.Execute(ctx, b)
	if err != nil || r.IsError {
		t.Fatalf("second update while the first's embed is held = %v %s; want it to go through", err, r.Text)
	}

	close(emb.gate)
	select {
	case out := <-first:
		if strings.Contains(out, "isError") {
			t.Fatalf("first update failed: %s", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the first update did not finish after its embed was released")
	}
	if got := embeddedTextFor(t, vs, id); !strings.Contains(got, "beta newest body") {
		t.Errorf("stored vector text = %q, want the newest body", got)
	}
}
