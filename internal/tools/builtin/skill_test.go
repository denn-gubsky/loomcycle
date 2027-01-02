package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/skills"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// loadSetWithSkills builds a skills.Set from a temp directory of
// (name, frontmatter-tools, body) tuples. Helper for the tests below.
func loadSetWithSkills(t *testing.T, defs []struct {
	Name  string
	Tools []string
	Body  string
}) *skills.Set {
	t.Helper()
	root := t.TempDir()
	for _, d := range defs {
		dir := filepath.Join(root, d.Name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		fm := "---\nname: " + d.Name + "\n"
		if len(d.Tools) > 0 {
			fm += "allowed-tools:\n"
			for _, tn := range d.Tools {
				fm += "  - " + tn + "\n"
			}
		}
		fm += "---\n" + d.Body
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(fm), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	set, err := skills.LoadSet(root)
	if err != nil {
		t.Fatalf("LoadSet: %v", err)
	}
	return set
}

// A skill loads only when the agent holds every tool it asks for. The static
// path (resolveSkills) has the same rule, and both must agree.
func TestSkillTool_LoadsOnlyWithinTheAgentsTools(t *testing.T) {
	for _, tc := range []struct {
		rule     string
		needs    []string
		agent    []string
		patterns []string // as the agent's definition writes its tools, when set
		refused  []string // the refusal names these; nil = it loads
		notNamed string
	}{
		{rule: "all held", needs: []string{"Read", "Skill"}, agent: []string{"Read", "Skill", "HTTP"}},
		// The agent holds Read, so only the others are missing.
		{rule: "some missing", needs: []string{"Read", "Write", "Edit"}, agent: []string{"Read"}, refused: []string{"Write", "Edit"}, notNamed: "Read"},
		{rule: "a tool under the agent's glob", needs: []string{"mcp__brave__search"}, agent: []string{"mcp__brave__*"}},
		{rule: "a glob wider than the agent's tool", needs: []string{"mcp__brave__*"}, agent: []string{"mcp__brave__search"}, refused: []string{"mcp__brave__*"}},
		// At invoke time the agent's own glob is already resolved to the tools
		// of the pool, which a skill's glob cannot match: the check has to read
		// the patterns. v1.25.2: the bundled sandbox agent could not load its
		// own skill.
		{rule: "a glob the agent's definition has", needs: []string{"mcp__sandbox__*"},
			agent:    []string{"mcp__sandbox__open", "mcp__sandbox__exec", "mcp__sandbox__close", "Interruption"},
			patterns: []string{"mcp__sandbox__*", "Interruption"}},
		{rule: "a glob wider than the definition's tool", needs: []string{"mcp__sandbox__*"}, agent: []string{"mcp__sandbox__exec"},
			patterns: []string{"mcp__sandbox__exec"}, refused: []string{"mcp__sandbox__*"}},
		// Prose guidance suits any agent, one with no tools included.
		{rule: "no tools needed"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			tool := &SkillTool{Set: loadSetWithSkills(t, []struct {
				Name  string
				Tools []string
				Body  string
			}{{Name: "s", Tools: tc.needs, Body: "THE BODY"}})}
			ctx := tools.UpdateRunPolicy(allSkills(), func(rp *tools.RunPolicy) { rp.Tools, rp.ToolPatterns = tc.agent, tc.patterns })
			res := execDef(t, tool, ctx, `{"name":"s"}`)
			if tc.refused == nil {
				if res.IsError || res.Text != "THE BODY" {
					t.Errorf("answer = %q (error %v), want the body", res.Text, res.IsError)
				}
				return
			}
			wantRefused(t, res, "the skill", tc.refused...)
			if tc.notNamed != "" && strings.Contains(res.Text, tc.notNamed) {
				t.Errorf("the refusal names %s, which the agent holds: %s", tc.notNamed, res.Text)
			}
		})
	}
}

func TestSkillTool_Refusals(t *testing.T) {
	set := loadSetWithSkills(t, []struct {
		Name  string
		Tools []string
		Body  string
	}{{Name: "alpha", Body: "x"}, {Name: "beta", Body: "y"}})
	wantCallsRefused(t, &SkillTool{Set: set}, allSkills(), []refusedCall{
		// The names there are let the model correct itself.
		{"an unknown skill", `{"name":"does-not-exist"}`, "alpha, beta"},
		{"no name", `{}`, "missing required field: name"},
		{"a blank name", `{"name":"   "}`, "missing required field: name"},
		{"not JSON", `{not json`, "invalid input JSON"},
	})

	// With no skills at all the operator is told where they come from, not
	// that one name is unknown: the registry first, then the directory.
	// LoadSet("") is what main builds without LOOMCYCLE_SKILLS_ROOT.
	empty, err := skills.LoadSet("")
	must(t, err)
	st, err := teststore.Open(t, ":memory:")
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })
	for rule, tool := range map[string]*SkillTool{"no set": {}, "an empty set": {Set: empty}, "an empty set and registry": {Set: empty, Store: st}} {
		t.Run(rule, func(t *testing.T) {
			wantRefused(t, execDef(t, tool, allSkills(), `{"name":"x"}`), "invoke", "/v1/_skilldef", "LOOMCYCLE_SKILLS_ROOT")
		})
	}
}

