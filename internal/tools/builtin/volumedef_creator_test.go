package builtin

import (
	"context"
	"encoding/json"
	"errors"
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
	// The legacy shared token, off a run and in one.
	legacy := auth.WithPrincipal(signIn(base, tools.TierOperatorPlane, "", nil),
		auth.Principal{TenantID: "acme", Subject: "default", Scopes: []string{auth.ScopeAdmin}, Legacy: true})
	const operators = "ops|legacy|open"
	callers := map[string]context.Context{
		"iso":        signIn(base, tools.TierIsolated, "eve", []string{auth.ScopeUser}),
		"legacy":     legacy,
		"legacy run": tools.WithRunID(tools.WithCallerTier(legacy, tools.TierRun), "r_legacy"),
		"open":       tools.WithCallerTier(nobody, tools.TierOperatorPlane),
		"ops":        signIn(base, tools.TierOperatorPlane, "ops", tenant),
		"dev":        signIn(base, tools.TierMember, "dev", member),
		"carol":      signIn(base, tools.TierMember, "carol", member),
		"ops run":    run("ops", tenant),
		"dev run":    run("dev", member),
		"carol run":  run("carol", member),
		"a run":      nobody,
	}
	dir := filepath.Join(root, "acme", "work")
	file := filepath.Join(dir, "notes.txt")
	body := `{"path":"` + dir + `","mode":"rw"}`
	for creator, others := range map[string]string{
		"ops":        "",
		"legacy":     "",
		"open":       "",
		"dev":        "dev",
		"iso":        "iso",
		"dev run":    "dev|dev run",
		"ops run":    "ops run",
		"legacy run": "legacy run",
		"a run":      "a run",
		"unknown":    "",
	} {
		for who, ctx := range callers {
			may := strings.Contains("|"+operators+"|"+others+"|", "|"+who+"|")
			for _, op := range []string{`{"op":"create","name":"work","mode":"ro"}`, `{"op":"delete","name":"work"}`, `{"op":"purge","name":"work"}`} {
				if creator == "unknown" {
					if err := os.MkdirAll(dir, 0o700); err != nil {
						t.Fatal(err)
					}
					if _, err := tool.Store.VolumeDefCreate(context.Background(), store.VolumeDefRow{TenantID: "acme", Name: "work", Definition: []byte(body)}, store.DefPromoter{}); err != nil {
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
				// A clean name for the next case: no row and no leftover.
				left, err := tool.Store.VolumeDefLeftoverCreator(context.Background(), "acme", "work")
				if err != nil {
					t.Fatal(err)
				}
				row, err := tool.Store.VolumeDefGetByName(context.Background(), "acme", "work")
				if isNotFound(err) {
					row, err = tool.Store.VolumeDefCreate(context.Background(), store.VolumeDefRow{TenantID: "acme", Name: "work", Definition: []byte(body)}, left)
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tool.Store.VolumeDefDelete(context.Background(), row, false); err != nil {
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
// ever recorded for is an operator's to take over. An empty one is free. An
// operator's create over somebody's files makes them the operator's, and says
// so without naming the person.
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
	takeOver := func(from string) {
		t.Helper()
		out, text, no := exec(ops, create)
		if w, _ := out["warning"].(string); no || !strings.Contains(w, "files left by "+from+" were") || strings.Contains(w, "carol") {
			t.Fatalf("an operator's create over files of %s: %s", from, text)
		}
	}
	takeOver("a member")
	if _, text, no := exec(carol, purge); !no {
		t.Errorf("carol purged the operator's volume: %s", text)
	}
	ok("the operator owns it", ops, purge)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the purge left the directory: %v", err)
	}
	ok("dev takes the freed name", dev, create)
	ok("dev", dev, del)
	ok("carol takes a name with an empty directory", carol, create)
	ok("carol", carol, purge)

	write() // files, and no row or record of one
	refused("dev, over an unrecorded directory", dev)
	if _, text, _ := exec(carol, create); !strings.Contains(text, "unrecorded owner") || strings.Contains(text, "deleted") {
		t.Errorf("the refusal over an unrecorded directory: %s", text)
	}
	takeOver("an unknown holder")
	ok("an operator", ops, purge)
}

// TestVolumeDefTool_TheSameModeAgainIsANoOpForAnyone: an agent that makes sure
// of its volume at each start is not refused over a volume somebody else
// created. Nothing is written, and only one who may change the volume moves
// where it is mounted.
func TestVolumeDefTool_TheSameModeAgainIsANoOpForAnyone(t *testing.T) {
	tool, base, _, done := volumeDefFixture(t)
	t.Cleanup(done)
	exec := execOn(t)(tool)
	member := []string{auth.ScopeRunsCreate}
	carol := signIn(base, tools.TierMember, "carol", member)
	mounted := func(name string) bool {
		t.Helper()
		_, err := tool.Store.DirentGet(context.Background(), "acme", "tenant", "", "/", name)
		if err != nil && !isNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}
	if _, text, no := exec(carol, `{"op":"create","name":"work"}`); no {
		t.Fatal(text)
	}
	before, err := tool.Store.VolumeDefGetByName(context.Background(), "acme", "work")
	if err != nil {
		t.Fatal(err)
	}
	for who, ctx := range map[string]context.Context{
		"dev":       signIn(base, tools.TierMember, "dev", member),
		"dev run":   tools.WithRunID(signIn(base, tools.TierRun, "dev", member), "r1"),
		"carol run": tools.WithRunID(signIn(base, tools.TierRun, "carol", member), "r2"),
	} {
		out, text, no := exec(ctx, `{"op":"create","name":"work","mode":"rw","mount_at":"/moved"}`)
		if no || out["mode"] != "rw" || out["mount_warning"] == nil || out["mount_at"] != nil {
			t.Errorf("%s: %s", who, text)
		}
		if mounted("moved") {
			t.Errorf("%s moved the mount", who)
		}
	}
	if out, text, no := exec(carol, `{"op":"create","name":"work","mount_at":"/moved"}`); no || out["mount_at"] != "/moved" || !mounted("moved") {
		t.Errorf("the creator could not mount it elsewhere: %s", text)
	}
	after, err := tool.Store.VolumeDefGetByName(context.Background(), "acme", "work")
	if err != nil || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("the row was written: %v, was %v (%v)", after.UpdatedAt, before.UpdatedAt, err)
	}
}

// TestVolumeDefTool_TheDefaultTenantsVolumesHaveACreatorToo: tenant "" is a
// tenant like any other here.
func TestVolumeDefTool_TheDefaultTenantsVolumesHaveACreatorToo(t *testing.T) {
	tool, base, root, done := volumeDefFixture(t)
	t.Cleanup(done)
	exec := execOn(t)(tool)
	by := func(subject string) context.Context {
		ctx := auth.WithPrincipal(base, auth.Principal{Subject: subject, Scopes: []string{auth.ScopeRunsCreate}})
		return tools.WithCallerTier(ctx, tools.TierMember)
	}
	if _, text, no := exec(by("carol"), `{"op":"create","name":"work"}`); no {
		t.Fatal(text)
	}
	if err := os.WriteFile(filepath.Join(root, "_shared", "work", "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		who, body string
		refused   bool
	}{
		{"dev", `{"op":"purge","name":"work"}`, true},
		{"carol", `{"op":"delete","name":"work"}`, false},
		{"dev", `{"op":"create","name":"work"}`, true},
		{"carol", `{"op":"create","name":"work"}`, false},
		{"carol", `{"op":"purge","name":"work"}`, false},
	} {
		if _, text, no := exec(by(step.who), step.body); no != step.refused {
			t.Errorf("%s: %s refused=%v: %s", step.who, step.body, no, text)
		}
	}
}

// volumeStoreHook fails the reads the creator check is made of, or lets
// another call in ahead of one.
type volumeStoreHook struct {
	store.Store
	getErr, leftErr error
	// beforeGet runs ahead of the VolumeDefGetByName with that number, from
	// 1; beforeWrite once, ahead of a create, an update or a delete.
	beforeGet   map[int]func()
	beforeWrite func()
	gets        int
}

func (h *volumeStoreHook) race() {
	if f := h.beforeWrite; f != nil {
		h.beforeWrite = nil
		f()
	}
}

func (h *volumeStoreHook) VolumeDefCreate(ctx context.Context, row store.VolumeDefRow, left store.DefPromoter) (store.VolumeDefRow, error) {
	h.race()
	return h.Store.VolumeDefCreate(ctx, row, left)
}

func (h *volumeStoreHook) VolumeDefUpdate(ctx context.Context, read store.VolumeDefRow, definition json.RawMessage) (store.VolumeDefRow, error) {
	h.race()
	return h.Store.VolumeDefUpdate(ctx, read, definition)
}

func (h *volumeStoreHook) VolumeDefGetByName(ctx context.Context, tenantID, name string) (store.VolumeDefRow, error) {
	h.gets++
	if f := h.beforeGet[h.gets]; f != nil {
		f()
	}
	if h.getErr != nil {
		return store.VolumeDefRow{}, h.getErr
	}
	return h.Store.VolumeDefGetByName(ctx, tenantID, name)
}

func (h *volumeStoreHook) VolumeDefLeftoverCreator(ctx context.Context, tenantID, name string) (store.DefPromoter, error) {
	if h.leftErr != nil {
		return store.DefPromoter{}, h.leftErr
	}
	return h.Store.VolumeDefLeftoverCreator(ctx, tenantID, name)
}

func (h *volumeStoreHook) VolumeDefDelete(ctx context.Context, row store.VolumeDefRow, filesLeft bool) (bool, error) {
	h.race()
	return h.Store.VolumeDefDelete(ctx, row, filesLeft)
}

// TestVolumeDefTool_AnUnreadableCreatorRefuses: when it cannot be read whose a
// volume or the files under its name are, nothing is changed, for its creator
// and for an operator too. A directory that cannot be read counts as holding
// files.
func TestVolumeDefTool_AnUnreadableCreatorRefuses(t *testing.T) {
	tool, base, root, done := volumeDefFixture(t)
	t.Cleanup(done)
	st, exec := tool.Store, execOn(t)(tool)
	dev := signIn(base, tools.TierMember, "dev", []string{auth.ScopeRunsCreate})
	callers := map[string]context.Context{"dev": dev, "ops": signIn(base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})}
	file := filepath.Join(root, "acme", "work", "notes.txt")
	if _, text, no := exec(dev, `{"op":"create","name":"work"}`); no {
		t.Fatal(text)
	}
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused := func(body string) {
		t.Helper()
		for who, ctx := range callers {
			if _, text, no := exec(ctx, body); !no || strings.Contains(text, "not found") {
				t.Errorf("%s: %s: %s", who, body, text)
			}
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("%s touched the files: %v", body, err)
		}
	}
	tool.Store = &volumeStoreHook{Store: st, getErr: errors.New("store down")}
	for _, body := range []string{`{"op":"create","name":"work"}`, `{"op":"create","name":"work","mode":"ro"}`, `{"op":"delete","name":"work"}`, `{"op":"purge","name":"work"}`} {
		refused(body)
	}
	tool.Store = st
	if _, text, no := exec(dev, `{"op":"delete","name":"work"}`); no {
		t.Fatal(text)
	}
	tool.Store = &volumeStoreHook{Store: st, leftErr: errors.New("store down")}
	refused(`{"op":"create","name":"work"}`)
	tool.Store = st

	if os.Geteuid() == 0 {
		return // root reads every directory
	}
	closed := filepath.Join(root, "acme", "closed")
	if err := os.Mkdir(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	if _, text, no := exec(dev, `{"op":"create","name":"closed"}`); !no || !strings.Contains(text, "unrecorded owner") {
		t.Errorf("a member took over a directory that cannot be read: %s", text)
	}
}

// TestVolumeDefTool_ARemovalStopsAtAVolumeThatTookTheName: the volume is
// deleted and its name taken by somebody else after the check. A delete leaves
// the new volume, and a purge its files as well.
func TestVolumeDefTool_ARemovalStopsAtAVolumeThatTookTheName(t *testing.T) {
	for op, arm := range map[string]func(*volumeStoreHook, func()){
		"delete": func(h *volumeStoreHook, f func()) { h.beforeWrite = f },
		"purge":  func(h *volumeStoreHook, f func()) { h.beforeGet = map[int]func(){2: f} },
	} {
		t.Run(op, func(t *testing.T) {
			tool, base, root, done := volumeDefFixture(t)
			t.Cleanup(done)
			other := &VolumeDef{Store: tool.Store, Cfg: tool.Cfg, MaxNameLen: tool.MaxNameLen}
			exec, meanwhile := execOn(t)(tool), execOn(t)(other)
			member := []string{auth.ScopeRunsCreate}
			dev, carol := signIn(base, tools.TierMember, "dev", member), signIn(base, tools.TierMember, "carol", member)
			if _, text, no := exec(dev, `{"op":"create","name":"work"}`); no {
				t.Fatal(text)
			}
			file := filepath.Join(root, "acme", "work", "notes.txt")
			ran := false
			h := &volumeStoreHook{Store: tool.Store}
			arm(h, func() {
				ran = true
				if _, text, no := meanwhile(dev, `{"op":"purge","name":"work"}`); no {
					t.Fatal(text)
				}
				if _, text, no := meanwhile(carol, `{"op":"create","name":"work"}`); no {
					t.Fatal(text)
				}
				if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			})
			tool.Store = h
			if _, text, no := exec(dev, `{"op":"`+op+`","name":"work"}`); !no || !ran {
				t.Errorf("accepted (raced %v): %s", ran, text)
			}
			if _, err := os.Stat(file); err != nil {
				t.Errorf("carol's file: %v", err)
			}
			if _, text, no := meanwhile(carol, `{"op":"purge","name":"work"}`); no {
				t.Errorf("carol cannot purge the volume carol created: %s", text)
			}
		})
	}
}

// TestVolumeDefTool_ACreateJudgesAgainWhatChangedBeforeItsWrite: carol acts
// between dev's check and dev's write. dev's create then answers for what is
// there by that time and overwrites nothing of carol's.
func TestVolumeDefTool_ACreateJudgesAgainWhatChangedBeforeItsWrite(t *testing.T) {
	const create, createRO = `{"op":"create","name":"work"}`, `{"op":"create","name":"work","mode":"ro"}`
	const del, purge = `{"op":"delete","name":"work"}`, `{"op":"purge","name":"work"}`
	for name, tc := range map[string]struct {
		devHas   bool // dev made the volume first, rw
		devPurge bool // and purges it before carol acts
		carol    []string
		write    bool // a file lands after carol's first call
		dev      string
		refusal  string // "" is success
		mode     string // of the volume that stands; "" is none
	}{
		"another mode":     {carol: []string{createRO}, dev: create, refusal: "created by another member", mode: "ro"},
		"the same mode":    {carol: []string{create}, dev: create, mode: "rw"},
		"files left":       {carol: []string{create, del}, write: true, dev: create, refusal: "files of a deleted volume created by another member"},
		"a changed volume": {devHas: true, devPurge: true, carol: []string{create}, dev: createRO, refusal: "created by another member", mode: "rw"},
	} {
		t.Run(name, func(t *testing.T) {
			tool, base, root, done := volumeDefFixture(t)
			t.Cleanup(done)
			st := tool.Store
			exec, meanwhile := execOn(t)(tool), execOn(t)(&VolumeDef{Store: st, Cfg: tool.Cfg, MaxNameLen: tool.MaxNameLen})
			member := []string{auth.ScopeRunsCreate}
			dev, carol := signIn(base, tools.TierMember, "dev", member), signIn(base, tools.TierMember, "carol", member)
			must := func(ctx context.Context, body string) {
				t.Helper()
				if _, text, no := meanwhile(ctx, body); no {
					t.Fatalf("%s: %s", body, text)
				}
			}
			if tc.devHas {
				must(dev, create)
			}
			ran := false
			tool.Store = &volumeStoreHook{Store: st, beforeWrite: func() {
				ran = true
				if tc.devPurge {
					must(dev, purge)
				}
				for i, body := range tc.carol {
					must(carol, body)
					if tc.write && i == 0 {
						if err := os.WriteFile(filepath.Join(root, "acme", "work", "notes.txt"), []byte("x"), 0o600); err != nil {
							t.Fatal(err)
						}
					}
				}
			}}
			_, text, no := exec(dev, tc.dev)
			if !ran || no != (tc.refusal != "") || !strings.Contains(text, tc.refusal) {
				t.Errorf("raced %v, refused %v: %s", ran, no, text)
			}
			if tc.mode == "" {
				must(carol, create) // the files are still carol's to take back
				return
			}
			row, err := st.VolumeDefGetByName(context.Background(), "acme", "work")
			if err != nil || row.Creator.Subject == nil || row.Creator.Subject.Subject != "carol" || !strings.Contains(string(row.Definition), `"`+tc.mode+`"`) {
				t.Errorf("the volume that stands: %+v %s %v", row.Creator, row.Definition, err)
			}
		})
	}
}
