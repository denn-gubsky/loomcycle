package builtin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// TestVolumeDefTool_OnlyTheCreatorOrAnOperatorRemovesAVolume (review finding
// B-3): who may re-create, delete and purge a volume, by who created it, off a
// run and inside one. A refused call changes neither the row nor the files.
func TestVolumeDefTool_OnlyTheCreatorOrAnOperatorRemovesAVolume(t *testing.T) {
	tool, base, root, done := volumeDefFixture(t)
	t.Cleanup(done)
	exec := execOn(t)(tool)
	member, tenant := []string{auth.ScopeRunsCreate}, []string{auth.ScopeTenant}
	run := func(subject string, scopes []string) context.Context {
		return tools.WithRunID(signIn(base, tools.TierRun, subject, scopes), "r_"+subject)
	}
	nobody := base
	{
		id := tools.RunIdentity(base)
		id.TenantID = "acme"
		nobody = tools.WithCallerTier(tools.WithRunIdentity(base, id), tools.TierRun)
	}
	callers := map[string]context.Context{
		"ops":       signIn(base, tools.TierOperatorPlane, "ops", tenant),
		"dev":       signIn(base, tools.TierMember, "dev", member),
		"carol":     signIn(base, tools.TierMember, "carol", member),
		"ops run":   run("ops", tenant),
		"dev run":   run("dev", member),
		"carol run": run("carol", member),
		"a run":     nobody,
	}
	dir := filepath.Join(root, "acme", "work")
	file := filepath.Join(dir, "notes.txt")
	body := `{"path":"` + dir + `","mode":"rw"}`
	for creator, allowed := range map[string][]string{
		"ops":     {"ops"},
		"dev":     {"ops", "dev"},
		"dev run": {"ops", "dev", "dev run"},
		"ops run": {"ops", "ops run"},
		"a run":   {"ops", "a run"},
		"unknown": {"ops"},
	} {
		for who, ctx := range callers {
			may := strings.Contains("|"+strings.Join(allowed, "|")+"|", "|"+who+"|")
			for _, op := range []string{`{"op":"create","name":"work","mode":"ro"}`, `{"op":"delete","name":"work"}`, `{"op":"purge","name":"work"}`} {
				if creator == "unknown" {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					if _, err := tool.Store.VolumeDefCreate(context.Background(), store.VolumeDefRow{TenantID: "acme", Name: "work", Definition: []byte(body)}); err != nil {
						t.Fatal(err)
					}
				} else if _, text, no := exec(callers[creator], `{"op":"create","name":"work","mode":"rw"}`); no {
					t.Fatalf("%s's create: %s", creator, text)
				}
				if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				_, text, no := exec(ctx, op)
				if no == may {
					t.Errorf("%s on a volume of %s: %s refused=%v: %s", who, creator, op, no, text)
				}
				if no {
					row, err := tool.Store.VolumeDefGetByName(context.Background(), "acme", "work")
					if err != nil || !strings.Contains(string(row.Definition), `"rw"`) {
						t.Errorf("%s on a volume of %s: a refused %s changed the row: %s %v", who, creator, op, row.Definition, err)
					}
					if _, err := os.Stat(file); err != nil {
						t.Errorf("%s on a volume of %s: a refused %s touched the files: %v", who, creator, op, err)
					}
				}
				if _, err := tool.Store.VolumeDefDelete(context.Background(), "acme", "work"); err != nil {
					t.Fatal(err)
				}
				if err := tool.Store.VolumeDefForgetLeftover(context.Background(), "acme", "work"); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// TestVolumeDefTool_AnOperatorsReCreateLeavesTheVolumeItsCreators: changing a
// member's volume does not take it over.
func TestVolumeDefTool_AnOperatorsReCreateLeavesTheVolumeItsCreators(t *testing.T) {
	tool, base, _, done := volumeDefFixture(t)
	t.Cleanup(done)
	exec := execOn(t)(tool)
	dev := signIn(base, tools.TierMember, "dev", []string{auth.ScopeRunsCreate})
	for _, step := range []struct {
		ctx  context.Context
		body string
	}{
		{dev, `{"op":"create","name":"work"}`},
		{signIn(base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant}), `{"op":"create","name":"work","mode":"ro"}`},
		{dev, `{"op":"purge","name":"work"}`},
	} {
		if _, text, no := exec(step.ctx, step.body); no {
			t.Fatalf("%s: %s", step.body, text)
		}
	}
}

// TestVolumeDefTool_ADeletedVolumesFilesStayItsCreators: a delete leaves the
// files, so the name is not free while they are there. A directory no row was
// ever recorded for is an operator's to take over. An empty one is free.
func TestVolumeDefTool_ADeletedVolumesFilesStayItsCreators(t *testing.T) {
	tool, base, root, done := volumeDefFixture(t)
	t.Cleanup(done)
	exec := execOn(t)(tool)
	member := []string{auth.ScopeRunsCreate}
	carol := signIn(base, tools.TierMember, "carol", member)
	dev := signIn(base, tools.TierMember, "dev", member)
	ops := signIn(base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})
	const create, del, purge = `{"op":"create","name":"work"}`, `{"op":"delete","name":"work"}`, `{"op":"purge","name":"work"}`
	dir := filepath.Join(root, "acme", "work")
	file := filepath.Join(dir, "notes.txt")
	ok := func(who string, ctx context.Context, body string) {
		t.Helper()
		if _, text, no := exec(ctx, body); no {
			t.Fatalf("%s: %s: %s", who, body, text)
		}
	}
	refused := func(who string, ctx context.Context) {
		t.Helper()
		for _, body := range []string{create, purge} {
			if _, text, no := exec(ctx, body); !no {
				t.Errorf("%s: %s was accepted: %s", who, body, text)
			}
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("%s: the file is gone: %v", who, err)
		}
	}
	write := func() {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ok("carol", carol, create)
	write()
	ok("carol", carol, del)
	refused("dev", dev)
	refused("carol's run over what carol made by hand", tools.WithRunID(signIn(base, tools.TierRun, "carol", member), "r1"))
	ok("carol takes it back", carol, create)
	ok("carol", carol, del)
	ok("an operator maps it again", ops, create)
	refused("dev, after the operator's create", dev)
	ok("carol still owns it", carol, purge)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the purge left the directory: %v", err)
	}
	ok("dev takes the freed name", dev, create)
	ok("dev", dev, del)
	ok("carol takes a name with an empty directory", carol, create)
	ok("carol", carol, purge)

	write() // files, and no row or record of one
	refused("dev, over an unrecorded directory", dev)
	refused("carol, over an unrecorded directory", carol)
	ok("an operator", ops, create)
	ok("an operator", ops, purge)
}
