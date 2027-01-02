package builtin

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// skillDefFixture builds a SkillDef tool over in-memory SQLite +
// a skills.Set with one static skill ("karpathy-guidelines"). The
// ctx carries a permissive RFC BA allowlist (empty patterns = allow
// all — create-anywhere); per-test code overrides for allowlist-
// specific cases.
func skillDefFixture(t *testing.T) (*SkillDef, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	set := loadSetWithSkills(t, []struct {
		Name  string
		Tools []string
		Body  string
	}{
		{Name: "karpathy-guidelines", Tools: []string{"Read", "WebFetch"}, Body: "STATIC SKILL BODY"},
	})
	tool := &SkillDef{
		Store:               s,
		Set:                 set,
		MaxBodyBytes:        131072,
		MaxDescriptionBytes: 8192,
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "researcher")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Tools = []string{"Read", "WebFetch", "SkillDef"} })
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Skill = tools.SkillPolicyValue{Granted: true} }) // empty = allow all
	return tool, ctx, func() { _ = s.Close() }
}

func TestSkillDefTool_CreateRefusesABodyWithNothingInIt(t *testing.T) {
	tool, ctx, cleanup := skillDefFixture(t)
	defer cleanup()
	wantCreatesRefused(t, tool, ctx, []badOverlay{
		{"empty", `{"body":""}`, "body"},
		{"only whitespace", `{"body":"   \n  "}`, "body"},
	})
}

func TestSkillDefTool_ForkToolsCannotWiden(t *testing.T) {
	tool, ctx, cleanup := skillDefFixture(t)
	defer cleanup()
	// The static root has [Read, WebFetch].
	wantRefused(t, execDef(t, tool, ctx, `{"op":"fork","name":"karpathy-guidelines","overlay":{"body":"x","tools":["Read","WebFetch","Write"]}}`), "adding Write", "Tools cannot widen")
}

// RFC BA: which skills an agent may author is its `skills:` pattern list. A
// run holding an empty list may author any (skillDefFixture's policy); a run
// whose entry point set no policy at all may author none.
func TestSkillDefTool_TheAllowlistDecidesWhichNamesAreAuthored(t *testing.T) {
	granted := func(patterns ...string) tools.SkillPolicyValue {
		return tools.SkillPolicyValue{Granted: true, Patterns: patterns}
	}
	for _, tc := range []struct {
		rule    string
		policy  tools.SkillPolicyValue
		allowed string
		refused string
	}{
		{"a name", granted("karpathy-guidelines"), "karpathy-guidelines", "different-skill"},
		{"a group", granted("doc/*"), "doc/summarizer", "marketing/seo"},
		{"an empty list is every name", granted(), "any-skill", ""},
		{"deny all", granted("-*"), "", "any-skill"},
		{"no policy", tools.SkillPolicyValue{}, "", "any-skill"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			tool, ctx, cleanup := skillDefFixture(t)
			defer cleanup()
			ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Skill = tc.policy })
			author := func(name string) tools.Result {
				op := "create"
				if name == "karpathy-guidelines" { // static: authored by forking it
					op = "fork"
				}
				return execDef(t, tool, ctx, `{"op":"`+op+`","name":"`+name+`","overlay":{"body":"x"}}`)
			}
			if tc.allowed != "" {
				if res := author(tc.allowed); res.IsError {
					t.Errorf("%s was refused: %s", tc.allowed, res.Text)
				}
			}
			if tc.refused != "" {
				wantRefused(t, author(tc.refused), tc.refused, "allowlist")
			}
		})
	}
}
