package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/egress"
)

// tilefetch.go — a FluidUI map's tile (RFC HR §6, P7). The core GETs the
// tile through the operator's tile route (workspace.surface.map_tiles) and
// serves it from the page's own origin, so the page keeps img-src 'self' and
// the tile provider sees only the core's address. The request goes through
// the same proxy a session's does: the path kept under the route's URL, the
// credential added by the core, netguard at dial, the audit line, and the
// surface's workspace's rate and byte limits for the route. The grant holds
// that one route only, so a redirect to anywhere else is refused.

// MaxTileBytes bounds one tile the core reads.
const MaxTileBytes = 1 << 20

// tileTypes are the pictures a tile may be. Never SVG: a tile is a raster
// the page shows as an image, and nothing in it may run.
var tileTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/webp": true}

// errTileRoute: the tile route named in config is not an operator route of
// this runtime (config load refuses that; kept for a manager built without
// the routes).
var errTileRoute = errors.New("the tile route is not an operator route")

// TileFetch GETs path under the operator route for a map tile of the surface
// of workspace workspaceID, and returns the tile and its media type. The
// workspace's row is read again for each tile, so a released workspace ends
// the fetching. The route is the operator's only: a tenant's route of the
// same name is never used, and the workspace need not hold the route, since
// the operator chose it for every surface.
func (m *Manager) TileFetch(ctx context.Context, tenantID, workspaceID, route, path string) ([]byte, string, error) {
	if m.proxy == nil {
		return nil, "", errors.New("this runtime sends no request out (no egress is configured)")
	}
	rt, ok := m.routes[route]
	if !ok {
		return nil, "", errTileRoute
	}
	row, err := m.store.WorkspaceGet(ctx, tenantID, workspaceID)
	if err != nil {
		return nil, "", fmt.Errorf("the surface's workspace cannot be read: %w", err)
	}
	g := egress.Grant{TenantID: row.TenantID, UserID: row.UserID, RunID: row.OwnerRunID, WorkspaceID: row.ID, Routes: []egress.Route{rt}}
	if rt.Credential != "" && row.OwnerKind != store.WorkspaceOwnerPrincipal {
		// An agent-scoped credential is the agent's, as for any request of
		// the workspace (Egress): one that cannot be read refuses the tile.
		run, err := m.store.GetRun(ctx, row.OwnerRunID)
		if err != nil || run.TenantID != row.TenantID {
			return nil, "", errors.New("the workspace's run cannot be read to resolve the tile route's credential")
		}
		g.AgentName = run.Agent
	}
	resp, err := m.proxy.Do(ctx, g, egress.Request{
		Route:  route,
		Method: http.MethodGet,
		Path:   path,
		Header: http.Header{"Accept": {"image/png, image/jpeg, image/webp"}},
	})
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.Status != http.StatusOK {
		return nil, "", fmt.Errorf("the tile server answered %d", resp.Status)
	}
	ct := mediaTypeOf(resp.Header.Get("Content-Type"))
	if !tileTypes[ct] {
		return nil, "", fmt.Errorf("the tile is not a png, jpeg or webp picture (%s)", ct)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxTileBytes+1))
	switch {
	case err != nil:
		return nil, "", err
	case len(b) > MaxTileBytes:
		return nil, "", fmt.Errorf("the tile is over %d bytes", MaxTileBytes)
	}
	return b, ct, nil
}
