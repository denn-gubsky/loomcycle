package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/snapshot/migrations"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// plantOutboundWebhook stores a definition at key and promotes it.
func plantOutboundWebhook(t *testing.T, s store.Store, k store.OutboundWebhookKey, id, body string) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.OutboundWebhookDefCreate(ctx, store.OutboundWebhookDefRow{DefID: id, TenantID: k.TenantID, Scope: k.Scope,
		ScopeID: k.ScopeID, Name: k.Name, Definition: json.RawMessage(body), ContentSHA256: "sha-" + id, CreatedBy: "ops"}); err != nil {
		t.Fatal(err)
	}
	if err := s.OutboundWebhookDefSetActive(ctx, k, id, "ops"); err != nil {
		t.Fatal(err)
	}
}

const outboundBody = `{"url":"https://crm.example.com/hooks","auth":{"kind":"bearer","credential":"$cred:crm"}}`

func TestOutboundWebhookDefs_RoundTripKeepsBothLevels(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	tk := store.OutboundWebhookKey{TenantID: "acme", Scope: store.OutboundWebhookScopeTenant, Name: "crm"}
	uk := store.OutboundWebhookKey{TenantID: "acme", Scope: store.OutboundWebhookScopeUser, ScopeID: "alice", Name: "crm"}
	plantOutboundWebhook(t, src, tk, "owd_t", outboundBody)
	plantOutboundWebhook(t, src, uk, "owd_u", outboundBody)

	res := mustRestore(t, dst, mustCapture(t, src), RestoreOptions{Validators: passValidators()})
	c := res.Counts()
	if c["outbound_webhook_defs"] != 2 || c["outbound_webhook_def_active"] != 2 {
		t.Fatalf("counts %v (warnings %v)", c, res.Warnings)
	}
	ctx := context.Background()
	for user, want := range map[string]string{"alice": "owd_u", "bob": "owd_t"} {
		got, err := dst.OutboundWebhookDefResolve(ctx, "acme", user, "crm")
		if err != nil || got.DefID != want || string(got.Definition) != outboundBody || got.CreatedBy != "ops" {
			t.Errorf("resolve for %s after restore: %+v, %v; want %s", user, got, err, want)
		}
	}
	again := mustRestore(t, dst, mustCapture(t, src), RestoreOptions{Validators: passValidators()})
	if c := again.Counts(); c["outbound_webhook_defs"] != 0 || c["outbound_webhook_def_active"] != 0 {
		t.Errorf("a repeated restore inserted %v", c)
	}
}

// A definition names a URL the target will send to, so with no validator
// wired none is restored, and neither is its pointer.
func TestOutboundWebhookDefs_RestoreWithoutValidatorRestoresNone(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	plantOutboundWebhook(t, src, store.OutboundWebhookKey{TenantID: "acme", Scope: store.OutboundWebhookScopeTenant, Name: "crm"}, "owd_t", outboundBody)

	v := passValidators()
	delete(v, migrations.SectionOutboundWebhookDefs)
	res := mustRestore(t, dst, mustCapture(t, src), RestoreOptions{Validators: v})
	if c := res.Counts(); c["outbound_webhook_defs"] != 0 || c["outbound_webhook_def_active"] != 0 || c["outbound_webhook_defs_refused"] != 1 {
		t.Fatalf("counts %v", c)
	}
	if !warningWith(res.Warnings, "outbound_webhook_def acme/crm", "no outbound_webhook_defs validator") {
		t.Errorf("warnings %v", res.Warnings)
	}
	if _, err := dst.OutboundWebhookDefResolve(context.Background(), "acme", "", "crm"); err == nil {
		t.Error("an unvalidated definition resolves on the target")
	}
}

// The injected validator sees each body and its refusal keeps the row out;
// a row with a broken level or a non-object body never reaches it.
func TestOutboundWebhookDefs_RestoreRefusesWhatTheChecksRefuse(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	dst, dstClose := newTestStore(t)
	defer dstClose()
	plantOutboundWebhook(t, src, store.OutboundWebhookKey{TenantID: "acme", Scope: store.OutboundWebhookScopeTenant, Name: "good"}, "owd_g", outboundBody)
	plantOutboundWebhook(t, src, store.OutboundWebhookKey{TenantID: "acme", Scope: store.OutboundWebhookScopeTenant, Name: "plain"},
		"owd_p", `{"url":"http://crm.example.com"}`)
	raw := mustCapture(t, src)
	// A hand-edited envelope: one row at a user level with no user, one with
	// a body that is not an object.
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	sec := env["sections"].(map[string]any)["outbound_webhook_defs"].(map[string]any)
	entries := sec["entries"].([]any)
	broken := map[string]any{}
	for k, v := range entries[0].(map[string]any) {
		broken[k] = v
	}
	broken["def_id"], broken["name"], broken["scope"] = "owd_x", "nouser", "user"
	array := map[string]any{}
	for k, v := range entries[0].(map[string]any) {
		array[k] = v
	}
	array["def_id"], array["name"], array["definition"] = "owd_y", "array", []any{1}
	sec["entries"] = append(entries, broken, array)
	edited, _ := json.Marshal(env)
	raw = []byte(restampSectionChecksum(t, string(edited)))

	seen := 0
	v := passValidators()
	v[migrations.SectionOutboundWebhookDefs] = func(body json.RawMessage) error {
		seen++
		if strings.Contains(string(body), "http://") {
			return errors.New("url must be https")
		}
		return nil
	}
	res := mustRestore(t, dst, raw, RestoreOptions{Validators: v})
	c := res.Counts()
	if c["outbound_webhook_defs"] != 1 || c["outbound_webhook_def_active"] != 1 || c["outbound_webhook_defs_refused"] != 3 {
		t.Fatalf("counts %v (warnings %v)", c, res.Warnings)
	}
	if seen != 2 {
		t.Errorf("the validator saw %d bodies, want 2 (the malformed rows stop before it)", seen)
	}
	if !warningWith(res.Warnings, "acme/plain", "url must be https") || !warningWith(res.Warnings, "acme/nouser", "scope_id") ||
		!warningWith(res.Warnings, "acme/array", "not a JSON object") {
		t.Errorf("warnings %v", res.Warnings)
	}
}

// A host that never stored one captures no outbound webhook section, so its
// snapshots read as they did before.
func TestOutboundWebhookDefs_NoDefinitionsNoSection(t *testing.T) {
	src, srcClose := newTestStore(t)
	defer srcClose()
	if raw := string(mustCapture(t, src)); strings.Contains(raw, "outbound_webhook_def") {
		t.Error("an empty host captured an outbound webhook section")
	}
}
