package lookup_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ---- WebhookDef resolver ----
//
// Mirrors the A2AAgentDef resolver tests (a2a_test.go). Reuses the
// a2aJSONTagsOf + assertTagSetsEqual helpers from that file (same
// lookup_test package).

type stubWebhookStore struct {
	defs map[string]store.WebhookDefRow
}

// WebhookDefGetActive ignores tenantID — these resolver tests exercise the
// precedence/equivalence logic with the shared "" tenant; per-tenant
// isolation is covered by the store contract test.
func (s *stubWebhookStore) WebhookDefGetActive(_ context.Context, _, name string) (store.WebhookDefRow, error) {
	if row, ok := s.defs[name]; ok {
		return row, nil
	}
	return store.WebhookDefRow{}, &store.ErrNotFound{Kind: "webhook_def_active", ID: name}
}

// RunByIdempotencyKey satisfies lookup.WebhookStore (RFC H Decision 10).
// The resolver tests never exercise dedup, so a constant miss suffices.
func (s *stubWebhookStore) RunByIdempotencyKey(_ context.Context, _ string) (store.Run, bool, error) {
	return store.Run{}, false, nil
}

func (s *stubWebhookStore) RunByDeliveryKeys(_ context.Context, _ []string) (store.Run, bool, error) {
	return store.Run{}, false, nil
}

// The resolver tests never deliver, so a claim is always granted.
func (s *stubWebhookStore) WebhookDeliveryClaim(_ context.Context, _ []string, _, _ time.Time) (bool, error) {
	return true, nil
}

func (s *stubWebhookStore) WebhookDeliveryRelease(_ context.Context, _ []string) error {
	return nil
}

func (s *stubWebhookStore) WebhookDeliveryClaimRun(_ context.Context, _ store.WebhookRunClaim) (store.WebhookRunClaimResult, error) {
	return store.WebhookRunClaimResult{Claimed: true, ClaimID: "c"}, nil
}

func (s *stubWebhookStore) WebhookDeliveryLinkRun(_ context.Context, _, _ string) (bool, error) {
	return true, nil
}

func (s *stubWebhookStore) WebhookDeliveryReleaseClaim(_ context.Context, _ string) error {
	return nil
}

func (s *stubWebhookStore) RunReleaseFailedDeliveryKeys(_ context.Context, _ []string) error {
	return nil
}

// ChannelPublish + MemorySet satisfy lookup.WebhookStore (WH-5b
// on_complete hooks). The resolver tests never fire hooks, so no-ops
// suffice.
func (s *stubWebhookStore) ChannelPublish(_ context.Context, _ store.ChannelMessage, _ int) (string, int, error) {
	return "", 0, nil
}

func (s *stubWebhookStore) ChannelGet(_ context.Context, _, name string) (store.ChannelRow, error) {
	return store.ChannelRow{}, &store.ErrNotFound{Kind: "channel", ID: name}
}

func (s *stubWebhookStore) MemorySet(_ context.Context, _ string, _ store.MemoryScope, _, _ string, _ json.RawMessage, _ time.Duration) error {
	return nil
}

