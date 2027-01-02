package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// pathFixture returns a Path tool over an in-memory sqlite store, plus a ctx
// whose identity resolves the agent scope to scope_id "agent-1" under tenant
// "tnt". Seed dirents with seedDirent (the tool itself doesn't create them —
// that's the Memory/Volume/Document wiring's job).
func pathFixture(t *testing.T) (*Path, context.Context, store.Store) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "agent-1")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test", UserID: "u1", TenantID: "tnt"})
	return &Path{Store: s}, ctx, s
}

func seedDirent(t *testing.T, s store.Store, tenant, scope, scopeID, parent, name, kind string) {
	t.Helper()
	if _, err := s.DirentCreate(context.Background(), store.DirentRow{
		TenantID: tenant, Scope: scope, ScopeID: scopeID,
		ParentPath: parent, Name: name, Kind: kind, ResourceRef: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatalf("seed %s%s: %v", parent, name, err)
	}
}

// seedAgent seeds into the fixture's agent scope (tnt / agent / agent-1).
func seedAgent(t *testing.T, s store.Store, parent, name, kind string) {
	seedDirent(t, s, "tnt", "agent", "agent-1", parent, name, kind)
}

func pathExec(t *testing.T, p *Path, ctx context.Context, body string) (map[string]any, tools.Result) {
	t.Helper()
	res, err := p.Execute(ctx, json.RawMessage(body))
	if err != nil {
		t.Fatalf("Execute hard error: %v", err)
	}
	var out map[string]any
	if !res.IsError {
		_ = json.Unmarshal([]byte(res.Text), &out)
	}
	return out, res
}

// ls gives one level, or with recursive every entry below. A directory needs no
// row of its own (as in S3): a document at /loomcycle/rfcs/<name> makes
// /loomcycle/rfcs a directory, and a listing that read only the rows of that
// parent left it out.
func TestPath_Ls(t *testing.T) {
	p, ctx, s := pathFixture(t)
	seedAgent(t, s, "/", "docs", "directory")
	seedAgent(t, s, "/docs/", "a", "document")
	seedAgent(t, s, "/docs/", "b", "document")
	seedAgent(t, s, "/docs/a/", "deep", "document")
	seedAgent(t, s, "/loomcycle/", "marketing", "document")
	seedAgent(t, s, "/loomcycle/rfcs/", "agent-teams", "document")
	seedAgent(t, s, "/loomcycle/rfcs/", "policies", "document")
	for _, tc := range []struct {
		rule, args string
		want       []string
	}{
		{"one level", `"path":"/docs"`, []string{"a document", "b document"}},
		{"recursive", `"path":"/docs","recursive":true`, []string{"a document", "b document", "deep document"}},
		{"an implied directory beside a document", `"path":"/loomcycle"`, []string{"marketing document", "rfcs directory"}},
		// docs is a row and implied by its entries: one line, not two.
		{"the root", `"path":"/"`, []string{"docs directory", "loomcycle directory"}},
		{"documents only", `"path":"/loomcycle","kind_filter":"document"`, []string{"marketing document"}},
		{"directories only", `"path":"/loomcycle","kind_filter":"directory"`, []string{"rfcs directory"}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			if got := lsNamesAndKinds(t, p, ctx, tc.args); !slices.Equal(got, tc.want) {
				t.Errorf("entries = %q, want %q", got, tc.want)
			}
		})
	}
}

// lsNamesAndKinds is the sorted "name kind" of each entry of an ls with args.
func lsNamesAndKinds(t *testing.T, p *Path, ctx context.Context, args string) []string {
	t.Helper()
	var out []string
	entries, _ := mustDef(t, p, ctx, `{"op":"ls",`+args+`}`)["entries"].([]any)
	for _, e := range entries {
		out = append(out, fmt.Sprint(atPath(e, "name"), " ", atPath(e, "kind")))
	}
	slices.Sort(out)
	return out
}

// wantTree checks the kind of each path, and that the gone ones do not resolve.
func wantTree(t *testing.T, p *Path, ctx context.Context, kinds map[string]string, gone ...string) {
	t.Helper()
	for path, kind := range kinds {
		if out := mustDef(t, p, ctx, `{"op":"resolve","path":"`+path+`"}`); out["kind"] != kind || out["full_path"] != path {
			t.Errorf("resolve %s = %v, want kind %s", path, out, kind)
		}
	}
	for _, path := range gone {
		wantRefused(t, execDef(t, p, ctx, `{"op":"resolve","path":"`+path+`"}`), "resolve "+path, "no such path")
	}
}

