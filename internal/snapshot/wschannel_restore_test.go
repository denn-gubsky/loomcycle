package snapshot

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A channel definition under "_ws/" or starting "@" is never restored (RFC HL
// §2): a workspace's channels are declared on its row, and such a row would
// govern another workspace's messages from outside it. It is counted and
// warned on, and the rest of the section still lands. No validators are
// passed, so the check holds without one.
func TestRestore_ChannelDefRefusesAReservedWorkspaceName(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	ctx := context.Background()
	for _, name := range []string{"_ws/ws_1/done", "@sim/done", "inbox"} {
		if err := src.ChannelsCreate(ctx, store.ChannelRow{Name: name, TenantID: "acme", Scope: "tenant", Semantic: "queue"}); err != nil {
			t.Fatal(err)
		}
	}
	_, raw, err := Capture(ctx, src, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := Restore(ctx, dst, raw, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.ChannelDefsRestored != 1 || res.ChannelDefsRefused != 2 {
		t.Errorf("restored %d, refused %d; want 1 (inbox) and 2", res.ChannelDefsRestored, res.ChannelDefsRefused)
	}
	warned := 0
	for _, w := range res.Warnings {
		if strings.Contains(w, "reserved for a workspace's own channels") {
			warned++
		}
	}
	if warned != 2 {
		t.Errorf("warnings %q: want one per reserved name", res.Warnings)
	}
	for _, name := range []string{"_ws/ws_1/done", "@sim/done"} {
		if _, err := dst.ChannelGet(ctx, "acme", name); err == nil {
			t.Errorf("%s was restored", name)
		}
	}
	if _, err := dst.ChannelGet(ctx, "acme", "inbox"); err != nil {
		t.Errorf("inbox after restore: %v", err)
	}
}
