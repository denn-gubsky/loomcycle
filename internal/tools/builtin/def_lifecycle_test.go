package builtin

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/scheduler"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The definition tools share one lifecycle: create, fork, get, list and retire
// over versions of a name, held to the caller's tenant and to its grant on the
// name. The tests here run that lifecycle over every kind, so a new kind is a
// row below (and in forkKinds), not a new copy of them. What only one kind
// does stays in that kind's own file.

type lifecycleKind struct {
	forkKind
	// static is a name the fixture's yaml (or skills folder) defines, and
	// staticSource how a refused create names that source.
	static, staticSource string
	// grant gives ctx these *_def_scopes, held by an agent called self. nil:
	// the kind has no grant per name (MCPServerDef), or not in this form
	// (SkillDef, whose allowlist skilldef_test.go covers).
	grant func(ctx context.Context, self string, scopes ...string) context.Context
	// reviewed kinds have a promote and a verify op, and their fork is a
	// proposal: it becomes active only when asked. A fork of any other kind
	// replaces the active version at once.
	reviewed bool
}

func lifecycleKinds() []lifecycleKind {
	rows := map[string]lifecycleKind{
		"AgentDef": {static: "researcher", staticSource: "static cfg.Agents", reviewed: true,
			grant: func(ctx context.Context, self string, scopes ...string) context.Context {
				return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
					rp.AgentDef = tools.AgentDefPolicyValue{Scopes: scopes, SelfName: self}
				})
			}},
		"SkillDef":     {static: "karpathy-guidelines", staticSource: "static SKILL.md", reviewed: true},
		"MCPServerDef": {static: "yaml-stable", staticSource: "static cfg.MCPServers", reviewed: true},
		"ScheduleDef": {static: "job-search-template", staticSource: "static cfg.ScheduledRuns",
			grant: func(ctx context.Context, self string, scopes ...string) context.Context {
				return tools.WithScheduleDefPolicy(ctx, tools.ScheduleDefPolicyValue{Scopes: scopes, SelfName: self})
			}},
		"WebhookDef": {static: "gh-push", staticSource: "static cfg.Webhooks",
			grant: func(ctx context.Context, self string, scopes ...string) context.Context {
				return tools.WithWebhookDefPolicy(ctx, tools.WebhookDefPolicyValue{Scopes: scopes, SelfName: self})
			}},
		"DocumentSourceDef": {static: "primary", staticSource: "static cfg.DocumentSources",
			grant: func(ctx context.Context, self string, scopes ...string) context.Context {
				return tools.WithDocumentSourceDefPolicy(ctx, tools.DocumentSourceDefPolicyValue{Scopes: scopes, SelfName: self})
			}},
		"MemoryBackendDef": {static: "primary", staticSource: "static cfg.MemoryBackends",
			grant: func(ctx context.Context, self string, scopes ...string) context.Context {
				return tools.WithMemoryBackendDefPolicy(ctx, tools.MemoryBackendDefPolicyValue{Scopes: scopes, SelfName: self})
			}},
		"A2AAgentDef": {static: "peer-jobs", staticSource: "static cfg.A2AAgents",
			grant: func(ctx context.Context, self string, scopes ...string) context.Context {
				return tools.WithA2AAgentDefPolicy(ctx, tools.A2AAgentDefPolicyValue{Scopes: scopes, SelfName: self})
			}},
		"A2AServerCardDef": {static: "jobs-card", staticSource: "static cfg.A2AServerCards",
			grant: func(ctx context.Context, self string, scopes ...string) context.Context {
				return tools.WithA2AServerCardDefPolicy(ctx, tools.A2AServerCardDefPolicyValue{Scopes: scopes, SelfName: self})
			}},
	}
	var out []lifecycleKind
	for _, k := range forkKinds() {
		if row, ok := rows[k.kind]; ok { // TeamDef has no static layer; teamdef_test.go covers it
			row.forkKind = k
			out = append(out, row)
		}
	}
	return out
}

// eachLifecycleKind runs f once per kind, on a fresh store.
func eachLifecycleKind(t *testing.T, f func(t *testing.T, k lifecycleKind, tool tools.Tool, ctx context.Context)) {
	t.Helper()
	for _, k := range lifecycleKinds() {
		t.Run(k.kind, func(t *testing.T) {
			tool, ctx, done := k.fixture(t)
			defer done()
			f(t, k, tool, ctx)
		})
	}
}

