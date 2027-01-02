package builtin

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// memoryFixture builds a Memory tool backed by a SQLite store and
// returns a ctx pre-populated with a sensible run identity. Tests
// override per-call ctx values (policy, agent name, user_id) when
// they want to exercise specific gates.
func memoryFixture(t *testing.T) (*Memory, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	tool := &Memory{
		Store:             s,
		MaxValueBytes:     65536,
		DefaultQuotaBytes: 1 << 20,
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "qa-agent")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "alice", AgentID: "a_test"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{
			AllowedScopes: []string{"agent", "user"},
			QuotaBytes:    0,
		}
	})
	return tool, ctx, func() { _ = s.Close() }
}

// memCaller is a run's context: its agent name, user and tenant (each may be
// empty) and the memory scopes it may use.
func memCaller(agent, user, tenant string, scopes ...string) context.Context {
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	if agent != "" {
		ctx = tools.WithAgentName(ctx, agent)
	}
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: user, TenantID: tenant})
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: scopes}
	})
}

// A user's key is theirs in their tenant: the same key of another user, or of
// the same user in another tenant, is another entry, and one never written
// reads as not there. RFC BL: every op used to key tenant "".
func TestMemory_UserScopeIsPerTenantAndUser(t *testing.T) {
	tool, _, cleanup := memoryFixture(t)
	defer cleanup()
	writers := map[string]context.Context{
		"alice in tenant-a": memCaller("qa-agent", "alice", "tenant-a", "user"),
		"alice in tenant-b": memCaller("qa-agent", "alice", "tenant-b", "user"),
		"bob in tenant-a":   memCaller("qa-agent", "bob", "tenant-a", "user"),
	}
	for who, ctx := range writers {
		mustDef(t, tool, ctx, `{"op":"set","scope":"user","key":"voice","value":{"who":"`+who+`"}}`)
	}
	mustDef(t, tool, writers["alice in tenant-a"], `{"op":"set","scope":"user","key":"a-only","value":1}`)
	for who, ctx := range writers {
		if got := atPath(mustDef(t, tool, ctx, `{"op":"get","scope":"user","key":"voice"}`), "value.who"); got != who {
			t.Errorf("%s reads the value of %v", who, got)
		}
		if got := mustDef(t, tool, ctx, `{"op":"get","scope":"user","key":"a-only"}`)["value"]; (got != nil) != (who == "alice in tenant-a") {
			t.Errorf("%s reads alice's own key in tenant-a as %v", who, got)
		}
	}
}

// Which scope a run may use, for every kind of op.
func TestMemory_ScopeRefusals(t *testing.T) {
	tool, _, cleanup := memoryFixture(t)
	defer cleanup()
	const get = `{"op":"get","scope":"agent","key":"x"}`
	for _, tc := range []struct {
		rule     string
		ctx      context.Context
		call     string
		mentions string
	}{
		// Memory is among the agent's tools, but nobody configured a scope.
		{"no memory_scopes", memCaller("qa-agent", "alice", ""), get, "no memory_scopes configured"},
		{"agent scope without an agent name", memCaller("", "alice", "", "agent"), get, "no agent name on the run context"},
		{"user scope without a user", memCaller("qa-agent", "", "", "user"), `{"op":"get","scope":"user","key":"x"}`, "requires a user_id"},
		{"set outside the scopes", memCaller("qa-agent", "alice", "", "agent"), `{"op":"set","scope":"user","key":"k","value":1}`, `"user" not in this agent's memory_scopes`},
		{"merge outside the scopes", memCaller("qa-agent", "alice", "", "agent"), `{"op":"merge","scope":"user","key":"k","value":{"x":1}}`, `"user" not in this agent's memory_scopes`},
		{"append_dedupe outside the scopes", memCaller("qa-agent", "alice", "", "agent"), `{"op":"append_dedupe","scope":"user","key":"k","value":1}`, `"user" not in this agent's memory_scopes`},
		{"bounded_list outside the scopes", memCaller("qa-agent", "alice", "", "agent"), `{"op":"bounded_list","scope":"user","key":"k","value":1,"limit":5}`, `"user" not in this agent's memory_scopes`},

		// The help index (RFC BL P1) lives in the reserved __help__ namespace
		// of the global scope, which no wire path may reach: not by the policy
		// a run has, and not when a wrong policy lists the scope.
		{"the global scope", memCaller("qa-agent", "alice", "", "agent", "user"), `{"op":"get","scope":"global","key":"__help__"}`, `"global" not in this agent's memory_scopes`},
		{"the global scope when a policy lists it", memCaller("qa-agent", "alice", "", "agent", "user", "global"), `{"op":"get","scope":"global","key":"__help__"}`, `unknown scope "global"`},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			wantRefused(t, execDef(t, tool, tc.ctx, tc.call), tc.call, tc.mentions)
		})
	}
}

