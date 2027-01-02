package storetest

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// testListPaging: pages read by cursor hold every row that existed at the first
// page exactly once, while new ones keep arriving, and filters stay in force.
func testListPaging(t *testing.T, s store.Store) {
	ctx := context.Background()
	newChat := func(tenant string) string {
		t.Helper()
		sess, err := s.CreateSession(ctx, tenant, "agent", "u")
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{TenantID: tenant, UserID: "u"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AppendEvent(ctx, run.ID, "text", []byte(`{"type":"text"}`)); err != nil {
			t.Fatal(err)
		}
		return sess.ID
	}
	want := map[string]bool{}
	for i := 0; i < 9; i++ {
		id := newChat("page")
		want[id] = true
		if i%4 == 0 {
			if err := s.SetSessionMeta(ctx, id, store.SessionMetaPatch{Pinned: boolPtr(true)}); err != nil {
				t.Fatal(err)
			}
		}
		newChat("other")
	}

	walk := func(what string, page func(cursor string) (ids []string, next string, total int64)) {
		t.Helper()
		seen, cursor := map[string]int{}, ""
		for n := 0; n < 20; n++ {
			ids, next, total := page(cursor)
			if cursor == "" && total != 5 {
				t.Errorf("%s: a count bounded at 4 = %d, want 5", what, total)
			}
			if cursor != "" && total != 0 {
				t.Errorf("%s: a page read by cursor was counted: %d", what, total)
			}
			for _, id := range ids {
				seen[id]++
			}
			if len(ids) == 0 {
				break
			}
			cursor = next
			newChat("page")
		}
		for id := range want {
			if seen[id] != 1 {
				t.Errorf("%s: chat %s was listed %d times, want once", what, id, seen[id])
			}
			delete(seen, id)
		}
		// A chat that arrived behind a page of pinned ones may show up, once.
		for id, n := range seen {
			if n != 1 {
				t.Errorf("%s: the new chat %s was listed %d times", what, id, n)
			}
		}
		// The next walk starts with the chats this one added.
		ids, err := s.SubjectSessionIDs(ctx, "page", "u", "", 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			want[id] = true
		}
	}
	walk("chats", func(cursor string) (ids []string, next string, total int64) {
		rows, total, err := s.ListSessions(ctx, store.SessionFilter{TenantID: "page",
			ListPage: store.ListPage{Cursor: cursor, MaxTotal: 4}}, 2, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			ids, next = append(ids, r.SessionID), store.EncodeSessionCursor(r)
		}
		return ids, next, total
	})
	walk("events", func(cursor string) (ids []string, next string, total int64) {
		rows, total, err := s.ListEvents(ctx, store.EventFilter{TenantID: "page", Type: "text",
			ListPage: store.ListPage{Cursor: cursor, MaxTotal: 4}}, 2, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			ids, next = append(ids, r.SessionID), store.EncodeEventCursor(r)
		}
		return ids, next, total
	})

	// By id, in pages, whatever becomes active meanwhile.
	all, after := []string{}, ""
	for {
		ids, err := s.SubjectSessionIDs(ctx, "page", "u", after, 4)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, ids...)
		if len(ids) < 4 {
			break
		}
		after = ids[3]
	}
	if len(all) != len(want) {
		t.Errorf("by id: %d chats, want %d", len(all), len(want))
	}

	for _, bad := range []string{"x", "chat_2_0000000000000001_a", "chat_0_1_a", "chat_0_ffffffffffffffff_a", "chat_0_0000000000000001_",
		"event_0000000000000001", "event_0000000000000001_a", "event_zz00000000000001_1"} {
		p := store.ListPage{Cursor: bad}
		_, _, err1 := s.ListSessions(ctx, store.SessionFilter{ListPage: p}, 1, 0)
		_, _, err2 := s.ListEvents(ctx, store.EventFilter{ListPage: p}, 1, 0)
		if !errors.Is(err1, store.ErrInvalidListCursor) || !errors.Is(err2, store.ErrInvalidListCursor) {
			t.Error(fmt.Sprintf("cursor %q:", bad), err1, err2)
		}
	}
}
