package http

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/dynvol"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// fileTwinFixture is a server with a dynamic root, a static "work" volume,
// and the File and Document tools on a real store and SQL Memory.
type fileTwinFixture struct {
	srv     *Server
	st      store.Store
	dynRoot string
	docs    *builtin.Document
}

func newFileTwinFixture(t *testing.T) *fileTwinFixture {
	t.Helper()
	dynRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Volumes: map[string]config.Volume{
			"pool": {Path: dynRoot, Mode: "rw", DynamicRoot: true},
			"work": {Path: work, Mode: "rw"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "file_twin.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	docs := &builtin.Document{Store: st, SqlMem: mgr}
	file := &builtin.File{Docs: docs, Provenance: st}
	srv := New(cfg, &stubResolver{p: &scriptedProvider{}}, []tools.Tool{file, docs}, concurrency.New(4, 4, time.Second), st)
	srv.sqlMem = mgr
	return &fileTwinFixture{srv: srv, st: st, dynRoot: dynRoot, docs: docs}
}

// run creates a top-level run of user in tenant, or a sub-run of parent.
func (f *fileTwinFixture) run(t *testing.T, tenant, user, parent string) string {
	t.Helper()
	ctx := context.Background()
	sess, err := f.st.CreateSession(ctx, tenant, "agent", user)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.st.CreateRun(ctx, sess.ID, store.RunIdentity{TenantID: tenant, UserID: user, ParentRunID: parent})
	if err != nil {
		t.Fatal(err)
	}
	return r.ID
}

// capture keeps one file in the inbox of the tree rooted at root, as a run of
// that tree does: through the server's tree state. live leaves the tree
// registered in this process, as a running tree is.
func (f *fileTwinFixture) capture(t *testing.T, root, tenant, name, origin string, data []byte, live bool) inbox.Record {
	t.Helper()
	if !live {
		set, release := f.srv.treeSets.acquire(root)
		defer release()
		return f.captureInto(t, set, root, tenant, inbox.Item{Name: name, Origin: origin}, data)
	}
	return f.captureItem(t, root, tenant, inbox.Item{Name: name, Origin: origin}, data)
}

// captureItem keeps it into a live tree, the item as given.
func (f *fileTwinFixture) captureItem(t *testing.T, root, tenant string, it inbox.Item, data []byte) inbox.Record {
	t.Helper()
	set, _ := f.srv.treeSets.acquire(root)
	return f.captureInto(t, set, root, tenant, it, data)
}

func (f *fileTwinFixture) captureInto(t *testing.T, set *tools.EphemeralVolumeSet, root, tenant string, it inbox.Item, data []byte) inbox.Record {
	t.Helper()
	ctx := tools.WithEphemeralVolumes(context.Background(), set)
	ctx = inbox.With(ctx, f.srv.inboxService(), f.srv.treeSets.inbox(root))
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{RootRunID: root, TenantID: tenant})
	ctx = tools.WithRunID(ctx, root)
	res := inbox.Capture(ctx, it, data)
	if !res.Kept {
		t.Fatalf("capture: %s", res.Stub)
	}
	return res.Record
}

// sessionCtx is what an MCP session's call carries: the principal, and the
// identity and grants the session stamps for it.
func sessionCtx(p auth.Principal) context.Context {
	ctx := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), p)
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: p.Subject, TenantID: p.TenantID, AgentID: "a_mcp-operator"})
	ctx = tools.WithAgentName(ctx, "mcp-operator")
	// Stamped as the MCP transport stamps it (internal/api/mcp/context.go):
	// without it the call reads as a run's, and an off-run gate never fires.
	ctx = tools.WithCallerTier(ctx, tools.TierForPrincipal(p, true, p.TenantID))
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Tools = []string{"*"}
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"agent", "user", "tenant"}}
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"agent", "user", "tenant"}}
	})
}

var (
	twinOwner    = auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}
	twinOperator = auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeTenant}}
	twinOutsider = auth.Principal{TenantID: "evil", Subject: "mallory", Scopes: []string{auth.ScopeTenant}}
	// twinReader is a member that owns none of the runs: neither the run's
	// owner nor an operator, so it may not read them either.
	twinReader = auth.Principal{TenantID: "acme", Subject: "dave", Scopes: []string{auth.ScopeRunsRead}}
	twinAdmin  = auth.Principal{TenantID: "", Subject: "root", Scopes: []string{auth.ScopeAdmin}}
)

func (f *fileTwinFixture) call(t *testing.T, p auth.Principal, in map[string]any) (map[string]any, string, bool) {
	t.Helper()
	raw, _ := json.Marshal(in)
	res, err := f.srv.File(sessionCtx(p), raw)
	if err != nil {
		t.Fatalf("File(%s): %v", raw, err)
	}
	var out map[string]any
	if !res.IsError {
		if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
			t.Fatalf("decode %q: %v", res.Text, err)
		}
	}
	return out, res.Text, res.IsError
}

