package http

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/useraddr"
)

// RFC IF Q3: for the shared tenant "", the user read (and /v1/_me, which
// calls the same gitAuthorOf), the OIDC fallback email and the commit's own
// policy name one address, labelled by the holder the server shares with
// the Git tool. A pin replaces the stored id's label everywhere, and a
// restore that adopts another id relabels this replica at once.
func TestGitAuthorDeployment_ReadOIDCAndCommitAgreeOnTheSharedTenantLabel(t *testing.T) {
	s, _ := tokenAuthServer(t, "legacy")
	ctx := context.Background()
	const stored = "00112233445566778899aabbccddeeff"
	d := &useraddr.DeploymentLabel{}
	d.SetID(stored)
	s.SetDeploymentLabel(d)
	s.cfg().Git.Author = config.GitAuthorConfig{Mode: config.GitAuthorModeUser}

	check := func(step, wantLabel string) {
		t.Helper()
		want := "anna@" + wantLabel + ".users.loomcycle.invalid"
		read := s.gitAuthorOf(ctx, "", "anna")
		commit := builtin.GitAuthorPolicy(s.cfg().Git.Author.Resolved(), d).Author(ctx, nil, "", "anna")
		claims := s.oidcUserClaims(ctx, config.AppClient{OIDCFallbackEmail: true},
			store.OAuthFamilyRow{Subject: "anna", OIDCScope: "openid email"}, store.UserRow{Subject: "anna"})
		if read == nil || read.Email != want || commit.Email != want || claims["email"] != want {
			t.Errorf("%s: read %+v, commit %q, oidc %v; want all %q", step, read, commit.Email, claims["email"], want)
		}
	}
	check("stored id", useraddr.DeploymentIDLabel(stored))

	const adopted = "ffeeddccbbaa99887766554433221100"
	s.postRestoreRefresh(ctx, &snapshot.RestoreResult{Refresh: snapshot.RestoreRefresh{DeploymentID: adopted}})
	check("after a restore adopting another id", useraddr.DeploymentIDLabel(adopted))

	s.cfg().Git.Author.DeploymentLabel = "home-lab"
	check("pinned", "home-lab")
}
