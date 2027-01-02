package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// memory_previous.go — RFC HW §3.5: the one previous value a Memory key keeps.

func memoryPreviousTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"MemoryPreviousKeepsOneStepBackOnMarkedSets", testMemoryPreviousKeepsOneStepBackOnMarkedSets},
		{"MemorySameValueAgreesWithWhatASetMoves", testMemorySameValueAgreesWithWhatASetMoves},
		{"MemoryPreviousUnmarkedWritesKeepNothing", testMemoryPreviousUnmarkedWritesKeepNothing},
		{"MemoryPreviousDeleteKeepsValueProvenanceAndExpiry", testMemoryPreviousDeleteKeepsValueProvenanceAndExpiry},
		{"MemoryRestorePreviousSwapsTheValuesBack", testMemoryRestorePreviousSwapsTheValuesBack},
		{"MemoryPreviousEndsWithTheKeysExpiry", testMemoryPreviousEndsWithTheKeysExpiry},
		{"MemoryPreviousSweepRemovesOnlyPastTheCutoff", testMemoryPreviousSweepRemovesOnlyPastTheCutoff},
		{"MemoryPreviousCountsInUsageAndGoesWithTheScope", testMemoryPreviousCountsInUsageAndGoesWithTheScope},
		{"SnapshotMemoryPreviousRoundTrip", testSnapshotMemoryPreviousRoundTrip},
	}
}

func prevNotFound(t *testing.T, s store.Store, tenant string, scope store.MemoryScope, scopeID, key, why string) {
	t.Helper()
	p, err := s.MemoryPreviousGet(context.Background(), tenant, scope, scopeID, key)
	var nf *store.ErrNotFound
	if !errors.As(err, &nf) {
		t.Fatalf("%s: MemoryPreviousGet(%s) = %s, %v; want ErrNotFound", why, key, p.Value, err)
	}
}

func prevValue(t *testing.T, s store.Store, tenant string, scope store.MemoryScope, scopeID, key string) store.MemoryPrevious {
	t.Helper()
	p, err := s.MemoryPreviousGet(context.Background(), tenant, scope, scopeID, key)
	if err != nil {
		t.Fatalf("MemoryPreviousGet(%s): %v", key, err)
	}
	return p
}

func liveValue(t *testing.T, s store.Store, tenant string, scope store.MemoryScope, scopeID, key string) string {
	t.Helper()
	e, err := s.MemoryGet(context.Background(), tenant, scope, scopeID, key)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		return ""
	}
	if err != nil {
		t.Fatalf("MemoryGet(%s): %v", key, err)
	}
	return string(e.Value)
}

func testMemoryPreviousKeepsOneStepBackOnMarkedSets(t *testing.T, s store.Store) {
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	const sid = "prev-set"
	set := func(c context.Context, v string) {
		t.Helper()
		if err := s.MemorySet(c, "t1", store.MemoryScopeUser, sid, "k", json.RawMessage(v), 0); err != nil {
			t.Fatal(err)
		}
	}
	set(keep, `"v1"`)
	prevNotFound(t, s, "t1", store.MemoryScopeUser, sid, "k", "a first set has nothing to set aside")
	set(keep, `"v2"`)
	if p := prevValue(t, s, "t1", store.MemoryScopeUser, sid, "k"); string(p.Value) != `"v1"` || p.Deleted || p.ReplacedAt.IsZero() {
		t.Fatalf("after v1 -> v2, previous = %s deleted=%v replaced_at=%v; want \"v1\", not deleted, a replace time", p.Value, p.Deleted, p.ReplacedAt)
	}
	set(keep, `"v3"`)
	if p := prevValue(t, s, "t1", store.MemoryScopeUser, sid, "k"); string(p.Value) != `"v2"` {
		t.Fatalf("one step deep: after v3, previous = %s; want \"v2\"", p.Value)
	}
	// Writing the stored value again must not replace the real previous value.
	set(keep, `"v3"`)
	if p := prevValue(t, s, "t1", store.MemoryScopeUser, sid, "k"); string(p.Value) != `"v2"` {
		t.Fatalf("a same-value set replaced the previous value: %s; want \"v2\"", p.Value)
	}
	// Another tenant's key of the same name sees nothing.
	prevNotFound(t, s, "t2", store.MemoryScopeUser, sid, "k", "another tenant")
}

