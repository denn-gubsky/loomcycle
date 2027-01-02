package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HW §3.5: Memory keeps one previous value per key; op=restore swaps it
// back, get previous:true reads it.

func memExec(t *testing.T, m *Memory, ctx context.Context, body string) (map[string]any, tools.Result) {
	t.Helper()
	res, err := m.Execute(ctx, json.RawMessage(body))
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	var out map[string]any
	if !res.IsError {
		_ = json.Unmarshal([]byte(res.Text), &out)
	}
	return out, res
}

func mustMem(t *testing.T, m *Memory, ctx context.Context, body string) map[string]any {
	t.Helper()
	out, res := memExec(t, m, ctx, body)
	if res.IsError {
		t.Fatalf("%s: %s", body, res.Text)
	}
	return out
}

func withRestore(ctx context.Context, scopes ...string) context.Context {
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Restore = tools.RestorePolicyValue{Scopes: scopes}
	})
}

func valueOf(out map[string]any) string {
	b, _ := json.Marshal(out["value"])
	return string(b)
}

func TestMemoryRestore_SwapsAnOverwriteBackAndCanBeUndone(t *testing.T) {
	m, ctx, cleanup := memoryFixture(t)
	defer cleanup()
	ctx = withRestore(ctx, "user")
	mustMem(t, m, ctx, `{"op":"set","scope":"user","key":"plan","value":"v1"}`)
	mustMem(t, m, ctx, `{"op":"set","scope":"user","key":"plan","value":"v2"}`)

	if got := valueOf(mustMem(t, m, ctx, `{"op":"get","scope":"user","key":"plan","previous":true}`)); got != `"v1"` {
		t.Fatalf("get previous = %s; want \"v1\"", got)
	}
	// A write answers an acknowledgement, never the value: off-run a caller
	// may hold write without read (the surfaces ask write for this op).
	out := mustMem(t, m, ctx, `{"op":"restore","scope":"user","key":"plan"}`)
	if _, has := out["value"]; has || out["restored"] != true || out["key"] != "plan" {
		t.Fatalf("restore = %v; want an acknowledgement naming the key, with no value", out)
	}
	if got := valueOf(mustMem(t, m, ctx, `{"op":"get","scope":"user","key":"plan"}`)); got != `"v1"` {
		t.Fatalf("after restore get = %s", got)
	}
	if got := valueOf(mustMem(t, m, ctx, `{"op":"get","scope":"user","key":"plan","previous":true}`)); got != `"v2"` {
		t.Fatalf("after restore previous = %s; want \"v2\" (the restore can be undone)", got)
	}
}

func TestMemoryRestore_BringsBackADeletedKey(t *testing.T) {
	m, ctx, cleanup := memoryFixture(t)
	defer cleanup()
	ctx = withRestore(ctx, "agent")
	mustMem(t, m, ctx, `{"op":"set","scope":"agent","key":"k","value":{"a":1}}`)
	mustMem(t, m, ctx, `{"op":"delete","scope":"agent","key":"k"}`)
	prev := mustMem(t, m, ctx, `{"op":"get","scope":"agent","key":"k","previous":true}`)
	if prev["deleted"] != true {
		t.Errorf("get previous after a delete = %v; want deleted: true", prev)
	}
	mustMem(t, m, ctx, `{"op":"restore","scope":"agent","key":"k"}`)
	if got := valueOf(mustMem(t, m, ctx, `{"op":"get","scope":"agent","key":"k"}`)); got != `{"a":1}` {
		t.Fatalf("restored value = %s", got)
	}
	if got := valueOf(mustMem(t, m, ctx, `{"op":"get","scope":"agent","key":"k","previous":true}`)); got != "null" {
		t.Fatalf("after restoring a delete, previous = %s; want null", got)
	}
}

func TestMemoryRestore_ARunNeedsTheGrantForThatScope(t *testing.T) {
	m, ctx, cleanup := memoryFixture(t)
	defer cleanup()
	mustMem(t, m, ctx, `{"op":"set","scope":"user","key":"k","value":"v1"}`)
	mustMem(t, m, ctx, `{"op":"set","scope":"user","key":"k","value":"v2"}`)
	for name, c := range map[string]context.Context{"no grant": ctx, "agent only": withRestore(ctx, "agent")} {
		if _, res := memExec(t, m, c, `{"op":"restore","scope":"user","key":"k"}`); !res.IsError || !strings.Contains(res.Text, "restore") {
			t.Fatalf("%s: restore = %s; want refused", name, res.Text)
		}
	}
	if got := valueOf(mustMem(t, m, ctx, `{"op":"get","scope":"user","key":"k"}`)); got != `"v2"` {
		t.Fatalf("a refused restore changed the value: %s", got)
	}
	// get previous stays a read.
	if got := valueOf(mustMem(t, m, ctx, `{"op":"get","scope":"user","key":"k","previous":true}`)); got != `"v1"` {
		t.Fatalf("get previous without the grant = %s; want \"v1\"", got)
	}
	// Off-run, the operator restores with no grant.
	mustMem(t, m, tools.WithCallerTier(ctx, tools.TierOperatorPlane), `{"op":"restore","scope":"user","key":"k"}`)
}

