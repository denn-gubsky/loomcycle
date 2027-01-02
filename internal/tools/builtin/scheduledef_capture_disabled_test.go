package builtin

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// A schedule restored from a snapshot without its literal credentials comes
// back disabled, with a capture_disabled marker listing the stripped keys and
// the fire count it had spent. These tests pin how a fork re-enables it: only
// by re-supplying every listed key, and never with its max_fires budget back.

// plantCaptureDisabled writes a def in the shape a snapshot restore leaves it:
// enabled:false, the marker, no literal values for the stripped keys, active,
// with a run state that has already spent fireCount fires.
func plantCaptureDisabled(t *testing.T, st store.Store, name string, stripped []string, fireCount int) string {
	t.Helper()
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	body, err := json.Marshal(map[string]any{
		"agent": "job-search-batch", "schedule": "0 6 * * *", "max_fires": 5, "enabled": false,
		"user_credentials_from_env": map[string]string{"telegram": "LOOMCYCLE_TG"},
		"capture_disabled":          map[string]any{"stripped_credentials": stripped},
	})
	if err != nil {
		t.Fatal(err)
	}
	defID := "sd_restored_" + name
	if _, err := st.SnapshotRestoreScheduleDef(ctx, store.ScheduleDefRow{
		DefID: defID, Name: name, Version: 1, Definition: body, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("plant def: %v", err)
	}
	if _, err := st.SnapshotRestoreScheduleDefActive(ctx, store.ScheduleDefActiveEntry{Name: name, DefID: defID}); err != nil {
		t.Fatalf("plant active: %v", err)
	}
	if _, err := st.SnapshotRestoreScheduleRunState(ctx, store.ScheduleRunStateRow{
		DefID: defID, NextRunAt: time.Now().Add(time.Hour), FireCount: fireCount,
	}); err != nil {
		t.Fatalf("plant run state: %v", err)
	}
	return defID
}

// forkResult runs a fork and returns the new def's decoded body and fire count.
func forkResult(t *testing.T, tool *ScheduleDef, ctx context.Context, input string) (string, mergedScheduleDef, int) {
	t.Helper()
	res, _ := tool.Execute(ctx, json.RawMessage(input))
	if res.IsError {
		t.Fatalf("fork: %s", res.Text)
	}
	defID, _ := decodeResult(t, res.Text)["def_id"].(string)
	row, err := tool.Store.ScheduleDefGet(context.Background(), defID)
	if err != nil {
		t.Fatalf("get fork %s: %v", defID, err)
	}
	var def mergedScheduleDef
	if err := json.Unmarshal(row.Definition, &def); err != nil {
		t.Fatalf("decode fork body: %v", err)
	}
	st, err := tool.Store.ScheduleRunStateGet(context.Background(), defID)
	if err != nil {
		t.Fatalf("fork %s has no run state: %v", defID, err)
	}
	return defID, def, st.FireCount
}

func enabledOf(d mergedScheduleDef) bool { return d.Enabled == nil || *d.Enabled }

// Every new version of a marked def follows one rule, whichever op writes it:
// the marker keeps the keys that version itself did not supply, the schedule
// stays disabled while one is left, whatever the overlay says, and the spent
// fires carry over, so re-enabling never hands back the max_fires budget.
func TestScheduleDefTool_OnlySupplyingEveryStrippedKeyReEnables(t *testing.T) {
	const (
		jobs  = `"user_credentials":{"jobs":"j-new"}`
		slack = `"user_credentials_from_env":{"slack":"LOOMCYCLE_SLACK"}`
		whole = `"agent":"job-search-batch","schedule":"0 6 * * *","max_fires":5,"enabled":true,`
	)
	fork := func(overlay string) string { return `{"op":"fork","name":"digest","overlay":{` + overlay + `}}` }
	for _, tc := range []struct {
		rule     string
		stripped []string
		call     string
		missing  []string
	}{
		{"fork supplying all", []string{"jobs", "slack"}, fork(`"enabled":true,` + jobs + `,` + slack), nil},
		{"fork supplying one of two", []string{"jobs", "slack"}, fork(`"enabled":true,` + jobs), []string{"slack"}},
		// The parent reads telegram from the environment, but was authored
		// to fire with the literal.
		{"the parent's own env source is no supply", []string{"telegram"}, fork(`"enabled":true`), []string{"telegram"}},
		{"an overlay cannot clear the marker", []string{"jobs"}, fork(`"enabled":true,"capture_disabled":{"stripped_credentials":[]}`), []string{"jobs"}},
		{"create supplying all", []string{"jobs", "slack"}, createInput("digest", `{`+whole+jobs+`,`+slack+`}`), nil},
		{"create supplying one of two", []string{"jobs", "slack"}, createInput("digest", `{`+whole+jobs+`}`), []string{"slack"}},
		{"a hook edit supplies nothing", []string{"jobs"}, `{"op":"add_hook","def_id":"sd_restored_digest","hook":{"kind":"memory.set","scope":"user","key":"k"}}`, []string{"jobs"}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			tool, ctx, cleanup := scheduleDefFixture(t)
			defer cleanup()
			plantCaptureDisabled(t, tool.Store, "digest", tc.stripped, 3)
			allowEnvCredential(t, tool.Cfg, "LOOMCYCLE_SLACK")

			_, def, count := forkResult(t, tool, ctx, tc.call)
			var missing []string
			if def.CaptureDisabled != nil {
				missing = def.CaptureDisabled.StrippedCredentials
			}
			if !slices.Equal(missing, tc.missing) {
				t.Errorf("marker lists %v, want %v", missing, tc.missing)
			}
			if enabledOf(def) != (tc.missing == nil) {
				t.Errorf("enabled = %v with %v missing", enabledOf(def), tc.missing)
			}
			if count != 3 {
				t.Errorf("fire_count = %d, want the 3 already spent", count)
			}
		})
	}
}