// The run's reader lists and stats its inbox; while the tree runs here, stat
// reports what the runtime recorded, origin included.
func TestFileTwin_ReaderListsAndStatsTheRunsInbox(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "report.pdf", "mcp:ms365/get-attachment", []byte("%PDF-1.7\nhello"), true)

	out, text, isErr := f.call(t, twinOperator, map[string]any{"run_id": runID, "op": "ls", "path": "volume:inbox:documents"})
	if isErr {
		t.Fatalf("ls: %s", text)
	}
	if !strings.Contains(text, rec.Ref) {
		t.Fatalf("ls does not list %s: %v", rec.Ref, out)
	}
	out, text, isErr = f.call(t, twinOperator, map[string]any{"run_id": runID, "op": "stat", "path": rec.Ref})
	if isErr || out["origin"] != "mcp:ms365/get-attachment" || out["sha256"] != rec.SHA256 {
		t.Fatalf("stat = %v %s", out, text)
	}
}

// With no run of the tree in this process, the twin still reads the inbox
// on disk; what only the live tree recorded (the origin) is unknown.
func TestFileTwin_ReadsAnInboxWithNoLiveTree(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "report.pdf", "mcp:ms365/get-attachment", []byte("%PDF-1.7\nhello"), false)

	out, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "stat", "path": rec.Ref})
	if isErr || out["origin"] != "unknown" || out["sha256"] != rec.SHA256 {
		t.Fatalf("stat = %v %s", out, text)
	}
}

// Another tenant's run, and an id that names no run, get the same answer.
func TestFileTwin_AnotherTenantsRunIsNotFound(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	f.capture(t, runID, "acme", "report.pdf", "http", []byte("%PDF-1.7\nhello"), true)

	_, cross, isErr := f.call(t, twinOutsider, map[string]any{"run_id": runID, "op": "ls"})
	if !isErr {
		t.Fatalf("another tenant listed the inbox: %s", cross)
	}
	_, missing, _ := f.call(t, twinOutsider, map[string]any{"run_id": "run_nosuch", "op": "ls"})
	if strings.Replace(cross, runID, "X", 1) != strings.Replace(missing, "run_nosuch", "X", 1) {
		t.Errorf("cross-tenant %q differs from missing %q", cross, missing)
	}
	// An admin sees every tenant's runs.
	if _, text, isErr := f.call(t, twinAdmin, map[string]any{"run_id": runID, "op": "ls"}); isErr {
		t.Errorf("admin ls: %s", text)
	}
}

// rm, clear and extract change the run's inbox: the run's owner and an admin
// may, a member who does not own the run may not (it may not read it either).
func TestFileTwin_ChangingTheInboxNeedsTheOwnerOrAnAdmin(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	a := f.capture(t, runID, "acme", "a.txt", "http", []byte("first file\n"), true)
	b := f.capture(t, runID, "acme", "b.txt", "http", []byte("second file\n"), true)
	dir := dynvol.DerivedEphemeralPath(f.dynRoot, runID, inbox.Name)

	for _, op := range []map[string]any{
		{"run_id": runID, "op": "rm", "path": a.Ref},
		{"run_id": runID, "op": "clear"},
		{"run_id": runID, "op": "extract", "path": a.Ref},
	} {
		if _, text, isErr := f.call(t, twinReader, op); !isErr || !strings.Contains(text, "not found") {
			t.Errorf("%v by a non-owner = %s", op["op"], text)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(a.Path))); err != nil {
		t.Fatalf("a refused rm removed the file: %v", err)
	}

	if _, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "rm", "path": a.Ref}); isErr {
		t.Fatalf("owner rm: %s", text)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(a.Path))); !os.IsNotExist(err) {
		t.Errorf("owner rm left the file: %v", err)
	}
	if _, text, isErr := f.call(t, twinAdmin, map[string]any{"run_id": runID, "op": "clear"}); isErr {
		t.Fatalf("admin clear: %s", text)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(b.Path))); !os.IsNotExist(err) {
		t.Errorf("admin clear left the file: %v", err)
	}
}