// What a series of ops answers last, and what is stored after it. The value is
// compared as JSON: Postgres does not keep the order of an object's fields.
func TestMemoryTool_WhatIsStored(t *testing.T) {
	const obj = `,"scope":"user","key":"k","value":`
	for _, tc := range []struct {
		rule   string
		calls  []string
		says   map[string]any // in the last answer
		stored string
	}{
		{"nothing was written", nil, nil, `null`},
		{"set", []string{`{"op":"set"` + obj + `{"style":"concise"}}`}, nil, `{"style":"concise"}`},
		{"delete", []string{`{"op":"set"` + obj + `1}`, `{"op":"delete","scope":"user","key":"k"}`}, map[string]any{"deleted": true}, `null`},

		{"incr starts at one", []string{`{"op":"incr","scope":"user","key":"k"}`}, map[string]any{"value": float64(1)}, `1`},
		{"incr adds one, or the delta", []string{`{"op":"incr","scope":"user","key":"k"}`, `{"op":"incr","scope":"user","key":"k"}`, `{"op":"incr","scope":"user","key":"k","delta":5}`},
			map[string]any{"value": float64(7)}, `7`},

		{"merge into nothing", []string{`{"op":"merge"` + obj + `{"name":"Alice"}}`}, nil, `{"name":"Alice"}`},
		{"merge overlays fields and replaces arrays", []string{`{"op":"merge"` + obj + `{"name":"Alice","likes":["rock"]}}`, `{"op":"merge"` + obj + `{"likes":["jazz"],"age":30}}`},
			nil, `{"name":"Alice","likes":["jazz"],"age":30}`},
		{"merge goes into nested objects", []string{`{"op":"merge"` + obj + `{"a":{"x":1}}}`, `{"op":"merge"` + obj + `{"a":{"y":2}}}`},
			nil, `{"a":{"x":1,"y":2}}`},

		{"append_dedupe adds a new item", []string{`{"op":"append_dedupe"` + obj + `"article-42"}`}, map[string]any{"appended": true}, `["article-42"]`},
		{"append_dedupe skips an item it holds", []string{`{"op":"append_dedupe"` + obj + `"article-42"}`, `{"op":"append_dedupe"` + obj + `"article-42"}`},
			map[string]any{"appended": false}, `["article-42"]`},
		{"append_dedupe ignores the order of fields", []string{`{"op":"append_dedupe"` + obj + `{"a":1,"b":2}}`, `{"op":"append_dedupe"` + obj + `{"b":2,"a":1}}`},
			map[string]any{"appended": false}, `[{"a":1,"b":2}]`},

		{"bounded_list keeps the order under its limit", []string{`{"op":"bounded_list","limit":3` + obj + `"a"}`, `{"op":"bounded_list","limit":3` + obj + `"b"}`, `{"op":"bounded_list","limit":3` + obj + `"c"}`},
			map[string]any{"dropped": float64(0)}, `["a","b","c"]`},
		{"bounded_list drops the oldest over its limit", []string{`{"op":"set"` + obj + `["a","b","c"]}`, `{"op":"bounded_list","limit":3` + obj + `"d"}`},
			map[string]any{"dropped": float64(1)}, `["b","c","d"]`},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			tool, ctx, cleanup := memoryFixture(t)
			defer cleanup()
			var last map[string]any
			for _, call := range tc.calls {
				last = mustDef(t, tool, ctx, call)
			}
			for key, want := range tc.says {
				if last[key] != want {
					t.Errorf("the last answer's %s = %v, want %v", key, last[key], want)
				}
			}
			var want any
			must(t, json.Unmarshal([]byte(tc.stored), &want))
			if got := mustDef(t, tool, ctx, `{"op":"get","scope":"user","key":"k"}`)["value"]; !reflect.DeepEqual(got, want) {
				t.Errorf("stored %v, want %s", got, tc.stored)
			}
		})
	}
}