// What one fork supplied is kept for the next, which supplies the rest.
func TestScheduleDefTool_StrippedKeysMayBeSuppliedInTwoForks(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	plantCaptureDisabled(t, tool.Store, "digest", []string{"jobs", "slack"}, 3)

	forkResult(t, tool, ctx, `{"op":"fork","name":"digest","overlay":{"enabled":true,"user_credentials":{"jobs":"j-new"}}}`)
	_, def, count := forkResult(t, tool, ctx, `{"op":"fork","name":"digest","overlay":{"enabled":true,"user_credentials":{"slack":"s-new"}}}`)
	if def.CaptureDisabled != nil || !enabledOf(def) || count != 3 {
		t.Errorf("second fork: marker %+v enabled %v fire_count %d, want cleared, enabled, 3", def.CaptureDisabled, enabledOf(def), count)
	}
	if def.UserCredentials["jobs"] != "j-new" || def.UserCredentials["slack"] != "s-new" {
		t.Errorf("credentials = %v, want both supplied values", def.UserCredentials)
	}
}

// The marker and the spent fires are the server's: a create on a free name
// gets neither, also when its overlay names the marker.
func TestScheduleDefTool_CreateOnAFreeNameStartsUnmarkedAtZero(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	_, def, count := forkResult(t, tool, ctx, createInput("fresh", `{"agent":"job-search-batch","schedule":"0 6 * * *","capture_disabled":{"stripped_credentials":["x"]}}`))
	if def.CaptureDisabled != nil || count != 0 {
		t.Errorf("marker %+v fire_count %d, want none and 0", def.CaptureDisabled, count)
	}
}

// An ordinary fork of an unmarked def — a per-user fork of a template —
// starts at zero, as it always has.
func TestScheduleDefTool_OrdinaryForkStartsAtZero(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"plain","overlay":{"agent":"job-search-batch","schedule":"0 6 * * *","max_fires":5}}`))
	if res.IsError {
		t.Fatalf("create: %s", res.Text)
	}
	parentID, _ := decodeResult(t, res.Text)["def_id"].(string)
	for i := 0; i < 3; i++ {
		if err := tool.Store.ScheduleRunStateRecordResult(context.Background(), store.ScheduleRunResult{
			DefID: parentID, LastStatus: "completed", LastRunAt: time.Now(), CountAsFire: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	_, _, count := forkResult(t, tool, ctx, `{"op":"fork","name":"plain","overlay":{"user_id":"bob"}}`)
	if count != 0 {
		t.Errorf("ordinary fork fire_count = %d, want 0", count)
	}
}

// V2b end to end: a schedule with a literal credential is captured, restored
// onto another store, and re-enabled there by a fork that re-supplies the key.
// The fork starts at the source's count, fires, and is disabled no more.
func TestScheduleDefTool_SnapshotRestoredDefReEnabledByForkKeepsCount(t *testing.T) {
	src, err := teststore.Open(t, filepath.Join(t.TempDir(), "src.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	bg := context.Background()
	body := json.RawMessage(`{"agent":"job-search-batch","schedule":"0 6 * * *","max_fires":5,"enabled":true,"user_credentials":{"jobs":"literal-jobs-token"}}`)
	if _, err := src.ScheduleDefCreate(bg, store.ScheduleDefRow{DefID: "sd_src", Name: "digest", Definition: body}); err != nil {
		t.Fatal(err)
	}
	if err := src.ScheduleDefSetActive(bg, "", "digest", "sd_src", "t", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := src.ScheduleRunStateSeed(bg, "sd_src", time.Now()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := src.ScheduleRunStateRecordResult(bg, store.ScheduleRunResult{
			DefID: "sd_src", LastStatus: "completed", LastRunAt: time.Now(), CountAsFire: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	_, raw, err := snapshot.Capture(bg, src, snapshot.CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}

	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	if _, err := snapshot.Restore(bg, tool.Store, raw, snapshot.RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	_, def, count := forkResult(t, tool, ctx, `{"op":"fork","name":"digest","overlay":{"enabled":true,"user_credentials":{"jobs":"new-jobs-token"}}}`)
	if def.CaptureDisabled != nil || !enabledOf(def) {
		t.Errorf("re-enabling fork: marker %+v enabled %v, want cleared and enabled", def.CaptureDisabled, enabledOf(def))
	}
	if count != 3 {
		t.Errorf("re-enabling fork fire_count = %d, want 3 — 2 of max_fires 5 left", count)
	}
}

// A fork of a marked def that is NOT promoted still gets its run state with
// the inherited count, so no later seed can start it at zero.
func TestScheduleDefTool_UnpromotedForkOfCaptureDisabledDefStillCarriesCount(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	plantCaptureDisabled(t, tool.Store, "digest", []string{"jobs"}, 2)

	forkID, _, count := forkResult(t, tool, ctx, `{"op":"fork","name":"digest","promote":false,"overlay":{"enabled":true,"user_credentials":{"jobs":"j"}}}`)
	if count != 2 {
		t.Errorf("unpromoted fork fire_count = %d, want 2", count)
	}
	// A run-now style seed afterwards keeps the carried count.
	if err := tool.Store.ScheduleRunStateSeed(context.Background(), forkID, time.Now()); err != nil {
		t.Fatal(err)
	}
	st, err := tool.Store.ScheduleRunStateGet(context.Background(), forkID)
	if err != nil || st.FireCount != 2 {
		t.Errorf("after a later seed fire_count = %d (err %v), want 2", st.FireCount, err)
	}
}
