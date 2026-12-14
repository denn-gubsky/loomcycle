package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// RFC IC P4: a schedule or a webhook with `delivery: sync` syncs a bound
// document instead of starting a run.

func TestScheduleDelivery_SyncTickNeedsATargetAndNothingRunShaped(t *testing.T) {
	cfg, err := loadScheduleYAML(t, `
  mirror:
    delivery: sync
    schedule: "*/15 * * * *"
    document_sync: { scope: tenant, under_path: /kb/handbook, direction: both }
`)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if ds := cfg.ScheduledRuns["mirror"].DocumentSync; ds == nil || ds.UnderPath != "/kb/handbook" || ds.Direction != "both" {
		t.Errorf("document_sync did not load: %+v", ds)
	}
	for name, tc := range map[string]struct{ yaml, want string }{
		"no target": {`
  m:
    delivery: sync
    schedule: "0 3 * * *"
`, "requires document_sync"},
		"both targets": {`
  m:
    delivery: sync
    schedule: "0 3 * * *"
    document_sync: { scope: tenant, document_id: d1, under_path: /kb }
`, "exactly one"},
		"agent scope": {`
  m:
    delivery: sync
    schedule: "0 3 * * *"
    document_sync: { scope: agent, document_id: d1 }
`, "tenant or user"},
		"bad direction": {`
  m:
    delivery: sync
    schedule: "0 3 * * *"
    document_sync: { scope: tenant, document_id: d1, direction: sideways }
`, "pull, push or both"},
		"user scope with no user": {`
  m:
    delivery: sync
    schedule: "0 3 * * *"
    document_sync: { scope: user, document_id: d1 }
`, "requires `user_id`"},
		"agent": {`
  m:
    delivery: sync
    agent: worker
    schedule: "0 3 * * *"
    document_sync: { scope: tenant, document_id: d1 }
`, "forbids `agent`"},
		"concurrency_policy": {`
  m:
    delivery: sync
    schedule: "0 3 * * *"
    concurrency_policy: allow
    document_sync: { scope: tenant, document_id: d1 }
`, "forbids concurrency_policy"},
		"target on a run": {`
  m:
    agent: worker
    schedule: "0 3 * * *"
    document_sync: { scope: tenant, document_id: d1 }
`, "read only by delivery: sync"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadScheduleYAML(t, tc.yaml)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func loadWebhookYAMLForSync(t *testing.T, webhooks string) error {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.yaml")
	body := "defaults: { provider: anthropic, model: x }\nwebhooks:\n" + webhooks
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(p)
	return err
}

func TestWebhookDelivery_SyncTakesItsTargetFromTheDefinitionOnly(t *testing.T) {
	ok := `
  forge:
    enabled: true
    delivery: sync
    auth: { kind: hmac, signing_secret_env: LOOMCYCLE_FORGE_SECRET }
    document_sync: { scope: tenant, under_path: /kb/handbook, direction: pull }
`
	if err := loadWebhookYAMLForSync(t, ok); err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	for name, tc := range map[string]struct{ yaml, want string }{
		"payload_mapping": {`
  forge:
    enabled: true
    delivery: sync
    auth: { kind: hmac, signing_secret_env: LOOMCYCLE_FORGE_SECRET }
    payload_mapping: { user_id: "$.sender.login" }
    document_sync: { scope: tenant, document_id: d1 }
`, "payload_mapping"},
		"user scope in yaml": {`
  forge:
    enabled: true
    delivery: sync
    auth: { kind: hmac, signing_secret_env: LOOMCYCLE_FORGE_SECRET }
    document_sync: { scope: user, document_id: d1 }
`, "scope tenant only"},
		"agent": {`
  forge:
    enabled: true
    delivery: sync
    agent: worker
    auth: { kind: hmac, signing_secret_env: LOOMCYCLE_FORGE_SECRET }
    document_sync: { scope: tenant, document_id: d1 }
`, "forbids `agent`"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := loadWebhookYAMLForSync(t, tc.yaml); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}