// TestSkillTool_ResolvesDBActiveOverStatic verifies the v0.8.22
// DB-first resolution behaviour. A promoted SkillDef row must
// override the same-named static SKILL.md body.
func TestSkillTool_ResolvesDBActiveOverStatic(t *testing.T) {
	// Static set carries one entry.
	set := loadSetWithSkills(t, []struct {
		Name  string
		Tools []string
		Body  string
	}{
		{Name: "shared-skill", Tools: []string{"Read"}, Body: "STATIC BODY"},
	})
	// Store contains a promoted SkillDef row for the same name
	// with a DIFFERENT body.
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx := tools.UpdateRunPolicy(allSkills(), func(rp *tools.RunPolicy) { rp.Tools = []string{"Read"} })

	skillDefTool := &SkillDef{Store: s, Set: set}
	// RFC BA: an empty allowlist = allow all (create-anywhere), the old ["any"].
	dctx := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Skill = tools.SkillPolicyValue{Granted: true} })
	dctx = tools.WithRunIdentity(dctx, tools.RunIdentityValue{AgentID: "a_seed"})
	dctx = tools.WithCallerTier(dctx, tools.TierOperatorPlane) // the operator seeds off-run
	res, _ := skillDefTool.Execute(dctx, json.RawMessage(`{"op":"fork","name":"shared-skill","overlay":{"body":"DB BODY"},"promote":true}`))
	if res.IsError {
		t.Fatalf("seed fork+promote: %s", res.Text)
	}

	// Skill tool with Store wired: should return DB body.
	skillTool := &SkillTool{Set: set, Store: s}
	res, _ = skillTool.Execute(ctx, json.RawMessage(`{"name":"shared-skill"}`))
	if res.IsError {
		t.Fatalf("Skill lookup: %s", res.Text)
	}
	if res.Text != "DB BODY" {
		t.Errorf("body = %q, want DB BODY (DB-active should override static)", res.Text)
	}

	// Skill tool without Store: should fall back to static body.
	staticOnly := &SkillTool{Set: set}
	res, _ = staticOnly.Execute(ctx, json.RawMessage(`{"name":"shared-skill"}`))
	if res.IsError {
		t.Fatalf("Skill lookup (static-only): %s", res.Text)
	}
	if res.Text != "STATIC BODY" {
		t.Errorf("static-only body = %q, want STATIC BODY", res.Text)
	}
}

// ---- RFC BA: Skill tool allowlist gating (list + invoke) ----

