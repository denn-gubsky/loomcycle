package grpc

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	lchttp "github.com/denn-gubsky/loomcycle/internal/api/http"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IF Q5 over gRPC: DirectoryInspect, the twin of GET /v1/_users/{subject},
// carries git_author only under git.author.mode user, computed by the HTTP
// server's own function (the wiring main.go uses), for the subject in the
// CALLER's tenant.
func TestDirectoryInspect_GitAuthorOnlyInUserModeAndInTheCallersTenant(t *testing.T) {
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "grpc-git-author.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	if err := st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "anna", DisplayName: "Anna K", AccessMode: "tenant", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "boris", DisplayName: "Boris V", AccessMode: "tenant", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UserIdentityCreate(ctx, store.UserIdentityRow{TenantID: "acme", Subject: "boris", Gate: "sso",
		Issuer: "https://idp.example", ExternalSubject: "b-1", Email: "boris@corp.example", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4}}
	httpSrv := lchttp.New(cfg, oneProvider{&answerProvider{}}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	adapter := New(Config{Store: st, CancelReg: cancel.NewRegistry(), Connector: httpSrv, Runner: httpSrv, GitAuthorOf: httpSrv.GitAuthorOf})
	opIn := func(tenant string) context.Context {
		return auth.WithPrincipal(authz.WithMode(ctx, authz.ModeCompat), auth.Principal{
			TenantID: tenant, Subject: "ops", Scopes: []string{auth.ScopeTenant},
		})
	}
	inspect := func(tenant, subject string) *loomcyclepb.GitAuthor {
		t.Helper()
		resp, err := adapter.DirectoryInspect(opIn(tenant), &loomcyclepb.DirectoryInspectRequest{Subject: subject})
		if err != nil {
			t.Fatalf("DirectoryInspect(%s/%s): %v", tenant, subject, err)
		}
		if resp.GetSubject() != subject {
			t.Fatalf("the inspection fields are gone: %v", resp)
		}
		return resp.GetGitAuthor()
	}

	if ga := inspect("acme", "anna"); ga != nil {
		t.Fatalf("git_author in mode operator: %v", ga)
	}

	cfg.Git.Author = config.GitAuthorConfig{Mode: config.GitAuthorModeUser}
	check := func(what string, got *loomcyclepb.GitAuthor, name, email, source string) {
		t.Helper()
		if got.GetName() != name || got.GetEmail() != email || got.GetSource() != source {
			t.Errorf("%s git_author = %v, want {%s %s %s}", what, got, name, email, source)
		}
	}
	check("fallback", inspect("acme", "anna"), "Anna K", "anna@acme.users.loomcycle.invalid", "fallback")
	check("verified", inspect("acme", "boris"), "Boris V", "boris@corp.example", "verified")
	// Another tenant's operator naming the same subject learns nothing of
	// acme's person: not the display name, not the verified address.
	check("other tenant", inspect("globex", "boris"), "boris", "boris@globex.users.loomcycle.invalid", "fallback")
}
