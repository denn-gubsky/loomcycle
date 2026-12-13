package builtin

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// RFC HU P2 — the read-only taxonomy mount of the tenant Path tree.

// mountFixture is membershipOntologyMD's corpus with a Path tool serving the mount:
//
//	/kb/risk      Report  on topics/risk
//	/kb/both      Report  on topics/risk and topics/risk/outsourcing
//	/kb/out       Report  on topics/risk/outsourcing
//	/kb/bare      Report  on nothing          (topics' unplaced)
//	/kb/pump      Drawing on systems/hydraulics/pumps
type mountFixture struct {
	*memberFixture
	p                          *Path
	risk, both, out, bare, pmp string
}

func newMountFixture(t *testing.T) *mountFixture {
	t.Helper()
	d, base, st := documentFixture(t)
	f := &mountFixture{memberFixture: newMemberFixture(t, d, base), p: &Path{Store: st, Taxonomies: d, Documents: d}}
	f.risk = f.doc("/kb/risk", "Report")
	f.place(f.risk, "topics/risk", "link_chunks")
	f.both = f.doc("/kb/both", "Report")
	f.place(f.both, "topics/risk", "link_chunks")
	f.place(f.both, "topics/risk/outsourcing", "link_chunks")
	f.out = f.doc("/kb/out", "Report")
	f.place(f.out, "topics/risk/outsourcing", "link_chunks")
	f.bare = f.doc("/kb/bare", "Report")
	f.pmp = f.doc("/kb/pump", "Drawing")
	f.place(f.pmp, "systems/hydraulics/pumps", "link_chunks")
	return f
}

// call runs one Path op in the tenant scope as the reader.
func (f *mountFixture) call(args map[string]any) (map[string]any, string, bool) {
	f.t.Helper()
	args["scope"] = "tenant"
	b, _ := json.Marshal(args)
	out, r := pathExec(f.t, f.p, f.reader, string(b))
	return out, r.Text, r.IsError
}

// ls lists path and fails the test on an error.
func (f *mountFixture) ls(path string, extra map[string]any) map[string]any {
	f.t.Helper()
	args := map[string]any{"op": "ls", "path": path}
	for k, v := range extra {
		args[k] = v
	}
	out, text, isErr := f.call(args)
	if isErr {
		f.t.Fatalf("ls %s: %s", path, text)
	}
	return out
}

type mountListed struct {
	name, kind, docID string
	tax               map[string]any
}

func mountEntries(t *testing.T, out map[string]any) []mountListed {
	t.Helper()
	raw, _ := out["entries"].([]any)
	var got []mountListed
	for _, x := range raw {
		e := x.(map[string]any)
		l := mountListed{name: e["name"].(string), kind: e["kind"].(string)}
		if ref, ok := e["resource_ref"].(map[string]any); ok {
			l.docID, _ = ref["document_id"].(string)
		}
		l.tax, _ = e["taxonomy"].(map[string]any)
		got = append(got, l)
	}
	return got
}

func mountNames(ls []mountListed) []string {
	out := []string{}
	for _, l := range ls {
		out = append(out, l.name)
	}
	return out
}

func mountDocs(ls []mountListed) []string {
	out := []string{}
	for _, l := range ls {
		if l.kind == "document" {
			out = append(out, l.docID)
		}
	}
	sort.Strings(out)
	return out
}