// mustDef runs a call that must be accepted and returns its answer.
func mustDef(t *testing.T, tool tools.Tool, ctx context.Context, input string) map[string]any {
	t.Helper()
	res := execDef(t, tool, ctx, input)
	if res.IsError {
		t.Fatalf("%s: %s", input, res.Text)
	}
	return decodeResult(t, res.Text)
}

func listedVersions(t *testing.T, tool tools.Tool, ctx context.Context, name string) []map[string]any {
	t.Helper()
	rows, _ := mustDef(t, tool, ctx, `{"op":"list","name":"`+name+`"}`)["versions"].([]any)
	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		out[i] = r.(map[string]any)
	}
	return out
}

// badOverlay is a definition create must refuse; mentions is what the refusal
// has to say for the author to fix it.
type badOverlay struct{ rule, overlay, mentions string }

func wantCreatesRefused(t *testing.T, tool tools.Tool, ctx context.Context, rows []badOverlay) {
	t.Helper()
	for _, r := range rows {
		t.Run(r.rule, func(t *testing.T) {
			wantRefused(t, execDef(t, tool, ctx, createInput("bad", r.overlay)), r.overlay, r.mentions)
		})
	}
}

func createInput(name, overlay string) string {
	return `{"op":"create","name":"` + name + `","overlay":` + overlay + `}`
}

func TestDefLifecycle_CreateMintsAnActiveFirstVersionThatGetReturns(t *testing.T) {
	eachLifecycleKind(t, func(t *testing.T, k lifecycleKind, tool tools.Tool, ctx context.Context) {
		made := mustDef(t, tool, ctx, createInput("adhoc", k.create))
		if made["name"] != "adhoc" || made["version"] != float64(1) || made["promoted"] != true {
			t.Errorf("create = name %v version %v promoted %v, want adhoc, 1, true", made["name"], made["version"], made["promoted"])
		}
		got := mustDef(t, tool, ctx, `{"op":"get","def_id":"`+made["def_id"].(string)+`"}`)
		if got["def_id"] != made["def_id"] || got["name"] != "adhoc" {
			t.Errorf("get = def_id %v name %v, want the created %v", got["def_id"], got["name"], made["def_id"])
		}
		if got["definition"] == nil || !reflect.DeepEqual(got["definition"], made["definition"]) {
			t.Errorf("get definition = %v, want the created %v", got["definition"], made["definition"])
		}
	})
}

func TestDefLifecycle_CreateWithoutANameIsRefused(t *testing.T) {
	eachLifecycleKind(t, func(t *testing.T, k lifecycleKind, tool tools.Tool, ctx context.Context) {
		wantRefused(t, execDef(t, tool, ctx, `{"op":"create","overlay":`+k.create+`}`), "create without a name", "required field: name")
	})
}

// The operator's own definition is changed by forking it, never shadowed by a
// second definition under its name.
func TestDefLifecycle_CreateOverAStaticNameIsRefused(t *testing.T) {
	eachLifecycleKind(t, func(t *testing.T, k lifecycleKind, tool tools.Tool, ctx context.Context) {
		wantRefused(t, execDef(t, tool, ctx, createInput(k.static, k.create)), "create over "+k.static, k.staticSource)
	})
}