// A tenant operator is the admin of its own tenant: it may change the inbox of
// any run there, as the owner may. Another tenant's operator still gets the
// not-found a missing run gets, for the writing ops as for the reading ones.
func TestFileTwin_TenantOperatorChangesItsOwnTenantsInbox(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	a := f.capture(t, runID, "acme", "a.txt", "http", []byte("first file\n"), true)
	b := f.capture(t, runID, "acme", "b.txt", "http", []byte("second file\n"), true)
	dir := dynvol.DerivedEphemeralPath(f.dynRoot, runID, inbox.Name)

	for _, in := range []map[string]any{
		{"run_id": runID, "op": "rm", "path": a.Ref},
		{"run_id": runID, "op": "clear"},
	} {
		_, cross, isErr := f.call(t, twinOutsider, in)
		in["run_id"] = "run_nosuch"
		_, missing, _ := f.call(t, twinOutsider, in)
		in["run_id"] = runID
		if !isErr || strings.Replace(cross, runID, "X", 1) != strings.Replace(missing, "run_nosuch", "X", 1) {
			t.Errorf("%v by another tenant's operator = %q, want the missing run's %q", in["op"], cross, missing)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(a.Path))); err != nil {
		t.Fatalf("another tenant's operator removed the file: %v", err)
	}

	if _, text, isErr := f.call(t, twinOperator, map[string]any{"run_id": runID, "op": "rm", "path": a.Ref}); isErr {
		t.Fatalf("tenant operator rm: %s", text)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(a.Path))); !os.IsNotExist(err) {
		t.Errorf("tenant operator rm left the file: %v", err)
	}
	if _, text, isErr := f.call(t, twinOperator, map[string]any{"run_id": runID, "op": "clear"}); isErr {
		t.Fatalf("tenant operator clear: %s", text)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(b.Path))); !os.IsNotExist(err) {
		t.Errorf("tenant operator clear left the file: %v", err)
	}
}

// An inbox made read-only by its run stays read-only to its owner here: the
// twin asks the tree's record before it writes.
func TestFileTwin_OwnerCannotRemoveFromAReadOnlyInbox(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	a := f.capture(t, runID, "acme", "a.txt", "http", []byte("first file\n"), true)
	ctx := context.Background()
	rows, err := f.st.EphemeralVolumeListByRun(ctx, runID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %v %v", rows, err)
	}
	if _, err := f.st.EphemeralVolumeSetReadOnly(ctx, runID, inbox.Name); err != nil {
		t.Fatal(err)
	}
	if _, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "rm", "path": a.Ref}); !isErr || !strings.Contains(text, "read-only") {
		t.Fatalf("rm from a read-only inbox = %s", text)
	}
}

// A sub-run's inbox is its tree's.
func TestFileTwin_SubRunNamesItsTreesInbox(t *testing.T) {
	f := newFileTwinFixture(t)
	parent := f.run(t, "acme", "alice", "")
	child := f.run(t, "acme", "alice", parent)
	rec := f.capture(t, parent, "acme", "photo.png", "mcp:x/y", fileTwinPNG(), true)
	if _, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": child, "op": "stat", "path": rec.Ref}); isErr {
		t.Fatalf("stat via the sub-run: %s", text)
	}
}

// A finished tree's inbox was deleted with it, and the answer says so; a run
// that kept nothing yet says that instead.
func TestFileTwin_FinishedRunsInboxIsGone(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "a.txt", "http", []byte("first file\n"), true)
	f.srv.purgeEphemeralVolumesForRun(runID)
	if err := f.st.FinishRun(context.Background(), runID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	if _, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "stat", "path": rec.Ref}); !isErr || !strings.Contains(text, "inbox is gone") {
		t.Fatalf("stat after the run ended = %s", text)
	}
	fresh := f.run(t, "acme", "alice", "")
	if _, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": fresh, "op": "ls"}); !isErr || !strings.Contains(text, "nothing has been kept") {
		t.Fatalf("ls of a run that kept nothing = %s", text)
	}
}

// mkTwinVolume records a dynamic volume of tenant and makes its directory.
func (f *fileTwinFixture) mkVolume(t *testing.T, tenant, name, mode string) string {
	t.Helper()
	dir, _, err := dynvol.Provision(f.dynRoot, tenant, name)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"path": dir, "mode": mode})
	if _, err := f.st.VolumeDefCreate(context.Background(), store.VolumeDefRow{TenantID: tenant, Name: name, Definition: body}, store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// keep copies into a read-write dynamic volume of the CALLER's tenant, at the
// path the runtime derives for it. A read-only one, a configured one and
// another tenant's are refused.
func TestFileTwin_KeepCopiesIntoTheCallersDynamicVolume(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "minutes.txt", "http", []byte("the minutes\n"), true)
	docs := f.mkVolume(t, "acme", "docs", "rw")
	f.mkVolume(t, "acme", "archive", "ro")
	f.mkVolume(t, "other", "theirs", "rw")

	if err := os.MkdirAll(filepath.Join(docs, "board"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "keep", "from": rec.Ref, "to": "volume:docs:board/"})
	if isErr {
		t.Fatalf("keep: %s", text)
	}
	if b, err := os.ReadFile(filepath.Join(docs, "board", "minutes.txt")); err != nil || string(b) != "the minutes\n" {
		t.Fatalf("kept file = %q %v (result %v)", b, err, out)
	}
	for to, want := range map[string]string{
		"volume:archive:x.txt": "read-only",
		"volume:work:x.txt":    "configured volume",
		"volume:theirs:x.txt":  "no volume named",
		"volume:inbox:x.txt":   "deleted with the run",
		"volume:x.txt":         "must name a volume",
	} {
		if _, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "keep", "from": rec.Ref, "to": to}); !isErr || !strings.Contains(text, want) {
			t.Errorf("keep to %s = %s, want %q", to, text, want)
		}
	}
}