// The Memory quota charges a set for the value it moves aside, and asks
// MemorySameValue whether there is one. Backends may differ on what is the same
// value (JSONB or text); each must agree with its own set.
func testMemorySameValueAgreesWithWhatASetMoves(t *testing.T, s store.Store) {
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	const sid = "prev-same"
	for _, tc := range []struct{ key, stored, written string }{
		{"the same text", `{"bb":"x","a":1}`, `{"bb":"x","a":1}`},
		{"other spacing and key order", `{"bb":"x","a":1}`, `{ "a": 1, "bb": "x" }`},
		{"another form of one number", `{"a":1e2}`, `{"a":100}`},
		{"integers past float64 precision", `9007199254740992`, `9007199254740993`},
		{"another value", `"v1"`, `"v2"`},
	} {
		set := func(v string) {
			t.Helper()
			if err := s.MemorySet(keep, "t1", store.MemoryScopeUser, sid, tc.key, json.RawMessage(v), 0); err != nil {
				t.Fatal(err)
			}
		}
		set(tc.stored)
		same, err := s.MemorySameValue(ctx, json.RawMessage(liveValue(t, s, "t1", store.MemoryScopeUser, sid, tc.key)), json.RawMessage(tc.written))
		if err != nil {
			t.Fatalf("%s: MemorySameValue: %v", tc.key, err)
		}
		set(tc.written)
		_, err = s.MemoryPreviousGet(ctx, "t1", store.MemoryScopeUser, sid, tc.key)
		var nf *store.ErrNotFound
		if err != nil && !errors.As(err, &nf) {
			t.Fatalf("%s: MemoryPreviousGet: %v", tc.key, err)
		}
		if moved := err == nil; moved == same {
			t.Errorf("%s: MemorySameValue = %v, but the set moved the stored value aside: %v", tc.key, same, moved)
		}
	}
}

func testMemoryPreviousUnmarkedWritesKeepNothing(t *testing.T, s store.Store) {
	ctx := context.Background()
	const sid = "prev-unmarked"
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, sid, "k", json.RawMessage(`"a"`), 0)
	_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, sid, "k", json.RawMessage(`"b"`), 0)
	prevNotFound(t, s, "", store.MemoryScopeAgent, sid, "k", "an unmarked overwrite")
	if _, err := s.MemoryDelete(ctx, "", store.MemoryScopeAgent, sid, "k"); err != nil {
		t.Fatal(err)
	}
	prevNotFound(t, s, "", store.MemoryScopeAgent, sid, "k", "an unmarked delete")
}

func testMemoryPreviousDeleteKeepsValueProvenanceAndExpiry(t *testing.T, s store.Store) {
	ctx := context.Background()
	const sid = "prev-del"
	observed := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	prov := store.MemoryProvenance{Origin: "agent", Class: "derived", SourceSessionID: "sess-1", SourceRunID: "run-1"}
	if err := s.MemorySetTimed(ctx, "t1", store.MemoryScopeUser, sid, "k", json.RawMessage(`{"a":1}`), time.Hour, prov,
		store.MemoryTimes{ObservedAt: observed}); err != nil {
		t.Fatal(err)
	}
	deleted, err := s.MemoryDelete(store.WithKeepPrevious(ctx), "t1", store.MemoryScopeUser, sid, "k")
	if err != nil || !deleted {
		t.Fatalf("delete = %v, %v", deleted, err)
	}
	if v := liveValue(t, s, "t1", store.MemoryScopeUser, sid, "k"); v != "" {
		t.Fatalf("the deleted key still reads %s", v)
	}
	p := prevValue(t, s, "t1", store.MemoryScopeUser, sid, "k")
	var got map[string]int
	if json.Unmarshal(p.Value, &got) != nil || got["a"] != 1 {
		t.Fatalf("previous value = %s; want {\"a\":1}", p.Value)
	}
	if !p.Deleted {
		t.Error("a delete's previous value is not marked deleted")
	}
	if p.Provenance != prov {
		t.Errorf("provenance = %+v; want %+v", p.Provenance, prov)
	}
	if p.ExpiresAt.IsZero() || p.ExpiresAt.Before(time.Now().Add(50*time.Minute)) {
		t.Errorf("expires_at = %v; want the key's own expiry, about an hour away", p.ExpiresAt)
	}
	if !p.ObservedAt.Equal(observed) {
		t.Errorf("observed_at = %v; want %v", p.ObservedAt, observed)
	}
}

