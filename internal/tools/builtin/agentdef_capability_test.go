package builtin

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/agents"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// TestUnhashedCapabilityTags_CoversEveryUnhashedOverlayField pins the dedup
// probe's field list to exactly (mergedDef ∖ agents.AgentContent). Without this
// the next field added to the overlay but left out of the hash silently
// reopens the collision the two tests above regress.
func TestUnhashedCapabilityTags_CoversEveryUnhashedOverlayField(t *testing.T) {
	mergedTags := jsonTagsOfFields(reflect.TypeOf(mergedDef{}))
	hashedTags := jsonTagsOfFields(reflect.TypeOf(agents.AgentContent{}))

	want := map[string]bool{}
	for tag := range mergedTags {
		if !hashedTags[tag] {
			want[tag] = true
		}
	}
	got := map[string]bool{}
	for _, tag := range unhashedCapabilityTags {
		got[tag] = true
	}
	for tag := range want {
		if !got[tag] {
			t.Errorf("mergedDef field %q is NOT in the content hash and NOT compared by the dedup probe — a create changing only it would dedup and silently hand back the old definition. Add it to unhashedCapabilityTags (or hash it).", tag)
		}
	}
	for tag := range got {
		if !want[tag] {
			t.Errorf("unhashedCapabilityTags lists %q, but that field IS in the content hash (or is not on mergedDef) — comparing it is redundant; remove it", tag)
		}
	}
}

// TestMergedDef_CoversEveryConfigAgentDefField is the guard against the
// capability-gate class of bug, which has now recurred twice.
//
// The overlay (mergedDef) is what an `AgentDef create` / `fork` persists and
// what `bootstrapped_from_static` snapshots. A gate declared on
// config.AgentDef but ABSENT here does not fail loudly — it is silently
// dropped at persist, and the agent comes back DEFAULT-DENY on reload. F40
// was that bug for the *_def_scopes gates; v1.34.0 was that bug again for
// sql_scopes / history_scope / volumes / sql_quota_bytes, where a forked
// consolidator died on:
//
//	history: no history_scope policy (default-deny); grant history_scope: [self]
//
// So: every yaml field on config.AgentDef must have a matching json tag on
// mergedDef, or appear in `exempt` with a reason. Adding a field to `exempt`
// is the conscious decision this test exists to force — do it only when the
// field genuinely must not round-trip through the substrate.
func TestMergedDef_CoversEveryConfigAgentDefField(t *testing.T) {
	exempt := map[string]string{
		// Resolved into SystemPrompt at config-load; it is a path on the
		// operator's host, meaningless (and unreadable) on another deployment,
		// so it must never be persisted into a substrate definition.
		"system_prompt_file": "config-load-time only — resolved into system_prompt",
		// A REMOVED-field tombstone (see config.AgentDef.SkillDefScopes): skill
		// authoring is governed by the unified `skills:` pattern allowlist now,
		// not a def-scope gate. Persisting it would resurrect a dead gate.
		"skill_def_scopes": "removed-field tombstone; superseded by the skills: allowlist",
		// A config-load-time NORMALIZER, not a runtime gate: addContextToolDefaults
		// reads it once to decide whether to append "Context" to Tools, and nothing
		// reads it afterwards. A substrate def carries an explicit Tools list, so
		// the decision is already baked into the field that does round-trip.
		"disable_context": "load-time normalizer — its effect is already baked into tools",
	}

	// Fields that DO round-trip but under a different tag name on the substrate
	// side. Deliberate renames, not drift — listed so the test can't be quieted
	// by accident.
	alias := map[string]string{
		"code": "code_body", // config yaml `code:` persists as `code_body`
	}

	mergedTags := jsonTagsOfFields(reflect.TypeOf(mergedDef{}))
	for _, tag := range yamlTagsOfFields(reflect.TypeOf(config.AgentDef{})) {
		if _, ok := exempt[tag]; ok {
			continue
		}
		if a, ok := alias[tag]; ok {
			tag = a
		}
		if !mergedTags[tag] {
			t.Errorf("config.AgentDef declares %q but builtin.mergedDef has no matching json tag — a fork/bootstrap of an agent using it is born default-deny.\n"+
				"Either thread it through mergedDef (struct + applyOverlay + staticToMergedDef, and lookup.SubstrateDef + ToConfigDef on the read side) "+
				"OR add %q to this test's exempt map with the reason it must not round-trip.", tag, tag)
		}
	}
}