// corruptVolumeStore answers a volume read as the store does for a row whose
// recorded creator cannot be decoded.
type corruptVolumeStore struct{ store.Store }

func (corruptVolumeStore) VolumeDefGetByName(context.Context, string, string) (store.VolumeDefRow, error) {
	return store.VolumeDefRow{}, store.ErrVolumeCorrupt
}

// A damaged volume row, whichever half of it is damaged, is refused with the
// next step: retrying does not help, an operator has to repair it.
func TestFileTwin_KeepRefusesACorruptVolumeWithANextStep(t *testing.T) {
	for name, corrupt := range map[string]func(t *testing.T, f *fileTwinFixture){
		"definition": func(t *testing.T, f *fileTwinFixture) {
			if _, err := f.st.VolumeDefCreate(context.Background(), store.VolumeDefRow{TenantID: "acme", Name: "docs", Definition: json.RawMessage(`{"mode":5}`)}, store.DefPromoter{}); err != nil {
				t.Fatal(err)
			}
		},
		"record": func(_ *testing.T, f *fileTwinFixture) { f.srv.store = corruptVolumeStore{f.st} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFileTwinFixture(t)
			runID := f.run(t, "acme", "alice", "")
			rec := f.capture(t, runID, "acme", "minutes.txt", "http", []byte("the minutes\n"), true)
			corrupt(t, f)
			raw, _ := json.Marshal(map[string]any{"run_id": runID, "op": "keep", "from": rec.Ref, "to": "volume:docs:x.txt"})
			res, err := f.srv.File(sessionCtx(twinOwner), raw)
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsError || !strings.Contains(res.Text, "unreadable record") {
				t.Fatalf("keep into a corrupt volume = %s", res.Text)
			}
			if res.ErrorInfo == nil || res.ErrorInfo.Retryable || res.ErrorInfo.Description != "Ask an operator to repair the volume." {
				t.Errorf("error info = %+v", res.ErrorInfo)
			}
		})
	}
}

// keep writes into the tenant's volumes, so a member that does not own the
// run may not: not even with overwrite, and nothing is written. The owner's
// access rules apply too: a volume its rules let it only read is refused.
func TestFileTwin_KeepNeedsTheOwnerOrAnAdmin(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "minutes.txt", "http", []byte("the minutes\n"), true)
	docs := f.mkVolume(t, "acme", "docs", "rw")
	target := filepath.Join(docs, "minutes.txt")
	if err := os.WriteFile(target, []byte("theirs\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, in := range []map[string]any{
		{"run_id": runID, "op": "keep", "from": rec.Ref, "to": "volume:docs:new.txt"},
		{"run_id": runID, "op": "keep", "from": rec.Ref, "to": "volume:docs:minutes.txt", "overwrite": true},
	} {
		if _, text, isErr := f.call(t, twinReader, in); !isErr || !strings.Contains(text, "not found") {
			t.Errorf("keep %v by a reader = %s", in, text)
		}
	}
	if _, err := os.Stat(filepath.Join(docs, "new.txt")); !os.IsNotExist(err) {
		t.Errorf("a refused keep wrote a file: %v", err)
	}
	if b, _ := os.ReadFile(target); string(b) != "theirs\n" {
		t.Errorf("a refused overwrite replaced the file: %q", b)
	}

	// The owner whose rules deny writing to the volume.
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "acme", ID: "alice"},
		Bindings: []authz.Binding{{ACL: "a", SubjectKind: authz.SubjectTenant}},
		ACLs: map[string]authz.ACLVersion{"a": {ACL: authz.ACL{Name: "a", Rules: []authz.Rule{
			{Effect: authz.Deny, Actions: []string{"write"}, Resources: []string{"volume:docs"}},
		}}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	ruled := twinOwner
	ruled.Effective = eff
	if _, text, isErr := f.call(t, ruled, map[string]any{"run_id": runID, "op": "keep", "from": rec.Ref, "to": "volume:docs:new.txt"}); !isErr || !strings.Contains(text, "access rules") {
		t.Errorf("keep against a write deny = %s", text)
	}
	if _, err := os.Stat(filepath.Join(docs, "new.txt")); !os.IsNotExist(err) {
		t.Errorf("a keep the rules deny wrote a file: %v", err)
	}
	// The admin may.
	if _, text, isErr := f.call(t, twinAdmin, map[string]any{"run_id": runID, "op": "keep", "from": rec.Ref, "to": "volume:shared:new.txt"}); isErr && !strings.Contains(text, "no volume named") {
		t.Errorf("admin keep = %s", text)
	}
}

// import builds the Document in the CALLER's own user scope, not the run's
// user's: here a tenant operator imports what the run's owner extracted.
func TestFileTwin_ImportBuildsTheDocumentInTheCallersScope(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "notes.md", "mcp:ms365/get-attachment", []byte("# Notes\n\n## Decision\n\nApprove the budget.\n"), true)

	ex, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "extract", "path": rec.Ref})
	if isErr {
		t.Fatalf("extract: %s", text)
	}
	out, text, isErr := f.call(t, twinOperator, map[string]any{"run_id": runID, "op": "import", "path": ex["ref"], "doc_path": "/board/notes"})
	if isErr {
		t.Fatalf("import: %s", text)
	}
	docID, _ := out["document_id"].(string)
	if docID == "" || out["source"] != "mcp:ms365/get-attachment" {
		t.Fatalf("import = %v", out)
	}
	get := json.RawMessage(`{"op":"get_document","scope":"user","path":"/board/notes"}`)
	res, err := f.docs.Execute(sessionCtx(twinOperator), get)
	if err != nil || res.IsError || !strings.Contains(res.Text, docID) {
		t.Fatalf("the importer's get_document = %+v %v", res, err)
	}
	if res, err := f.docs.Execute(sessionCtx(twinOwner), get); err != nil || !res.IsError {
		t.Errorf("the run owner's user scope holds the importer's document: %+v %v", res, err)
	}
}

