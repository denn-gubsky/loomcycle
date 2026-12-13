package lifecycle

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// RFC HR P7: a map tile comes through the operator's tile route only, as a
// raster picture of bounded size, and nothing else the upstream answers is
// passed on.
func TestTileFetch_GetsARasterThroughTheOperatorsTileRouteOnly(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	var hits atomic.Int32
	var accept atomic.Value
	png := "\x89PNG\r\n\x1a\nfake"
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		accept.Store(r.Header.Get("Accept"))
		switch r.URL.Path {
		case "/osm/3/4/2.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, png)
		case "/osm/svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = io.WriteString(w, `<svg onload="x()"/>`)
		case "/osm/big":
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, strings.Repeat("a", MaxTileBytes+1))
		case "/osm/moved":
			http.Redirect(w, r, "/elsewhere/x.png", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(up.Close)
	f.m.SetEgress(testProxy(t, f.m, nil, egress.Limits{}), OperatorRoutes(map[string]config.EgressRoute{
		"osm": {URL: up.URL + "/osm/"},
	}))
	o := f.run(t, "alice")
	// The workspace holds no route: the tile route is the operator's, for
	// every surface.
	row, err := f.m.Open(context.Background(), o, OpenRequest{Name: "board", Toolchains: []string{"python"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	b, ct, err := f.m.TileFetch(ctx, row.TenantID, row.ID, "osm", "3/4/2.png")
	if err != nil || string(b) != png || ct != "image/png" {
		t.Fatalf("tile = %q %q, %v", b, ct, err)
	}
	if a, _ := accept.Load().(string); !strings.Contains(a, "image/png") {
		t.Fatalf("accept = %q", a)
	}
	for path, want := range map[string]string{
		"svg":     "not a png, jpeg or webp picture (image/svg+xml)",
		"big":     "over 1048576 bytes",
		"missing": "answered 404",
		"moved":   "",
	} {
		_, _, err := f.m.TileFetch(ctx, row.TenantID, row.ID, "osm", path)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", path, err, want)
		}
	}
	before := hits.Load()
	if _, _, err := f.m.TileFetch(ctx, row.TenantID, row.ID, "nope", "3/4/2.png"); err == nil {
		t.Fatal("a route that is no operator route fetched a tile")
	}
	if _, _, err := f.m.TileFetch(ctx, row.TenantID, "ws-gone", "osm", "3/4/2.png"); err == nil {
		t.Fatal("a workspace that cannot be read fetched a tile")
	}
	if hits.Load() != before {
		t.Fatal("a refused tile reached the network")
	}
}