// yamlTagsOfFields walks a struct's exported fields and returns the yaml tag
// names (the part before any ","). Fields tagged `yaml:"-"` are skipped: they
// are derived, not operator-declared, so they are not part of the surface this
// test guards.
func yamlTagsOfFields(t reflect.Type) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("yaml")
		if tag == "" || tag == "-" {
			continue
		}
		if j := indexByte(tag, ','); j >= 0 {
			tag = tag[:j]
		}
		if tag == "" || tag == "-" {
			continue
		}
		out = append(out, tag)
	}
	return out
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

// TestUnhashedCapabilityFieldsMatch_IgnoresJSONBSpacingAndKeyOrder is the
// regression for the Postgres dedup miss: jsonb hands a stored definition back
// re-spaced and with object keys re-ordered, and the probe compared the
// capability fields byte for byte, so an unchanged re-create never matched the
// active row and minted a new identical version on every call.
func TestUnhashedCapabilityFieldsMatch_IgnoresJSONBSpacingAndKeyOrder(t *testing.T) {
	spawn := config.SpawnList{"reader", "writer"}
	incoming := mergedDef{
		GitRemote:         []string{"origin"},
		Workspace:         &config.AgentWorkspace{Ops: []string{"read", "write"}, Open: true, Share: true},
		Spawn:             &spawn,
		RunTimeoutSeconds: 30,
	}
	// As Postgres returns it: ", " and ": " separators, the workspace keys in
	// another order than the struct writes them.
	const asJSONB = `{"spawn": ["reader", "writer"], "workspace": {"share": true, "open": true, "ops": ["read", "write"]}, "git_remote": ["origin"], "run_timeout_seconds": 30}`
	if !unhashedCapabilityFieldsMatch(json.RawMessage(asJSONB), incoming) {
		t.Fatal("a stored definition equal to the incoming one but re-spaced and key-reordered (as jsonb returns it) did not match — every idempotent create on Postgres mints a new version")
	}

	differs := map[string]string{
		"a spawn list naming another agent":  `{"spawn": ["reader", "admin"], "workspace": {"share": true, "open": true, "ops": ["read", "write"]}, "git_remote": ["origin"], "run_timeout_seconds": 30}`,
		"a workspace without share":          `{"spawn": ["reader", "writer"], "workspace": {"open": true, "ops": ["read", "write"]}, "git_remote": ["origin"], "run_timeout_seconds": 30}`,
		"another run timeout":                `{"spawn": ["reader", "writer"], "workspace": {"share": true, "open": true, "ops": ["read", "write"]}, "git_remote": ["origin"], "run_timeout_seconds": 30.5}`,
		"a reordered authority list":         `{"spawn": ["writer", "reader"], "workspace": {"share": true, "open": true, "ops": ["read", "write"]}, "git_remote": ["origin"], "run_timeout_seconds": 30}`,
		"no git_remote grant":                `{"spawn": ["reader", "writer"], "workspace": {"share": true, "open": true, "ops": ["read", "write"]}, "run_timeout_seconds": 30}`,
		"a JSON null where the field is set": `{"spawn": null, "workspace": {"share": true, "open": true, "ops": ["read", "write"]}, "git_remote": ["origin"], "run_timeout_seconds": 30}`,
	}
	for name, stored := range differs {
		if unhashedCapabilityFieldsMatch(json.RawMessage(stored), incoming) {
			t.Errorf("stored definition with %s matched the incoming one", name)
		}
	}

	// Absent still equals absent, and a present JSON null is not absent: the
	// equivalence the byte comparison had.
	if !unhashedCapabilityFieldsMatch(json.RawMessage(`{}`), mergedDef{}) {
		t.Error("a definition holding no capability field did not match an empty incoming one")
	}
	if unhashedCapabilityFieldsMatch(json.RawMessage(`{"volumes": null}`), mergedDef{}) {
		t.Error("a stored JSON null matched an absent incoming field")
	}
}