// Headings reach the File tool from outside a run too: the twin's own field
// list takes them, and the document is structured and keeps the capture
// record of the file it came from.
func TestFileTwin_ImportTakesHeadings(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "reg.md", "mcp:ms365/download-bytes",
		[]byte("Положення\n1. Загальні положення\n1. Текст пункту.\n2. Ще один пункт.\n"), true)
	out, text, isErr := f.call(t, twinOperator, map[string]any{"run_id": runID, "op": "import", "path": rec.Ref,
		"headings": []any{
			map[string]any{"line": 2, "level": 2, "as": "heading"},
			map[string]any{"line": 3, "level": 3, "as": "marker", "title": "1. Текст пункту"},
		}})
	if isErr {
		t.Fatalf("import: %s", text)
	}
	p, _ := out["provenance"].(map[string]any)
	s, _ := p["structured"].(map[string]any)
	if s["headings"] != float64(2) || p["sha256"] != rec.SHA256 {
		t.Errorf("provenance = %v, want the capture record and 2 structured headings", p)
	}
	if n, _ := out["chunks"].(float64); n != 3 {
		t.Errorf("chunks = %v, want 3 (root, section, пункт)", out["chunks"])
	}
}

// A level entry reaches the File tool from outside a run: the twin's typed
// headings carry as "level", and the re-levelled heading is counted.
func TestFileTwin_ImportTakesALevelEntry(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "reg.md", "mcp:ms365/download-bytes",
		[]byte("# Положення\n#### 1. Загальні положення\nТекст.\n"), true)
	out, text, isErr := f.call(t, twinOperator, map[string]any{"run_id": runID, "op": "import", "path": rec.Ref,
		"headings": []any{map[string]any{"line": 2, "level": 2, "as": "level"}}})
	if isErr {
		t.Fatalf("import: %s", text)
	}
	p, _ := out["provenance"].(map[string]any)
	s, _ := p["structured"].(map[string]any)
	if s["headings"] != float64(1) || s["relevelled"] != float64(1) || p["sha256"] != rec.SHA256 {
		t.Errorf("provenance = %v, want the capture record and 1 re-levelled heading", p)
	}
}

// structure reaches extract from outside a run: the twin's field list takes
// it, and the result counts what heading recovery did.
func TestFileTwin_ExtractTakesStructure(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	page := `<html><head><title>Notes</title></head><body><p><b>Decision</b></p>` +
		`<p>The board approved the budget for the coming year after a short discussion of the risks.</p></body></html>`
	rec := f.capture(t, runID, "acme", "notes.html", "mcp:ms365/get-attachment", []byte(page), true)
	ex, text, isErr := f.call(t, twinOwner, map[string]any{"run_id": runID, "op": "extract", "path": rec.Ref,
		"structure": map[string]any{"infer_headings": true}})
	if isErr {
		t.Fatalf("extract: %s", text)
	}
	if ex["inferred_headings"] != float64(1) {
		t.Errorf("extract = %v, want inferred_headings 1", ex)
	}
}

