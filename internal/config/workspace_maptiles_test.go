package config

import (
	"strings"
	"testing"
)

// mapTilesBlock is a workspace block with one operator route, osm, and
// surface.map_tiles written as tiles.
func mapTilesBlock(tiles string) string {
	return "workspace:\n  egress:\n    routes:\n      osm: {url: \"https://tile.example.org/\"}\n" +
		"  surface:\n    enabled: true\n    map_tiles:\n" + tiles
}

// Absent, a surface serves no tiles; written, the unset keys take their
// defaults.
func TestWorkspaceSurfaceMapTiles_ResolvesTheDefaults(t *testing.T) {
	cfg, err := loadConversion(t, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Workspace.Resolved().Surface.MapTiles; got != nil {
		t.Fatalf("absent map_tiles resolved to %+v", got)
	}
	cfg, err = loadConversion(t, mapTilesBlock("      route: osm\n      attribution: \"© OpenStreetMap contributors\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Workspace.Resolved().Surface.MapTiles
	want := WorkspaceSurfaceMapTiles{Route: "osm", Path: "{z}/{x}/{y}.png", Attribution: "© OpenStreetMap contributors",
		MaxZoom: 19, CacheTTLS: 86400, CacheMaxBytes: 64 << 20}
	if got == nil || *got != want {
		t.Fatalf("resolved = %+v, want %+v", got, want)
	}
	if cfg.Workspace.Surface.MapTiles.Path != "" {
		t.Fatal("resolving wrote the defaults into the loaded config")
	}
}

func TestWorkspaceSurfaceMapTiles_RefusesWhatTheCoreCannotServe(t *testing.T) {
	const attr = "      attribution: x\n"
	for _, c := range []struct{ tiles, want string }{
		{"      route: nope\n" + attr, `workspace.surface.map_tiles.route: "nope" is not an operator route`},
		{"      route: Bad_Name\n" + attr, `workspace.surface.map_tiles.route: "Bad_Name" is not a route name`},
		{"      route: osm\n", "workspace.surface.map_tiles.attribution: the provider's attribution is required"},
		{"      route: osm\n      attribution: \"   \"\n", "map_tiles.attribution"},
		{"      route: osm\n" + attr + "      path: \"{z}/{x}.png\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      path: \"{z}/{x}/{y}/{z}.png\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      path: \"/{z}/{x}/{y}.png\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      path: \"../{z}/{x}/{y}.png\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      path: \"{z}/{x}/{y}.png#{s}\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      path: \"{z}/{x}/{y}{r}.png\"\n", "workspace.surface.map_tiles.path"},
		{"      route: osm\n" + attr + "      max_zoom: 23\n", "workspace.surface.map_tiles.max_zoom: 23 is out of range"},
		{"      route: osm\n" + attr + "      cache_ttl_s: -1\n", "workspace.surface.map_tiles.cache_ttl_s: -1 is out of range"},
		{"      route: osm\n" + attr + "      cache_max_bytes: 1000\n", "workspace.surface.map_tiles.cache_max_bytes: 1000 is out of range"},
		{"      route: osm\n" + attr + "      provider: osm\n", `unknown key "provider"`},
	} {
		_, err := loadConversion(t, mapTilesBlock(c.tiles))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want %q", c.tiles, err, c.want)
		}
	}
	// A path with a query (a style, a scale) is a path.
	if _, err := loadConversion(t, mapTilesBlock("      route: osm\n"+attr+"      path: \"styles/{z}/{x}/{y}@2x.png?lang=uk\"\n")); err != nil {
		t.Fatalf("a path with a query was refused: %v", err)
	}
}
