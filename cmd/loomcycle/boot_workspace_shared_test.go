package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// A live operator token in the store is a principal config load cannot see:
// beside the legacy token it makes two, so the boot refuses a local
// workspace worker without workspace.local_shared. A retired token does not
// count, and the opt-in accepts it.
func TestLocalWorkspaceShared_AStoredOperatorTokenRefusesTheBoot(t *testing.T) {
	ctx := context.Background()
	open := func(t *testing.T, retired bool) teststore.Store {
		t.Helper()
		s, err := teststore.Open(t, filepath.Join(t.TempDir(), "store.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		row := store.OperatorTokenDefRow{DefID: "def_00000000000000a1", Name: "ops", TenantID: "acme", Subject: "ops",
			TokenHash: auth.HashToken("", "lct_ops"), AllowedScopes: []string{"runs:create"}}
		if retired {
			row.RetiredAt = time.Now().Add(-time.Hour)
		}
		if _, err := s.OperatorTokenDefCreate(ctx, row); err != nil {
			t.Fatal(err)
		}
		return s
	}
	cfg := func(mode string, shared bool) *config.Config {
		return &config.Config{Env: config.Env{AuthToken: "legacy"}, Workspace: config.WorkspaceConfig{Mode: mode, LocalShared: shared}}
	}

	err := localWorkspaceSharedError(ctx, cfg(config.WorkspaceModeLocal, false), open(t, false))
	if err == nil || !strings.Contains(err.Error(), "more than one principal") || !strings.Contains(err.Error(), "workspace.local_shared") {
		t.Fatalf("a live stored token: err = %v, want the refusal", err)
	}
	if err := localWorkspaceSharedError(ctx, cfg(config.WorkspaceModeLocal, false), open(t, true)); err != nil {
		t.Errorf("a retired stored token: %v", err)
	}
	if err := localWorkspaceSharedError(ctx, cfg(config.WorkspaceModeLocal, true), open(t, false)); err != nil {
		t.Errorf("local_shared: %v", err)
	}
	if err := localWorkspaceSharedError(ctx, cfg(config.WorkspaceModeRemote, false), open(t, false)); err != nil {
		t.Errorf("mode remote: %v", err)
	}
}

// RFC IO §4.5: workspace.app.allow_host_engine is for a single-person
// install, and a live stored operator token beside the legacy one makes two
// principals config load could not see: the boot refuses it.
func TestWorkspaceAppHostEngine_AStoredOperatorTokenRefusesTheBoot(t *testing.T) {
	ctx := context.Background()
	s, err := teststore.Open(t, filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "def_00000000000000a1", Name: "ops", TenantID: "acme", Subject: "ops",
		TokenHash: auth.HashToken("", "lct_ops"), AllowedScopes: []string{"runs:create"}}); err != nil {
		t.Fatal(err)
	}
	cfg := func(host bool) *config.Config {
		return &config.Config{Env: config.Env{AuthToken: "legacy"}, Workspace: config.WorkspaceConfig{Mode: config.WorkspaceModeRemote,
			App: config.WorkspaceAppConfig{Enabled: true, AllowHostEngine: host}}}
	}
	if err := localWorkspaceSharedError(ctx, cfg(true), s); err == nil || !strings.Contains(err.Error(), "allow_host_engine") {
		t.Fatalf("allow_host_engine with a stored token: err = %v, want the refusal", err)
	}
	if err := localWorkspaceSharedError(ctx, cfg(false), s); err != nil {
		t.Errorf("without allow_host_engine: %v", err)
	}
}
