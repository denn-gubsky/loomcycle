package storetest

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// testTranscriptRows: every selection is the matching part of GetTranscript,
// row for row and in its order, and never another session's.
func testTranscriptRows(t *testing.T, s store.Store) {
	ctx := context.Background()
	newRun := func() (string, string) {
		sess, err := s.CreateSession(ctx, "t", "a", "u")
		if err != nil {
			t.Fatal(err)
		}
		run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{TenantID: "t", UserID: "u"})
		if err != nil {
			t.Fatal(err)
		}
		return sess.ID, run.ID
	}
	sid, run := newRun()
	_, other := newRun()
	for i := range 9 {
		typ := []string{"text", "usage", "context_compaction"}[i%3]
		for _, r := range []string{run, other} {
			if err := s.AppendEvent(ctx, r, typ, []byte(fmt.Sprintf(`{"n":%d}`, i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	all, err := s.GetTranscript(ctx, sid)
	if err != nil || len(all) != 9 {
		t.Fatalf("GetTranscript = %d rows, %v; want 9", len(all), err)
	}
	for name, tc := range map[string]struct {
		q    store.TranscriptQuery
		want []store.Event
	}{
		"all":                        {store.TranscriptQuery{}, all},
		"after":                      {store.TranscriptQuery{After: all[3].Seq}, all[4:]},
		"before":                     {store.TranscriptQuery{Before: all[3].Seq}, all[:3]},
		"between":                    {store.TranscriptQuery{After: all[1].Seq, Before: all[6].Seq}, all[2:6]},
		"the oldest":                 {store.TranscriptQuery{Limit: 2}, all[:2]},
		"the newest, still in order": {store.TranscriptQuery{Limit: 2, Newest: true}, all[7:]},
		"the newest before":          {store.TranscriptQuery{Before: all[6].Seq, Limit: 3, Newest: true}, all[3:6]},
		"types":                      {store.TranscriptQuery{Types: []string{"usage", "context_compaction"}, Limit: 3}, []store.Event{all[1], all[2], all[4]}},
		"nothing":                    {store.TranscriptQuery{After: all[8].Seq}, nil},
	} {
		got, err := s.TranscriptRows(ctx, sid, tc.q)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(got) != len(tc.want) || len(got) > 0 && !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, tc.want)
		}
	}
	if got, err := s.TranscriptRows(ctx, "no-such-session", store.TranscriptQuery{}); err != nil || len(got) != 0 {
		t.Errorf("an unknown session = %d rows, %v; want none", len(got), err)
	}
}