func TestWebhook_EquivalenceYamlVsSubstrate(t *testing.T) {
	yamlHook := config.Webhook{
		Enabled:  true,
		Delivery: "spawn",
		Agent:    "intake",
		Auth: config.WebhookAuth{
			Kind:             "hmac",
			Algorithm:        "sha256",
			Header:           "X-Hub-Signature-256",
			SigningSecretEnv: "LOOMCYCLE_WH_SECRET",
			DeliveryIDHeader: "X-Delivery-ID",
		},
		RateLimit:              config.WebhookRateLimit{RequestsPerMinute: 60, Burst: 10},
		BodySizeLimitBytes:     1 << 20,
		UserCredentialsFromEnv: map[string]string{"peer-token": "LOOMCYCLE_PEER_TOKEN"},
		PayloadMapping:         map[string]string{"action": "$.action"},
		SyncResponse:           config.WebhookSyncResponse{Enabled: true, TimeoutMs: 30000},
		OnComplete: []config.ScheduledRunHook{
			{Kind: "channel.publish", Channel: "_system/webhooks"},
		},
	}

	substrateShape := lookup.SubstrateWebhookDef{
		Enabled:  yamlHook.Enabled,
		Delivery: yamlHook.Delivery,
		Agent:    yamlHook.Agent,
		Auth: lookup.SubstrateWebhookAuth{
			Kind:             "hmac",
			Algorithm:        "sha256",
			Header:           "X-Hub-Signature-256",
			SigningSecretEnv: "LOOMCYCLE_WH_SECRET",
			DeliveryIDHeader: "X-Delivery-ID",
		},
		RateLimit:              lookup.SubstrateWebhookRateLimit{RequestsPerMinute: 60, Burst: 10},
		BodySizeLimitBytes:     1 << 20,
		UserCredentialsFromEnv: map[string]string{"peer-token": "LOOMCYCLE_PEER_TOKEN"},
		PayloadMapping:         map[string]string{"action": "$.action"},
		SyncResponse:           lookup.SubstrateWebhookSyncResp{Enabled: true, TimeoutMs: 30000},
		OnComplete: []config.ScheduledRunHook{
			{Kind: "channel.publish", Channel: "_system/webhooks"},
		},
	}
	defJSON, err := json.Marshal(substrateShape)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	ss := &stubWebhookStore{
		defs: map[string]store.WebhookDefRow{
			"gh-push": {DefID: "wh_v1", Name: "gh-push", Version: 1, Definition: defJSON, CreatedAt: time.Now()},
		},
	}
	resolved, ok := lookup.Webhook(context.Background(), ss, &config.Config{}, "", "gh-push")
	if !ok {
		t.Fatal("resolver returned !ok")
	}
	if resolved.DefID != "wh_v1" {
		t.Errorf("def id = %q, want the stored version it was read from", resolved.DefID)
	}
	if !resolved.DefCreatedAt.Equal(ss.defs["gh-push"].CreatedAt) {
		t.Errorf("def created at = %v, want the stored version's", resolved.DefCreatedAt)
	}
	resolved.DefID, resolved.DefCreatedAt = "", time.Time{} // operator yaml has none
	if !reflect.DeepEqual(resolved, yamlHook) {
		t.Errorf("substrate-resolved webhook != yaml webhook:\n got %+v\nwant %+v", resolved, yamlHook)
	}
}

func TestWebhook_StaticBeforeSubstrate(t *testing.T) {
	cfg := &config.Config{
		Webhooks: map[string]config.Webhook{
			"hook": {Delivery: "spawn", Agent: "yaml-agent"},
		},
	}
	ss := &stubWebhookStore{
		defs: map[string]store.WebhookDefRow{
			"hook": {DefID: "wh_v1", Name: "hook", Definition: json.RawMessage(`{"delivery":"spawn","agent":"substrate-agent"}`)},
		},
	}
	got, ok := lookup.Webhook(context.Background(), ss, cfg, "", "hook")
	if !ok {
		t.Fatal("resolver returned !ok")
	}
	if got.Agent != "yaml-agent" {
		t.Errorf("Agent = %q, want yaml-agent (static must win)", got.Agent)
	}
}

// tenantWebhookStore keys active defs by "tenant/name", so the resolver's
// per-tier lookups are distinguishable.
type tenantWebhookStore struct {
	stubWebhookStore
	active map[string]store.WebhookDefRow
}

func (s *tenantWebhookStore) WebhookDefGetActive(_ context.Context, tenantID, name string) (store.WebhookDefRow, error) {
	if row, ok := s.active[tenantID+"/"+name]; ok {
		return row, nil
	}
	return store.WebhookDefRow{}, &store.ErrNotFound{Kind: "webhook_def_active", ID: name}
}