// A fork of a static name first writes the static definition as version 1,
// then the fork as version 2 over it, keeping what the overlay leaves out.
func TestDefLifecycle_ForkOfAStaticNameBuildsOnIt(t *testing.T) {
	forks := map[string]struct {
		overlay string
		want    map[string]any // path in the forked definition → value
	}{
		"AgentDef": {`{"system_prompt":"forked prompt"}`,
			map[string]any{"system_prompt": "forked prompt", "model": "claude-haiku-4-5"}},
		"SkillDef": {`{"description":"d"}`,
			map[string]any{"description": "d", "body": "STATIC SKILL BODY"}},
		"ScheduleDef": {`{"user_id":"alice","user_credentials":{"jobs":"x","slack":"y"}}`,
			map[string]any{"user_id": "alice", "agent": "job-search-batch", "timezone": "Europe/Berlin",
				// Regression: the overlay's absent bool decoded to false and
				// switched the template's enabled: true off in every fork
				// that only rotated credentials.
				"enabled": true}},
		"WebhookDef": {`{"rate_limit":{"requests_per_minute":120}}`,
			map[string]any{"rate_limit.requests_per_minute": float64(120), "agent": "intake"}},
		"DocumentSourceDef": {`{"config":{"api_version":"v2"}}`,
			map[string]any{"config.api_version": "v2", "config.base_url": "https://docs.example.com", "name": "primary"}},
		"MemoryBackendDef": {`{"config":{"api_version":"v2"}}`,
			map[string]any{"config.api_version": "v2", "config.base_url": "https://backend.example.com", "name": "primary"}},
		"A2AAgentDef": {`{"auth":{"bearer_credential_ref":"rotated-token"}}`,
			map[string]any{"auth.bearer_credential_ref": "rotated-token", "agent_card_url": "https://peer.example/.well-known/agent-card.json"}},
		"A2AServerCardDef": {`{"description":"tenant-acme"}`,
			map[string]any{"description": "tenant-acme", "name": "jobs-card"}},
	}
	eachLifecycleKind(t, func(t *testing.T, k lifecycleKind, tool tools.Tool, ctx context.Context) {
		f, ok := forks[k.kind]
		if !ok && k.kind == "MCPServerDef" { // a server the yaml declares has no fork
			wantRefused(t, execDef(t, tool, ctx, `{"op":"fork","name":"`+k.static+`","overlay":`+k.fork+`}`), "fork of "+k.static, "no DB rows")
			return
		}
		out := mustDef(t, tool, ctx, `{"op":"fork","name":"`+k.static+`","overlay":`+f.overlay+`}`)
		if out["version"] != float64(2) || out["promoted"] != !k.reviewed {
			t.Errorf("fork = version %v promoted %v, want 2, %v", out["version"], out["promoted"], !k.reviewed)
		}
		for path, want := range f.want {
			if got := atPath(out["definition"], path); got != want {
				t.Errorf("forked %s = %v, want %v", path, got, want)
			}
		}
		versions := listedVersions(t, tool, ctx, k.static)
		if len(versions) != 2 {
			t.Fatalf("after the fork: %d versions, want the static one and the fork", len(versions))
		}
		if root := versions[1]; root["bootstrapped_from_static"] != true || root["def_id"] != out["parent_def_id"] {
			t.Errorf("version 1 = %v, want the static definition, parent of the fork (%v)", root, out["parent_def_id"])
		}
	})
}

// atPath reads a dotted path out of decoded JSON; nil when absent.
func atPath(v any, path string) any {
	for _, key := range strings.Split(path, ".") {
		m, _ := v.(map[string]any)
		v = m[key]
	}
	return v
}

// A definition that carries its name is stamped with the name it is stored
// under. Regression: an A2A server card took the overlay's own name, so the
// served card could advertise another name than the one it is selected by.
func TestDefLifecycle_TheStoredNameWinsOverTheOverlays(t *testing.T) {
	for _, k := range lifecycleKinds() {
		switch k.kind {
		case "DocumentSourceDef", "MemoryBackendDef", "A2AServerCardDef":
		default:
			continue // the definition holds no name
		}
		t.Run(k.kind, func(t *testing.T) {
			tool, ctx, done := k.fixture(t)
			defer done()
			overlay := `{"name":"divergent",` + strings.Replace(strings.TrimPrefix(k.create, "{"), `"name":"card",`, "", 1)
			out := mustDef(t, tool, ctx, createInput("canon", overlay))
			if got := atPath(out["definition"], "name"); got != "canon" {
				t.Errorf("stored definition's name = %v, want canon", got)
			}
		})
	}
}

func TestDefLifecycle_ListReturnsEveryVersionNewestFirst(t *testing.T) {
	eachLifecycleKind(t, func(t *testing.T, k lifecycleKind, tool tools.Tool, ctx context.Context) {
		ids := []any{mustDef(t, tool, ctx, createInput("multi", k.create))["def_id"]}
		for range 2 {
			ids = append(ids, mustDef(t, tool, ctx, `{"op":"fork","name":"multi","overlay":`+k.fork+`}`)["def_id"])
		}
		versions := listedVersions(t, tool, ctx, "multi")
		if len(versions) != 3 {
			t.Fatalf("list returned %d versions, want 3", len(versions))
		}
		for i, v := range versions {
			if v["version"] != float64(3-i) || v["def_id"] != ids[2-i] {
				t.Errorf("row %d = version %v (%v), want %d (%v)", i, v["version"], v["def_id"], 3-i, ids[2-i])
			}
			// The Library renders a version from its list row, with no second
			// request: the rows once came without a body and every one
			// expanded to nothing.
			if v["definition"] == nil {
				t.Errorf("row %d has no definition: %v", i, v)
			}
		}
	})
}

