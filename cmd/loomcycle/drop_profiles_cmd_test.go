package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

func TestDropEmptyProfiles_ListsByDefaultAndDropsOnApply(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close() }()
	doc := &builtin.Document{Store: st, SqlMem: mgr}
	for user, md := range map[string]string{
		"idle":   memory.UserRootTemplate(),
		"edited": memory.UserRootTemplate() + "\nMine.\n",
	} {
		ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{UserID: user, TenantID: "acme"})
		in, _ := json.Marshal(map[string]any{"op": "import_md", "scope": "user", "path": memory.UserRootPath, "markdown": md})
		if r, err := doc.Execute(ctx, in); err != nil || r.IsError {
			t.Fatalf("%s: %v %s", user, err, r.Text)
		}
	}

	for _, step := range []struct {
		apply bool
		want  []string
		left  int
	}{
		{false, []string{"would drop  acme/idle", "kept  acme/edited: the profile differs", "2 user scope(s): would drop 1, kept 1, failed 0", "--apply"}, 2},
		{true, []string{"dropped  acme/idle", "2 user scope(s): dropped 1, kept 1, failed 0"}, 1},
		{true, []string{"1 user scope(s): dropped 0, kept 1, failed 0"}, 1},
	} {
		var out bytes.Buffer
		if err := dropEmptyProfiles(context.Background(), st, mgr, step.apply, &out); err != nil {
			t.Fatal(err)
		}
		for _, w := range step.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("apply=%v: output lacks %q:\n%s", step.apply, w, out.String())
			}
		}
		keys, err := mgr.ListScopes(context.Background())
		if err != nil || len(keys) != step.left {
			t.Errorf("apply=%v: %d scopes left (%v), want %d", step.apply, len(keys), err, step.left)
		}
	}
}

func TestDropEmptyProfiles_RefusesASQLiteDeployment(t *testing.T) {
	cfgPath, _ := auditCmdEnv(t)
	t.Setenv("LOOMCYCLE_SQLMEM_PG_DSN", "")
	var out, errb bytes.Buffer
	if rc := runDropEmptyProfiles([]string{"--config", cfgPath}, &out, &errb); rc != 2 || !strings.Contains(errb.String(), "Postgres SQL Memory") {
		t.Errorf("rc = %d, stderr: %s", rc, errb.String())
	}
}