func TestMemoryRestore_RefusedInNoDeleteModeAndOnAReadOnlyScope(t *testing.T) {
	m, ctx, cleanup := memoryFixture(t)
	defer cleanup()
	ctx = withRestore(ctx, "user", "agent")
	mustMem(t, m, ctx, `{"op":"set","scope":"user","key":"k","value":"v1"}`)
	mustMem(t, m, ctx, `{"op":"set","scope":"user","key":"k","value":"v2"}`)
	noDelete := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.ToolModes = map[string]string{"Memory": config.ToolModeNoDelete}
	})
	if _, res := memExec(t, m, noDelete, `{"op":"restore","scope":"user","key":"k"}`); !res.IsError {
		t.Fatal("restore in no_delete mode ran; want refused, grant or not")
	}
	readOnly := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory.ReadOnlyScopes = []string{"user"}
	})
	if _, res := memExec(t, m, readOnly, `{"op":"restore","scope":"user","key":"k"}`); !res.IsError || !strings.Contains(res.Text, "read-only") {
		t.Fatalf("restore on a read-only scope = %s; want refused as read-only", res.Text)
	}
	if got := valueOf(mustMem(t, m, ctx, `{"op":"get","scope":"user","key":"k"}`)); got != `"v2"` {
		t.Fatalf("a refused restore changed the value: %s", got)
	}
}

// Document bodies follow their chunk (RFC HW §3.1): deleting one through the
// Memory tool keeps no previous value, and restore refuses the namespace.
func TestMemoryRestore_DocumentBodyKeysAreNotKept(t *testing.T) {
	m, ctx, cleanup := memoryFixture(t)
	defer cleanup()
	ctx = withRestore(ctx, "user")
	key := "doc.chunk:abc"
	if err := m.Store.MemorySet(ctx, "", store.MemoryScopeUser, "alice", key, json.RawMessage(`{"body":"x"}`), 0); err != nil {
		t.Fatal(err)
	}
	memExec(t, m, ctx, `{"op":"delete","scope":"user","key":"doc.chunk:abc"}`)
	var nf *store.ErrNotFound
	if _, err := m.Store.MemoryPreviousGet(ctx, "", store.MemoryScopeUser, "alice", key); !errors.As(err, &nf) {
		t.Fatalf("a document body kept a previous value: %v", err)
	}
	if _, res := memExec(t, m, ctx, `{"op":"restore","scope":"user","key":"doc.chunk:abc"}`); !res.IsError {
		t.Fatal("restore of a document body key ran; want refused")
	}
}

// Q8: the previous value counts against the scope's quota until swept, so an
// overwrite that keeps the old value is charged for it.
func TestMemorySet_PreviousValueCountsAgainstTheQuota(t *testing.T) {
	m, ctx, cleanup := memoryFixture(t)
	defer cleanup()
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Memory.QuotaBytes = 70 })
	v1 := `"` + strings.Repeat("a", 38) + `"`
	v2 := `"` + strings.Repeat("b", 38) + `"`
	mustMem(t, m, ctx, `{"op":"set","scope":"agent","key":"k","value":`+v1+`}`)
	if _, res := memExec(t, m, ctx, `{"op":"set","scope":"agent","key":"k","value":`+v2+`}`); !res.IsError || !strings.Contains(res.Text, "quota") {
		t.Fatalf("overwrite whose kept previous value passes the quota = %s; want refused", res.Text)
	}
	// Rewriting the stored value keeps nothing new, so it is not charged.
	mustMem(t, m, ctx, `{"op":"set","scope":"agent","key":"k","value":`+v1+`}`)
}

// Whether a set replaces a different value is the store's to say. Postgres
// keeps JSONB, so a value comes back with other spacing, key order and number
// forms than it was written with; comparing those bytes charged a rewrite of
// the stored value as an overwrite, and refused it near the quota.
func TestMemorySet_OnlyAChangedValueIsChargedAsAnOverwrite(t *testing.T) {
	text := `{"bb":"` + strings.Repeat("a", 38) + `",`
	for _, tc := range []struct {
		name          string
		first, second string
		refused       bool
	}{
		{"an object written again", text + `"a":1}`, text + `"a":1}`, false},
		{"a number the store writes another way", text + `"a":1e2}`, text + `"a":1e2}`, false},
		{"integers that differ past float64 precision", text + `"a":9007199254740992}`, text + `"a":9007199254740993}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, ctx, cleanup := memoryFixture(t)
			defer cleanup()
			// Room for the value once, not for it and a kept previous value.
			ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Memory.QuotaBytes = 90 })
			mustMem(t, m, ctx, `{"op":"set","scope":"agent","key":"k","value":`+tc.first+`}`)
			_, res := memExec(t, m, ctx, `{"op":"set","scope":"agent","key":"k","value":`+tc.second+`}`)
			if res.IsError != tc.refused || (tc.refused && !strings.Contains(res.Text, "bytes would be exceeded")) {
				t.Fatalf("second set = %s; want refused for the quota: %v", res.Text, tc.refused)
			}
		})
	}
}