func testMemoryRestorePreviousSwapsTheValuesBack(t *testing.T, s store.Store) {
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	const sid = "prev-restore"
	_ = s.MemorySet(keep, "t1", store.MemoryScopeUser, sid, "k", json.RawMessage(`"v1"`), 0)
	_ = s.MemorySet(keep, "t1", store.MemoryScopeUser, sid, "k", json.RawMessage(`"v2"`), 0)

	got, err := s.MemoryRestorePrevious(ctx, "t1", store.MemoryScopeUser, sid, "k")
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Value) != `"v1"` {
		t.Fatalf("restore returned %s; want \"v1\"", got.Value)
	}
	if v := liveValue(t, s, "t1", store.MemoryScopeUser, sid, "k"); v != `"v1"` {
		t.Fatalf("after restore the key reads %s; want \"v1\"", v)
	}
	if p := prevValue(t, s, "t1", store.MemoryScopeUser, sid, "k"); string(p.Value) != `"v2"` {
		t.Fatalf("after restore the previous value is %s; want \"v2\" (a restore can be undone)", p.Value)
	}
	// Undo the restore.
	if _, err := s.MemoryRestorePrevious(ctx, "t1", store.MemoryScopeUser, sid, "k"); err != nil {
		t.Fatal(err)
	}
	if v := liveValue(t, s, "t1", store.MemoryScopeUser, sid, "k"); v != `"v2"` {
		t.Fatalf("second restore reads %s; want \"v2\"", v)
	}

	// A delete restored: the value is back and nothing is left to restore.
	if _, err := s.MemoryDelete(keep, "t1", store.MemoryScopeUser, sid, "k"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MemoryRestorePrevious(ctx, "t1", store.MemoryScopeUser, sid, "k"); err != nil {
		t.Fatal(err)
	}
	if v := liveValue(t, s, "t1", store.MemoryScopeUser, sid, "k"); v != `"v2"` {
		t.Fatalf("restore after delete reads %s; want \"v2\"", v)
	}
	prevNotFound(t, s, "t1", store.MemoryScopeUser, sid, "k", "after restoring a delete")
	var nf *store.ErrNotFound
	if _, err := s.MemoryRestorePrevious(ctx, "t1", store.MemoryScopeUser, sid, "k"); !errors.As(err, &nf) {
		t.Fatalf("restore with no previous value = %v; want ErrNotFound", err)
	}
}