// TestTaxonomyMount_WalksASchemeLikeAFolderTree — the root shows /taxonomies, which
// shows a folder per scheme; a scheme shows its top concepts and _unplaced with their
// members; a concept shows its narrower concepts and the documents placed on it, each
// naming the real document; a document under two concepts is listed under both with
// one id, and resolve finds it by the name ls gave.
func TestTaxonomyMount_WalksASchemeLikeAFolderTree(t *testing.T) {
	f := newMountFixture(t)

	root := mountEntries(t, f.ls("/", nil))
	if !strings.Contains(strings.Join(mountNames(root), ","), "taxonomies") {
		t.Fatalf("root = %v, want a taxonomies folder", mountNames(root))
	}
	if got := mountNames(mountEntries(t, f.ls("/taxonomies", nil))); !reflect.DeepEqual(got, []string{"systems", "topics"}) {
		t.Fatalf("/taxonomies = %v, want systems, topics", got)
	}

	top := mountEntries(t, f.ls("/taxonomies/topics", map[string]any{"with_counts": true}))
	if got := mountNames(top); !reflect.DeepEqual(got, []string{"_unplaced", "reporting", "risk"}) {
		t.Fatalf("/taxonomies/topics = %v, want _unplaced, reporting, risk", got)
	}
	members := map[string]float64{}
	for _, l := range top {
		members[l.name], _ = l.tax["members"].(float64)
	}
	if members["risk"] != 3 || members["reporting"] != 0 || members["_unplaced"] != 1 {
		t.Errorf("members = %v, want risk 3 (risk, both, out), reporting 0, _unplaced 1 (bare)", members)
	}

	risk := mountEntries(t, f.ls("/taxonomies/topics/risk", nil))
	if risk[0].name != "outsourcing" || risk[0].kind != "directory" {
		t.Errorf("risk lists %v first, want the outsourcing folder", risk[0])
	}
	if got, want := mountDocs(risk), sortedIDs(f.risk, f.both); !reflect.DeepEqual(got, want) {
		t.Errorf("risk documents = %v, want risk and both %v (out is only on outsourcing)", got, want)
	}
	out := mountEntries(t, f.ls("/taxonomies/topics/risk/outsourcing", nil))
	if got, want := mountDocs(out), sortedIDs(f.both, f.out); !reflect.DeepEqual(got, want) {
		t.Errorf("outsourcing documents = %v, want both and out %v", got, want)
	}
	for _, l := range out {
		if l.docID == f.both {
			if want := "both." + f.both[:12]; l.name != want {
				t.Errorf("both is named %q, want %q", l.name, want)
			}
			if l.tax["path"] != "/kb/both" || l.tax["type"] != "Report" {
				t.Errorf("both's taxonomy = %v, want its own path and type", l.tax)
			}
			got, _, isErr := f.call(map[string]any{"op": "resolve", "path": "/taxonomies/topics/risk/outsourcing/" + l.name})
			if isErr || got["kind"] != "document" || got["resource_ref"].(map[string]any)["document_id"] != f.both {
				t.Errorf("resolve %s = %v, want the document both", l.name, got)
			}
		}
	}

	if got := mountDocs(mountEntries(t, f.ls("/taxonomies/topics/_unplaced", nil))); !reflect.DeepEqual(got, []string{f.bare}) {
		t.Errorf("_unplaced = %v, want bare", got)
	}
	if got := mountDocs(mountEntries(t, f.ls("/taxonomies/systems/hydraulics/pumps", nil))); !reflect.DeepEqual(got, []string{f.pmp}) {
		t.Errorf("pumps = %v, want pump", got)
	}

	for _, missing := range []string{"/taxonomies/nope", "/taxonomies/topics/nope", "/taxonomies/topics/risk/bare." + f.bare[:12]} {
		if _, text, isErr := f.call(map[string]any{"op": "resolve", "path": missing}); !isErr || !strings.Contains(text, "no such path") {
			t.Errorf("resolve %s = %v %s, want no such path", missing, isErr, text)
		}
	}
	got, _, isErr := f.call(map[string]any{"op": "stat", "path": "/taxonomies/topics/risk"})
	if isErr || got["kind"] != "directory" || got["taxonomy"].(map[string]any)["tag"] != "topics/risk" {
		t.Errorf("stat risk = %v, want the folder of topics/risk", got)
	}
}

// TestTaxonomyMount_PagesAFoldersDocuments — a page holds the folders, then as many
// documents as the limit leaves; next_cursor carries on with the documents only, and
// the pages together list each document once.
func TestTaxonomyMount_PagesAFoldersDocuments(t *testing.T) {
	f := newMountFixture(t)
	var seen []string
	page := f.ls("/taxonomies/topics/risk", map[string]any{"limit": 2})
	first := mountEntries(t, page)
	if len(first) != 2 || first[0].kind != "directory" || page["truncated"] != true {
		t.Fatalf("first page = %v (truncated %v), want outsourcing and one document, truncated", first, page["truncated"])
	}
	seen = append(seen, mountDocs(first)...)
	next := f.ls("/taxonomies/topics/risk", map[string]any{"limit": 2, "cursor": page["next_cursor"]})
	rest := mountEntries(t, next)
	for _, l := range rest {
		if l.kind != "document" {
			t.Errorf("a later page lists %v, want documents only", l)
		}
	}
	seen = append(seen, mountDocs(rest)...)
	sort.Strings(seen)
	if want := sortedIDs(f.risk, f.both); !reflect.DeepEqual(seen, want) || next["truncated"] == true {
		t.Errorf("pages listed %v (last truncated %v), want %v once each", seen, next["truncated"], want)
	}
	if _, text, isErr := f.call(map[string]any{"op": "ls", "path": "/taxonomies/topics", "recursive": true}); !isErr || !strings.Contains(text, "one level at a time") {
		t.Errorf("recursive ls in the mount = %v %s, want refused", isErr, text)
	}
}

