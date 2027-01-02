package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// GET /v1/_events: a page names the next one's cursor; only a page read without
// one carries a total, and a cursor with an offset is refused.
func TestListEvents_PagesByCursor(t *testing.T) {
	srv := newOwnRunsFixture(t).srv
	ctx := context.Background()
	_, all, err := srv.store.ListEvents(ctx, store.EventFilter{}, 1, 0)
	if err != nil || all < 3 {
		t.Fatalf("the fixture has %d events, %v; want at least 3", all, err)
	}
	get := func(query string) (int, map[string]json.RawMessage) {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.handleListEvents(rec, httptest.NewRequest(http.MethodGet, "/v1/_events?"+query, nil).WithContext(ctx))
		var body map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return rec.Code, body
	}
	seen, query := map[int64]bool{}, "limit=2"
	for page := 0; ; page++ {
		code, body := get(query)
		if code != http.StatusOK {
			t.Fatalf("?%s = %d %s", query, code, body)
		}
		_, hasTotal := body["total"]
		_, hasOffset := body["offset"]
		if first := page == 0; hasTotal != first || hasOffset != first {
			t.Errorf("?%s: total present=%v offset present=%v, want them on the first page only", query, hasTotal, hasOffset)
		}
		var events []wireEvent
		if err := json.Unmarshal(body["events"], &events); err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if seen[e.Seq] {
				t.Errorf("event %d came twice", e.Seq)
			}
			seen[e.Seq] = true
		}
		var next string
		if raw, ok := body["next_cursor"]; !ok {
			break
		} else if err := json.Unmarshal(raw, &next); err != nil {
			t.Fatal(err)
		}
		query = "limit=2&cursor=" + next
	}
	if int64(len(seen)) != all {
		t.Errorf("the pages hold %d events, want %d", len(seen), all)
	}
	for _, bad := range []string{"cursor=nonsense", query + "&offset=0"} {
		if code, _ := get(bad); code != http.StatusBadRequest {
			t.Errorf("?%s = %d, want 400", bad, code)
		}
	}
}