func TestDefLifecycle_RetireIsStoredAndUndone(t *testing.T) {
	eachLifecycleKind(t, func(t *testing.T, k lifecycleKind, tool tools.Tool, ctx context.Context) {
		id := createDefFor(t, tool, ctx, "retiree", k.create)
		for _, retired := range []string{"true", "false"} {
			want := retired == "true"
			if out := mustDef(t, tool, ctx, `{"op":"retire","def_id":"`+id+`","retired":`+retired+`}`); out["retired"] != want {
				t.Errorf("retire %s answered %v", retired, out["retired"])
			}
			if got := mustDef(t, tool, ctx, `{"op":"get","def_id":"`+id+`"}`); got["retired"] != want {
				t.Errorf("after retire %s, get says retired=%v", retired, got["retired"])
			}
		}
	})
}

func TestDefLifecycle_AGrantCoversOnlyTheNamesItLists(t *testing.T) {
	for _, tc := range []struct {
		scopes  []string
		allows  string // a name the grant covers; "" when it covers none
		refusal string // why, and when a grant is held, which
	}{
		{nil, "", "default-deny"},
		{[]string{"self"}, "me", "[self]"},
		{[]string{"named:adhoc"}, "adhoc", "[named:adhoc]"},
		{[]string{"named:adhoc", "named:second"}, "second", "[named:adhoc named:second]"},
	} {
		t.Run(strings.Join(append([]string{"scopes"}, tc.scopes...), " "), func(t *testing.T) {
			eachLifecycleKind(t, func(t *testing.T, k lifecycleKind, tool tools.Tool, ctx context.Context) {
				if k.grant == nil {
					t.Skip("no grant per name")
				}
				existing := createDefFor(t, tool, ctx, "other", k.create)
				ctx = k.grant(ctx, "me", tc.scopes...)
				if tc.allows != "" {
					mustDef(t, tool, ctx, createInput(tc.allows, k.create))
				}
				for _, call := range []string{
					createInput("another", k.create),
					`{"op":"fork","name":"other","overlay":` + k.fork + `}`,
					`{"op":"get","def_id":"` + existing + `"}`,
					`{"op":"list","name":"other"}`,
					`{"op":"retire","def_id":"` + existing + `","retired":true}`,
				} {
					wantRefused(t, execDef(t, tool, ctx, call), call, tc.refusal)
				}
			})
		})
	}
}

// get, list, retire and promote were once held only to the name grant, which
// does not know tenants: a caller could read, enumerate, retire and promote
// another tenant's definitions (RFC N). Both callers here hold every name, so
// only the tenant keeps them apart. By id, another tenant's definition answers
// as one that does not exist.
func TestDefLifecycle_AnotherTenantsDefinitionIsNeitherReadNorChanged(t *testing.T) {
	eachLifecycleKind(t, func(t *testing.T, k lifecycleKind, tool tools.Tool, base context.Context) {
		acme, globex := asTenant(base, "acme"), asTenant(base, "globex")
		id := createDefFor(t, tool, globex, "theirs", k.create)
		get := `{"op":"get","def_id":"` + id + `"}`

		calls := []string{get, `{"op":"retire","def_id":"` + id + `","retired":true}`}
		if k.reviewed {
			calls = append(calls, `{"op":"promote","def_id":"`+id+`"}`)
		}
		member := auth.WithPrincipal(acme, auth.Principal{TenantID: "acme", Subject: "dev", Scopes: []string{auth.ScopeRunsCreate}})
		for who, ctx := range map[string]context.Context{"a run": acme, "a member": member} {
			for _, call := range calls {
				wantRefused(t, execDef(t, tool, ctx, call), who+": "+call, "not found")
			}
			if v := listedVersions(t, tool, ctx, "theirs"); len(v) != 0 {
				t.Errorf("%s of acme lists %d versions of globex's name", who, len(v))
			}
		}

		if got := mustDef(t, tool, globex, get); got["retired"] != false {
			t.Error("acme's refused retire changed globex's row")
		}
		if v := listedVersions(t, tool, globex, "theirs"); len(v) != 1 {
			t.Errorf("globex lists %d versions of its own name, want 1", len(v))
		}
		// An admin crosses tenants on the reads behind the Library: without
		// it, every body outside the admin's own tenant showed empty.
		mustDef(t, tool, asAdmin(base), get)
		if v := listedVersions(t, tool, asAdmin(base), "theirs"); len(v) != 1 {
			t.Errorf("an admin lists %d versions of globex's name, want 1", len(v))
		}
	})
}