// The owner is the tier the def came from — never the URL tenant that asked,
// and never the def's own tenant_id (where its runs execute).
func TestResolveWebhook_OwnerIsTheTierItResolvedFrom(t *testing.T) {
	def := func(agent, execTenant string) store.WebhookDefRow {
		return store.WebhookDefRow{Definition: json.RawMessage(`{"delivery":"spawn","agent":"` + agent + `","tenant_id":"` + execTenant + `"}`)}
	}
	ss := &tenantWebhookStore{active: map[string]store.WebhookDefRow{
		"acme/own":    def("acme-agent", "globex"),
		"/shared":     def("shared-agent", ""),
		"/yaml":       def("shadowed-agent", ""),
		"globex/yaml": def("globex-agent", "globex"),
	}}
	cfg := &config.Config{Webhooks: map[string]config.Webhook{"yaml": {Delivery: "spawn", Agent: "yaml-agent"}}}

	for _, tc := range []struct {
		urlTenant, name, agent string
		want                   lookup.WebhookOwner
	}{
		{"acme", "own", "acme-agent", lookup.WebhookOwner{TenantID: "acme"}},
		{"acme", "yaml", "yaml-agent", lookup.WebhookOwner{Static: true}},
		{"made-up", "yaml", "yaml-agent", lookup.WebhookOwner{Static: true}},
		{"", "yaml", "yaml-agent", lookup.WebhookOwner{Static: true}},
		{"globex", "yaml", "globex-agent", lookup.WebhookOwner{TenantID: "globex"}},
		{"acme", "shared", "shared-agent", lookup.WebhookOwner{}},
		{"", "shared", "shared-agent", lookup.WebhookOwner{}},
	} {
		got, owner, ok := lookup.ResolveWebhook(context.Background(), ss, cfg, tc.urlTenant, tc.name)
		if !ok || got.Agent != tc.agent {
			t.Errorf("%s/%s resolved (%q, %v), want agent %q", tc.urlTenant, tc.name, got.Agent, ok, tc.agent)
			continue
		}
		if owner != tc.want {
			t.Errorf("%s/%s owner = %+v, want %+v", tc.urlTenant, tc.name, owner, tc.want)
		}
	}
}

// TestWebhook_DriftDetection pins the SubstrateWebhookDef field set
// against an explicit `want` enumeration. A field added to or removed
// from SubstrateWebhookDef without updating this map fails CI.
//
// The complementary direction (mergedWebhookDef ↔ SubstrateWebhookDef)
// lives in the builtin package (WH-2:
// TestMergedWebhookDef_DriftDetection_VsLookupSubstrate). This `want`
// map is the canonical field-set both the substrate-read shape here and
// the substrate-write `mergedWebhookDef` must match.
func TestWebhook_DriftDetection(t *testing.T) {
	want := map[string]bool{
		"enabled":                   true,
		"delivery":                  true,
		"agent":                     true,
		"channel":                   true,
		"auth":                      true,
		"rate_limit":                true,
		"body_size_limit_bytes":     true,
		"user_tier":                 true, // pins the started run's tier; a delivery never chooses it
		"user_credentials_from_env": true,
		"user_bearer":               true, // the run's bearer, a $cred: reference
		"user_credentials":          true, // RFC F fork-time parity (PR 2/2)
		"metadata":                  true, // non-secret agent metadata (PR 2/2)
		"tenant_id":                 true, // tenant the spawned run executes as (RFC N follow-up)
		"payload_mapping":           true,
		"sync_response":             true,
		"on_complete":               true,
		"provider":                  true, // a forge preset: header, auth and shape defaults
		"event_header":              true, // the header naming a delivery's event
		"events":                    true, // the only events that start anything
		"event_shapes":              true, // the paths a listed event's signed body must hold
		"filters":                   true, // conditions on the signed body every delivery must meet
		"dedup_key":                 true, // signed fields that name one event
		"dedup_ttl_seconds":         true, // how long that name is held
		"require_known_user":        true, // the mapped user_id must be an active user of the tenant
		"act_as_user":               true, // the run acts as the mapped user
		"act_as_users":              true, // the only users act_as_user accepts
		"team":                      true, // delivery=team: the team whose walk a delivery starts
		"vars":                      true, // delivery=team: the walk's variables, as JSONPaths into the body
		"document_sync":             true, // delivery=sync (RFC IC P4): the bound document or folder a delivery syncs
		"operator_key_restricted":   true, // RFC AX: captured operator-key restriction (anti-bypass)
		"isolated":                  true, // RFC BX P2b: captured isolation bit (anti-bypass)
		"acl_owner":                 true, // RFC EZ §1.5: captured owner whose ACL set binds each delivery
		"capture_disabled":          true, // server-set by a snapshot restore that stripped literal credentials
	}
	have := a2aJSONTagsOf(reflect.TypeOf(lookup.SubstrateWebhookDef{}))
	assertTagSetsEqual(t, "SubstrateWebhookDef", want, have)
}

