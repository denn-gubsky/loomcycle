package http

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// TileFetch fetches through the fixture's tileFetch in place of the
// operator's tile route.
func (x testExposures) TileFetch(ctx context.Context, tenantID, workspaceID, route, path string) ([]byte, string, error) {
	if x.f.tileFetch == nil {
		return x.Manager.TileFetch(ctx, tenantID, workspaceID, route, path)
	}
	return x.f.tileFetch(tenantID, workspaceID, route, path)
}

const mapTree = `{"rev":1,"root":{"id":"s1","type":"screen","children":[
  {"id":"m","type":"map","center":{"lat":50.45,"lon":30.52},"zoom":3,"from":{"markers":"/buses"}}
]}}`

var testMapTiles = &config.WorkspaceSurfaceMapTiles{Route: "osm", Path: "tiles/{z}/{x}/{y}.png?style=day",
	Attribution: "© OpenStreetMap contributors", MaxZoom: 5, CacheTTLS: 3600, CacheMaxBytes: 1 << 20}

// mapSurface is a surface whose tree holds tree, with tiles served by
// tiles (nil: map_tiles unset), and a record of the tiles fetched.
func mapSurface(t *testing.T, tree string, tiles *config.WorkspaceSurfaceMapTiles) (*exposureFixture, *[]string) {
	t.Helper()
	f := surfaceExposureOf(t, true, tree, `{"from": "app", "wake": true}`)
	srv := &Server{}
	srv.SetFluidTiles(tiles)
	f.fluid = srv.fluidSurface
	f.rebuild()
	var mu sync.Mutex
	fetched := &[]string{}
	f.tileFetch = func(tenantID, workspaceID, route, path string) ([]byte, string, error) {
		mu.Lock()
		defer mu.Unlock()
		*fetched = append(*fetched, tenantID+" "+workspaceID+" "+route+" "+path)
		if strings.Contains(path, "/0/0/0") {
			return nil, "", errors.New("upstream answered 503")
		}
		return []byte("\x89PNG tile " + path), "image/png", nil
	}
	return f, fetched
}

// RFC HR P7: a map's tile is fetched through the operator's tile route with
// the operator's path, served from the page's origin as a picture that runs
// nothing, and kept, so the same tile is fetched once.
func TestFluidSurface_ServesAMapsTilesThroughTheOperatorsRoute(t *testing.T) {
	f, fetched := mapSurface(t, mapTree, testMapTiles)
	w := f.as(alice, http.MethodGet, surfaceBase+fluidTilesPath+"3/4/2", nil)
	if w.Code != http.StatusOK || w.Body.String() != "\x89PNG tile tiles/3/4/2.png?style=day" {
		t.Fatalf("tile: %d %q", w.Code, w.Body.String())
	}
	h := w.Header()
	if h.Get("Content-Type") != "image/png" || h.Get("Content-Security-Policy") != fluidPicturePolicy || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("headers: %v", h)
	}
	if cc := h.Get("Cache-Control"); cc != "private, max-age=3600" {
		t.Fatalf("cache-control = %q", cc)
	}
	if w := f.as(alice, http.MethodGet, surfaceBase+fluidTilesPath+"3/4/2", nil); w.Code != http.StatusOK {
		t.Fatalf("second read: %d", w.Code)
	}
	if len(*fetched) != 1 || (*fetched)[0] != "acme ws_1 osm tiles/3/4/2.png?style=day" {
		t.Fatalf("fetched = %q, want the one tile once, for the surface's workspace", *fetched)
	}
	if w := f.as(alice, http.MethodGet, surfaceBase+fluidTilesPath+"0/0/0", nil); w.Code != http.StatusBadGateway {
		t.Fatalf("a failing upstream: %d, want 502", w.Code)
	}
	if n := f.seenCount(); n != 0 {
		t.Errorf("the workspace's server was asked %d times", n)
	}

	var info map[string]any
	w = f.as(alice, http.MethodGet, surfaceBase+fluidMapPath, nil)
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil || info["tiles"] != true || info["attribution"] != "© OpenStreetMap contributors" || info["max_zoom"] != float64(5) {
		t.Fatalf("map info: %d %s", w.Code, w.Body.String())
	}
}