// download and upload, and paths outside the inbox, are refused before the
// run is read.
func TestFileTwin_RefusesTransfersAndPathsOutsideTheInbox(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	f.capture(t, runID, "acme", "a.txt", "http", []byte("first file\n"), true)
	for _, in := range []map[string]any{
		{"run_id": runID, "op": "download", "url": "https://example.com/a.pdf"},
		{"run_id": runID, "op": "upload", "from": "volume:inbox:documents/a.txt", "url": "https://example.com/u"},
		{"run_id": runID, "op": "stat", "path": "volume:work:secret.txt"},
		{"run_id": runID, "op": "ls", "path": "volume:"},
		{"run_id": runID, "op": "keep", "from": "volume:work:secret.txt", "to": "volume:docs:x"},
		{"run_id": "../etc", "op": "ls"},
	} {
		if _, text, isErr := f.call(t, twinAdmin, in); !isErr {
			t.Errorf("%v was not refused: %s", in, text)
		}
	}
}

// fileTwinPNG is a valid 1x1 PNG.
func fileTwinPNG() []byte {
	return []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
}

// The input is decoded strictly, and the File tool is handed the input that
// was authorised, never the caller's bytes: a key that differs from a known
// one only by case, a key given twice, or a key the twin does not take is
// refused, so no call can be authorised as one op and run as another.
func TestFileTwin_DecodesStrictly(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "a.txt", "http", []byte("first file\n"), true)
	dir := dynvol.DerivedEphemeralPath(f.dynRoot, runID, inbox.Name)
	raw := func(p auth.Principal, body string) (string, bool) {
		t.Helper()
		res, err := f.srv.File(sessionCtx(p), json.RawMessage(body))
		if err != nil {
			t.Fatalf("File(%s): %v", body, err)
		}
		return res.Text, res.IsError
	}
	for body, want := range map[string]string{
		`{"run_id":"` + runID + `","op":"rm","OP":"stat","path":"` + rec.Ref + `"}`:   `"OP"`,
		`{"run_id":"` + runID + `","op":"stat","OP":"rm","path":"` + rec.Ref + `"}`:   `"OP"`,
		`{"run_id":"` + runID + `","op":"stat","op":"rm","path":"` + rec.Ref + `"}`:   `"op" more than once`,
		`{"run_id":"` + runID + `","op":"ls","url":"https://example.com/"}`:           `"url"`,
		`{"run_id":"` + runID + `","op":"ls","bogus":1}`:                              `"bogus"`,
		`{"run_id":"` + runID + `","Run_ID":"other","op":"ls"}`:                       `"Run_ID"`,
		`{"run_id":"` + runID + `","op":"stat","path":"` + rec.Ref + `"} {"op":"rm"}`: "trailing",
	} {
		if text, isErr := raw(twinOperator, body); !isErr || !strings.Contains(text, want) {
			t.Errorf("%s = %s, want a refusal naming %s", body, text, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rec.Path))); err != nil {
		t.Fatalf("a refused call removed the file: %v", err)
	}
	if text, isErr := raw(twinOperator, `{"run_id":"`+runID+`","op":"stat","path":"`+rec.Ref+`"}`); isErr || !strings.Contains(text, rec.SHA256) {
		t.Errorf("a valid stat = %s", text)
	}
}

// The keys the strict decoder admits are exactly the ones the struct it
// authorises carries, so a field added to one cannot be dropped by the other.
func TestFileTwin_FieldsAreTheArgs(t *testing.T) {
	var got []string
	ty := reflect.TypeOf(fileTwinArgs{})
	got = append(got, "run_id")
	for i := range ty.NumField() {
		name, _, _ := strings.Cut(ty.Field(i).Tag.Get("json"), ",")
		got = append(got, name)
	}
	if !reflect.DeepEqual(got, connector.FileTwinFields) {
		t.Errorf("fileTwinArgs fields %v, connector.FileTwinFields %v", got, connector.FileTwinFields)
	}
}