func testMemoryPreviousEndsWithTheKeysExpiry(t *testing.T, s store.Store) {
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	const sid = "prev-ttl"
	// The previous value is read before it expires, so a slow runner can read it
	// too late. Only then, by the clock, try again with a longer expiry.
	var expired time.Time
	for ttl := 40 * time.Millisecond; ; ttl *= 10 {
		start := time.Now()
		if err := s.MemorySet(ctx, "", store.MemoryScopeAgent, sid, "k", json.RawMessage(`"short"`), ttl); err != nil {
			t.Fatal(err)
		}
		expired = time.Now().Add(ttl)
		if err := s.MemorySet(keep, "", store.MemoryScopeAgent, sid, "k", json.RawMessage(`"long"`), 0); err != nil {
			t.Fatal(err)
		}
		p, err := s.MemoryPreviousGet(ctx, "", store.MemoryScopeAgent, sid, "k")
		if err == nil && string(p.Value) == `"short"` {
			break
		}
		if late := time.Since(start) >= ttl; !late || ttl > time.Second {
			t.Fatalf("previous = %s, %v; want \"short\"", p.Value, err)
		}
	}
	time.Sleep(time.Until(expired) + 20*time.Millisecond)
	prevNotFound(t, s, "", store.MemoryScopeAgent, sid, "k", "past the key's own expiry")
	var nf *store.ErrNotFound
	if _, err := s.MemoryRestorePrevious(ctx, "", store.MemoryScopeAgent, sid, "k"); !errors.As(err, &nf) {
		t.Fatalf("restore of an expired previous value = %v; want ErrNotFound", err)
	}
	if _, err := s.MemorySweep(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := s.SnapshotReadMemoryPrevious(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.ScopeID == sid {
			t.Fatalf("MemorySweep left the expired previous value %s", r.Value)
		}
	}
}

func testMemoryPreviousSweepRemovesOnlyPastTheCutoff(t *testing.T, s store.Store) {
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	const sid = "prev-sweep"
	for _, k := range []string{"a", "b"} {
		_ = s.MemorySet(ctx, "", store.MemoryScopeAgent, sid, k, json.RawMessage(`1`), 0)
		_ = s.MemorySet(keep, "", store.MemoryScopeAgent, sid, k, json.RawMessage(`2`), 0)
	}
	if n, err := s.MemoryPreviousSweep(ctx, time.Now().Add(-time.Hour), 0); err != nil || n != 0 {
		t.Fatalf("sweep with a cutoff an hour ago = %d, %v; want 0 removed", n, err)
	}
	prevValue(t, s, "", store.MemoryScopeAgent, sid, "a")
	n, err := s.MemoryPreviousSweep(ctx, time.Now().Add(time.Second), 1)
	if err != nil || n != 1 {
		t.Fatalf("sweep with limit 1 = %d, %v; want 1", n, err)
	}
	if n, err := s.MemoryPreviousSweep(ctx, time.Now().Add(time.Second), 0); err != nil || n < 1 {
		t.Fatalf("second sweep = %d, %v; want the other one", n, err)
	}
	prevNotFound(t, s, "", store.MemoryScopeAgent, sid, "a", "past the cutoff")
	prevNotFound(t, s, "", store.MemoryScopeAgent, sid, "b", "past the cutoff")
	if v := liveValue(t, s, "", store.MemoryScopeAgent, sid, "a"); v != "2" {
		t.Fatalf("the sweep touched the live value: %s", v)
	}
}

func testMemoryPreviousCountsInUsageAndGoesWithTheScope(t *testing.T, s store.Store) {
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	const sid = "prev-scope"
	_ = s.MemorySet(ctx, "t1", store.MemoryScopeUser, sid, "k", json.RawMessage(`"0123456789"`), 0)
	_, before, err := s.MemoryScopeUsage(ctx, "t1", store.MemoryScopeUser, sid)
	if err != nil {
		t.Fatal(err)
	}
	countBefore, _ := s.MemoryCountScope(ctx, "t1", store.MemoryScopeUser, sid)
	_ = s.MemorySet(keep, "t1", store.MemoryScopeUser, sid, "k", json.RawMessage(`"ab"`), 0)
	_, after, err := s.MemoryScopeUsage(ctx, "t1", store.MemoryScopeUser, sid)
	if err != nil {
		t.Fatal(err)
	}
	// The live row shrank by 8 bytes; the previous value holds the old 13.
	if want := before - 8 + len("k") + len(`"0123456789"`); after != want {
		t.Fatalf("usage after an overwrite = %d bytes; want %d (live row plus the previous value)", after, want)
	}
	count, _ := s.MemoryCountScope(ctx, "t1", store.MemoryScopeUser, sid)
	if count != countBefore+1 {
		t.Fatalf("MemoryCountScope = %d; want %d (the previous value is held data)", count, countBefore+1)
	}
	n, err := s.MemoryDeleteScope(ctx, "t1", store.MemoryScopeUser, sid)
	if err != nil {
		t.Fatal(err)
	}
	if n != count {
		t.Errorf("MemoryDeleteScope removed %d; MemoryCountScope said %d", n, count)
	}
	prevNotFound(t, s, "t1", store.MemoryScopeUser, sid, "k", "after MemoryDeleteScope")
}

func testSnapshotMemoryPreviousRoundTrip(t *testing.T, s store.Store) {
	ctx := context.Background()
	keep := store.WithKeepPrevious(ctx)
	const sid = "prev-snap"
	_ = s.MemorySet(ctx, "t1", store.MemoryScopeUser, sid, "k", json.RawMessage(`"old"`), 0)
	_ = s.MemorySet(keep, "t1", store.MemoryScopeUser, sid, "k", json.RawMessage(`"new"`), 0)
	want := prevValue(t, s, "t1", store.MemoryScopeUser, sid, "k")

	rows, err := s.SnapshotReadMemoryPrevious(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var row *store.MemoryPreviousSnapshotEntry
	for i := range rows {
		if rows[i].ScopeID == sid {
			row = &rows[i]
		}
	}
	if row == nil || row.TenantID != "t1" || row.Key != "k" || string(row.Value) != `"old"` {
		t.Fatalf("snapshot rows = %+v; want t1/%s/k = \"old\"", rows, sid)
	}
	// A previous value already there is left alone.
	if ins, err := s.SnapshotRestoreMemoryPrevious(ctx, *row); err != nil || ins {
		t.Fatalf("restore over an existing previous value = %v, %v; want left alone", ins, err)
	}
	if _, err := s.MemoryDeleteScope(ctx, "t1", store.MemoryScopeUser, sid); err != nil {
		t.Fatal(err)
	}
	if ins, err := s.SnapshotRestoreMemoryPrevious(ctx, *row); err != nil || !ins {
		t.Fatalf("restore = %v, %v; want inserted", ins, err)
	}
	got := prevValue(t, s, "t1", store.MemoryScopeUser, sid, "k")
	if string(got.Value) != `"old"` || !got.ReplacedAt.Equal(want.ReplacedAt) || !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Fatalf("restored previous = %s replaced %v updated %v; want \"old\" replaced %v updated %v",
			got.Value, got.ReplacedAt, got.UpdatedAt, want.ReplacedAt, want.UpdatedAt)
	}
}