// TestResolveWebhook_LegacyEmptyBodyTenantRunsInOwningTenant: a row a tenant
// wrote before create stamped the author's tenant into the body names no
// tenant, and the receiver reads only the body — so tenant acme's webhook ran,
// published and fired its hooks in the operator layer "". It executes in the
// tenant that owns the row — a row bootstrapped from the yaml under a tenant
// too, which a fork used to write. The shared layer's own row keeps "".
//
// Fails-before: the legacy row resolves with TenantID "".
func TestResolveWebhook_LegacyEmptyBodyTenantRunsInOwningTenant(t *testing.T) {
	body := json.RawMessage(`{"delivery":"spawn","agent":"intake"}`)
	ss := &tenantWebhookStore{active: map[string]store.WebhookDefRow{
		"acme/legacy": {TenantID: "acme", Definition: body},
		"acme/boot":   {TenantID: "acme", Definition: body, BootstrappedFromStatic: true},
		"/shared":     {Definition: body},
	}}
	for _, tc := range []struct{ tenant, name, want string }{
		{"acme", "legacy", "acme"},
		{"acme", "boot", "acme"},
		{"", "shared", ""},
	} {
		got, _, ok := lookup.ResolveWebhook(context.Background(), ss, nil, tc.tenant, tc.name)
		if !ok {
			t.Fatalf("%s/%s did not resolve", tc.tenant, tc.name)
		}
		if got.TenantID != tc.want {
			t.Errorf("%s/%s executes in %q, want %q", tc.tenant, tc.name, got.TenantID, tc.want)
		}
	}
}

// Retiring the active version takes the webhook out of service: the store
// keeps the active pointer, so the resolver is what must refuse the row.
// Un-retiring puts it back.
func TestResolveWebhook_RetiredActiveVersionDoesNotResolve(t *testing.T) {
	row := store.WebhookDefRow{Definition: json.RawMessage(`{"enabled":true,"delivery":"spawn","agent":"x"}`)}
	ss := &tenantWebhookStore{active: map[string]store.WebhookDefRow{"acme/hook": row, "/base": row}}
	setRetired := func(retired bool) {
		row.Retired = retired
		ss.active["acme/hook"], ss.active["/base"] = row, row
	}
	resolves := func(tenant, name string) bool {
		_, _, ok := lookup.ResolveWebhook(context.Background(), ss, &config.Config{}, tenant, name)
		return ok
	}

	if !resolves("acme", "hook") || !resolves("", "base") {
		t.Fatal("precondition: a live active version must resolve")
	}
	setRetired(true)
	if resolves("acme", "hook") {
		t.Error("tenant webhook whose active version is retired still resolves")
	}
	if resolves("", "base") {
		t.Error("shared webhook whose active version is retired still resolves")
	}
	setRetired(false)
	if !resolves("acme", "hook") || !resolves("", "base") {
		t.Error("un-retired webhook does not resolve again")
	}
}

// A tenant that retires its override is served by the next tier of the same
// name, exactly as if it had never overridden it (the agent plane's rule).
func TestResolveWebhook_RetiredTenantOverrideFallsThroughToNextTier(t *testing.T) {
	def := func(agent string, retired bool) store.WebhookDefRow {
		return store.WebhookDefRow{Retired: retired, Definition: json.RawMessage(`{"delivery":"spawn","agent":"` + agent + `"}`)}
	}
	ss := &tenantWebhookStore{active: map[string]store.WebhookDefRow{
		"acme/yaml":   def("acme-agent", true),
		"acme/shared": def("acme-agent", true),
		"/shared":     def("shared-agent", false),
	}}
	cfg := &config.Config{Webhooks: map[string]config.Webhook{"yaml": {Delivery: "spawn", Agent: "yaml-agent"}}}

	for _, tc := range []struct {
		name, agent string
		want        lookup.WebhookOwner
	}{
		{"yaml", "yaml-agent", lookup.WebhookOwner{Static: true}},
		{"shared", "shared-agent", lookup.WebhookOwner{}},
	} {
		got, owner, ok := lookup.ResolveWebhook(context.Background(), ss, cfg, "acme", tc.name)
		if !ok || got.Agent != tc.agent {
			t.Errorf("acme/%s resolved (%q, %v), want agent %q", tc.name, got.Agent, ok, tc.agent)
			continue
		}
		if owner != tc.want {
			t.Errorf("acme/%s owner = %+v, want %+v", tc.name, owner, tc.want)
		}
	}
}