// A fork by name takes its parent from the caller's tenant, then from the
// shared "" tenant. The fallback is how a tenant migrates a name seeded before
// tenants existed: list showed the name while fork said it had no parent.
func TestDefLifecycle_ForkByNameFindsTheOwnThenTheSharedParent(t *testing.T) {
	eachLifecycleKind(t, func(t *testing.T, k lifecycleKind, tool tools.Tool, base context.Context) {
		shared := createDefFor(t, tool, asTenant(base, ""), "seeded", k.create)
		// The tenant's operator, off-run: a run may not promote over a shared
		// name (RFC HP).
		acme := tools.WithCallerTier(asTenant(base, "acme"), tools.TierOperatorPlane)
		fork := `{"op":"fork","name":"seeded","promote":true,"overlay":` + k.fork + `}`

		first := mustDef(t, tool, acme, fork)
		if first["parent_def_id"] != shared {
			t.Errorf("first fork's parent = %v, want the shared %s", first["parent_def_id"], shared)
		}
		if second := mustDef(t, tool, acme, fork); second["parent_def_id"] != first["def_id"] {
			t.Errorf("second fork's parent = %v, want acme's own %v", second["parent_def_id"], first["def_id"])
		}
		// A fork may send no overlay: a copy of its parent.
		mustDef(t, tool, acme, `{"op":"fork","name":"seeded"}`)
		for _, v := range listedVersions(t, tool, asTenant(base, "globex"), "seeded") {
			if v["def_id"] != shared {
				t.Errorf("globex lists acme's fork %v", v["def_id"])
			}
		}

		wantRefused(t, execDef(t, tool, acme, `{"op":"fork","name":"never-existed","overlay":`+k.fork+`}`), "fork of an unknown name", "own tenant or shared")
	})
}

// verify answers whether the active version is the one the caller holds.
func TestDefLifecycle_VerifyComparesTheActiveVersion(t *testing.T) {
	eachLifecycleKind(t, func(t *testing.T, k lifecycleKind, tool tools.Tool, ctx context.Context) {
		if !k.reviewed {
			t.Skip("no verify op")
		}
		first := mustDef(t, tool, ctx, createInput("held", k.create))
		proposal := mustDef(t, tool, ctx, `{"op":"fork","name":"held","overlay":`+k.fork+`}`)
		sha := func(v map[string]any) string { h, _ := v["content_sha256"].(string); return h }
		if !strings.HasPrefix(sha(first), "sha256:") || len(sha(first)) != 71 || sha(first) == sha(proposal) {
			t.Fatalf("content_sha256 = %q and, for the changed fork, %q", sha(first), sha(proposal))
		}
		// The name is part of what is signed, so equal bodies under two names
		// are two contents.
		if twin := mustDef(t, tool, ctx, createInput("twin", k.create)); sha(twin) == sha(first) {
			t.Errorf("the same body under another name has the same content_sha256 %s", sha(twin))
		}
		for _, v := range append(listedVersions(t, tool, ctx, "held"), mustDef(t, tool, ctx, `{"op":"get","def_id":"`+first["def_id"].(string)+`"}`)) {
			if want := map[any]string{first["def_id"]: sha(first), proposal["def_id"]: sha(proposal)}[v["def_id"]]; sha(v) != want {
				t.Errorf("read back %v with content_sha256 %q, want %q", v["def_id"], sha(v), want)
			}
		}

		verify := func(name, hash string, deployed, matches bool, current string) {
			t.Helper()
			out := mustDef(t, tool, ctx, `{"op":"verify","name":"`+name+`"`+hash+`}`)
			if got, _ := out["current_sha256"].(string); out["deployed"] != deployed || out["matches"] != matches || got != current {
				t.Errorf("verify %s%s = %v, want deployed=%v matches=%v current=%q", name, hash, out, deployed, matches, current)
			}
		}
		with := func(h string) string { return `,"content_sha256":"` + h + `"` }
		verify("held", with(sha(first)), true, true, sha(first))
		verify("held", with(sha(proposal)), true, false, sha(first))
		// No hash is not a match, also not with a row whose own hash is
		// still empty.
		verify("held", "", true, false, sha(first))
		verify("never-existed", with("sha256:abc"), false, false, "")

		// Promoting the proposal moves what verify compares with.
		mustDef(t, tool, ctx, `{"op":"promote","def_id":"`+proposal["def_id"].(string)+`"}`)
		verify("held", with(sha(proposal)), true, true, sha(proposal))
	})
}

