package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A webhook restored from a snapshot without its literal credentials comes back
// disabled, with a capture_disabled marker listing the stripped keys. These
// tests pin how a fork re-enables it: only when its OWN overlay re-supplies
// every listed key. Webhooks have no fire count, so nothing else carries over.

// plantCaptureDisabledWebhook writes a webhook def in the shape a snapshot
// restore leaves it: enabled:false, the marker, no literal values for the
// stripped keys, active. The parent already sources "telegram" from env.
func plantCaptureDisabledWebhook(t *testing.T, st store.Store, name string, stripped []string) string {
	t.Helper()
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	body, err := json.Marshal(map[string]any{
		"delivery": "spawn", "agent": "intake", "enabled": false,
		"auth":                      map[string]any{"kind": "hmac", "signing_secret_env": "LOOMCYCLE_WH_SECRET"},
		"user_credentials_from_env": map[string]string{"telegram": "LOOMCYCLE_TG"},
		"capture_disabled":          map[string]any{"stripped_credentials": stripped},
	})
	if err != nil {
		t.Fatal(err)
	}
	defID := "wh_restored_" + name
	if _, err := st.SnapshotRestoreWebhookDef(ctx, store.WebhookDefRow{
		DefID: defID, Name: name, Version: 1, Definition: body, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("plant def: %v", err)
	}
	if _, err := st.SnapshotRestoreWebhookDefActive(ctx, store.WebhookDefActiveEntry{Name: name, DefID: defID}); err != nil {
		t.Fatalf("plant active: %v", err)
	}
	return defID
}

// webhookForkResult runs a fork and returns the decoded result and new body.
func webhookForkResult(t *testing.T, tool *WebhookDef, ctx context.Context, input string) (map[string]any, mergedWebhookDef) {
	t.Helper()
	res, _ := tool.Execute(ctx, json.RawMessage(input))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	defID, _ := out["def_id"].(string)
	row, err := tool.Store.WebhookDefGet(context.Background(), defID)
	if err != nil {
		t.Fatalf("get fork %s: %v", defID, err)
	}
	var def mergedWebhookDef
	if err := json.Unmarshal(row.Definition, &def); err != nil {
		t.Fatalf("decode fork body: %v", err)
	}
	return out, def
}

// resolvedWebhook is what the receiver would see for the name.
func resolvedWebhook(t *testing.T, tool *WebhookDef, name string) config.Webhook {
	t.Helper()
	w, ok := lookup.Webhook(context.Background(), tool.Store, tool.Cfg, "", name)
	if !ok {
		t.Fatalf("webhook %q does not resolve", name)
	}
	return w
}

// Every new version of a marked def follows one rule, whichever op writes it:
// the marker keeps the keys that version itself did not supply, and the
// webhook stays disabled while one is left, whatever the overlay says. The
// answer and the receiver both see it.
func TestWebhookDefTool_OnlySupplyingEveryStrippedKeyReEnables(t *testing.T) {
	const (
		jobs  = `"user_credentials":{"jobs":"j-new"}`
		slack = `"user_credentials_from_env":{"slack":"LOOMCYCLE_SLACK"}`
		whole = `"enabled":true,"delivery":"spawn","agent":"intake","auth":{"signing_secret_env":"LOOMCYCLE_WH_SECRET"},`
	)
	fork := func(overlay string) string {
		return `{"op":"fork","name":"restored","overlay":{"enabled":true,` + overlay + `}}`
	}
	for _, tc := range []struct {
		rule     string
		stripped []string
		calls    []string
		missing  []string
	}{
		{"fork supplying all", []string{"jobs", "slack"}, []string{fork(jobs + `,` + slack)}, nil},
		{"fork supplying one of two", []string{"jobs", "slack"}, []string{fork(jobs)}, []string{"slack"}},
		{"the rest in a second fork", []string{"jobs", "slack"}, []string{fork(jobs), fork(slack)}, nil},
		// The parent already reads telegram from the environment.
		{"the parent's own env source is no supply", []string{"telegram"}, []string{fork(`"body_size_limit_bytes":4096`)}, []string{"telegram"}},
		{"create supplying all", []string{"jobs", "slack"}, []string{createInput("restored", `{`+whole+jobs+`,`+slack+`}`)}, nil},
		{"create supplying one of two", []string{"jobs", "slack"}, []string{createInput("restored", `{`+whole+jobs+`}`)}, []string{"slack"}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			tool, ctx, cleanup := webhookDefFixture(t)
			defer cleanup()
			plantCaptureDisabledWebhook(t, tool.Store, "restored", tc.stripped)
			allowEnvCredential(t, tool.Cfg, "LOOMCYCLE_SLACK")

			var out map[string]any
			for _, call := range tc.calls {
				out = mustDef(t, tool, ctx, call)
			}
			listed, present := out["disabled_until_credentials_supplied"]
			if present != (tc.missing != nil) || present && !reflect.DeepEqual(listed, []any{tc.missing[0]}) {
				t.Errorf("the answer lists %v, want %v", listed, tc.missing)
			}
			w := resolvedWebhook(t, tool, "restored")
			var missing []string
			if w.CaptureDisabled != nil {
				missing = w.CaptureDisabled.StrippedCredentials
			}
			if !slices.Equal(missing, tc.missing) || w.Enabled != (tc.missing == nil) {
				t.Errorf("the receiver sees enabled=%v missing=%v, want %v missing", w.Enabled, missing, tc.missing)
			}
		})
	}
}

