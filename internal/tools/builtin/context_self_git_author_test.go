package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IF Q5: op=self reports git_author, what this run's commits would name
// as author, only under git.author mode user for a run that would commit as
// its user; absent where it would commit as the operator.
func TestContextSelf_GitAuthorOnlyWhenTheRunCommitsAsItsUser(t *testing.T) {
	userMode := &config.Config{}
	userMode.Git.Author.Mode = config.GitAuthorModeUser
	for name, tc := range map[string]struct {
		cfg     *config.Config
		ident   tools.RunIdentityValue
		present bool
	}{
		"user mode, a run for anna": {userMode, tools.RunIdentityValue{UserID: "anna", TenantID: "acme"}, true},
		"operator mode":             {&config.Config{}, tools.RunIdentityValue{UserID: "anna", TenantID: "acme"}, false},
		"no user":                   {userMode, tools.RunIdentityValue{TenantID: "acme"}, false},
		"no user scope":             {userMode, tools.RunIdentityValue{UserID: "anna", TenantID: "acme", CredentialsNoUserScope: true}, false},
		"no config":                 {nil, tools.RunIdentityValue{UserID: "anna", TenantID: "acme"}, false},
	} {
		ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tc.ident)
		res, _ := (&Context{Cfg: tc.cfg}).Execute(ctx, json.RawMessage(`{"op":"self"}`))
		if res.IsError {
			t.Fatalf("%s: self: %s", name, res.Text)
		}
		var out struct {
			GitAuthor *struct{ Name, Email, Source string } `json:"git_author"`
		}
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatalf("%s: self JSON: %v", name, err)
		}
		if (out.GitAuthor != nil) != tc.present {
			t.Errorf("%s: git_author present = %v, want %v", name, out.GitAuthor != nil, tc.present)
			continue
		}
		if tc.present && (out.GitAuthor.Name != "anna" || out.GitAuthor.Email != "anna@acme.users.loomcycle.invalid" || out.GitAuthor.Source != "fallback") {
			t.Errorf("%s: git_author = %+v", name, *out.GitAuthor)
		}
	}
}