func TestMemoryTool_ListPrefix(t *testing.T) {
	tool, ctx, cleanup := memoryFixture(t)
	defer cleanup()
	for _, k := range []string{"events/1", "events/2", "prefs/x"} {
		mustDef(t, tool, ctx, `{"op":"set","scope":"agent","key":"`+k+`","value":1}`)
	}
	wantInText(t, execDef(t, tool, ctx, `{"op":"list","scope":"agent","prefix":"events/"}`),
		[]string{`"events/1"`, `"events/2"`}, []string{`"prefs/x"`})
}

func TestMemoryTool_Refusals(t *testing.T) {
	tool, ctx, cleanup := memoryFixture(t)
	defer cleanup()
	tool.MaxValueBytes = 64
	mustDef(t, tool, ctx, `{"op":"set","scope":"agent","key":"object","value":{"hello":"world"}}`)
	mustDef(t, tool, ctx, `{"op":"set","scope":"agent","key":"number","value":42}`)
	wantCallsRefused(t, tool, ctx, []refusedCall{
		{"an unknown op", `{"op":"clear","scope":"agent"}`, `unknown op "clear"`},
		{"a value over the size limit", `{"op":"set","scope":"agent","key":"k","value":"` + strings.Repeat("a", 100) + `"}`, "exceeds max 64 bytes"},
		{"incr of an object", `{"op":"incr","scope":"agent","key":"object"}`, "not a JSON number"},

		// Replacing the value in silence would surprise the agent.
		{"merge into a number", `{"op":"merge","scope":"agent","key":"number","value":{"x":1}}`, "existing value is not a JSON object"},
		{"merge of an array", `{"op":"merge","scope":"agent","key":"k","value":[1,2,3]}`, "value must be a JSON object"},
		{"append_dedupe to an object", `{"op":"append_dedupe","scope":"agent","key":"object","value":"x"}`, "existing value is not a JSON array"},
		{"bounded_list to an object", `{"op":"bounded_list","scope":"agent","key":"object","value":"x","limit":5}`, "existing value is not a JSON array"},
		{"bounded_list with a limit of zero", `{"op":"bounded_list","scope":"agent","key":"k","value":"x","limit":0}`, "limit must be >= 1"},
		{"bounded_list with a limit over the most", `{"op":"bounded_list","scope":"agent","key":"k","value":"x","limit":20000}`, "limit must be <= 10000"},

		{"merge without a value", `{"op":"merge","scope":"agent","key":"k"}`, "merge: missing required field: value"},
		{"append_dedupe without a value", `{"op":"append_dedupe","scope":"agent","key":"k"}`, "append_dedupe: missing required field: value"},
		{"bounded_list without a value", `{"op":"bounded_list","scope":"agent","key":"k","limit":5}`, "bounded_list: missing required field: value"},
	})
	wantCallsRefused(t, &Memory{}, context.Background(), []refusedCall{
		{"no store", `{"op":"get","scope":"agent","key":"x"}`, "not configured"},
	})
}

func TestMemoryTool_QuotaEnforcement(t *testing.T) {
	tool, ctx, cleanup := memoryFixture(t)
	defer cleanup()
	// Room for one of the values, not for two.
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"agent"}, QuotaBytes: 64}
	})
	value := strings.Repeat("a", 30)
	mustDef(t, tool, ctx, `{"op":"set","scope":"agent","key":"k1","value":"`+value+`"}`)
	wantRefused(t, execDef(t, tool, ctx, `{"op":"set","scope":"agent","key":"k2","value":"`+value+`"}`), "the second value", "quota")
}

// Compile-time guard: every store the test fixture uses satisfies
// store.Store. (Just a smoke check; the SQLite adapter is well-tested
// already.)
var _ store.Store = (teststore.Store)(nil)

// mustMarshal is a tiny helper for building input JSON in tests.
func mustMarshal(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
