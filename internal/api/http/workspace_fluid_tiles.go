package http

// workspace_fluid_tiles.go — a FluidUI map's tiles, served from the page's
// own origin (RFC HR §6, P7).
//
// A map node draws its markers over tiles at ./_fluid/tiles/{z}/{x}/{y}. The
// core fetches each tile through the operator's tile route
// (workspace.surface.map_tiles), keeps it for a bounded time, and serves it,
// so the page keeps img-src 'self' and connect-src 'self', and the tile
// provider sees only the core's address, never the person's. No route is
// named, no tile is served: the map then draws on a plain ground.
//
// The exposure route has authenticated the page's user before any of this.
// A surface gets tiles only while its tree holds a map, and only for tiles
// that exist at a zoom the operator serves, so the path is no general fetch.
// The cache is keyed by the surface's tenant and user as well as the tile:
// a person cannot tell from how fast a tile comes whether someone else
// looked at that place.

import (
	"container/list"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

const (
	fluidMapPath   = "/_fluid/map"
	fluidTilesPath = "/_fluid/tiles/"
	// fluidTileFetches bounds the tile requests in flight on one replica,
	// so pages panning at once cannot flood the tile provider.
	fluidTileFetches = 8
	// fluidTileWait bounds a tile's wait for a place among them.
	fluidTileWait = 10 * time.Second
	// fluidTileTimeout bounds one tile's request.
	fluidTileTimeout = 15 * time.Second
	// fluidTileBrowserTTL caps how long the page's browser keeps a tile.
	fluidTileBrowserTTL = 86400
)

// fluidTilePathRe is a tile's address under ./_fluid/tiles/: z/x/y, decimal.
var fluidTilePathRe = regexp.MustCompile(`^(0|[1-9][0-9]?)/(0|[1-9][0-9]{0,6})/(0|[1-9][0-9]{0,6})$`)

// tileFetcher fetches a tile through the operator's tile route: the
// lifecycle manager's TileFetch.
type tileFetcher interface {
	TileFetch(ctx context.Context, tenantID, workspaceID, route, path string) ([]byte, string, error)
}

// The workspace bookkeeping is what fetches tiles in a running server; were
// it to stop satisfying tileFetcher, tiles would quietly 404.
var _ tileFetcher = (*lifecycle.Manager)(nil)

// fluidTiles is the tile source of the surfaces' maps: the operator's
// resolved map_tiles, the cache and the bound on requests in flight.
type fluidTiles struct {
	cfg   config.WorkspaceSurfaceMapTiles
	cache *tileCache
	slots chan struct{}
}

// SetFluidTiles turns map tiles on with the operator's
// workspace.surface.map_tiles (resolved); nil leaves them off. Boot wiring
// only.
func (s *Server) SetFluidTiles(t *config.WorkspaceSurfaceMapTiles) {
	if t == nil {
		s.fluidTiles = nil
		return
	}
	s.fluidTiles = &fluidTiles{
		cfg:   *t,
		cache: newTileCache(t.CacheMaxBytes, time.Duration(t.CacheTTLS)*time.Second, time.Now),
		slots: make(chan struct{}, fluidTileFetches),
	}
}

// fluidMapInfo tells the page whether tiles are served, and the attribution
// and deepest zoom it draws them with.
func (s *Server) fluidMapInfo(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	t := s.fluidTiles
	if t == nil {
		fluidAnswer(w, http.StatusOK, map[string]any{"tiles": false})
		return
	}
	fluidAnswer(w, http.StatusOK, map[string]any{"tiles": true, "attribution": t.cfg.Attribution, "max_zoom": t.cfg.MaxZoom})
}

// fluidTile serves one tile of a surface's map.
func (s *Server) fluidTile(x *exposureHandler, w http.ResponseWriter, r *http.Request, e store.WorkspaceExposure, row store.WorkspaceRow, rel string) {
	t := s.fluidTiles
	z, tx, ty, ok := parseTilePath(rel)
	if t == nil || !ok || z > t.cfg.MaxZoom || tx >= 1<<z || ty >= 1<<z || !treeHasMap(e.FluidTree) {
		http.Error(w, "no such tile", http.StatusNotFound)
		return
	}
	fetcher, ok := x.x.(tileFetcher)
	if !ok {
		http.Error(w, "no such tile", http.StatusNotFound)
		return
	}
	key := tileCacheKey(row, z, tx, ty)
	b, ct, hit := t.cache.get(key)
	if !hit && e.Parked() {
		// A parked surface fetches nothing through its workspace's routes
		// (RFC IH §6.13.7): a tile the cache does not hold is missing.
		http.Error(w, "no such tile", http.StatusNotFound)
		return
	}
	if !hit {
		wait, cancel := context.WithTimeout(r.Context(), fluidTileWait)
		select {
		case t.slots <- struct{}{}:
			cancel()
		case <-wait.Done():
			cancel()
			w.Header().Set("Retry-After", "1")
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		ctx, done := context.WithTimeout(r.Context(), fluidTileTimeout)
		var err error
		b, ct, err = fetcher.TileFetch(ctx, row.TenantID, row.ID, t.cfg.Route, tilePath(t.cfg.Path, z, tx, ty))
		done()
		<-t.slots
		if err != nil {
			slog.WarnContext(r.Context(), "fluid surface: a map tile could not be fetched", "exposure_id", e.ID, "route", t.cfg.Route, "err", err)
			http.Error(w, "no tile", http.StatusBadGateway)
			return
		}
		t.cache.put(key, b, ct)
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Content-Security-Policy", fluidPicturePolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "private, max-age="+strconv.Itoa(min(t.cfg.CacheTTLS, fluidTileBrowserTTL)))
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		// #nosec G705 -- a raster tile (png, jpeg or webp, checked by TileFetch) under a policy that runs nothing, with nosniff
		_, _ = w.Write(b)
	}
}

// tileCacheKey is a tile's place in the cache: the surface's tenant and
// user, and the tile. JSON keeps the parts apart whatever they hold.
func tileCacheKey(row store.WorkspaceRow, z, x, y int) string {
	b, _ := json.Marshal([]any{row.TenantID, row.UserID, z, x, y})
	return string(b)
}

// parseTilePath reads z/x/y.
func parseTilePath(rel string) (z, x, y int, ok bool) {
	m := fluidTilePathRe.FindStringSubmatch(rel)
	if m == nil {
		return 0, 0, 0, false
	}
	z, _ = strconv.Atoi(m[1])
	x, _ = strconv.Atoi(m[2])
	y, _ = strconv.Atoi(m[3])
	return z, x, y, true
}

// tilePath is the operator's path template with the tile's numbers.
func tilePath(tmpl string, z, x, y int) string {
	return strings.NewReplacer("{z}", strconv.Itoa(z), "{x}", strconv.Itoa(x), "{y}", strconv.Itoa(y)).Replace(tmpl)
}

// treeHasMap reports whether the stored tree holds a map node: a surface
// without one gets no tiles.
func treeHasMap(stored *string) bool {
	if stored == nil {
		return false
	}
	tr, err := fluid.ParseTree([]byte(*stored))
	if err != nil || tr.Root == nil {
		return false
	}
	var walk func(n *fluid.Node) bool
	walk = func(n *fluid.Node) bool {
		if n.Type == "map" {
			return true
		}
		for _, c := range n.Children {
			if walk(c) {
				return true
			}
		}
		return false
	}
	return walk(tr.Root)
}

// tileCache keeps tiles for a bounded time within a bound of bytes, the
// least recently used going first.
type tileCache struct {
	mu    sync.Mutex
	max   int64
	ttl   time.Duration
	now   func() time.Time
	size  int64
	order *list.List
	items map[string]*list.Element
}

type tileEntry struct {
	key     string
	b       []byte
	ct      string
	expires time.Time
}

func newTileCache(max int64, ttl time.Duration, now func() time.Time) *tileCache {
	return &tileCache{max: max, ttl: ttl, now: now, order: list.New(), items: map[string]*list.Element{}}
}

func (c *tileCache) get(key string) ([]byte, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, "", false
	}
	en := el.Value.(*tileEntry)
	if !c.now().Before(en.expires) {
		c.remove(el)
		return nil, "", false
	}
	c.order.MoveToFront(el)
	return en.b, en.ct, true
}

func (c *tileCache) put(key string, b []byte, ct string) {
	if int64(len(b)) > c.max {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.remove(el)
	}
	c.items[key] = c.order.PushFront(&tileEntry{key: key, b: b, ct: ct, expires: c.now().Add(c.ttl)})
	c.size += int64(len(b))
	for c.size > c.max {
		c.remove(c.order.Back())
	}
}

func (c *tileCache) remove(el *list.Element) {
	en := c.order.Remove(el).(*tileEntry)
	delete(c.items, en.key)
	c.size -= int64(len(en.b))
}