// listNames decodes a Skill op=list result into the sorted set of skill names.
func listNames(t *testing.T, res tools.Result) []string {
	t.Helper()
	if res.IsError {
		t.Fatalf("list returned IsError: %s", res.Text)
	}
	var out struct {
		Skills []struct {
			Name string `json:"name"`
		} `json:"skills"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode list result %q: %v", res.Text, err)
	}
	names := make([]string, 0, len(out.Skills))
	for _, s := range out.Skills {
		names = append(names, s.Name)
	}
	return names
}

func groupedSet(t *testing.T) *skills.Set {
	return loadSetWithSkills(t, []struct {
		Name  string
		Tools []string
		Body  string
	}{
		{Name: "doc/redactor", Body: "R"},
		{Name: "doc/summarizer", Body: "S"},
		{Name: "marketing/seo", Body: "M"},
	})
}

// The agent's `skills:` patterns bound both what op=list offers and what
// loads, whatever the catalog holds. No patterns is every skill, so an agent
// written before the field keeps working.
func TestSkillTool_AllowlistBoundsListAndInvoke(t *testing.T) {
	tool := &SkillTool{Set: groupedSet(t)}
	all := []string{"doc/redactor", "doc/summarizer", "marketing/seo"}
	for _, tc := range []struct {
		rule     string
		patterns []string
		list     string
		listed   []string
		loads    []string
	}{
		{"a group", []string{"doc/*"}, `{"op":"list"}`, all[:2], all[:2]},
		{"none", []string{"-*"}, `{"op":"list"}`, nil, nil},
		{"no patterns", nil, `{"op":"list"}`, all, all},
		{"a list narrowed by its own pattern", nil, `{"op":"list","pattern":"marketing/*"}`, all[2:], all},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			ctx := tools.UpdateRunPolicy(allSkills(), func(rp *tools.RunPolicy) {
				rp.Skill = tools.SkillPolicyValue{Granted: true, Patterns: tc.patterns}
			})
			if got := listNames(t, execDef(t, tool, ctx, tc.list)); !slices.Equal(got, tc.listed) {
				t.Errorf("list = %v, want %v", got, tc.listed)
			}
			for _, name := range all {
				res := execDef(t, tool, ctx, `{"name":"`+name+`"}`)
				if slices.Contains(tc.loads, name) {
					if res.IsError {
						t.Errorf("%s does not load: %s", name, res.Text)
					}
					continue
				}
				wantRefused(t, res, name, "allowlist")
			}
		})
	}
}

// Retiring the active version of a SkillDef takes it out of service for the
// Skill tool: the store keeps the active pointer, so invoke must refuse the
// row itself and fall through to the static skill of the name, or to "unknown"
// when there is none; list stops offering it. Un-retiring restores it.
func TestSkillTool_RetiredActiveSkillDefIsNotServed(t *testing.T) {
	set := loadSetWithSkills(t, []struct {
		Name  string
		Tools []string
		Body  string
	}{
		{Name: "with-static", Body: "STATIC BODY"},
	})
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := tools.WithRunIdentity(tools.UpdateRunPolicy(allSkills(), func(rp *tools.RunPolicy) { rp.Tools = []string{"Read"} }),
		tools.RunIdentityValue{AgentID: "a_seed", TenantID: "acme"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Skill = tools.SkillPolicyValue{Granted: true} })
	authoring := &SkillDef{Store: st, Set: set}
	ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane) // the operator seeds off-run
	defIDs := map[string]string{}
	for _, seed := range []string{
		`{"op":"fork","name":"with-static","overlay":{"body":"DB BODY"},"promote":true}`,
		`{"op":"create","name":"db-only","overlay":{"body":"DB ONLY BODY"},"promote":true}`,
	} {
		res, _ := authoring.Execute(ctx, json.RawMessage(seed))
		if res.IsError {
			t.Fatalf("seed: %s", res.Text)
		}
		var row struct {
			DefID string `json:"def_id"`
			Name  string `json:"name"`
		}
		_ = json.Unmarshal([]byte(res.Text), &row)
		defIDs[row.Name] = row.DefID
	}
	retire := func(retired bool) {
		t.Helper()
		for _, id := range defIDs {
			in := fmt.Sprintf(`{"op":"retire","def_id":%q,"retired":%v}`, id, retired)
			if res, _ := authoring.Execute(ctx, json.RawMessage(in)); res.IsError {
				t.Fatalf("retire %s: %s", id, res.Text)
			}
		}
	}
	tool := &SkillTool{Set: set, Store: st}
	invoke := func(name string) tools.Result {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"name":"`+name+`"}`))
		return res
	}
	listed := func() string {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"list"}`))
		return strings.Join(listNames(t, res), ",")
	}

	if res := invoke("with-static"); res.Text != "DB BODY" {
		t.Fatalf("precondition: with-static = %q, want DB BODY", res.Text)
	}
	retire(true)
	if res := invoke("with-static"); res.IsError || res.Text != "STATIC BODY" {
		t.Errorf("retired override: with-static = %q (error %v), want the static body", res.Text, res.IsError)
	}
	if res := invoke("db-only"); !res.IsError || strings.Contains(res.Text, "DB ONLY BODY") {
		t.Errorf("retired db-only skill was served: %q", res.Text)
	}
	if got := listed(); got != "with-static" {
		t.Errorf("list with both retired = %q, want only the static skill", got)
	}
	retire(false)
	if res := invoke("with-static"); res.Text != "DB BODY" {
		t.Errorf("un-retired override: with-static = %q, want DB BODY", res.Text)
	}
	if res := invoke("db-only"); res.IsError || res.Text != "DB ONLY BODY" {
		t.Errorf("un-retired db-only = %q (error %v), want it served", res.Text, res.IsError)
	}
	if got := listed(); got != "db-only,with-static" {
		t.Errorf("list after un-retire = %q, want both", got)
	}
}

// list and invoke read the same tiers: the run's own tenant, the shared ""
// tenant, then the static set. Every name list offers loads, and what it
// leaves out does not: another tenant's skill, a retired one, and one that
// was never promoted (no active version).
func TestSkillTool_EveryListedSkillCanBeInvoked(t *testing.T) {
	set := loadSetWithSkills(t, []struct {
		Name  string
		Tools []string
		Body  string
	}{
		{Name: "static-only", Body: "STATIC ONLY"},
		{Name: "shared-over-static", Body: "STATIC SHADOWED"},
	})
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	authoring := &SkillDef{Store: st, Set: set}
	seed := func(tenant, op string) {
		t.Helper()
		ctx := tools.UpdateRunPolicy(tools.UpdateRunPolicy(allSkills(), func(rp *tools.RunPolicy) { rp.Tools = []string{"Read"} }), func(rp *tools.RunPolicy) { rp.Skill = tools.SkillPolicyValue{Granted: true} })
		ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_seed", TenantID: tenant})
		// The operator seeds off-run: a run may not promote over a static
		// skill (RFC HP addendum 2026-12-10).
		ctx = tools.WithCallerTier(ctx, tools.TierOperatorPlane)
		res, _ := authoring.Execute(ctx, json.RawMessage(op))
		if res.IsError {
			t.Fatalf("seed %q %s: %s", tenant, op, res.Text)
		}
		if strings.Contains(op, `"retire-me"`) {
			var row struct {
				DefID string `json:"def_id"`
			}
			_ = json.Unmarshal([]byte(res.Text), &row)
			if res, _ := authoring.Execute(ctx, json.RawMessage(`{"op":"retire","def_id":"`+row.DefID+`","retired":true}`)); res.IsError {
				t.Fatalf("retire: %s", res.Text)
			}
		}
	}
	seed("", `{"op":"create","name":"shared","overlay":{"body":"SHARED BODY"}}`)
	seed("", `{"op":"fork","name":"shared-over-static","overlay":{"body":"SHARED OVERRIDE"},"promote":true}`)
	seed("", `{"op":"create","name":"shared-draft","overlay":{"body":"DRAFT"},"promote":false}`)
	seed("", `{"op":"create","name":"retire-me","overlay":{"body":"RETIRED"}}`)
	seed("acme", `{"op":"create","name":"own","overlay":{"body":"OWN BODY"}}`)
	seed("acme", `{"op":"create","name":"own-draft","overlay":{"body":"DRAFT"},"promote":false}`)
	seed("globex", `{"op":"create","name":"theirs","overlay":{"body":"THEIRS"}}`)

	ctx := tools.WithRunIdentity(tools.UpdateRunPolicy(allSkills(), func(rp *tools.RunPolicy) { rp.Tools = []string{"Read"} }),
		tools.RunIdentityValue{AgentID: "a_caller", TenantID: "acme"})
	tool := &SkillTool{Set: set, Store: st}
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"list"}`))
	listed := listNames(t, res)
	if got, want := strings.Join(listed, ","), "own,shared,shared-over-static,static-only"; got != want {
		t.Errorf("list = %q, want %q", got, want)
	}
	for _, name := range listed {
		if res, _ := tool.Execute(ctx, json.RawMessage(`{"name":"`+name+`"}`)); res.IsError {
			t.Errorf("listed skill %q does not load: %s", name, res.Text)
		}
	}
	// The shared tier is read, ahead of the static set.
	if res, _ := tool.Execute(ctx, json.RawMessage(`{"name":"shared-over-static"}`)); res.Text != "SHARED OVERRIDE" {
		t.Errorf("shared-over-static = %q, want the shared override", res.Text)
	}
	for _, name := range []string{"shared-draft", "own-draft", "retire-me", "theirs"} {
		if res, _ := tool.Execute(ctx, json.RawMessage(`{"name":"`+name+`"}`)); !res.IsError {
			t.Errorf("unlisted skill %q loads: %q", name, res.Text)
		}
	}
}