// TestTaxonomyMount_IsReadOnly — nothing is named, moved or removed in the mount, by
// the Path tool or by a Document naming a document there; a dot-name directly under
// /taxonomies is ordinary, and is listed beside the schemes. In a user's own tree the
// name is not the mount at all.
func TestTaxonomyMount_IsReadOnly(t *testing.T) {
	f := newMountFixture(t)
	for _, args := range []map[string]any{
		{"op": "mkdir", "path": "/taxonomies/topics/mine"},
		{"op": "mkdir", "path": "/taxonomies/mine"},
		{"op": "mv", "path": "/kb/bare", "to": "/taxonomies/topics/bare"},
		{"op": "mv", "path": "/taxonomies/topics/risk", "to": "/kb/risk2"},
		{"op": "rm", "path": "/taxonomies/topics/risk", "recursive": true},
		{"op": "rm", "path": "/taxonomies", "recursive": true},
	} {
		if _, text, isErr := f.call(args); !isErr || !strings.Contains(text, "read_only_mount") {
			t.Errorf("%v = %v %s, want read_only_mount", args, isErr, text)
		}
	}
	b, _ := json.Marshal(map[string]any{"op": "create_document", "scope": "tenant", "title": "X", "path": "/taxonomies/topics/x"})
	if _, r := docExec(t, f.d, f.op, string(b)); !r.IsError || !strings.Contains(r.Text, "read_only_mount") {
		t.Errorf("create_document in the mount = %v %s, want read_only_mount", r.IsError, r.Text)
	}

	if _, text, isErr := f.call(map[string]any{"op": "mkdir", "path": "/taxonomies/.drafts"}); isErr {
		t.Fatalf("mkdir /taxonomies/.drafts: %s", text)
	}
	if got := mountNames(mountEntries(t, f.ls("/taxonomies", nil))); !reflect.DeepEqual(got, []string{".drafts", "systems", "topics"}) {
		t.Errorf("/taxonomies = %v, want .drafts beside the schemes", got)
	}

	b, _ = json.Marshal(map[string]any{"op": "mkdir", "scope": "user", "path": "/taxonomies/topics/mine"})
	if _, r := pathExec(t, f.p, f.reader, string(b)); r.IsError {
		t.Errorf("mkdir in a user's tree: %s, want the name ordinary there", r.Text)
	}
}

// TestTaxonomyMount_NamesAreSegmentsAndUnique — a concept's folder is its tag segment
// cut to Path's characters; siblings that come out alike, or empty, carry their id.
func TestTaxonomyMount_NamesAreSegmentsAndUnique(t *testing.T) {
	for in, want := range map[string]string{
		"risk-management": "risk-management", "R&D": "r-d", "_x.y_": "x-y", "Пенсії": "", "a  b": "a-b",
	} {
		if got := mountSegment(in); got != want {
			t.Errorf("mountSegment(%q) = %q, want %q", in, got, want)
		}
	}
	got := uniqueMountNames([]string{"a", "a", "b", ""}, []string{"11111111x", "22222222y", "3", "44444444z"})
	if want := []string{"a_11111111", "a_22222222", "b", "concept_44444444"}; !reflect.DeepEqual(got, want) {
		t.Errorf("uniqueMountNames = %v, want %v", got, want)
	}
	if got := mountDocumentName(SchemeTreeDocument{DocumentID: "0123456789abcdef", Title: "A Title"}); got != "a-title.0123456789ab" {
		t.Errorf("an unnamed document is %q, want its title and id prefix", got)
	}
	for _, c := range []string{"/taxonomies/x", "/taxonomies/x/y"} {
		if !inTaxonomyMount(c) {
			t.Errorf("%s is not in the mount", c)
		}
	}
	for _, c := range []string{"/taxonomies", "/taxonomies/.drafts", "/taxonomies/.drafts/d", "/taxonomiesx/y", "/kb"} {
		if inTaxonomyMount(c) {
			t.Errorf("%s is in the mount", c)
		}
	}
}
