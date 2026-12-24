package builtin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// RFC HR P6: a workspace program posts its surface's data through the egress
// address (§3.6, D13). The dispatcher hands ProgramPost the posting
// workspace's row; these tests call it as the dispatcher does.

// post sends one post as a program of row's workspace and reads the answer.
func (f *fluidFixture) post(t *testing.T, row store.WorkspaceRow, method, path, ctype, body string) (int, http.Header, map[string]any) {
	t.Helper()
	h := http.Header{}
	if ctype != "" {
		h.Set("Content-Type", ctype)
	}
	req := egress.Request{Route: "_surface", Method: method, Path: path, Header: h, ContentLength: -1}
	if body != "" {
		req.Body = strings.NewReader(body)
	}
	resp, err := f.surface.ProgramPost(context.Background(), row, req)
	if err != nil {
		t.Fatalf("ProgramPost(%s %s): %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("ProgramPost(%s %s) answered %d with no JSON: %q", method, path, resp.Status, raw)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("an answer of Content-Type %q", ct)
	}
	return resp.Status, resp.Header, out
}

// openSurface opens workspace ws with a surface and returns its row and the
// surface's exposure id.
func (f *fluidFixture) openSurface(t *testing.T, ctx context.Context, ws, extra string) (store.WorkspaceRow, string) {
	t.Helper()
	f.mustOK(t, ctx, `{"op":"open","name":"`+ws+`"}`)
	out := f.surfaceOK(t, ctx, `{"op":"open","workspace":"`+ws+`","tree":`+statTree+extra+`}`)
	id, _ := out["exposure_id"].(string)
	if id == "" {
		t.Fatalf("open answered no exposure_id: %v", out)
	}
	return f.row(t, ctx, ws), id
}

// A program's post applies op=data's ops to its own surface's data model,
// one revision up, base_rev honoured, and leaves the tree alone.
func TestSurface_ProgramPostWritesItsSurfaceData(t *testing.T) {
	f := newFluidFixture(t)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	row, id := f.openSurface(t, ctx, "game", `,"data":{"a":1}`)

	st, _, out := f.post(t, row, http.MethodPost, id+"/data", "application/json",
		`{"ops":[{"op":"set","path":"/weather/kyiv/temp","value":-3},{"op":"append","path":"/series/kyiv","value":{"t":1,"v":-3},"max":2}]}`)
	if st != http.StatusOK || out["data_rev"] != float64(2) {
		t.Fatalf("post answered %d %v, want 200 data_rev 2", st, out)
	}
	if got := dataJSON(t, f.storedData(t, ctx, "game")); got != `{"a":1,"series":{"kyiv":[{"t":1,"v":-3}]},"weather":{"kyiv":{"temp":-3}}}` {
		t.Fatalf("stored data = %s", got)
	}
	st, _, out = f.post(t, row, http.MethodPost, id+"/data", "application/json; charset=utf-8", `{"base_rev":2,"ops":[{"op":"remove","path":"/a"}]}`)
	if st != http.StatusOK || out["data_rev"] != float64(3) {
		t.Fatalf("a post on base_rev 2 answered %d %v", st, out)
	}
	if tr, _ := f.storedTree(t, ctx, "game"); tr.Rev != 1 {
		t.Errorf("posts moved the tree to rev %d", tr.Rev)
	}
	// What the model reads of it is fenced, as every value of the data model.
	stOut := f.surfaceOK(t, ctx, `{"op":"state","workspace":"game","with_data":true}`)
	if block, _ := stOut["data"].(string); !strings.HasPrefix(block, "<untrusted>\n") || !strings.Contains(block, `"temp":-3`) {
		t.Errorf("state with_data = %v", stOut)
	}
}

// What a post may not do, answered as op=data would be under the HTTP status
// that says the same, writing nothing.
func TestSurface_ProgramPostRefusalsWriteNothing(t *testing.T) {
	f := newFluidFixture(t)
	f.surface.Config.MaxDataBytes = 1024
	ctx := f.runCtx(t, "alice", "", wsSurface)
	row, id := f.openSurface(t, ctx, "game", `,"data":{"a":1}`)

	big := strings.Repeat("x", 2000)
	huge := strings.Repeat("x", 1024+surfacePostSlack)
	for _, c := range []struct {
		name, method, path, ctype, body string
		status                          int
		class                           string
	}{
		{"stale base_rev", "POST", id + "/data", "application/json", `{"base_rev":0,"ops":[{"op":"set","path":"/a","value":2}]}`, http.StatusConflict, fluid.DataCodeStaleRev},
		{"over the data bound", "POST", id + "/data", "application/json", `{"ops":[{"op":"set","path":"/b","value":"` + big + `"}]}`, http.StatusRequestEntityTooLarge, fluid.DataCodeTooLarge},
		{"a body past any bound", "POST", id + "/data", "application/json", `{"ops":[{"op":"set","path":"/b","value":"` + huge + `"}]}`, http.StatusRequestEntityTooLarge, fluid.DataCodeTooLarge},
		{"under _feeds", "POST", id + "/data", "application/json", `{"ops":[{"op":"set","path":"/_feeds/x","value":{"ok":true}}]}`, http.StatusBadRequest, fluid.DataCodeReservedPath},
		{"a bad op", "POST", id + "/data", "application/json", `{"ops":[{"op":"shuffle","path":"/a"}]}`, http.StatusBadRequest, fluid.DataCodeInvalidOp},
		{"no ops", "POST", id + "/data", "application/json", `{}`, http.StatusBadRequest, "invalid_argument"},
		{"an unknown key", "POST", id + "/data", "application/json", `{"ops":[{"op":"set","path":"/a","value":2}],"tree":{}}`, http.StatusBadRequest, "invalid_argument"},
		{"two bodies", "POST", id + "/data", "application/json", `{"ops":[]} {"ops":[]}`, http.StatusBadRequest, "invalid_argument"},
		{"no body", "POST", id + "/data", "application/json", ``, http.StatusBadRequest, "invalid_argument"},
		{"not JSON", "POST", id + "/data", "text/plain", `{"ops":[{"op":"set","path":"/a","value":2}]}`, http.StatusUnsupportedMediaType, "invalid_argument"},
		{"GET", "GET", id + "/data", "", ``, http.StatusMethodNotAllowed, "invalid_argument"},
		{"no /data", "POST", id, "application/json", `{"ops":[]}`, http.StatusNotFound, "not_found"},
		{"a query", "POST", id + "/data?x=1", "application/json", `{"ops":[]}`, http.StatusNotFound, "not_found"},
		{"more path", "POST", id + "/data/x", "application/json", `{"ops":[]}`, http.StatusNotFound, "not_found"},
		{"no such surface", "POST", "0123456789abcdef01234567/data", "application/json", `{"ops":[{"op":"set","path":"/a","value":2}]}`, http.StatusNotFound, "not_found"},
		{"a malformed id", "POST", "../" + id + "/data", "application/json", `{"ops":[]}`, http.StatusNotFound, "not_found"},
	} {
		st, h, out := f.post(t, row, c.method, c.path, c.ctype, c.body)
		if st != c.status || out["error"] != c.class {
			t.Errorf("%s: answered %d %v, want %d %s", c.name, st, out, c.status, c.class)
		}
		if c.method == "GET" && h.Get("Allow") != http.MethodPost {
			t.Errorf("%s: Allow %q", c.name, h.Get("Allow"))
		}
	}
	if d := f.storedData(t, ctx, "game"); d.Rev != 1 || dataJSON(t, d) != `{"a":1}` {
		t.Errorf("refused posts left rev %d %s", d.Rev, dataJSON(t, d))
	}
}

// A program reaches only a surface its own workspace shows: an id of another
// workspace's surface, the same person's or another's, is answered as no
// surface at all, and that surface's data is untouched. A closed surface
// takes no post.
func TestSurface_ProgramPostReachesOnlyItsOwnWorkspacesSurface(t *testing.T) {
	f := newFluidFixture(t)
	alice := f.runCtx(t, "alice", "", wsSurface)
	gameRow, gameID := f.openSurface(t, alice, "game", `,"data":{"a":1}`)
	otherRow, _ := f.openSurface(t, alice, "other", ``)
	bob := f.runCtx(t, "bob", "", wsSurface)
	bobRow, _ := f.openSurface(t, bob, "game", ``)

	set := `{"ops":[{"op":"set","path":"/a","value":2}]}`
	for name, row := range map[string]store.WorkspaceRow{"alice's other workspace": otherRow, "bob's workspace": bobRow} {
		st, _, out := f.post(t, row, http.MethodPost, gameID+"/data", "application/json", set)
		if st != http.StatusNotFound || out["error"] != "not_found" {
			t.Errorf("a post from %s answered %d %v, want 404", name, st, out)
		}
	}
	if d := f.storedData(t, alice, "game"); d.Rev != 1 || dataJSON(t, d) != `{"a":1}` {
		t.Fatalf("another workspace's posts reached game's data: rev %d %s", d.Rev, dataJSON(t, d))
	}

	f.surfaceOK(t, alice, `{"op":"close","workspace":"game"}`)
	if st, _, out := f.post(t, gameRow, http.MethodPost, gameID+"/data", "application/json", set); st != http.StatusNotFound || out["error"] != "not_found" {
		t.Errorf("a post to a closed surface answered %d %v", st, out)
	}
}

// With surfaces off, every post is refused whole.
func TestSurface_ProgramPostIsRefusedWithSurfacesOff(t *testing.T) {
	f := newFluidFixture(t)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	row, id := f.openSurface(t, ctx, "game", `,"data":{"a":1}`)
	f.surface.Config.Enabled = false
	st, _, out := f.post(t, row, http.MethodPost, id+"/data", "application/json", `{"ops":[{"op":"set","path":"/a","value":2}]}`)
	if st != http.StatusForbidden || out["error"] != "surface_off" {
		t.Fatalf("answered %d %v, want 403 surface_off", st, out)
	}
}

// A surface takes at most surfacePostsPerSecond posts a second: past them a
// post is answered 429 with Retry-After and writes nothing.
func TestSurface_ProgramPostIsRateLimitedPerSurface(t *testing.T) {
	f := newFluidFixture(t)
	ctx := f.runCtx(t, "alice", "", wsSurface)
	row, id := f.openSurface(t, ctx, "game", ``)
	otherRow, otherID := f.openSurface(t, ctx, "other", ``)
	// A slow machine takes long enough over the posts to refill some.
	still := time.Now()
	f.surface.postNow = func() time.Time { return still }
	set := `{"ops":[{"op":"set","path":"/n","value":1}]}`
	ok := 0
	var last int
	var lastHeader http.Header
	for range surfacePostsPerSecond + 5 {
		st, h, _ := f.post(t, row, http.MethodPost, id+"/data", "application/json", set)
		if st == http.StatusOK {
			ok++
		}
		last, lastHeader = st, h
	}
	if ok != surfacePostsPerSecond || last != http.StatusTooManyRequests || lastHeader.Get("Retry-After") != "1" {
		t.Fatalf("%d of %d posts passed, the last answered %d (Retry-After %q)", ok, surfacePostsPerSecond+5, last, lastHeader.Get("Retry-After"))
	}
	if d := f.storedData(t, ctx, "game"); d.Rev != ok {
		t.Errorf("the data is at rev %d after %d posts passed", d.Rev, ok)
	}
	// Another surface has its own bucket.
	if st, _, out := f.post(t, otherRow, http.MethodPost, otherID+"/data", "application/json", set); st != http.StatusOK {
		t.Errorf("another surface's post answered %d %v", st, out)
	}
}

// The bucket refills at the rate, and holds no more than a second's worth.
func TestPostRate_RefillsAtTheRateAndHoldsASecond(t *testing.T) {
	var r postRate
	t0 := time.Unix(1000, 0)
	for i := range surfacePostsPerSecond {
		if !r.take("s", t0) {
			t.Fatalf("post %d of the first second refused", i)
		}
	}
	if r.take("s", t0) {
		t.Fatal("a post past the burst passed")
	}
	if !r.take("s", t0.Add(100*time.Millisecond)) || r.take("s", t0.Add(100*time.Millisecond)) {
		t.Fatal("a tenth of a second should refill one post, and only one")
	}
	later := t0.Add(time.Hour)
	n := 0
	for r.take("s", later) {
		n++
	}
	if n != surfacePostsPerSecond {
		t.Fatalf("an idle hour refilled %d posts, want %d", n, surfacePostsPerSecond)
	}
}

// End to end on the host engine: a command in the workspace posts to
// $LOOMCYCLE_EGRESS/_surface/<id>/data, and its values land in the surface's
// data model. The request comes through the worker's own egress port, and
// the worker names the workspace by the port, never by the request.
func TestSurface_AWorkspaceCommandPostsItsSurfaceData(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("needs curl on the host")
	}
	f := newFluidFixtureWith(t, worker.Options{Capacity: 10, HostEgress: true})
	f.h.D.SetSurfacePost(f.surface.ProgramPost)
	pol := wsSurface
	pol.Exec = true
	ctx := f.runCtx(t, "alice", "", pol)
	_, id := f.openSurface(t, ctx, "game", ``)

	cmd := `curl -sS -o out.json -w '%{http_code}' -X POST -H 'Content-Type: application/json' ` +
		`--data '{"ops":[{"op":"set","path":"/weather/kyiv/temp","value":7}]}' "${LOOMCYCLE_EGRESS}_surface/` + id + `/data" && echo && cat out.json`
	res := f.mustOK(t, ctx, `{"op":"exec","name":"game","command":`+strconv.Quote(cmd)+`}`)
	if !strings.Contains(res.Text, "200") || !strings.Contains(res.Text, `data_rev`) {
		t.Fatalf("the command's post: %s", res.Text)
	}
	if got := dataJSON(t, f.storedData(t, ctx, "game")); got != `{"weather":{"kyiv":{"temp":7}}}` {
		t.Fatalf("stored data = %s", got)
	}
}