// The unknown-skill hint names what this run could load — its own tenant's
// and the shared skills with an active version — and nothing else: it used to
// list every tenant's. Where all skills come from the registry it must not send
// the operator to LOOMCYCLE_SKILLS_ROOT.
func TestSkillTool_UnknownSkillHintNamesOnlyLoadableSkills(t *testing.T) {
	emptySet, err := skills.LoadSet("")
	if err != nil {
		t.Fatal(err)
	}
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seed := func(tenant, op string) {
		t.Helper()
		ctx := tools.UpdateRunPolicy(tools.UpdateRunPolicy(allSkills(), func(rp *tools.RunPolicy) { rp.Tools = []string{"Read"} }), func(rp *tools.RunPolicy) { rp.Skill = tools.SkillPolicyValue{Granted: true} })
		ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_seed", TenantID: tenant})
		if res, _ := (&SkillDef{Store: st, Set: emptySet}).Execute(ctx, json.RawMessage(op)); res.IsError {
			t.Fatalf("seed %q %s: %s", tenant, op, res.Text)
		}
	}
	seed("", `{"op":"create","name":"shared-skill","overlay":{"body":"b"}}`)
	seed("", `{"op":"create","name":"shared-draft","overlay":{"body":"b"},"promote":false}`)
	seed("acme", `{"op":"create","name":"own-skill","overlay":{"body":"b"}}`)
	seed("globex", `{"op":"create","name":"their-skill","overlay":{"body":"b"}}`)

	ctx := tools.WithRunIdentity(tools.UpdateRunPolicy(allSkills(), func(rp *tools.RunPolicy) { rp.Tools = []string{"Read"} }),
		tools.RunIdentityValue{AgentID: "a_caller", TenantID: "acme"})
	res, _ := (&SkillTool{Set: emptySet, Store: st}).Execute(ctx, json.RawMessage(`{"name":"does-not-exist"}`))
	if !res.IsError {
		t.Fatalf("expected IsError for unknown skill; got %+v", res)
	}
	for _, want := range []string{"own-skill", "shared-skill", "substrate"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("the hint omits %q: %s", want, res.Text)
		}
	}
	for _, not := range []string{"their-skill", "shared-draft", "LOOMCYCLE_SKILLS_ROOT"} {
		if strings.Contains(res.Text, not) {
			t.Errorf("the hint names %q: %s", not, res.Text)
		}
	}
}

// allSkills is a run granted every skill — what an agent declaring no
// `skills:` holds. A run with no skill policy at all may load none.
func allSkills() context.Context {
	return tools.WithRunPolicy(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunPolicy{Skill: tools.SkillPolicyValue{Granted: true}})
}
