package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/lookup"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// TestMemoryUnits_OverlayRoundTripsAndIsHashed — authored as false, it survives
// create → lookup, a fork that does not mention it keeps it, and it changes the
// content hash.
func TestMemoryUnits_OverlayRoundTripsAndIsHashed(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"plain","overlay":{"system_prompt":"read"}}`))
	plainSHA, _ := decodeResult(t, res.Text)["content_sha256"].(string)
	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"reader","overlay":{"system_prompt":"read","memory_units":false}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	sha, _ := decodeResult(t, res.Text)["content_sha256"].(string)
	if sha == "" || sha == plainSHA {
		t.Errorf("memory_units:false did not change the content hash")
	}
	if r, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"reader","promote":true,"overlay":{"description":"x"}}`)); r.IsError {
		t.Fatalf("fork: %s", r.Text)
	}
	def, ok := lookup.Agent(context.Background(), tool.Store, tool.Cfg, "", "reader")
	if !ok || def.MemoryUnits == nil || *def.MemoryUnits {
		t.Errorf("after a fork that did not mention it, memory_units = %v", def.MemoryUnits)
	}
}

// TestMemorySearch_ReportsTheUnitThatFoundAChunk — the Memory tool renders
// matched_unit, and an agent with memory_units:false never sees one.
func TestMemorySearch_ReportsTheUnitThatFoundAChunk(t *testing.T) {
	d, _, ctx, ids := unitsDocFixture(t)
	if _, err := d.ReplaceUnits(ctx, "user", ids["install"], []DerivedUnit{{Kind: memrank.UnitQuestion, Text: "how often to reboot"}}, UnitSource{Model: "m", BodyRevision: 1}); err != nil {
		t.Fatal(err)
	}
	m := &Memory{Store: d.Store, Embedder: d.Embedder, SqlMem: d.SqlMem, MaxValueBytes: 1 << 16, DefaultQuotaBytes: 1 << 20}
	search := func(policy tools.MemoryPolicyValue) string {
		t.Helper()
		policy.AllowedScopes = []string{"user"}
		res, _ := m.Execute(tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Memory = policy }), json.RawMessage(`{"op":"search","scope":"user","query":"reboot","top_k":3}`))
		if res.IsError {
			t.Fatalf("search: %s", res.Text)
		}
		return res.Text
	}
	if out := search(tools.MemoryPolicyValue{}); !strings.Contains(out, `"matched_unit":{"kind":"question","text":"how often to reboot"}`) ||
		strings.Contains(out, `"key":"doc.unit:`) {
		t.Errorf("default search: %s", out)
	}
	off := false
	if out := search(tools.MemoryPolicyValue{Units: &off}); strings.Contains(out, "matched_unit") || strings.Contains(out, "doc.unit:") {
		t.Errorf("memory_units:false search: %s", out)
	}
}