// The log says a version stays disabled only when one was saved: a create or
// fork refused for something else writes no such line.
func TestWebhookDefTool_ARefusedVersionIsNotLoggedAsStayingDisabled(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	tool, ctx, cleanup := webhookDefFixture(t)
	defer cleanup()
	plantCaptureDisabledWebhook(t, tool.Store, "restored", []string{"jobs"})
	tool.MaxDescriptionBytes = 4
	call := func(op, description string) tools.Result {
		t.Helper()
		logs.Reset()
		res, err := tool.Execute(ctx, json.RawMessage(`{"op":"`+op+`","name":"restored","description":"`+description+`","overlay":{
			"delivery":"spawn","agent":"intake","auth":{"signing_secret_env":"LOOMCYCLE_WH_SECRET"}}}`))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	for _, op := range []string{"create", "fork"} {
		if res := call(op, "too long"); !res.IsError || strings.Contains(logs.String(), "stays disabled") {
			t.Errorf("%s refused=%v, logged:\n%s\nwant a refusal and no such line", op, res.IsError, logs.String())
		}
		if res := call(op, "ok"); res.IsError || !strings.Contains(logs.String(), op+" stays disabled") {
			t.Errorf("%s: %s, logged:\n%s\nwant it saved and the line written", op, res.Text, logs.String())
		}
	}
}

// V2c: an overlay can neither set nor clear the marker. It used to be ignored
// without a word; an overlay that names it is now refused, and the marker a
// restore wrote stays as it was.
func TestWebhookDefTool_OverlayCannotSetOrClearCaptureDisabled(t *testing.T) {
	tool, ctx, cleanup := webhookDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"fresh","overlay":{"enabled":true,"delivery":"spawn","agent":"a",
		"auth":{"signing_secret_env":"LOOMCYCLE_S"},"capture_disabled":{"stripped_credentials":["x"]}}}`))
	if !res.IsError || !strings.Contains(res.Text, `"capture_disabled" cannot be set`) {
		t.Fatalf("create with an overlay marker: %s, want it refused", res.Text)
	}

	plantCaptureDisabledWebhook(t, tool.Store, "restored", []string{"jobs"})
	for _, overlay := range []string{`{"enabled":true,"capture_disabled":null}`, `{"enabled":true,"capture_disabled":{"stripped_credentials":[]}}`} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"restored","overlay":`+overlay+`}`))
		if !res.IsError || !strings.Contains(res.Text, `"capture_disabled" cannot be set`) {
			t.Errorf("fork with %s: %s, want it refused", overlay, res.Text)
		}
	}
	if w := resolvedWebhook(t, tool, "restored"); w.CaptureDisabled == nil || w.Enabled {
		t.Errorf("after the refused forks: marker=%+v enabled=%v, want the marker kept and disabled", w.CaptureDisabled, w.Enabled)
	}
}

// A marked def with enabled:true in its body (a hand-edited store, say) still
// reaches the receiver marked, so the receiver's marker check is what decides.
func TestWebhookDef_MarkerSurvivesToReceiverShape(t *testing.T) {
	tool, _, cleanup := webhookDefFixture(t)
	defer cleanup()
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	body := json.RawMessage(`{"delivery":"spawn","agent":"a","enabled":true,"auth":{"signing_secret_env":"LOOMCYCLE_S"},
		"capture_disabled":{"stripped_credentials":["jobs"]}}`)
	if _, err := tool.Store.SnapshotRestoreWebhookDef(ctx, store.WebhookDefRow{DefID: "wh_m", Name: "m", Version: 1, Definition: body, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Store.SnapshotRestoreWebhookDefActive(ctx, store.WebhookDefActiveEntry{Name: "m", DefID: "wh_m"}); err != nil {
		t.Fatal(err)
	}
	w := resolvedWebhook(t, tool, "m")
	if w.CaptureDisabled == nil || !reflect.DeepEqual(w.CaptureDisabled.StrippedCredentials, []string{"jobs"}) {
		t.Errorf("config.Webhook marker = %+v, want [jobs]", w.CaptureDisabled)
	}
}

// TestMergedWebhookDef_DriftDetection_CaptureDisabledMarker pins the marker on
// all three webhook mirrors — the write shape, the substrate read shape and
// config.Webhook the receiver consumes — and its nested keys pairwise: the
// snapshot restore writes them as raw JSON, the fork reads them here, and the
// receiver reads them through config.Webhook.
func TestMergedWebhookDef_DriftDetection_CaptureDisabledMarker(t *testing.T) {
	for name, tags := range map[string]map[string]bool{
		"builtin.mergedWebhookDef":   jsonTagsOfFields(reflect.TypeOf(mergedWebhookDef{})),
		"lookup.SubstrateWebhookDef": jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateWebhookDef{})),
		"config.Webhook":             jsonTagsOfFields(reflect.TypeOf(config.Webhook{})),
	} {
		if !tags["capture_disabled"] {
			t.Errorf("%s has no capture_disabled field; a def restored without its credentials would lose its marker there", name)
		}
	}
	want := map[string]bool{"stripped_credentials": true}
	for name, tags := range map[string]map[string]bool{
		"builtin.mergedWebhookCaptureDisabled":   jsonTagsOfFields(reflect.TypeOf(mergedWebhookCaptureDisabled{})),
		"lookup.SubstrateWebhookCaptureDisabled": jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateWebhookCaptureDisabled{})),
		"config.WebhookCaptureDisabled":          jsonTagsOfFields(reflect.TypeOf(config.WebhookCaptureDisabled{})),
	} {
		if !reflect.DeepEqual(tags, want) {
			t.Errorf("%s keys = %v, want %v", name, tags, want)
		}
	}
}