// Each kind is written by this package and read back by others, each through
// its own struct. A field one of them lacks is dropped without an error at the
// JSON boundary: the definition is stored whole and behaves as if the field
// were never set.
func TestDefLifecycle_WriterAndReadersAgreeOnTheStoredFields(t *testing.T) {
	for _, tc := range []struct {
		name            string
		written, read   map[string]bool
		writtenOnly     string // one field the reader does without
		writtenOnlyNote string
	}{
		{name: "AgentDef", written: jsonTagsOfFields(reflect.TypeOf(mergedDef{})), read: jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateAgentDef{})),
			writtenOnly: "description", writtenOnlyNote: "stored on the row, not part of config.AgentDef"},
		{name: "ScheduleDef", written: jsonTagsOfFields(reflect.TypeOf(mergedScheduleDef{})), read: jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateScheduleDef{})),
			writtenOnly: "user_credentials", writtenOnlyNote: "only the sweeper reads them, and config.ScheduledRun has no place for a credential"},
		// The sweeper decodes the row with a struct of its own. Tier-based
		// forks once parked there: user_tier was read but never written.
		{name: "ScheduleDef as the sweeper reads it", written: jsonTagsOfFields(reflect.TypeOf(mergedScheduleDef{})), read: scheduler.ScheduleDefJSONTagsForDrift()},
		{name: "WebhookDef", written: jsonTagsOfFields(reflect.TypeOf(mergedWebhookDef{})), read: jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateWebhookDef{}))},
		{name: "DocumentSourceDef", written: jsonTagsOfFields(reflect.TypeOf(mergedDocumentSourceDef{})), read: jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateDocumentSourceDef{}))},
		{name: "MemoryBackendDef", written: jsonTagsOfFields(reflect.TypeOf(mergedMemoryBackendDef{})), read: jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateMemoryBackendDef{}))},
		{name: "A2AAgentDef", written: jsonTagsOfFields(reflect.TypeOf(mergedA2AAgentDef{})), read: jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateA2AAgentDef{}))},
		{name: "A2AServerCardDef", written: jsonTagsOfFields(reflect.TypeOf(mergedA2AServerCardDef{})), read: jsonTagsOfFields(reflect.TypeOf(lookup.SubstrateA2AServerCardDef{}))},
	} {
		for tag := range tc.written {
			if !tc.read[tag] && tag != tc.writtenOnly {
				t.Errorf("%s: %q is written but not read: add it to the reading struct, or explain here why the reader does without it", tc.name, tag)
			}
		}
		for tag := range tc.read {
			if !tc.written[tag] {
				t.Errorf("%s: %q is read but never written: nothing can set it", tc.name, tag)
			}
		}
		if tc.writtenOnly != "" && (tc.read[tc.writtenOnly] || !tc.written[tc.writtenOnly]) {
			t.Errorf("%s: %q is no longer written only (%s): drop the exemption", tc.name, tc.writtenOnly, tc.writtenOnlyNote)
		}
	}
}

// jsonTagsOfFields returns the json names of a struct's fields.
func jsonTagsOfFields(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := range t.NumField() {
		if tag, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); tag != "" && tag != "-" {
			out[tag] = true
		}
	}
	return out
}