// A run the caller may not read is the same not-found as a missing run, for
// the reading ops and for import alike: whether it is another tenant's, or a
// colleague's run seen by an isolated member of the same tenant (who may read
// only its own). The isolated member's own run stays reachable.
func TestFileTwin_UnreadableRunIsNotFoundForEveryOp(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "notes.md", "http", []byte("# Notes\n\nBody.\n"), true)
	isolated := auth.Principal{TenantID: "acme", Subject: "carol", Scopes: []string{auth.ScopeUser, auth.ScopeRunsRead}}

	for _, c := range []struct {
		name string
		p    auth.Principal
	}{{"another tenant", twinOutsider}, {"an isolated member who does not own the run", isolated}} {
		for _, in := range []map[string]any{
			{"op": "ls"},
			{"op": "stat", "path": rec.Ref},
			{"op": "import", "path": rec.Ref},
		} {
			in["run_id"] = runID
			_, got, isErr := f.call(t, c.p, in)
			in["run_id"] = "run_nosuch"
			_, missing, _ := f.call(t, c.p, in)
			if !isErr || strings.Replace(got, runID, "X", 1) != strings.Replace(missing, "run_nosuch", "X", 1) {
				t.Errorf("%s, %v: %q, want the missing run's %q", c.name, in["op"], got, missing)
			}
		}
	}
	own := f.run(t, "acme", "carol", "")
	f.capture(t, own, "acme", "mine.txt", "http", []byte("mine\n"), true)
	if _, text, isErr := f.call(t, isolated, map[string]any{"run_id": own, "op": "ls"}); isErr {
		t.Errorf("the isolated member's own run: %s", text)
	}
}

// A run's inbox is listed on the Volumes page like any ephemeral volume, to
// its tenant and not to another: the row the first capture writes carries the
// run's tenant, which is what the listing filters on.
func TestFileTwin_InboxIsListedAsTheTenantsEphemeralVolume(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	f.capture(t, runID, "acme", "a.txt", "http", []byte("first file\n"), true)
	list := func(tenant string) []ephemeralVolumeEntry {
		rec := httptest.NewRecorder()
		f.srv.handleListEphemeralVolumes(rec, reqWithTenant("/v1/_volumes/ephemeral", tenant))
		var resp ephemeralVolumesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
		return resp.Entries
	}
	got := list("acme")
	if len(got) != 1 || got[0].Name != inbox.Name || got[0].RootRunID != runID || got[0].Mode != "rw" {
		t.Errorf("acme's ephemeral volumes = %+v, want the run's inbox", got)
	}
	if other := list("evil"); len(other) != 0 {
		t.Errorf("another tenant sees %+v", other)
	}
}

// An isolated user is confined to its own scope, and a dynamic volume is
// shared by its tenant. Inside a run the agent definition picks the volumes
// it writes; off-run keep would let the user pick any of them, so an
// isolated owner may not keep, and nothing is written.
func TestFileTwin_KeepRefusesAnIsolatedOwner(t *testing.T) {
	f := newFileTwinFixture(t)
	runID := f.run(t, "acme", "alice", "")
	rec := f.capture(t, runID, "acme", "minutes.txt", "http", []byte("the minutes\n"), true)
	docs := f.mkVolume(t, "acme", "docs", "rw")

	isolated := auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeUser, auth.ScopeRunsCreate, auth.ScopeRunsRead}}
	if _, text, isErr := f.call(t, isolated, map[string]any{"run_id": runID, "op": "keep", "from": rec.Ref, "to": "volume:docs:new.txt"}); !isErr || !strings.Contains(text, "isolated") {
		t.Errorf("keep by an isolated owner = %s", text)
	}
	if _, err := os.Stat(filepath.Join(docs, "new.txt")); !os.IsNotExist(err) {
		t.Errorf("a refused keep wrote a file: %v", err)
	}
}

