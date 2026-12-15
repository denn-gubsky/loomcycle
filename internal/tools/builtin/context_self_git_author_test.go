package builtin

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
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

// RFC IF Q3: for the shared tenant "", op=self names the address a commit
// uses, labelled by the holder both share: the stored id's label, then the
// pin, then a relabel (a restore adopting another id) seen by both at once.
func TestContextSelf_GitAuthorSharedTenantMatchesTheCommit(t *testing.T) {
	cfg := &config.Config{}
	cfg.Git.Author.Mode = config.GitAuthorModeUser
	run := tools.RunIdentityValue{UserID: "anna", AgentID: "a1"}
	ga := userModeAuthor(&fakeGitDirectory{}, nil)
	c := &Context{Cfg: cfg, Deployment: ga.Deployment}
	check := func(step, wantLabel string) {
		t.Helper()
		ga.Config = cfg.Git.Author.Resolved()
		author, _, _ := ga.identity(gitAuthorCtx(run), "", "")
		res, _ := c.Execute(tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), run), json.RawMessage(`{"op":"self"}`))
		var out struct {
			GitAuthor struct{ Email string } `json:"git_author"`
		}
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatalf("%s: self JSON: %v", step, err)
		}
		want := "anna@" + wantLabel + ".users.loomcycle.invalid"
		if author.Email != want || out.GitAuthor.Email != want {
			t.Errorf("%s: commit %q, op=self %q, want both %q", step, author.Email, out.GitAuthor.Email, want)
		}
	}
	check("stored id", useraddr.DeploymentIDLabel(testDeploymentID))
	const adopted = "ffeeddccbbaa99887766554433221100"
	ga.Deployment.SetID(adopted)
	check("adopted id", useraddr.DeploymentIDLabel(adopted))
	cfg.Git.Author.DeploymentLabel = "home-lab"
	check("pinned", "home-lab")
}