func TestPath_MvTakesTheSubtreeAlong(t *testing.T) {
	p, ctx, s := pathFixture(t)
	seedAgent(t, s, "/", "docs", "directory")
	seedAgent(t, s, "/docs/", "a", "document")
	seedAgent(t, s, "/docs/a/", "b", "document")
	mustDef(t, p, ctx, `{"op":"mv","path":"/docs","to":"/archive"}`)
	wantTree(t, p, ctx, map[string]string{"/archive": "directory", "/archive/a": "document", "/archive/a/b": "document"}, "/docs", "/docs/a")
}

func TestPath_RmRecursive(t *testing.T) {
	p, ctx, s := pathFixture(t)
	seedAgent(t, s, "/", "docs", "directory")
	seedAgent(t, s, "/docs/", "a", "document")
	mustDef(t, p, ctx, `{"op":"rm","path":"/docs","recursive":true}`)
	wantTree(t, p, ctx, nil, "/docs", "/docs/a")
}

// A refused call leaves the tree as it was.
func TestPath_Refusals(t *testing.T) {
	p, ctx, s := pathFixture(t)
	seedAgent(t, s, "/", "proj", "directory")
	seedAgent(t, s, "/proj/", "file", "document")
	tree := map[string]string{"/proj": "directory", "/proj/file": "document"}
	for _, kind := range []string{"document", "volume_mount", "memory_entry"} {
		seedAgent(t, s, "/x/", kind, kind)
		tree["/x/"+kind] = kind
	}
	wantCallsRefused(t, p, ctx, []refusedCall{
		{"resolve of a missing path", `{"op":"resolve","path":"/proj/missing"}`, "no such path: /proj/missing"},
		{"a path with ..", `{"op":"resolve","path":"/docs/../etc/passwd"}`, `".."`},

		{"mv onto another entry", `{"op":"mv","path":"/proj/file","to":"/x/document"}`, "destination already exists"},
		{"mv of the root", `{"op":"mv","path":"/","to":"/y"}`, "cannot move the root path"},
		// It would orphan the whole tree.
		{"mv into its own subtree", `{"op":"mv","path":"/proj","to":"/proj/inner"}`, "its own subtree"},

		{"rm of a path with entries below", `{"op":"rm","path":"/proj"}`, "pass recursive:true"},
		{"rm of the resource too", `{"op":"rm","path":"/x/memory_entry","resource_too":true}`, "resource_too is not supported"},

		{"mkdir of the root", `{"op":"mkdir","path":"/"}`, "cannot mkdir the root path"},
		// The store's create is an upsert: without the check a mkdir would
		// make the entry a directory, whatever its kind.
		{"mkdir over a document", `{"op":"mkdir","path":"/x/document"}`, "kind=document"},
		{"mkdir over a volume", `{"op":"mkdir","path":"/x/volume_mount"}`, "kind=volume_mount"},
		{"mkdir over a memory entry", `{"op":"mkdir","path":"/x/memory_entry"}`, "kind=memory_entry"},
	})
	wantTree(t, p, ctx, tree)

	noUser := tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "tnt"})
	wantCallsRefused(t, p, noUser, []refusedCall{{"user scope without a user", `{"op":"ls","path":"/","scope":"user"}`, "user_id"}})
}

// THE isolation test: an agent's entry is in no other scope and no other tenant.
func TestPath_ScopeAndTenantIsolation(t *testing.T) {
	p, ctx, s := pathFixture(t)
	seedAgent(t, s, "/", "secret", "memory_entry") // tnt / agent / agent-1
	if got := lsNamesAndKinds(t, p, ctx, `"path":"/","scope":"user"`); len(got) != 0 {
		t.Errorf("the user scope lists the agent's entry: %q", got)
	}
	other := tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "other"})
	wantTree(t, p, other, nil, "/secret")
	wantTree(t, p, ctx, map[string]string{"/secret": "memory_entry"})
}

// RFC AM: mkdir writes a directory entry (it was a no-op in RFC AL). One that
// is there, or that entries below imply, is left alone.
func TestPath_MkdirMakesADirectoryOnce(t *testing.T) {
	p, ctx, s := pathFixture(t)
	seedAgent(t, s, "/docs/launches/", "v1", "document")
	for _, tc := range []struct {
		path    string
		created bool
	}{{"/work", true}, {"/work", false}, {"/docs/launches", false}} {
		if out := mustDef(t, p, ctx, `{"op":"mkdir","path":"`+tc.path+`"}`); out["created"] != tc.created {
			t.Errorf("mkdir %s created = %v, want %v", tc.path, out["created"], tc.created)
		}
	}
	wantTree(t, p, ctx, map[string]string{"/work": "directory"})
	if got, want := lsNamesAndKinds(t, p, ctx, `"path":"/"`), []string{"docs directory", "work directory"}; !slices.Equal(got, want) {
		t.Errorf("entries = %q, want %q", got, want)
	}
	// Nothing is below it, so rm needs no recursive.
	mustDef(t, p, ctx, `{"op":"rm","path":"/work"}`)
	wantTree(t, p, ctx, nil, "/work")
}