// The tree's root names a folder under dynamic_root. A stored parent id is
// not trusted as a path segment: a sub-run whose recorded parent is ".." is
// the missing run's not-found, never a look at dynamic_root's own folders.
func TestFileTwin_StoredParentIDIsNotAPathSegment(t *testing.T) {
	f := newFileTwinFixture(t)
	ctx := context.Background()
	sess, err := f.st.CreateSession(ctx, "acme", "agent", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateRun(ctx, sess.ID, store.RunIdentity{ID: "..", TenantID: "acme", UserID: "alice"}); err != nil {
		t.Fatalf("plant a parent row with a path-segment id: %v", err)
	}
	child := f.run(t, "acme", "alice", "..")

	_, got, isErr := f.call(t, twinAdmin, map[string]any{"run_id": child, "op": "ls"})
	if !isErr {
		t.Fatalf("ls on a run whose parent id is \"..\" answered: %s", got)
	}
	if want := fileTwinNotFound(child).Text; got != want {
		t.Errorf("reply = %q, want the missing run's %q", got, want)
	}
}

// render needs no run (RFC GR D8): a document of the caller's own scope is
// written into a read-write dynamic volume of its tenant, and logged on the
// document as the caller's.
func TestFileTwin_RenderWritesADocumentIntoTheCallersVolume(t *testing.T) {
	f := newFileTwinFixture(t)
	reports := f.mkVolume(t, "acme", "reports", "rw")
	f.mkVolume(t, "acme", "archive", "ro")
	raw, _ := json.Marshal(map[string]any{"op": "import_md", "scope": "user", "markdown": "# Minutes\n\n## Agenda\n\nFirst item.\n"})
	res, err := f.srv.Document(sessionCtx(twinOwner), raw)
	if err != nil || res.IsError {
		t.Fatalf("import_md: %v %s", err, res.Text)
	}
	var doc map[string]any
	_ = json.Unmarshal([]byte(res.Text), &doc)
	id, _ := doc["document_id"].(string)

	out, text, isErr := f.call(t, twinOwner, map[string]any{"op": "render", "document": id, "format": "docx", "to": "volume:reports:minutes.docx"})
	if isErr {
		t.Fatalf("render: %s", text)
	}
	if b, err := os.ReadFile(filepath.Join(reports, "minutes.docx")); err != nil || len(b) < 100 || string(b[:2]) != "PK" {
		t.Fatalf("written file: %d bytes, %v (result %v)", len(b), err, out)
	}
	if out["render_id"] == nil || out["document_id"] != id {
		t.Errorf("result = %v", out)
	}

	for name, in := range map[string]map[string]any{
		"run_id":     {"op": "render", "run_id": "r1", "document": id, "format": "docx", "to": "volume:reports:x.docx"},
		"path":       {"op": "render", "path": "volume:inbox:x.md", "format": "docx", "to": "volume:reports:x.docx"},
		"no to":      {"op": "render", "document": id, "format": "docx"},
		"read-only":  {"op": "render", "document": id, "format": "docx", "to": "volume:archive:x.docx"},
		"configured": {"op": "render", "document": id, "format": "docx", "to": "volume:work:x.docx"},
		"not theirs": {"op": "render", "document": id, "format": "docx", "to": "volume:reports:y.docx"},
	} {
		p := twinOwner
		if name == "not theirs" {
			p = twinOutsider // another tenant: no such volume, and no such document
		}
		if _, text, isErr := f.call(t, p, in); !isErr {
			t.Errorf("%s: rendered (%s)", name, text)
		}
	}
	if _, err := os.Stat(filepath.Join(reports, "y.docx")); err == nil {
		t.Error("another tenant wrote into the volume")
	}
}

// A member renders as the MCP document tool reads: an agent's scope is
// reached only from a run of that agent, so render refuses it.
func TestFileTwin_RenderRefusesAMemberTheAgentScope(t *testing.T) {
	f := newFileTwinFixture(t)
	f.mkVolume(t, "acme", "reports", "rw")
	_, text, isErr := f.call(t, twinOwner, map[string]any{"op": "render", "document": "d1", "scope": "agent", "format": "docx", "to": "volume:reports:x.docx"})
	if !isErr || !strings.Contains(text, "render: not found") {
		t.Fatalf("member render of the agent scope = %s", text)
	}
}

// The twin passes a style object and page_text through to the File tool as
// given (RFC HB D3, D5): the file is written in the call's style.
func TestFileTwin_RenderTakesAStyleAndPageTextOnTheCall(t *testing.T) {
	f := newFileTwinFixture(t)
	reports := f.mkVolume(t, "acme", "reports", "rw")
	raw, _ := json.Marshal(map[string]any{"op": "import_md", "scope": "user", "markdown": "# Minutes\n\nFirst item.\n"})
	res, err := f.srv.Document(sessionCtx(twinOwner), raw)
	if err != nil || res.IsError {
		t.Fatalf("import_md: %v %s", err, res.Text)
	}
	var doc map[string]any
	_ = json.Unmarshal([]byte(res.Text), &doc)
	id, _ := doc["document_id"].(string)

	_, text, isErr := f.call(t, twinOwner, map[string]any{"op": "render", "document": id, "format": "html", "to": "volume:reports:m.html",
		"style": map[string]any{"loomcycle_style": 1, "font": "serif"}, "page_text": map[string]any{"header": "Board · {title}"}})
	if isErr {
		t.Fatalf("render: %s", text)
	}
	b, err := os.ReadFile(filepath.Join(reports, "m.html"))
	if err != nil || !strings.Contains(string(b), `"Noto Serif"`) || !strings.Contains(string(b), `<p class="style-header">Board · Minutes</p>`) {
		t.Fatalf("written page (%v):\n%s", err, b)
	}
	if _, text, isErr := f.call(t, twinOwner, map[string]any{"op": "render", "document": id, "format": "html", "to": "volume:reports:n.html",
		"style": map[string]any{"loomcycle_style": 1, "font": "comic"}}); !isErr || !strings.Contains(text, "font") {
		t.Errorf("a bad inline style: %s", text)
	}
}
