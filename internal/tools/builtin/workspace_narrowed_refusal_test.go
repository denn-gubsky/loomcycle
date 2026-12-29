package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A refusal says which side lacks the grant: the agent's definition, or the
// run that started it. Without that the answer named the agent's own grant
// where that grant was whole.
func TestGrantRefusals_NameTheStarterOnlyWhenItNarrowed(t *testing.T) {
	const byStarter = "the run that started this one does not hold it"
	full := tools.DeclaredGrants{
		Workspace: tools.WorkspacePolicyValue{Read: true, Write: true, Exec: true, Open: true, Durable: true, Roots: true},
		GitRemote: tools.GitRemotePolicyValue{Fetch: true, Push: true},
	}
	run := func(p tools.RunPolicy) context.Context {
		return tools.WithRunID(tools.WithRunPolicy(context.Background(), p), "r_1")
	}
	open := tools.WorkspacePolicyValue{Read: true, Open: true}
	for _, tc := range []struct {
		name, input string
		tool        tools.Tool
		held        tools.WorkspacePolicyValue
	}{
		{"an op", `{"op":"list"}`, &Workspace{}, tools.WorkspacePolicyValue{}},
		{"a durable workspace", `{"op":"open","name":"w","lifetime":"durable"}`, &Workspace{}, open},
		{"a user's folder", `{"op":"open","name":"w","root":"home"}`, &Workspace{}, open},
		{"a git push", `{"op":"push","volume":"repo"}`, &Git{}, tools.WorkspacePolicyValue{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, declared := range []tools.DeclaredGrants{full, {}} {
				res, err := tc.tool.Execute(run(tools.RunPolicy{Workspace: tc.held, Declared: declared}), json.RawMessage(tc.input))
				if err != nil || !res.IsError {
					t.Fatalf("err %v, result %q; want a refusal", err, res.Text)
				}
				if !strings.Contains(res.Text, "not_granted") && !strings.Contains(res.Text, "git_remote_not_allowed") {
					t.Fatalf("refused for another reason: %s", res.Text)
				}
				if got, want := strings.Contains(res.Text, byStarter), declared.GitRemote.Push; got != want {
					t.Errorf("names the starter = %v, want %v: %s", got, want, res.Text)
				}
			}
		})
	}
}