// A tile path is no general fetch: only z/x/y of a tile that exists, at a
// zoom the operator serves, for a surface whose tree holds a map.
func TestFluidSurface_ServesOnlyTilesThatExistOfAMap(t *testing.T) {
	f, fetched := mapSurface(t, mapTree, testMapTiles)
	for _, p := range []string{
		"6/0/0",      // deeper than max_zoom
		"2/4/0",      // x past the zoom's tiles
		"2/0/4",      // y past the zoom's tiles
		"3/4",        // not z/x/y
		"3/4/2.png",  // the operator's extension is the core's to add
		"03/4/2",     // not canonical
		"-1/0/0",     // negative
		"3/4/2/x",    // a path past the tile
		"3/4/%2e%2e", // escapes
		"999/0/0",
	} {
		if w := f.as(alice, http.MethodGet, surfaceBase+fluidTilesPath+p, nil); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, w.Code)
		}
	}
	if w := f.as(alice, http.MethodPost, surfaceBase+fluidTilesPath+"1/0/0", nil); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("a POST: %d, want 405", w.Code)
	}
	if len(*fetched) != 0 {
		t.Fatalf("fetched %q", *fetched)
	}
	// A query on the page's request is never passed on: the operator's
	// template is the whole upstream path.
	if w := f.as(alice, http.MethodGet, surfaceBase+fluidTilesPath+"3/4/2?x=../..&style=night", nil); w.Code != http.StatusOK {
		t.Fatalf("a tile with a query: %d", w.Code)
	}
	if len(*fetched) != 1 || (*fetched)[0] != "acme ws_1 osm tiles/3/4/2.png?style=day" {
		t.Fatalf("fetched %q", *fetched)
	}

	// A surface with no map gets no tiles.
	g, gotFetched := mapSurface(t, intakeTree, testMapTiles)
	if w := g.as(alice, http.MethodGet, surfaceBase+fluidTilesPath+"1/0/0", nil); w.Code != http.StatusNotFound {
		t.Errorf("a surface with no map: %d, want 404", w.Code)
	}
	// Tiles off: none served, and the page is told.
	o, offFetched := mapSurface(t, mapTree, nil)
	if w := o.as(alice, http.MethodGet, surfaceBase+fluidTilesPath+"1/0/0", nil); w.Code != http.StatusNotFound {
		t.Errorf("tiles off: %d, want 404", w.Code)
	}
	if w := o.as(alice, http.MethodGet, surfaceBase+fluidMapPath, nil); w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"tiles":false}` {
		t.Errorf("tiles off, map info: %d %s", w.Code, w.Body.String())
	}
	if len(*gotFetched)+len(*offFetched) != 0 {
		t.Fatal("a refused tile was fetched")
	}
}

// The cache keeps a tile for its time and within its bytes, the least
// recently used going first.
func TestTileCache_KeepsTilesForTheirTimeWithinItsBytes(t *testing.T) {
	now := time.Unix(1000, 0)
	c := newTileCache(10, time.Minute, func() time.Time { return now })
	c.put("a", []byte("aaaa"), "image/png")
	c.put("b", []byte("bbbb"), "image/png")
	if _, _, ok := c.get("a"); !ok {
		t.Fatal("a is gone")
	}
	c.put("c", []byte("cccc"), "image/png") // 12 bytes: b, least recently used, goes
	if _, _, ok := c.get("b"); ok {
		t.Fatal("b was kept past the bound")
	}
	if _, _, ok := c.get("a"); !ok {
		t.Fatal("a, used recently, went")
	}
	c.put("huge", []byte("0123456789x"), "image/png")
	if _, _, ok := c.get("huge"); ok {
		t.Fatal("a tile over the whole bound was kept")
	}
	now = now.Add(time.Minute)
	if _, _, ok := c.get("a"); ok {
		t.Fatal("a was kept past its time")
	}
	if c.size != 4 || c.order.Len() != 1 {
		t.Fatalf("size %d, entries %d", c.size, c.order.Len())
	}
}

// The cache is keyed by the surface's tenant and user as well as the tile:
// one person's viewing never makes another's tile come faster.
func TestTileCacheKey_SeparatesTenantsAndUsers(t *testing.T) {
	base := tileCacheKey(store.WorkspaceRow{TenantID: "acme", UserID: "alice"}, 3, 4, 2)
	for _, other := range []string{
		tileCacheKey(store.WorkspaceRow{TenantID: "acme", UserID: "bob"}, 3, 4, 2),
		tileCacheKey(store.WorkspaceRow{TenantID: "globex", UserID: "alice"}, 3, 4, 2),
		tileCacheKey(store.WorkspaceRow{TenantID: "acme", UserID: "alice"}, 3, 2, 4),
		// A tenant or user name holding the separator cannot reach
		// another's key.
		tileCacheKey(store.WorkspaceRow{TenantID: "acme\x00alice", UserID: ""}, 3, 4, 2),
	} {
		if other == base {
			t.Fatalf("two different tiles share the key %q", base)
		}
	}
	if tileCacheKey(store.WorkspaceRow{TenantID: "acme", UserID: "alice", ID: "ws_9"}, 3, 4, 2) != base {
		t.Fatal("one person's surfaces do not share their tiles")
	}
}

// End to end through the real bookkeeping and egress proxy: the page's tile
// request becomes one GET to the operator's tile host, at the operator's
// path, and nothing of the page's request (its query, its credential)
// reaches the upstream.
func TestFluidSurface_FetchesATileThroughTheEgressProxy(t *testing.T) {
	var mu sync.Mutex
	var got []*http.Request
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Clone(context.Background()))
		mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		_, _ = io.WriteString(w, "\x89PNG real")
	}))
	t.Cleanup(up.Close)
	f := surfaceExposureOf(t, true, mapTree, `{"from": "app", "wake": true}`)
	proxy, err := egress.New(egress.Options{
		PrivateHostAllowlist: []string{"127.0.0.1/32"},
		TLSConfig:            &tls.Config{RootCAs: up.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, MinVersion: tls.VersionTLS12},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.m.SetEgress(proxy, lifecycle.OperatorRoutes(map[string]config.EgressRoute{"osm": {URL: up.URL + "/osm/"}}))
	srv := &Server{}
	srv.SetFluidTiles(testMapTiles)
	f.fluid = srv.fluidSurface
	f.rebuild()

	w := f.as(alice, http.MethodGet, surfaceBase+fluidTilesPath+"5/18/10?key=page-secret", nil)
	if w.Code != http.StatusOK || w.Body.String() != "\x89PNG real" || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("tile: %d %q %v", w.Code, w.Body.String(), w.Header())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("the tile host was asked %d times", len(got))
	}
	r := got[0]
	if r.Method != http.MethodGet || r.URL.Path != "/osm/tiles/5/18/10.png" || r.URL.RawQuery != "style=day" {
		t.Fatalf("upstream got %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
	}
	if a := r.Header.Get("Authorization"); a != "" {
		t.Fatalf("the page's credential reached the tile host: %q", a)
	}
	if n := f.seenCount(); n != 0 {
		t.Errorf("the workspace's server was asked %d times", n)
	}
}
