package retention

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// deletesStore records the sessions a sweep asks to delete, in order, and fails
// the ones named.
type deletesStore struct {
	teststore.Store
	asked []string
	fail  map[string]bool
}

func (d *deletesStore) DeleteAgedSession(ctx context.Context, id string, olderThan time.Time) (bool, error) {
	d.asked = append(d.asked, id)
	if d.fail[id] {
		return false, errors.New("delete refused by the test")
	}
	return d.Store.DeleteAgedSession(ctx, id, olderThan)
}

func newDeletesStore(t *testing.T) *deletesStore {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &deletesStore{Store: st, fail: map[string]bool{}}
}

func chatsSweeper(st store.Store, batch int) *Sweeper {
	cfg := internalChatsConfig(time.Now().Add(60 * 24 * time.Hour))
	sw := New(st, cfg)
	sw.chatsBatch = batch
	return sw
}

func TestSweeper_ChatsOnePassClearsABacklogOfSeveralBatches(t *testing.T) {
	st := newDeletesStore(t)
	for range 7 {
		seedChatSessionForAgent(t, st.Store, "chat")
	}
	n, _, err := chatsSweeper(st, 2).sweepChatsOnce(t.Context())
	if err != nil || n != 7 {
		t.Fatalf("one pass deleted %d chats, %v; want all 7", n, err)
	}
}

// The internal chats' backlog must not use up a pass before a real chat is
// reached.
func TestSweeper_ChatsInternalAndNormalBatchesTakeTurns(t *testing.T) {
	st := newDeletesStore(t)
	internal, normal := map[string]bool{}, map[string]bool{}
	for range 3 {
		internal[seedChatSessionForAgent(t, st.Store, "memory/extractor")] = true
		normal[seedChatSessionForAgent(t, st.Store, "chat")] = true
	}
	n, in, err := chatsSweeper(st, 1).sweepChatsOnce(t.Context())
	if err != nil || n != 3 || in != 3 {
		t.Fatalf("deleted %d normal and %d internal, %v; want 3 and 3", n, in, err)
	}
	for i, id := range st.asked {
		if want := i%2 == 0; internal[id] != want {
			t.Fatalf("delete %d was internal=%v, want them to alternate: %v", i, internal[id], st.asked)
		}
	}
}

// The oldest sessions come first in every list, so ones that cannot be deleted
// stay at its head. They must neither hide the rest nor be tried twice.
func TestSweeper_ChatsThatFailDoNotHideTheRest(t *testing.T) {
	st := newDeletesStore(t)
	var ids []string
	for range 6 {
		ids = append(ids, seedChatSessionForAgent(t, st.Store, "chat"))
	}
	st.fail[ids[0]] = true
	n, _, err := chatsSweeper(st, 2).sweepChatsOnce(t.Context())
	if err != nil || n != 5 {
		t.Fatalf("deleted %d chats, %v; want the 5 that can be", n, err)
	}
	sorted := slices.Sorted(slices.Values(st.asked))
	if len(slices.Compact(sorted)) != len(st.asked) {
		t.Errorf("a session was tried twice in one pass: %v", st.asked)
	}
}

func TestSweeper_ChatsBatchWhereAllFailEndsThePass(t *testing.T) {
	st := newDeletesStore(t)
	for range 6 {
		st.fail[seedChatSessionForAgent(t, st.Store, "chat")] = true
	}
	n, _, err := chatsSweeper(st, 2).sweepChatsOnce(t.Context())
	if err != nil || n != 0 || len(st.asked) != 2 {
		t.Fatalf("deleted %d, tried %d, %v; want one batch of 2 tried and no more", n, len(st.asked), err)
	}
}

// Running out of time is how a long backlog ends a pass, not an error.
func TestSweeper_ChatsPassStopsAtItsDeadline(t *testing.T) {
	st := newDeletesStore(t)
	seedChatSessionForAgent(t, st.Store, "chat")
	sw := chatsSweeper(st, 2)
	sw.maxPass = time.Nanosecond
	if n, _, err := sw.sweepChatsOnce(t.Context()); err != nil || n != 0 {
		t.Fatalf("past the deadline: deleted %d, %v; want 0 and no error", n, err)
	}
	if got := New(st, Config{}).maxPass; got != DefaultMaxPassDuration {
		t.Errorf("maxPass unset = %s, want %s", got, DefaultMaxPassDuration)
	}
}
