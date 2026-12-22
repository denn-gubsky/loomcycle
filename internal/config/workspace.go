package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Workspace modes (RFC GW §8).
const (
	// WorkspaceModeOff serves no workspaces: no worker attaches, and an
	// agent's workspace grant reaches nothing. The default.
	WorkspaceModeOff = "off"
	// WorkspaceModeRemote listens on the worker endpoint for workspace
	// workers that run as their own processes.
	WorkspaceModeRemote = "remote"
	// WorkspaceModeLocal starts one workspace worker as a child of the
	// runtime, on a private Unix socket, serving workspace.local.tenant
	// (RFC GW D9).
	WorkspaceModeLocal = "local"
	// WorkspaceModeLocalRemote is both: the local child, and workers of
	// their own on the worker endpoint.
	WorkspaceModeLocalRemote = "local+remote"
	// LegacyTenant is the tenant every run carries under the legacy
	// LOOMCYCLE_AUTH_TOKEN, whatever its request names (the synthetic
	// principal the API resolves that secret to).
	LegacyTenant = "default"
)

// WorkspaceConfig is the `workspace:` block: whether the runtime serves
// workspaces on workers (RFC GW), and its bounds. Policy and tuning, so yaml
// only (RFC GN). Resolved fills its defaults.
type WorkspaceConfig struct {
	// Mode is off (default), local, remote or local+remote.
	Mode string `yaml:"mode,omitempty"`
	// Local configures the worker of mode local.
	Local WorkspaceLocalConfig `yaml:"local,omitempty"`
	// LocalShared accepts a local worker where more than one principal can
	// sign in: every one of them then runs commands as the runtime's own
	// user (CheckWorkspaceLocalShared).
	LocalShared bool `yaml:"local_shared,omitempty"`
	// MaxPerRun bounds the workspaces one run holds at once. Default 4.
	MaxPerRun int `yaml:"max_per_run,omitempty"`
	// MaxPerTenant bounds a tenant's workspaces across its runs; 0 is
	// unlimited.
	MaxPerTenant int `yaml:"max_per_tenant,omitempty"`
	// Exec bounds a command's run time.
	Exec WorkspaceExecConfig `yaml:"exec,omitempty"`
	// LostAfterS is how long a worker may be away before its workspaces are
	// marked lost. Default 300.
	LostAfterS int `yaml:"lost_after_s,omitempty"`
	// DiskQuotaMB bounds what one workspace may hold on its worker's disk,
	// in MiB (RFC GW P2). Default 2048; at most 16 TiB.
	DiskQuotaMB int64 `yaml:"disk_quota_mb,omitempty"`
	// Copy bounds a folder copy into or out of a workspace.
	Copy WorkspaceCopyConfig `yaml:"copy,omitempty"`
	// Checkout bounds File op=checkout of Documents into a workspace (RFC
	// GW P7).
	Checkout WorkspaceCheckoutConfig `yaml:"checkout,omitempty"`
	// Convert configures the conversion child of the local worker.
	Convert WorkspaceConvertConfig `yaml:"convert,omitempty"`
	// Kernel configures the persistent interpreters (RFC GW §5.7).
	Kernel WorkspaceKernelConfig `yaml:"kernel,omitempty"`
	// Egress is the named routes a workspace reaches the network through
	// (RFC GW §6.3).
	Egress WorkspaceEgressConfig `yaml:"egress,omitempty"`
	// MCP configures Workspace on loomcycle's MCP server (RFC GW D35): off
	// unless enabled.
	MCP WorkspaceMCPConfig `yaml:"mcp,omitempty"`
	// Expose is `workspace.expose`: serving a workspace's port to its user
	// through the API (RFC GW §5.3). Off unless enabled.
	Expose WorkspaceExposeConfig `yaml:"expose,omitempty"`
	// Durable is `workspace.durable`: workspaces kept past their run under
	// the tenant, the user and a name (RFC GW §4.2, P12). Off unless
	// enabled.
	Durable WorkspaceDurableConfig `yaml:"durable,omitempty"`
	// PersonalWorkers lets a user's own machine attach as a worker of that
	// user's runs (RFC GW §4.5, D29). Off by default; on only for a local
	// deployment: the worker endpoint must listen on loopback (D32).
	PersonalWorkers bool `yaml:"personal_workers,omitempty"`
	// Checkpoint bounds a workspace's checkpoints (RFC GW §5.4).
	Checkpoint WorkspaceCheckpointConfig `yaml:"checkpoint,omitempty"`
	// Template bounds workspace templates (RFC GW §5.5).
	Template WorkspaceTemplateConfig `yaml:"template,omitempty"`
	// Push bounds a git workspace's push (RFC GW §6.2, P11).
	Push WorkspacePushConfig `yaml:"push,omitempty"`
	// Git bounds git workspaces' mirrors (RFC GW P11).
	Git WorkspaceGitConfig `yaml:"git,omitempty"`
	// Link is `workspace.link`: a workspace's declared channels and the
	// link its applications reach them through (RFC HL §2 to §5). Off
	// unless enabled.
	Link WorkspaceLinkConfig `yaml:"link,omitempty"`
	// Surface is `workspace.surface`: FluidUI surfaces, pages the runtime's
	// shell renders from an agent's UI tree (RFC HM). Off unless enabled.
	Surface WorkspaceSurfaceConfig `yaml:"surface,omitempty"`
	// App is `workspace.app`: programs in a workspace calling loomcycle as
	// their run (RFC IO). Off unless enabled.
	App WorkspaceAppConfig `yaml:"app,omitempty"`
}

// WorkspaceAppConfig is `workspace.app` (RFC IO §4.5, §5.1): whether an agent
// with an app grant gets the app address in its workspaces, on which
// engines, and the most a grant's model budget may be.
type WorkspaceAppConfig struct {
	// Enabled offers the app address to agents with an app grant. Off by
	// default.
	Enabled bool `yaml:"enabled,omitempty"`
	// AllowHostEngine offers it on the host engine too, where every program
	// of the worker's user can read the address and act as the run while it
	// lives (RFC IO §4.5). For a single-person install only: refused where
	// more than one principal can sign in (CheckWorkspaceAppHostEngine).
	AllowHostEngine bool `yaml:"allow_host_engine,omitempty"`
	// MaxModelTokensPerBinding is the most an agent's
	// workspace.app.model_budget.tokens may be. Default 5,000,000.
	MaxModelTokensPerBinding int64 `yaml:"max_model_tokens_per_binding,omitempty"`
	// AllowShared lets an agent's workspace.app.shared take effect: a program
	// called while a surface on its workspace is shared with other people
	// (RFC IO Q8). Off by default, a program is refused on such a surface
	// whatever its grant says. Read at every call.
	AllowShared bool `yaml:"allow_shared,omitempty"`
}

// The workspace.app defaults and bounds.
const (
	DefaultWorkspaceAppMaxModelTokens = 5_000_000
	MaxWorkspaceAppMaxModelTokens     = 1_000_000_000
)

// WorkspaceSurfaceConfig is `workspace.surface` (RFC HM §8): whether an
// agent with the surface grant may open a FluidUI surface, and how large
// the tree it sends may grow. A surface is also a workspace with declared
// channels and an exposed port, so workspace.link and workspace.expose must
// be on as well.
type WorkspaceSurfaceConfig struct {
	// Enabled lets an agent with the surface grant open surfaces. Off by
	// default.
	Enabled bool `yaml:"enabled,omitempty"`
	// MaxTreeBytes bounds a surface's tree as stored. Default 256 KiB.
	MaxTreeBytes int `yaml:"max_tree_bytes,omitempty"`
	// MaxNodes bounds the nodes of a surface's tree. Default 2000.
	MaxNodes int `yaml:"max_nodes,omitempty"`
	// MaxDataBytes bounds a surface's data model as stored (RFC HR §1).
	// Default 64 KiB.
	MaxDataBytes int `yaml:"max_data_bytes,omitempty"`
	// MaxFeeds bounds the feeds one surface may declare, of all sources
	// together (RFC HR §3.2). Default 8.
	MaxFeeds int `yaml:"max_feeds,omitempty"`
	// FeedMinIntervalS is the least every_s a polling feed may declare
	// (RFC HR §3.3, D9). Default 10; an operator may lower it to 2.
	FeedMinIntervalS int `yaml:"feed_min_interval_s,omitempty"`
	// MaxFeedCalls bounds the polling feeds' requests in flight on one
	// replica, route requests and MCP tool calls together (RFC HR §3.5,
	// D9), so dashboards never flood a stdio pool. Default 16.
	MaxFeedCalls int `yaml:"max_feed_calls,omitempty"`
	// MapTiles is where a map node's tiles come from (RFC HR §6, P7): an
	// operator route the core fetches tiles through and serves from the
	// page's own origin. Absent, the runtime serves no tiles and a map
	// draws its markers on a plain ground.
	MapTiles *WorkspaceSurfaceMapTiles `yaml:"map_tiles,omitempty"`
	// Snapshot is workspace.surface.snapshot (RFC IE §4.7): Surface
	// op=snapshot, a picture of the surface drawn in the workspace's
	// browser session.
	Snapshot WorkspaceSurfaceSnapshot `yaml:"snapshot,omitempty"`
	// Sharing is workspace.surface.sharing (RFC IH §8): other users and
	// groups of the surface's tenant as its members. Off unless enabled.
	Sharing WorkspaceSurfaceSharing `yaml:"sharing,omitempty"`
	// Persist is workspace.surface.persist (RFC IH §6.13): a surface on a
	// durable workspace that outlives its run. Off unless enabled.
	Persist WorkspaceSurfacePersist `yaml:"persist,omitempty"`
	// Media is workspace.surface.media (RFC IR): pictures, video and audio
	// a surface pins from the store. Off unless enabled.
	Media WorkspaceSurfaceMedia `yaml:"media,omitempty"`
}

// WorkspaceSurfaceMedia is workspace.surface.media (RFC IR): whether a
// surface may show media pinned from a tenant's documents, volumes or run
// inbox, how large one file may be, and how much the tenant's surface media
// store holds. Each pinned file is checked and kept once per tenant by its
// SHA-256, so the bounds are per file and per tenant, not per surface.
type WorkspaceSurfaceMedia struct {
	// Enabled lets a surface's tree pin media from the store. Off by
	// default, as every other surface feature beyond the tree itself.
	Enabled bool `yaml:"enabled,omitempty"`
	// Video lets it show video and audio too, the workspace's own files
	// included, beside pictures. Enabled must be on as well. Off by default.
	Video bool `yaml:"video,omitempty"`
	// Sounds lets it hold sound nodes, the short sounds effects play. nil is
	// on, whenever Enabled is (SoundsOn).
	Sounds *bool `yaml:"sounds,omitempty"`
	// MaxSoundKB and MaxSoundS bound one of them: its file, default 512 and
	// at most 4096, and its length in seconds, default 10 and at most 60.
	MaxSoundKB int `yaml:"max_sound_kb,omitempty"`
	MaxSoundS  int `yaml:"max_sound_s,omitempty"`
	// MaxPictureMB bounds one picture. Default 8, at most 64.
	MaxPictureMB int `yaml:"max_picture_mb,omitempty"`
	// MaxVideoMB bounds one video. Default 100, at most 2048.
	MaxVideoMB int `yaml:"max_video_mb,omitempty"`
	// MaxAudioMB bounds one audio file. Default 32, at most 512.
	MaxAudioMB int `yaml:"max_audio_mb,omitempty"`
	// MaxTenantMB bounds the bytes a tenant's surface media store holds,
	// every surface's pinned files together. Default 2048, at most 1048576
	// (1 TiB).
	MaxTenantMB int `yaml:"max_tenant_mb,omitempty"`
	// MaxSnapshotMB bounds the pinned pictures a runtime snapshot carries
	// for its parked surfaces, all together (RFC IR §4.11); those past it
	// restore drawing missing. Default 128, at most 192: the envelope is
	// JSON, so they travel as base64 (a third larger) inside its own 512 MiB
	// bound, and a capture holds them to 3/8 of its max_bytes besides.
	MaxSnapshotMB int `yaml:"max_snapshot_mb,omitempty"`
}

// SoundsOn reports whether a surface may play sounds as effects.
func (m WorkspaceSurfaceMedia) SoundsOn() bool { return m.Enabled && (m.Sounds == nil || *m.Sounds) }

// WorkspaceSurfacePersist is workspace.surface.persist (RFC IH §6.13, D21,
// D32): whether an agent with the surface_persist grant may keep a surface
// past its run, how many each user keeps, how long a parked one lives
// unused, and how much of its workspace's pictures and scripts its park
// copies into the core.
type WorkspaceSurfacePersist struct {
	// Enabled lets a surface on a durable workspace be made persistent.
	// Off by default: off, every surface closes with its run, as before,
	// and the next sweep closes every parked one (persist_off).
	Enabled bool `yaml:"enabled,omitempty"`
	// MaxPerUser bounds a user's persistent surfaces, live or parked.
	// Default 4.
	MaxPerUser int `yaml:"max_per_user,omitempty"`
	// IdleCloseS closes a persistent surface nobody opened, no run held
	// and no event reached for this long. Default 604800 (7 days), at most
	// 7776000 (90 days).
	IdleCloseS int `yaml:"idle_close_s,omitempty"`
	// MaxAssetMB bounds the pictures, scripts, video and audio a surface's park
	// copies into the core, together. Default 16.
	MaxAssetMB int `yaml:"max_asset_mb,omitempty"`
	// MaxStartsPerHour bounds the runs a parked surface's events may start
	// when its owner chose on_event start, per surface, across every
	// replica. Default 6, at most 60.
	MaxStartsPerHour int `yaml:"max_starts_per_hour,omitempty"`
}

// WorkspaceSurfaceSharing is workspace.surface.sharing (RFC IH §6.1, §8):
// whether a surface may have members besides its owner, how many, for how
// long at most, and each member's own event and wake bounds.
type WorkspaceSurfaceSharing struct {
	// Enabled lets a surface's owner (its agent with the surface_share
	// grant, or the person over HTTP) add members. Off by default: off, no
	// one but the owner opens a surface, as before.
	Enabled bool `yaml:"enabled,omitempty"`
	// MaxMembers bounds one surface's member entries. Default 32.
	MaxMembers int `yaml:"max_members,omitempty"`
	// MaxMemberTTLS bounds how far ahead an entry's expires_at may be.
	// Default 604800 (7 days).
	MaxMemberTTLS int `yaml:"max_member_ttl_s,omitempty"`
	// MaxEventsPerMemberPerMinute bounds each person's posts to a shared
	// surface a minute. Default 30.
	MaxEventsPerMemberPerMinute int `yaml:"max_events_per_member_per_minute,omitempty"`
	// MaxWakesPerMemberPerMinute bounds each person's waking events on a
	// shared surface a minute. Default 6.
	MaxWakesPerMemberPerMinute int `yaml:"max_wakes_per_member_per_minute,omitempty"`
	// MaxConnectionsPerMember bounds the requests one member's pages have
	// open at once to the surface's workspace, per replica: a page's stream
	// is one for its whole life. The members together also leave one
	// member's worth of workspace.expose.max_connections (at most half) to
	// the owner's pages. Default 4.
	MaxConnectionsPerMember int `yaml:"max_connections_per_member,omitempty"`
	// AllowWithFeeds lets a surface with feeds be shared (RFC IH D11): its
	// feeds run under the owner's credentials, so members see what the
	// owner's grants fetch. Off by default; on, a share still has to ask
	// for it with with_feeds.
	AllowWithFeeds bool `yaml:"allow_with_feeds,omitempty"`
}

// WorkspaceSurfaceSnapshot is workspace.surface.snapshot (RFC IE §4.7).
type WorkspaceSurfaceSnapshot struct {
	// Enabled lets an agent with the surface grant take snapshots. Off by
	// default; it also needs a worker whose session image carries the
	// snapshot driver.
	Enabled bool `yaml:"enabled,omitempty"`
	// MaxHeightPx bounds full_height's whole page, in CSS pixels. Default
	// 4000.
	MaxHeightPx int `yaml:"max_height_px,omitempty"`
	// MaxPerMinute bounds one run's snapshots each minute. Default 12.
	MaxPerMinute int `yaml:"max_per_minute,omitempty"`
}

// WorkspaceSurfaceMapTiles is `workspace.surface.map_tiles` (RFC HR §6): the
// tile source of a surface's maps. The core GETs each tile through Route, an
// operator route of workspace.egress.routes, so the page keeps img-src
// 'self' and the tile provider sees only the core's address.
type WorkspaceSurfaceMapTiles struct {
	// Route is an operator route (workspace.egress.routes), never a
	// tenant's: the operator alone chooses the tile provider.
	Route string `yaml:"route"`
	// Path is the tile's path under the route, with {z}, {x} and {y} each
	// once. Default "{z}/{x}/{y}.png".
	Path string `yaml:"path,omitempty"`
	// Attribution is the text the map shows over its tiles, as the
	// provider's terms ask (e.g. "© OpenStreetMap contributors").
	Attribution string `yaml:"attribution"`
	// MaxZoom is the deepest zoom the core serves. Default 19.
	MaxZoom int `yaml:"max_zoom,omitempty"`
	// CacheTTLS is how long a tile is kept by the core and the page.
	// Default 86400 (a day).
	CacheTTLS int `yaml:"cache_ttl_s,omitempty"`
	// CacheMaxBytes bounds the tiles one replica keeps. Default 64 MiB.
	CacheMaxBytes int64 `yaml:"cache_max_bytes,omitempty"`
}

// The workspace.surface.map_tiles defaults and bounds.
const (
	DefaultMapTilesPath          = "{z}/{x}/{y}.png"
	DefaultMapTilesMaxZoom       = 19
	MaxMapTilesMaxZoom           = 22
	DefaultMapTilesCacheTTLS     = 86400
	MaxMapTilesCacheTTLS         = 30 * 86400
	DefaultMapTilesCacheMaxBytes = 64 << 20
	MaxMapTilesCacheMaxBytes     = 4 << 30
	MaxMapTilesAttribution       = 200
)

// Resolved is t with its defaults, in a new value; nil stays nil.
func (t *WorkspaceSurfaceMapTiles) Resolved() *WorkspaceSurfaceMapTiles {
	if t == nil {
		return nil
	}
	r := *t
	if r.Path == "" {
		r.Path = DefaultMapTilesPath
	}
	if r.MaxZoom == 0 {
		r.MaxZoom = DefaultMapTilesMaxZoom
	}
	if r.CacheTTLS == 0 {
		r.CacheTTLS = DefaultMapTilesCacheTTLS
	}
	if r.CacheMaxBytes == 0 {
		r.CacheMaxBytes = DefaultMapTilesCacheMaxBytes
	}
	return &r
}

// The workspace.surface defaults and bounds. They are the fluid package's
// (internal/fluid), restated because config imports no runtime package.
const (
	DefaultWorkspaceSurfaceMaxTreeBytes     = 256 << 10
	MaxWorkspaceSurfaceMaxTreeBytes         = 1 << 20
	DefaultWorkspaceSurfaceMaxNodes         = 2000
	MaxWorkspaceSurfaceMaxNodes             = 10000
	DefaultWorkspaceSurfaceMaxDataBytes     = 64 << 10
	MaxWorkspaceSurfaceMaxDataBytes         = 1 << 20
	DefaultWorkspaceSurfaceMaxFeeds         = 8
	MaxWorkspaceSurfaceMaxFeeds             = 64
	DefaultWorkspaceSurfaceFeedMinIntervalS = 10
	// workspace.surface.snapshot's bounds (RFC IE §4.7). The height's
	// ceiling is the worker's own (workspace.MaxSnapshotHeight).
	DefaultWorkspaceSurfaceSnapshotMaxHeightPx  = 4000
	MaxWorkspaceSurfaceSnapshotMaxHeightPx      = 16000
	DefaultWorkspaceSurfaceSnapshotMaxPerMinute = 12
	MaxWorkspaceSurfaceSnapshotMaxPerMinute     = 600
	LeastWorkspaceSurfaceFeedMinIntervalS       = 2
	MaxWorkspaceSurfaceFeedMinIntervalS         = 86400
	DefaultWorkspaceSurfaceMaxFeedCalls         = 16
	// workspace.surface.sharing's bounds (RFC IH D20).
	DefaultWorkspaceSurfaceSharingMaxMembers      = 32
	MaxWorkspaceSurfaceSharingMaxMembers          = 1000
	DefaultWorkspaceSurfaceSharingMaxMemberTTLS   = 7 * 86400
	MaxWorkspaceSurfaceSharingMaxMemberTTLS       = 90 * 86400
	DefaultWorkspaceSurfaceSharingEventsPerMinute = 30
	DefaultWorkspaceSurfaceSharingWakesPerMinute  = 6
	DefaultWorkspaceSurfaceSharingMemberConns     = 4
	MaxWorkspaceSurfaceSharingMemberConns         = 1024
	MaxWorkspaceSurfaceSharingPerMemberPerMinute  = 6000
	MaxWorkspaceSurfaceMaxFeedCalls               = 256
	// workspace.surface.persist's bounds (RFC IH D32).
	DefaultWorkspaceSurfacePersistMaxPerUser = 4
	MaxWorkspaceSurfacePersistMaxPerUser     = 1000
	DefaultWorkspaceSurfacePersistIdleCloseS = 7 * 86400
	MaxWorkspaceSurfacePersistIdleCloseS     = 90 * 86400
	DefaultWorkspaceSurfacePersistMaxAssetMB = 16
	MaxWorkspaceSurfacePersistMaxAssetMB     = 256
	DefaultWorkspaceSurfacePersistStartsHour = 6
	MaxWorkspaceSurfacePersistStartsHour     = 60
	// workspace.surface.media's bounds (RFC IR).
	DefaultWorkspaceSurfaceMediaMaxPictureMB  = 8
	MaxWorkspaceSurfaceMediaMaxPictureMB      = 64
	DefaultWorkspaceSurfaceMediaMaxVideoMB    = 100
	MaxWorkspaceSurfaceMediaMaxVideoMB        = 2048
	DefaultWorkspaceSurfaceMediaMaxAudioMB    = 32
	MaxWorkspaceSurfaceMediaMaxAudioMB        = 512
	DefaultWorkspaceSurfaceMediaMaxSoundKB    = 512
	MaxWorkspaceSurfaceMediaMaxSoundKB        = 4096
	DefaultWorkspaceSurfaceMediaMaxSoundS     = 10
	MaxWorkspaceSurfaceMediaMaxSoundS         = 60
	DefaultWorkspaceSurfaceMediaMaxTenantMB   = 2048
	MaxWorkspaceSurfaceMediaMaxTenantMB       = 1 << 20
	DefaultWorkspaceSurfaceMediaMaxSnapshotMB = 128
	MaxWorkspaceSurfaceMediaMaxSnapshotMB     = 192
)

// WorkspaceLinkConfig is `workspace.link` (RFC HL §6, §7): whether an agent
// with the link grant may declare channels on a workspace it opens, how
// many, and how long a parked run is held for a still-running application.
type WorkspaceLinkConfig struct {
	// Enabled lets an agent with the link grant declare workspace channels.
	// Off by default.
	Enabled bool `yaml:"enabled,omitempty"`
	// MaxHoldS bounds how long a parked interactive run is held while its
	// workspace's application runs (RFC HL §5, D8b), counted from the start
	// of the current park: each park after an operator's turn starts a new
	// window, and so does a run resumed after a restart or a snapshot
	// restore, since the resumed run parks anew. A
	// pointer, as expose.max_lease_s is, so the unset key (nil, the default
	// 86400) differs from an explicit 0, which turns the hold off. Read it
	// through MaxHoldSeconds.
	MaxHoldS *int `yaml:"max_hold_s,omitempty"`
	// MaxChannels bounds the channels one workspace may declare; the
	// runtime's own _runtime channel is not counted. Default 8.
	MaxChannels int `yaml:"max_channels,omitempty"`
}

// The workspace.link defaults and bounds.
const (
	DefaultWorkspaceLinkMaxHoldS    = 86400
	MaxWorkspaceLinkMaxHoldS        = 30 * 86400
	DefaultWorkspaceLinkMaxChannels = 8
	MaxWorkspaceLinkMaxChannels     = 32
)

// MaxHoldSeconds is workspace.link.max_hold_s: the default when unset, and
// 0 when the operator turned the hold off.
func (l WorkspaceLinkConfig) MaxHoldSeconds() int {
	if l.MaxHoldS == nil {
		return DefaultWorkspaceLinkMaxHoldS
	}
	return *l.MaxHoldS
}

// WorkspaceGitConfig is `workspace.git` (RFC GW P11, the owner's ruling of
// 2026-11-26): a worker's mirror of a repository grows with every fetch and
// outlives the workspaces over it, so it is bounded and collected.
type WorkspaceGitConfig struct {
	// MirrorMaxMB caps one mirror: a fetch that would take it past the cap
	// is refused and leaves it as it was. Default 4096, at most 1 TiB.
	MirrorMaxMB int64 `yaml:"mirror_max_mb,omitempty"`
	// MirrorIdleS is how long a mirror no workspace pins is kept after its
	// last use, on the local worker; a remote worker reads
	// LOOMCYCLE_WORKSPACE_MIRROR_IDLE_S. Default 3600, at most 30 days.
	MirrorIdleS int `yaml:"mirror_idle_s,omitempty"`
}

// Defaults and ceilings of workspace.git.
const (
	DefaultWorkspaceMirrorMaxMB = 4096
	DefaultWorkspaceMirrorIdleS = 3600
	maxWorkspaceMirrorMB        = 1 << 20
	MaxWorkspaceMirrorIdleS     = 30 * 24 * 3600
)

// WorkspaceTemplateConfig is `workspace.template`: the size of one template's
// archive and how many a tenant holds (RFC GW §5.5).
type WorkspaceTemplateConfig struct {
	// MaxMB bounds one template's archive, in MiB. Default 1024.
	MaxMB int64 `yaml:"max_mb,omitempty"`
	// MaxPerTenant bounds the templates a tenant holds, user and tenant
	// ones together. Default 20.
	MaxPerTenant int `yaml:"max_per_tenant,omitempty"`
	// MaxPerUser bounds one user's user templates, so one member cannot
	// fill the tenant's bound alone. Default 5, or max_per_tenant when that
	// is lower; at most max_per_tenant.
	MaxPerUser int `yaml:"max_per_user,omitempty"`
}

// WorkspaceCheckpointConfig is `workspace.checkpoint`. A checkpoint's size
// counts against its workspace's disk quota; this bounds their number.
type WorkspaceCheckpointConfig struct {
	// MaxPerWorkspace is the checkpoints one workspace may hold. Default 8.
	MaxPerWorkspace int `yaml:"max_per_workspace,omitempty"`
}

// WorkspaceMCPConfig is `workspace.mcp`: the `workspace` tool of loomcycle's
// MCP server, whose workspaces belong to the session's token identity
// (tenant and subject), not to a run (RFC GW D35).
type WorkspaceMCPConfig struct {
	// Enabled offers the tool. Off by default.
	Enabled bool `yaml:"enabled,omitempty"`
	// Ops are what a session may do in its workspaces: read, write, exec.
	// Empty is read and write; exec only when listed. Opening is implied.
	Ops []string `yaml:"ops,omitempty"`
	// IdleReleaseS releases a workspace no op reached for this long.
	IdleReleaseS int `yaml:"idle_release_s,omitempty"`
	// MaxLifetimeS releases a workspace this long after it opened, however
	// busy.
	MaxLifetimeS int `yaml:"max_lifetime_s,omitempty"`
	// Egress are the operator routes (workspace.egress.routes) a session's
	// workspace may use; open may name a subset. Empty, none (P4 plan O28).
	Egress []string `yaml:"egress,omitempty"`
}

// The workspace.mcp defaults, and the bounds its two times may be set to.
const (
	DefaultWorkspaceMCPIdleReleaseS = 3600
	DefaultWorkspaceMCPMaxLifetimeS = 86400
	maxWorkspaceMCPSeconds          = 30 * 86400
)

// WorkspaceDurableConfig is `workspace.durable` (RFC GW P12): a durable
// workspace outlives its run and keeps a worker's disk, so it is off unless
// the operator turns it on, and bounded per user.
type WorkspaceDurableConfig struct {
	// Enabled lets an agent with the durable grant open one. Off by
	// default.
	Enabled bool `yaml:"enabled,omitempty"`
	// MaxPerUser is how many durable workspaces, pinned or parked, one
	// user of a tenant may keep.
	MaxPerUser int `yaml:"max_per_user,omitempty"`
}

// The durable bound's default and ceiling.
const (
	DefaultWorkspaceDurableMaxPerUser = 8
	maxWorkspaceDurablePerUser        = 1024
)

// WorkspaceExposeConfig is `workspace.expose`: a workspace's server served
// to its user at /v1/workspaces/exposures/{id}/… (RFC GW §5.3, P9 plan
// §3.3). Every bound is per workspace; the connection and rate bounds are
// kept per replica.
type WorkspaceExposeConfig struct {
	// Enabled lets an agent with the expose grant publish a port. Off by
	// default.
	Enabled bool `yaml:"enabled,omitempty"`
	// MaxPerWorkspace is how many ports one workspace may expose at once.
	MaxPerWorkspace int `yaml:"max_per_workspace,omitempty"`
	// MaxConnections is how many requests to one workspace's exposures may
	// be open at once.
	MaxConnections int `yaml:"max_connections,omitempty"`
	// IdleTimeoutS closes an exposure no request used for this long.
	IdleTimeoutS int `yaml:"idle_timeout_s,omitempty"`
	// MaxIdleTimeoutS bounds the idle timeout an agent may ask for one page
	// (`expose {idle_timeout_s}`, RFC HI §3). It defaults to IdleTimeoutS,
	// so an agent can ask for more only once the operator raises it.
	MaxIdleTimeoutS int `yaml:"max_idle_timeout_s,omitempty"`
	// MaxLeaseS bounds one lease a client takes on a page (RFC HI §2): while
	// it is live the page does not close idle and its parked run does not
	// end. A pointer, as retry_attempts and keep_last_n are, so the unset
	// key (nil, the default 28800) differs from an explicit 0, which turns
	// leases off. Read it through MaxLeaseSeconds.
	MaxLeaseS *int `yaml:"max_lease_s,omitempty"`
	// RequestsPerSecond and BytesPerSecond bound one workspace's exposures:
	// requests started, and response bytes sent.
	RequestsPerSecond int   `yaml:"requests_per_second,omitempty"`
	BytesPerSecond    int64 `yaml:"bytes_per_second,omitempty"`
	// MaxMessageBytes bounds one WebSocket message through a page, each
	// way (RFC GW §5.3: "operator setting").
	MaxMessageBytes int64 `yaml:"max_message_bytes,omitempty"`
	// SocketLifetimeS closes a page's WebSocket this long after it opened,
	// however busy. A quiet one closes at IdleTimeoutS.
	SocketLifetimeS int `yaml:"socket_lifetime_s,omitempty"`
}

// The workspace.expose defaults and bounds.
const (
	DefaultWorkspaceExposeMaxPerWorkspace = 2
	DefaultWorkspaceExposeMaxConnections  = 32
	DefaultWorkspaceExposeIdleTimeoutS    = 900
	DefaultWorkspaceExposeRequestsPerS    = 20
	DefaultWorkspaceExposeBytesPerS       = 8 << 20
	DefaultWorkspaceExposeMessageBytes    = 16 << 20
	DefaultWorkspaceExposeSocketLifetimeS = 14400
	DefaultWorkspaceExposeMaxLeaseS       = 28800
	maxWorkspaceExposeMaxLeaseS           = 86400
	maxWorkspaceExposeMessageBytes        = 64 << 20
	maxWorkspaceExposeSocketLifetimeS     = 86400
	maxWorkspaceExposePerWorkspace        = 16
	maxWorkspaceExposeConnections         = 1024
	maxWorkspaceExposeIdleTimeoutS        = 86400
	maxWorkspaceExposeRequestsPerS        = 10000
	maxWorkspaceExposeBytesPerS           = 1 << 30
)

// WorkspaceKernelConfig is `workspace.kernel`.
type WorkspaceKernelConfig struct {
	// InterruptGraceSeconds is how long a cell interrupted at its timeout
	// has to stop before its kernel is killed and its variables lost: an
	// interrupt does not reach a long call in native code. Default 5.
	InterruptGraceSeconds int `yaml:"interrupt_grace_seconds,omitempty"`
}

// WorkspaceConvertConfig is `workspace.convert`: the conversion child a
// workspace worker converts its workspaces' files in (RFC GW D34). It reaches
// the local worker only; a worker of its own reads
// LOOMCYCLE_WORKSPACE_CONVERT_MEMORY_LIMIT_MB from its environment, as it
// loads no config.
type WorkspaceConvertConfig struct {
	// MemoryLimitMB is the child's memory limit in MiB. Default 1024.
	MemoryLimitMB int `yaml:"memory_limit_mb,omitempty"`
}

// WorkspaceCopyConfig is `workspace.copy`: the most a folder copy may move.
type WorkspaceCopyConfig struct {
	// MaxFiles is the files a folder copy may hold. Default 2000.
	MaxFiles int `yaml:"max_files,omitempty"`
	// MaxBytes is the bytes a folder copy may hold. Default 1 GiB.
	MaxBytes int64 `yaml:"max_bytes,omitempty"`
}

// WorkspaceCheckoutConfig is `workspace.checkout`: the most one checkout of
// Documents into a workspace writes. What passes either bound is left out
// and listed, never cut part way through a document.
type WorkspaceCheckoutConfig struct {
	// MaxDocuments is the documents one checkout writes. Default 500.
	MaxDocuments int `yaml:"max_documents,omitempty"`
	// MaxBytes is the bytes one checkout writes. Default 256 MiB.
	MaxBytes int64 `yaml:"max_bytes,omitempty"`
}

// WorkspaceLocalConfig is `workspace.local`: the one tenant the local worker
// serves, and where it keeps its workspaces.
type WorkspaceLocalConfig struct {
	// Tenant is the tenant whose runs may open workspaces on the local
	// worker. Unset, Config.WorkspaceLocalTenant works it out.
	Tenant string `yaml:"tenant,omitempty"`
	// Root is the directory the local worker makes its workspaces in.
	// Default <LOOMCYCLE_DATA_DIR>/workspaces (Config.WorkspaceLocalRoot).
	Root string `yaml:"root,omitempty"`
}

// WorkspaceExecConfig is `workspace.exec`.
type WorkspaceExecConfig struct {
	// DefaultTimeoutS bounds a command that names no timeout. Default 120.
	DefaultTimeoutS int `yaml:"default_timeout_s,omitempty"`
	// MaxTimeoutS is the longest timeout a command may ask for. Default 900.
	MaxTimeoutS int `yaml:"max_timeout_s,omitempty"`
}

// Defaults of the workspace block.
const (
	DefaultWorkspaceMaxPerRun      = 4
	DefaultWorkspaceExecTimeoutS   = 120
	DefaultWorkspaceExecMaxTimeout = 900
	DefaultWorkspaceLostAfterS     = 300
	DefaultWorkspaceDiskQuotaMB    = 2048
	DefaultWorkspaceCopyMaxFiles   = 2000
	DefaultWorkspaceCopyMaxBytes   = 1 << 30
	DefaultWorkspaceConvertMemMB   = 1024
	DefaultWorkspaceCheckoutDocs   = 500
	DefaultWorkspaceCheckoutBytes  = 256 << 20
	DefaultWorkspaceKernelGraceS   = 5
	DefaultWorkspaceCheckpoints    = 8
	DefaultWorkspaceTemplateMaxMB  = 1024
	DefaultWorkspaceTemplates      = 20
	DefaultWorkspaceUserTemplates  = 5
	// maxWorkspaceTemplateMB bounds workspace.template.max_mb (64 GiB), and
	// maxWorkspaceTemplates workspace.template.max_per_tenant.
	maxWorkspaceTemplateMB = 64 << 10
	maxWorkspaceTemplates  = 1000
	// maxWorkspaceCheckpoints bounds workspace.checkpoint.max_per_workspace.
	maxWorkspaceCheckpoints = 100
	// maxWorkspaceKernelGraceS bounds workspace.kernel.interrupt_grace_seconds.
	maxWorkspaceKernelGraceS = 300
	// The bounds of workspace.convert.memory_limit_mb.
	minWorkspaceConvertMemMB = 64
	maxWorkspaceConvertMemMB = 1 << 20
	// MaxWorkspaceDiskQuotaMB is 16 TiB in MiB.
	MaxWorkspaceDiskQuotaMB = 16 << 20
	// maxWorkspaceCopyFiles and maxWorkspaceCopyBytes bound what the copy
	// bounds may be set to.
	maxWorkspaceCopyFiles = 1_000_000
	maxWorkspaceCopyBytes = 16 << 40
	// maxWorkspaceCheckoutDocs bounds what workspace.checkout.max_documents
	// may be set to; max_bytes shares the copy bound's 16 TiB.
	maxWorkspaceCheckoutDocs = 100_000
)

// Resolved is the block with its defaults filled in.
func (w WorkspaceConfig) Resolved() WorkspaceConfig {
	if w.Mode == "" {
		w.Mode = WorkspaceModeOff
	}
	if w.MaxPerRun == 0 {
		w.MaxPerRun = DefaultWorkspaceMaxPerRun
	}
	if w.Exec.DefaultTimeoutS == 0 {
		w.Exec.DefaultTimeoutS = DefaultWorkspaceExecTimeoutS
	}
	if w.Exec.MaxTimeoutS == 0 {
		w.Exec.MaxTimeoutS = DefaultWorkspaceExecMaxTimeout
	}
	if w.LostAfterS == 0 {
		w.LostAfterS = DefaultWorkspaceLostAfterS
	}
	if w.DiskQuotaMB == 0 {
		w.DiskQuotaMB = DefaultWorkspaceDiskQuotaMB
	}
	if w.Copy.MaxFiles == 0 {
		w.Copy.MaxFiles = DefaultWorkspaceCopyMaxFiles
	}
	if w.Copy.MaxBytes == 0 {
		w.Copy.MaxBytes = DefaultWorkspaceCopyMaxBytes
	}
	if w.Convert.MemoryLimitMB == 0 {
		w.Convert.MemoryLimitMB = DefaultWorkspaceConvertMemMB
	}
	if w.Checkout.MaxDocuments == 0 {
		w.Checkout.MaxDocuments = DefaultWorkspaceCheckoutDocs
	}
	if w.Checkout.MaxBytes == 0 {
		w.Checkout.MaxBytes = DefaultWorkspaceCheckoutBytes
	}
	if w.Kernel.InterruptGraceSeconds == 0 {
		w.Kernel.InterruptGraceSeconds = DefaultWorkspaceKernelGraceS
	}
	if w.Checkpoint.MaxPerWorkspace == 0 {
		w.Checkpoint.MaxPerWorkspace = DefaultWorkspaceCheckpoints
	}
	if w.Template.MaxMB == 0 {
		w.Template.MaxMB = DefaultWorkspaceTemplateMaxMB
	}
	if w.Template.MaxPerTenant == 0 {
		w.Template.MaxPerTenant = DefaultWorkspaceTemplates
	}
	if w.Template.MaxPerUser == 0 {
		w.Template.MaxPerUser = min(DefaultWorkspaceUserTemplates, w.Template.MaxPerTenant)
	}
	w.Egress = w.Egress.Resolved()
	w.Push = w.Push.Resolved()
	if w.Git.MirrorMaxMB == 0 {
		w.Git.MirrorMaxMB = DefaultWorkspaceMirrorMaxMB
	}
	if w.Git.MirrorIdleS == 0 {
		w.Git.MirrorIdleS = DefaultWorkspaceMirrorIdleS
	}
	if w.Expose.MaxPerWorkspace == 0 {
		w.Expose.MaxPerWorkspace = DefaultWorkspaceExposeMaxPerWorkspace
	}
	if w.Durable.MaxPerUser == 0 {
		w.Durable.MaxPerUser = DefaultWorkspaceDurableMaxPerUser
	}
	if w.Link.MaxHoldS == nil {
		v := DefaultWorkspaceLinkMaxHoldS
		w.Link.MaxHoldS = &v
	}
	if w.Link.MaxChannels == 0 {
		w.Link.MaxChannels = DefaultWorkspaceLinkMaxChannels
	}
	if w.Surface.MaxTreeBytes == 0 {
		w.Surface.MaxTreeBytes = DefaultWorkspaceSurfaceMaxTreeBytes
	}
	if w.Surface.MaxNodes == 0 {
		w.Surface.MaxNodes = DefaultWorkspaceSurfaceMaxNodes
	}
	if w.Surface.MaxDataBytes == 0 {
		w.Surface.MaxDataBytes = DefaultWorkspaceSurfaceMaxDataBytes
	}
	if w.Surface.MaxFeeds == 0 {
		w.Surface.MaxFeeds = DefaultWorkspaceSurfaceMaxFeeds
	}
	if w.Surface.FeedMinIntervalS == 0 {
		w.Surface.FeedMinIntervalS = DefaultWorkspaceSurfaceFeedMinIntervalS
	}
	if w.Surface.MaxFeedCalls == 0 {
		w.Surface.MaxFeedCalls = DefaultWorkspaceSurfaceMaxFeedCalls
	}
	w.Surface.MapTiles = w.Surface.MapTiles.Resolved()
	if w.App.MaxModelTokensPerBinding == 0 {
		w.App.MaxModelTokensPerBinding = DefaultWorkspaceAppMaxModelTokens
	}
	if w.Surface.Snapshot.MaxHeightPx == 0 {
		w.Surface.Snapshot.MaxHeightPx = DefaultWorkspaceSurfaceSnapshotMaxHeightPx
	}
	if w.Surface.Snapshot.MaxPerMinute == 0 {
		w.Surface.Snapshot.MaxPerMinute = DefaultWorkspaceSurfaceSnapshotMaxPerMinute
	}
	if w.Surface.Sharing.MaxMembers == 0 {
		w.Surface.Sharing.MaxMembers = DefaultWorkspaceSurfaceSharingMaxMembers
	}
	if w.Surface.Sharing.MaxMemberTTLS == 0 {
		w.Surface.Sharing.MaxMemberTTLS = DefaultWorkspaceSurfaceSharingMaxMemberTTLS
	}
	if w.Surface.Sharing.MaxEventsPerMemberPerMinute == 0 {
		w.Surface.Sharing.MaxEventsPerMemberPerMinute = DefaultWorkspaceSurfaceSharingEventsPerMinute
	}
	if w.Surface.Sharing.MaxWakesPerMemberPerMinute == 0 {
		w.Surface.Sharing.MaxWakesPerMemberPerMinute = DefaultWorkspaceSurfaceSharingWakesPerMinute
	}
	if w.Surface.Sharing.MaxConnectionsPerMember == 0 {
		w.Surface.Sharing.MaxConnectionsPerMember = DefaultWorkspaceSurfaceSharingMemberConns
	}
	if w.Surface.Persist.MaxPerUser == 0 {
		w.Surface.Persist.MaxPerUser = DefaultWorkspaceSurfacePersistMaxPerUser
	}
	if w.Surface.Persist.IdleCloseS == 0 {
		w.Surface.Persist.IdleCloseS = DefaultWorkspaceSurfacePersistIdleCloseS
	}
	if w.Surface.Persist.MaxAssetMB == 0 {
		w.Surface.Persist.MaxAssetMB = DefaultWorkspaceSurfacePersistMaxAssetMB
	}
	if w.Surface.Persist.MaxStartsPerHour == 0 {
		w.Surface.Persist.MaxStartsPerHour = DefaultWorkspaceSurfacePersistStartsHour
	}
	if w.Surface.Media.MaxPictureMB == 0 {
		w.Surface.Media.MaxPictureMB = DefaultWorkspaceSurfaceMediaMaxPictureMB
	}
	if w.Surface.Media.MaxVideoMB == 0 {
		w.Surface.Media.MaxVideoMB = DefaultWorkspaceSurfaceMediaMaxVideoMB
	}
	if w.Surface.Media.MaxAudioMB == 0 {
		w.Surface.Media.MaxAudioMB = DefaultWorkspaceSurfaceMediaMaxAudioMB
	}
	if w.Surface.Media.MaxSoundKB == 0 {
		w.Surface.Media.MaxSoundKB = DefaultWorkspaceSurfaceMediaMaxSoundKB
	}
	if w.Surface.Media.MaxSoundS == 0 {
		w.Surface.Media.MaxSoundS = DefaultWorkspaceSurfaceMediaMaxSoundS
	}
	if w.Surface.Media.MaxTenantMB == 0 {
		w.Surface.Media.MaxTenantMB = DefaultWorkspaceSurfaceMediaMaxTenantMB
	}
	if w.Surface.Media.MaxSnapshotMB == 0 {
		w.Surface.Media.MaxSnapshotMB = DefaultWorkspaceSurfaceMediaMaxSnapshotMB
	}
	if w.Expose.MaxConnections == 0 {
		w.Expose.MaxConnections = DefaultWorkspaceExposeMaxConnections
	}
	if w.Expose.IdleTimeoutS == 0 {
		w.Expose.IdleTimeoutS = DefaultWorkspaceExposeIdleTimeoutS
	}
	if w.Expose.MaxIdleTimeoutS == 0 {
		w.Expose.MaxIdleTimeoutS = w.Expose.IdleTimeoutS
	}
	if w.Expose.MaxLeaseS == nil {
		v := DefaultWorkspaceExposeMaxLeaseS
		w.Expose.MaxLeaseS = &v
	}
	if w.Expose.RequestsPerSecond == 0 {
		w.Expose.RequestsPerSecond = DefaultWorkspaceExposeRequestsPerS
	}
	if w.Expose.BytesPerSecond == 0 {
		w.Expose.BytesPerSecond = DefaultWorkspaceExposeBytesPerS
	}
	if w.Expose.MaxMessageBytes == 0 {
		w.Expose.MaxMessageBytes = DefaultWorkspaceExposeMessageBytes
	}
	if w.Expose.SocketLifetimeS == 0 {
		w.Expose.SocketLifetimeS = DefaultWorkspaceExposeSocketLifetimeS
	}
	if len(w.MCP.Ops) == 0 {
		w.MCP.Ops = []string{WorkspaceOpRead, WorkspaceOpWrite}
	}
	if w.MCP.IdleReleaseS == 0 {
		w.MCP.IdleReleaseS = DefaultWorkspaceMCPIdleReleaseS
	}
	if w.MCP.MaxLifetimeS == 0 {
		w.MCP.MaxLifetimeS = DefaultWorkspaceMCPMaxLifetimeS
	}
	return w
}

// RemoteWorkers reports whether the mode listens for workspace workers.
func (w WorkspaceConfig) RemoteWorkers() bool {
	return w.Mode == WorkspaceModeRemote || w.Mode == WorkspaceModeLocalRemote
}

// LocalWorker reports whether the mode starts the local workspace worker.
func (w WorkspaceConfig) LocalWorker() bool {
	return w.Mode == WorkspaceModeLocal || w.Mode == WorkspaceModeLocalRemote
}

// Serves reports whether the mode serves workspaces at all.
func (w WorkspaceConfig) Serves() bool { return w.LocalWorker() || w.RemoteWorkers() }

// WorkspaceLocalTenant is the one tenant the local workspace worker serves,
// and a few words on why. workspace.local.tenant when written; otherwise the
// tenant a run on this install carries when its request names none, which is
// how a single-user install runs:
//
//   - under the legacy LOOMCYCLE_AUTH_TOKEN, LegacyTenant: the API resolves
//     that secret to a principal of tenant "default" and ignores the wire
//     tenant_id;
//   - with no authentication configured (open mode), the empty tenant: no
//     principal is stamped and a run keeps the tenant_id its request names,
//     none meaning "" (the dispatcher serves "" on the local worker only);
//   - with config principals and no legacy secret, their tenant when they
//     all share one; with several, LegacyTenant, and the operator should
//     write workspace.local.tenant (the reason says so).
//
// A token minted into the store is not seen here (config loads before the
// store): an install whose runs carry a minted token's tenant writes
// workspace.local.tenant.
func (c *Config) WorkspaceLocalTenant() (tenant, why string) {
	if t := c.Workspace.Local.Tenant; t != "" {
		return t, "workspace.local.tenant"
	}
	if c.Env.AuthToken != "" {
		return LegacyTenant, "the legacy LOOMCYCLE_AUTH_TOKEN runs every run under tenant " + LegacyTenant
	}
	if len(c.Principals) == 0 {
		return "", "no authentication is configured (open mode): a run that names no tenant_id has the empty tenant"
	}
	tenants := map[string]bool{}
	for _, p := range c.Principals {
		tenants[p.Tenant] = true
	}
	if len(tenants) == 1 {
		for t := range tenants {
			return t, "every config principal is of tenant " + t
		}
	}
	return LegacyTenant, "config principals of several tenants; set workspace.local.tenant to the one whose runs use the local worker"
}

// WorkspaceLocalRoot is where the local workspace worker keeps its
// workspaces: workspace.local.root, else a directory of the data dir, so they
// survive a restart of the runtime and the next attach reconciles them.
func (c *Config) WorkspaceLocalRoot() string {
	if r := c.Workspace.Local.Root; r != "" {
		return r
	}
	return filepath.Join(c.Env.DataDir, "workspaces")
}

// WorkspaceTemplateDir is where the core keeps template archives (RFC GW
// §5.5): a directory of the data dir.
func (c *Config) WorkspaceTemplateDir() string {
	return filepath.Join(c.Env.DataDir, "workspace-templates")
}

// validateWorkspace refuses a mode it does not know, a remote mode with no
// worker endpoint, a local block for a mode that starts no local worker, and
// values out of range. The endpoint's own values are validateConversion's,
// which runs first. Part of validate.
func validateWorkspace(c *Config) error {
	w := c.Workspace
	switch w.Mode {
	case "", WorkspaceModeOff, WorkspaceModeRemote, WorkspaceModeLocal, WorkspaceModeLocalRemote:
	default:
		return fmt.Errorf("workspace.mode: unknown mode %q (want %s, %s, %s or %s)", w.Mode,
			WorkspaceModeOff, WorkspaceModeLocal, WorkspaceModeRemote, WorkspaceModeLocalRemote)
	}
	if w.Local != (WorkspaceLocalConfig{}) && !w.LocalWorker() {
		return fmt.Errorf("workspace.local: set, but workspace.mode %q starts no local worker (want %s or %s)", w.Mode, WorkspaceModeLocal, WorkspaceModeLocalRemote)
	}
	if w.RemoteWorkers() && c.ResolvedWorkerEndpoint().Listen == "" {
		return fmt.Errorf("worker_endpoint.listen: workspace mode %s needs the host:port workers attach to", w.Mode)
	}
	if err := validatePersonalWorkers(c); err != nil {
		return err
	}
	if w.MaxPerRun < 0 || w.MaxPerTenant < 0 || w.LostAfterS < 0 || w.Exec.DefaultTimeoutS < 0 || w.Exec.MaxTimeoutS < 0 {
		return errors.New("workspace: max_per_run, max_per_tenant, lost_after_s and the exec timeouts may not be negative")
	}
	if w.DiskQuotaMB < 0 || w.DiskQuotaMB > MaxWorkspaceDiskQuotaMB {
		return fmt.Errorf("workspace.disk_quota_mb: %d is out of range (1 to %d, 16 TiB)", w.DiskQuotaMB, MaxWorkspaceDiskQuotaMB)
	}
	if w.Copy.MaxFiles < 0 || w.Copy.MaxFiles > maxWorkspaceCopyFiles {
		return fmt.Errorf("workspace.copy.max_files: %d is out of range (1 to %d)", w.Copy.MaxFiles, maxWorkspaceCopyFiles)
	}
	if w.Copy.MaxBytes < 0 || w.Copy.MaxBytes > maxWorkspaceCopyBytes {
		return fmt.Errorf("workspace.copy.max_bytes: %d is out of range (1 to %d, 16 TiB)", w.Copy.MaxBytes, int64(maxWorkspaceCopyBytes))
	}
	if w.Checkout.MaxDocuments < 0 || w.Checkout.MaxDocuments > maxWorkspaceCheckoutDocs {
		return fmt.Errorf("workspace.checkout.max_documents: %d is out of range (1 to %d)", w.Checkout.MaxDocuments, maxWorkspaceCheckoutDocs)
	}
	if w.Checkout.MaxBytes < 0 || w.Checkout.MaxBytes > maxWorkspaceCopyBytes {
		return fmt.Errorf("workspace.checkout.max_bytes: %d is out of range (1 to %d, 16 TiB)", w.Checkout.MaxBytes, int64(maxWorkspaceCopyBytes))
	}
	if m := w.Convert.MemoryLimitMB; m != 0 && (m < minWorkspaceConvertMemMB || m > maxWorkspaceConvertMemMB) {
		return fmt.Errorf("workspace.convert.memory_limit_mb: %d is out of range (%d to %d)", m, minWorkspaceConvertMemMB, maxWorkspaceConvertMemMB)
	}
	if g := w.Kernel.InterruptGraceSeconds; g < 0 || g > maxWorkspaceKernelGraceS {
		return fmt.Errorf("workspace.kernel.interrupt_grace_seconds: %d is out of range (1 to %d)", g, maxWorkspaceKernelGraceS)
	}
	if w.Git.MirrorMaxMB < 0 || w.Git.MirrorMaxMB > maxWorkspaceMirrorMB {
		return fmt.Errorf("workspace.git.mirror_max_mb: %d is out of range (1 to %d, 1 TiB)", w.Git.MirrorMaxMB, maxWorkspaceMirrorMB)
	}
	if w.Git.MirrorIdleS < 0 || w.Git.MirrorIdleS > MaxWorkspaceMirrorIdleS {
		return fmt.Errorf("workspace.git.mirror_idle_s: %d is out of range (1 to %d, 30 days)", w.Git.MirrorIdleS, MaxWorkspaceMirrorIdleS)
	}
	if err := validateWorkspacePush(w.Push); err != nil {
		return err
	}
	if c := w.Checkpoint.MaxPerWorkspace; c < 0 || c > maxWorkspaceCheckpoints {
		return fmt.Errorf("workspace.checkpoint.max_per_workspace: %d is out of range (1 to %d)", c, maxWorkspaceCheckpoints)
	}
	if m := w.Template.MaxMB; m < 0 || m > maxWorkspaceTemplateMB {
		return fmt.Errorf("workspace.template.max_mb: %d is out of range (1 to %d)", m, maxWorkspaceTemplateMB)
	}
	if c := w.Template.MaxPerTenant; c < 0 || c > maxWorkspaceTemplates {
		return fmt.Errorf("workspace.template.max_per_tenant: %d is out of range (1 to %d)", c, maxWorkspaceTemplates)
	}
	if u, r := w.Template.MaxPerUser, w.Resolved().Template; u < 0 || u > r.MaxPerTenant {
		return fmt.Errorf("workspace.template.max_per_user: %d is out of range (1 to max_per_tenant, %d)", u, r.MaxPerTenant)
	}
	for _, op := range w.MCP.Ops {
		switch op {
		case WorkspaceOpRead, WorkspaceOpWrite, WorkspaceOpExec:
		default:
			return fmt.Errorf("workspace.mcp.ops: %q is not read, write or exec", op)
		}
	}
	if d := w.Durable.MaxPerUser; d < 0 || d > maxWorkspaceDurablePerUser {
		return fmt.Errorf("workspace.durable.max_per_user: %d is not from 1 to %d", d, maxWorkspaceDurablePerUser)
	}
	if err := validateWorkspaceExpose(w.Expose); err != nil {
		return err
	}
	if err := validateWorkspaceLink(w.Link); err != nil {
		return err
	}
	if err := validateWorkspaceSurface(w.Surface); err != nil {
		return err
	}
	if err := validateWorkspaceApp(w.App); err != nil {
		return err
	}
	if t := w.Surface.MapTiles; t != nil {
		if _, ok := w.Egress.Routes[t.Route]; !ok {
			return fmt.Errorf("workspace.surface.map_tiles.route: %q is not an operator route (workspace.egress.routes)", t.Route)
		}
	}
	if v := w.MCP.IdleReleaseS; v < 0 || v > maxWorkspaceMCPSeconds {
		return fmt.Errorf("workspace.mcp.idle_release_s: %d is out of range (1 to %d)", v, maxWorkspaceMCPSeconds)
	}
	if v := w.MCP.MaxLifetimeS; v < 0 || v > maxWorkspaceMCPSeconds {
		return fmt.Errorf("workspace.mcp.max_lifetime_s: %d is out of range (1 to %d)", v, maxWorkspaceMCPSeconds)
	}
	if err := validateWorkspaceEgress(w.Egress); err != nil {
		return err
	}
	// Only the operator's own routes: a session's workspace has no run, so
	// no tenant route is resolved for it (P4 plan O28).
	for i, name := range w.MCP.Egress {
		switch {
		case !ValidEgressRouteName(name):
			return fmt.Errorf("workspace.mcp.egress[%d]: %q is not a route name", i, name)
		case slices.Contains(w.MCP.Egress[:i], name):
			return fmt.Errorf("workspace.mcp.egress[%d]: %q is listed twice", i, name)
		}
		if _, ok := w.Egress.Routes[name]; !ok {
			return fmt.Errorf("workspace.mcp.egress[%d]: %q is not an operator route (workspace.egress.routes)", i, name)
		}
	}
	r := w.Resolved()
	if r.Exec.DefaultTimeoutS > r.Exec.MaxTimeoutS {
		return fmt.Errorf("workspace.exec.default_timeout_s (%d) is over max_timeout_s (%d)", r.Exec.DefaultTimeoutS, r.Exec.MaxTimeoutS)
	}
	return nil
}

// workspaceGrantWarnings is workspaceWarnings for agent name of c, less the
// mode-off advisory on a grant an embedded bundle gave and no operator layer
// changed. Under RFC GW P14 (owner ruling Q4 a) a bundle's agents gain
// Workspace and keep their old shell tool until P15, so on an install with
// workspaces off the grant is a prepared path, not an operator's mistake. An
// agent the operator took the tool from is still advised on.
func (c *Config) workspaceGrantWarnings(name string, a AgentDef) []string {
	mode := c.Workspace.Resolved().Mode
	if mode == WorkspaceModeOff && c.bundledWorkspace[name] && slices.Contains(a.Tools, "Workspace") {
		return nil
	}
	return workspaceWarnings(name, a, mode)
}

// bundledWorkspaceGrants names the agents whose merged workspace grant is
// the one the last embedded layer setting it gave. A layer that does not
// parse here gives none, so its agents keep every advisory.
func bundledWorkspaceGrants(cfg *Config, layers []Layer) map[string]bool {
	given := map[string]*AgentWorkspace{}
	for _, l := range layers {
		if !l.Embedded || l.Data == nil {
			continue
		}
		var doc struct {
			Agents map[string]struct {
				Workspace *AgentWorkspace `yaml:"workspace"`
			} `yaml:"agents"`
		}
		if yaml.Unmarshal(l.Data, &doc) != nil {
			continue
		}
		for name, a := range doc.Agents {
			if a.Workspace != nil {
				given[name] = a.Workspace
			}
		}
	}
	out := map[string]bool{}
	for name, w := range given {
		if a, ok := cfg.Agents[name]; ok && reflect.DeepEqual(a.Workspace, w) {
			out[name] = true
		}
	}
	return out
}

// bundledGitRemotes names the agents whose git_remote an embedded layer gave
// and the merged config still holds unchanged, as bundledWorkspaceGrants does
// for the workspace grant.
func bundledGitRemotes(cfg *Config, layers []Layer) map[string]bool {
	given := map[string][]string{}
	for _, l := range layers {
		if !l.Embedded || l.Data == nil {
			continue
		}
		var doc struct {
			Agents map[string]struct {
				GitRemote []string `yaml:"git_remote"`
			} `yaml:"agents"`
		}
		if yaml.Unmarshal(l.Data, &doc) != nil {
			continue
		}
		for name, a := range doc.Agents {
			if a.GitRemote != nil {
				given[name] = a.GitRemote
			}
		}
	}
	out := map[string]bool{}
	for name, g := range given {
		if a, ok := cfg.Agents[name]; ok && slices.Equal(a.GitRemote, g) {
			out[name] = true
		}
	}
	return out
}

// InertWorkspaceGrants names, sorted, the agents whose workspace grant
// reaches nothing: Workspace is not in their tools, or workspace.mode is off.
// The same agents workspaceWarnings advises on at load.
func (c *Config) InertWorkspaceGrants() []string {
	var out []string
	for name, a := range c.Agents {
		if len(c.workspaceGrantWarnings(name, a)) > 0 {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (w *WorkspaceConfig) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "workspace", nil, reflect.TypeOf(*w)); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "exec"), "workspace.exec", nil, reflect.TypeOf(WorkspaceExecConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "local"), "workspace.local", nil, reflect.TypeOf(WorkspaceLocalConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "copy"), "workspace.copy", nil, reflect.TypeOf(WorkspaceCopyConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "convert"), "workspace.convert", nil, reflect.TypeOf(WorkspaceConvertConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "kernel"), "workspace.kernel", nil, reflect.TypeOf(WorkspaceKernelConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "push"), "workspace.push", nil, reflect.TypeOf(WorkspacePushConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "git"), "workspace.git", nil, reflect.TypeOf(WorkspaceGitConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "checkpoint"), "workspace.checkpoint", nil, reflect.TypeOf(WorkspaceCheckpointConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "template"), "workspace.template", nil, reflect.TypeOf(WorkspaceTemplateConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "mcp"), "workspace.mcp", nil, reflect.TypeOf(WorkspaceMCPConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "expose"), "workspace.expose", nil, reflect.TypeOf(WorkspaceExposeConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "durable"), "workspace.durable", nil, reflect.TypeOf(WorkspaceDurableConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "link"), "workspace.link", nil, reflect.TypeOf(WorkspaceLinkConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "surface"), "workspace.surface", nil, reflect.TypeOf(WorkspaceSurfaceConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(n, "app"), "workspace.app", nil, reflect.TypeOf(WorkspaceAppConfig{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(valueOf(n, "surface"), "map_tiles"), "workspace.surface.map_tiles", nil, reflect.TypeOf(WorkspaceSurfaceMapTiles{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(valueOf(n, "surface"), "sharing"), "workspace.surface.sharing", nil, reflect.TypeOf(WorkspaceSurfaceSharing{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(valueOf(n, "surface"), "persist"), "workspace.surface.persist", nil, reflect.TypeOf(WorkspaceSurfacePersist{})); err != nil {
		return err
	}
	if err := strictKeys(valueOf(valueOf(n, "surface"), "media"), "workspace.surface.media", nil, reflect.TypeOf(WorkspaceSurfaceMedia{})); err != nil {
		return err
	}
	type plain WorkspaceConfig
	return n.Decode((*plain)(w))
}

// validateWorkspaceExpose refuses a workspace.expose bound out of range. Zero
// is the default.
// validatePersonalWorkers holds workspace.personal_workers to a local
// deployment (RFC GW §4.5, D29, D32): a personal worker attaches over the
// worker endpoint, so the mode must accept workers there, and the endpoint
// must listen on loopback, so the worker and the core are one machine. It is
// checked, not assumed: a configuration that breaks it does not start.
func validatePersonalWorkers(c *Config) error {
	w := c.Workspace
	if !w.PersonalWorkers {
		return nil
	}
	if !w.RemoteWorkers() {
		return fmt.Errorf("workspace.personal_workers: a personal worker attaches over the worker endpoint, so workspace.mode must be %s or %s (it is %q)",
			WorkspaceModeRemote, WorkspaceModeLocalRemote, w.Mode)
	}
	if l := c.ResolvedWorkerEndpoint().Listen; !IsLoopbackListenAddr(l) {
		return fmt.Errorf("workspace.personal_workers: worker_endpoint.listen %q must be a loopback address (127.0.0.1, ::1 or localhost): a personal worker is for a local deployment only", l)
	}
	return nil
}

func validateWorkspaceExpose(e WorkspaceExposeConfig) error {
	for _, b := range []struct {
		name   string
		v, max int64
	}{
		{"max_per_workspace", int64(e.MaxPerWorkspace), maxWorkspaceExposePerWorkspace},
		{"max_connections", int64(e.MaxConnections), maxWorkspaceExposeConnections},
		{"idle_timeout_s", int64(e.IdleTimeoutS), maxWorkspaceExposeIdleTimeoutS},
		{"max_idle_timeout_s", int64(e.MaxIdleTimeoutS), maxWorkspaceExposeIdleTimeoutS},
		{"requests_per_second", int64(e.RequestsPerSecond), maxWorkspaceExposeRequestsPerS},
		{"bytes_per_second", e.BytesPerSecond, maxWorkspaceExposeBytesPerS},
		{"max_message_bytes", e.MaxMessageBytes, maxWorkspaceExposeMessageBytes},
		{"socket_lifetime_s", int64(e.SocketLifetimeS), maxWorkspaceExposeSocketLifetimeS},
	} {
		if b.v < 0 || b.v > b.max {
			return fmt.Errorf("workspace.expose.%s: %d is out of range (1 to %d)", b.name, b.v, b.max)
		}
	}
	// An agent's page timeout is bounded by the operator's own at least: a
	// ceiling below the default would refuse a page the default allows.
	idle := e.IdleTimeoutS
	if idle == 0 {
		idle = DefaultWorkspaceExposeIdleTimeoutS
	}
	if e.MaxIdleTimeoutS != 0 && e.MaxIdleTimeoutS < idle {
		return fmt.Errorf("workspace.expose.max_idle_timeout_s: %d is below idle_timeout_s (%d)", e.MaxIdleTimeoutS, idle)
	}
	// 0 is a value here (leases off), so the range starts at 0.
	if e.MaxLeaseS != nil && (*e.MaxLeaseS < 0 || *e.MaxLeaseS > maxWorkspaceExposeMaxLeaseS) {
		return fmt.Errorf("workspace.expose.max_lease_s: %d is out of range (0 to %d; 0 turns leases off)", *e.MaxLeaseS, maxWorkspaceExposeMaxLeaseS)
	}
	return nil
}

// validateWorkspaceLink refuses a workspace.link bound out of range. Zero
// max_channels is the default; zero max_hold_s is a value (the hold off).
func validateWorkspaceLink(l WorkspaceLinkConfig) error {
	if c := l.MaxChannels; c < 0 || c > MaxWorkspaceLinkMaxChannels {
		return fmt.Errorf("workspace.link.max_channels: %d is out of range (0 for the default %d, or 1 to %d)", c, DefaultWorkspaceLinkMaxChannels, MaxWorkspaceLinkMaxChannels)
	}
	if l.MaxHoldS != nil && (*l.MaxHoldS < 0 || *l.MaxHoldS > MaxWorkspaceLinkMaxHoldS) {
		return fmt.Errorf("workspace.link.max_hold_s: %d is out of range (0 to %d, 30 days; 0 turns the hold off)", *l.MaxHoldS, MaxWorkspaceLinkMaxHoldS)
	}
	return nil
}

// validateWorkspaceApp refuses a workspace.app bound out of range, and
// allow_host_engine or allow_shared with the app off, where it would do
// nothing. Zero
// max_model_tokens_per_binding is the default.
func validateWorkspaceApp(a WorkspaceAppConfig) error {
	if m := a.MaxModelTokensPerBinding; m < 0 || m > MaxWorkspaceAppMaxModelTokens {
		return fmt.Errorf("workspace.app.max_model_tokens_per_binding: %d is out of range (0 for the default %d, or 1 to %d)", m, DefaultWorkspaceAppMaxModelTokens, MaxWorkspaceAppMaxModelTokens)
	}
	if a.AllowHostEngine && !a.Enabled {
		return fmt.Errorf("workspace.app.allow_host_engine: set, but workspace.app.enabled is off, so it would do nothing")
	}
	if a.AllowShared && !a.Enabled {
		return fmt.Errorf("workspace.app.allow_shared: set, but workspace.app.enabled is off, so it would do nothing")
	}
	return nil
}

// validateWorkspaceSurface refuses a workspace.surface bound out of range;
// zero is the default.
func validateWorkspaceSurface(s WorkspaceSurfaceConfig) error {
	if b := s.MaxTreeBytes; b < 0 || (b > 0 && b < 1024) || b > MaxWorkspaceSurfaceMaxTreeBytes {
		return fmt.Errorf("workspace.surface.max_tree_bytes: %d is out of range (0 for the default %d, or 1024 to %d)", b, DefaultWorkspaceSurfaceMaxTreeBytes, MaxWorkspaceSurfaceMaxTreeBytes)
	}
	if n := s.MaxNodes; n < 0 || n > MaxWorkspaceSurfaceMaxNodes {
		return fmt.Errorf("workspace.surface.max_nodes: %d is out of range (0 for the default %d, or 1 to %d)", n, DefaultWorkspaceSurfaceMaxNodes, MaxWorkspaceSurfaceMaxNodes)
	}
	if b := s.MaxDataBytes; b < 0 || (b > 0 && b < 1024) || b > MaxWorkspaceSurfaceMaxDataBytes {
		return fmt.Errorf("workspace.surface.max_data_bytes: %d is out of range (0 for the default %d, or 1024 to %d)", b, DefaultWorkspaceSurfaceMaxDataBytes, MaxWorkspaceSurfaceMaxDataBytes)
	}
	if n := s.MaxFeeds; n < 0 || n > MaxWorkspaceSurfaceMaxFeeds {
		return fmt.Errorf("workspace.surface.max_feeds: %d is out of range (0 for the default %d, or 1 to %d)", n, DefaultWorkspaceSurfaceMaxFeeds, MaxWorkspaceSurfaceMaxFeeds)
	}
	if n := s.FeedMinIntervalS; n < 0 || (n > 0 && n < LeastWorkspaceSurfaceFeedMinIntervalS) || n > MaxWorkspaceSurfaceFeedMinIntervalS {
		return fmt.Errorf("workspace.surface.feed_min_interval_s: %d is out of range (0 for the default %d, or %d to %d)", n, DefaultWorkspaceSurfaceFeedMinIntervalS, LeastWorkspaceSurfaceFeedMinIntervalS, MaxWorkspaceSurfaceFeedMinIntervalS)
	}
	if n := s.MaxFeedCalls; n < 0 || n > MaxWorkspaceSurfaceMaxFeedCalls {
		return fmt.Errorf("workspace.surface.max_feed_calls: %d is out of range (0 for the default %d, or 1 to %d)", n, DefaultWorkspaceSurfaceMaxFeedCalls, MaxWorkspaceSurfaceMaxFeedCalls)
	}
	if n := s.Snapshot.MaxHeightPx; n < 0 || (n > 0 && n < 200) || n > MaxWorkspaceSurfaceSnapshotMaxHeightPx {
		return fmt.Errorf("workspace.surface.snapshot.max_height_px: %d is out of range (0 for the default %d, or 200 to %d)", n, DefaultWorkspaceSurfaceSnapshotMaxHeightPx, MaxWorkspaceSurfaceSnapshotMaxHeightPx)
	}
	if n := s.Snapshot.MaxPerMinute; n < 0 || n > MaxWorkspaceSurfaceSnapshotMaxPerMinute {
		return fmt.Errorf("workspace.surface.snapshot.max_per_minute: %d is out of range (0 for the default %d, or 1 to %d)", n, DefaultWorkspaceSurfaceSnapshotMaxPerMinute, MaxWorkspaceSurfaceSnapshotMaxPerMinute)
	}
	if err := validateSurfaceSharing(s.Sharing); err != nil {
		return err
	}
	if err := validateSurfacePersist(s.Persist); err != nil {
		return err
	}
	if err := validateSurfaceMedia(s.Media); err != nil {
		return err
	}
	return validateMapTiles(s.MapTiles)
}

// validateSurfaceMedia holds workspace.surface.media's numbers to their
// bounds; 0 is each one's default.
func validateSurfaceMedia(m WorkspaceSurfaceMedia) error {
	for _, b := range []struct {
		key          string
		v, def, most int
	}{
		{"max_picture_mb", m.MaxPictureMB, DefaultWorkspaceSurfaceMediaMaxPictureMB, MaxWorkspaceSurfaceMediaMaxPictureMB},
		{"max_video_mb", m.MaxVideoMB, DefaultWorkspaceSurfaceMediaMaxVideoMB, MaxWorkspaceSurfaceMediaMaxVideoMB},
		{"max_audio_mb", m.MaxAudioMB, DefaultWorkspaceSurfaceMediaMaxAudioMB, MaxWorkspaceSurfaceMediaMaxAudioMB},
		{"max_sound_kb", m.MaxSoundKB, DefaultWorkspaceSurfaceMediaMaxSoundKB, MaxWorkspaceSurfaceMediaMaxSoundKB},
		{"max_sound_s", m.MaxSoundS, DefaultWorkspaceSurfaceMediaMaxSoundS, MaxWorkspaceSurfaceMediaMaxSoundS},
		{"max_tenant_mb", m.MaxTenantMB, DefaultWorkspaceSurfaceMediaMaxTenantMB, MaxWorkspaceSurfaceMediaMaxTenantMB},
		{"max_snapshot_mb", m.MaxSnapshotMB, DefaultWorkspaceSurfaceMediaMaxSnapshotMB, MaxWorkspaceSurfaceMediaMaxSnapshotMB},
	} {
		if b.v < 0 || b.v > b.most {
			return fmt.Errorf("workspace.surface.media.%s: %d is out of range (0 for the default %d, or 1 to %d)", b.key, b.v, b.def, b.most)
		}
	}
	return nil
}

// validateSurfacePersist holds workspace.surface.persist's numbers to their
// bounds; 0 is each one's default.
func validateSurfacePersist(p WorkspaceSurfacePersist) error {
	for _, b := range []struct {
		key          string
		v, def, most int
	}{
		{"max_per_user", p.MaxPerUser, DefaultWorkspaceSurfacePersistMaxPerUser, MaxWorkspaceSurfacePersistMaxPerUser},
		{"idle_close_s", p.IdleCloseS, DefaultWorkspaceSurfacePersistIdleCloseS, MaxWorkspaceSurfacePersistIdleCloseS},
		{"max_asset_mb", p.MaxAssetMB, DefaultWorkspaceSurfacePersistMaxAssetMB, MaxWorkspaceSurfacePersistMaxAssetMB},
		{"max_starts_per_hour", p.MaxStartsPerHour, DefaultWorkspaceSurfacePersistStartsHour, MaxWorkspaceSurfacePersistStartsHour},
	} {
		if b.v < 0 || b.v > b.most {
			return fmt.Errorf("workspace.surface.persist.%s: %d is out of range (0 for the default %d, or 1 to %d)", b.key, b.v, b.def, b.most)
		}
	}
	return nil
}

// validateSurfaceSharing holds workspace.surface.sharing's numbers to their
// bounds; 0 is each one's default.
func validateSurfaceSharing(s WorkspaceSurfaceSharing) error {
	for _, b := range []struct {
		key          string
		v, def, most int
	}{
		{"max_members", s.MaxMembers, DefaultWorkspaceSurfaceSharingMaxMembers, MaxWorkspaceSurfaceSharingMaxMembers},
		{"max_member_ttl_s", s.MaxMemberTTLS, DefaultWorkspaceSurfaceSharingMaxMemberTTLS, MaxWorkspaceSurfaceSharingMaxMemberTTLS},
		{"max_events_per_member_per_minute", s.MaxEventsPerMemberPerMinute, DefaultWorkspaceSurfaceSharingEventsPerMinute, MaxWorkspaceSurfaceSharingPerMemberPerMinute},
		{"max_wakes_per_member_per_minute", s.MaxWakesPerMemberPerMinute, DefaultWorkspaceSurfaceSharingWakesPerMinute, MaxWorkspaceSurfaceSharingPerMemberPerMinute},
		{"max_connections_per_member", s.MaxConnectionsPerMember, DefaultWorkspaceSurfaceSharingMemberConns, MaxWorkspaceSurfaceSharingMemberConns},
	} {
		if b.v < 0 || b.v > b.most {
			return fmt.Errorf("workspace.surface.sharing.%s: %d is out of range (0 for the default %d, or 1 to %d)", b.key, b.v, b.def, b.most)
		}
	}
	return nil
}

// mapTilesPathRe is a tile path: a relative path of plain characters, with
// an optional query, the placeholders checked apart.
var mapTilesPathRe = regexp.MustCompile(`^[A-Za-z0-9{}@._~\-]+(/[A-Za-z0-9{}@._~\-]+)*(\?[A-Za-z0-9{}._~=&\-]*)?$`)

// validateMapTiles refuses a map_tiles block the core could not serve from.
// The route's existence is checked beside workspace.egress, which this
// block does not see.
func validateMapTiles(t *WorkspaceSurfaceMapTiles) error {
	if t == nil {
		return nil
	}
	if !ValidEgressRouteName(t.Route) {
		return fmt.Errorf("workspace.surface.map_tiles.route: %q is not a route name", t.Route)
	}
	if p := t.Path; p != "" {
		ok := mapTilesPathRe.MatchString(p) && !strings.Contains(p, "..")
		for _, ph := range []string{"{z}", "{x}", "{y}"} {
			ok = ok && strings.Count(p, ph) == 1
		}
		rest := strings.NewReplacer("{z}", "", "{x}", "", "{y}", "").Replace(p)
		if !ok || strings.ContainsAny(rest, "{}") {
			return fmt.Errorf("workspace.surface.map_tiles.path: %q must be a relative path under the route with {z}, {x} and {y} each once, e.g. %s", p, DefaultMapTilesPath)
		}
	}
	if a := strings.TrimSpace(t.Attribution); a == "" || utf8.RuneCountInString(t.Attribution) > MaxMapTilesAttribution || strings.ContainsAny(t.Attribution, "\r\n") {
		return fmt.Errorf("workspace.surface.map_tiles.attribution: the provider's attribution is required, one line of at most %d characters", MaxMapTilesAttribution)
	}
	if z := t.MaxZoom; z < 0 || z > MaxMapTilesMaxZoom {
		return fmt.Errorf("workspace.surface.map_tiles.max_zoom: %d is out of range (0 for the default %d, or 1 to %d)", z, DefaultMapTilesMaxZoom, MaxMapTilesMaxZoom)
	}
	if v := t.CacheTTLS; v < 0 || v > MaxMapTilesCacheTTLS {
		return fmt.Errorf("workspace.surface.map_tiles.cache_ttl_s: %d is out of range (0 for the default %d, or 1 to %d)", v, DefaultMapTilesCacheTTLS, MaxMapTilesCacheTTLS)
	}
	if b := t.CacheMaxBytes; b < 0 || (b > 0 && b < 1<<20) || b > MaxMapTilesCacheMaxBytes {
		return fmt.Errorf("workspace.surface.map_tiles.cache_max_bytes: %d is out of range (0 for the default %d, or %d to %d)", b, int64(DefaultMapTilesCacheMaxBytes), int64(1<<20), int64(MaxMapTilesCacheMaxBytes))
	}
	return nil
}

// MaxLeaseSeconds is workspace.expose.max_lease_s: the default when unset,
// and 0 when the operator turned leases off.
func (e WorkspaceExposeConfig) MaxLeaseSeconds() int {
	if e.MaxLeaseS == nil {
		return DefaultWorkspaceExposeMaxLeaseS
	}
	return *e.MaxLeaseS
}

// SignInPrincipalsReason says why more than one principal can sign in,
// counting storedPrincipals live minted tokens besides the configured
// credentials: a sign-in gate (any number of users sign in through it), or
// more than one credential — the count AuditRequiredReason uses. "" for a
// single operator.
func (c *Config) SignInPrincipalsReason(storedPrincipals int) string {
	if len(c.ResolvedAuth.Gates) > 0 {
		return "a sign-in gate is configured"
	}
	if n := c.ConfiguredPrincipals() + storedPrincipals; n > 1 {
		return fmt.Sprintf("more than one principal can sign in (%d: the legacy LOOMCYCLE_AUTH_TOKEN, config principals and live operator tokens)", n)
	}
	return ""
}

// CheckWorkspaceAppHostEngine refuses workspace.app.allow_host_engine where
// more than one principal can sign in (RFC IO §4.5, Q3): on the host engine
// the app address is readable by every program of the worker's user, so
// any of them could act as any run with an app grant while it lives. That is
// a single-person install's choice to make, never a shared one's. Config load
// calls it with no stored principals.
func (c *Config) CheckWorkspaceAppHostEngine(storedPrincipals int) error {
	if !c.Workspace.App.AllowHostEngine {
		return nil
	}
	if r := c.SignInPrincipalsReason(storedPrincipals); r != "" {
		return fmt.Errorf("workspace.app.allow_host_engine lets every program of a host-engine worker's user act as the run that "+
			"opened its workspace, and %s: it is for a single-person install only; remove it, and run workspaces on the container engine", r)
	}
	return nil
}

// CheckWorkspaceLocalShared refuses a local workspace worker (mode local or
// local+remote) where more than one principal can sign in, unless
// workspace.local_shared says the operator accepts it. The local worker runs
// every agent's commands as the runtime's own user, so a command can read
// the runtime's data directory, its config and secrets files and, on Linux,
// its environment with the provider keys: on a shared install that hands
// every principal the reach of all. Config load calls it with no stored
// principals; the boot calls it again with the live operator tokens the
// store holds. local_shared with no local worker is refused: it would do
// nothing.
func (c *Config) CheckWorkspaceLocalShared(storedPrincipals int) error {
	w := c.Workspace
	if !w.LocalWorker() {
		if w.LocalShared {
			return fmt.Errorf("workspace.local_shared: set, but workspace.mode %q starts no local worker (want %s or %s)", w.Mode, WorkspaceModeLocal, WorkspaceModeLocalRemote)
		}
		return nil
	}
	if w.LocalShared {
		return nil
	}
	if r := c.SignInPrincipalsReason(storedPrincipals); r != "" {
		return fmt.Errorf("workspace.mode %s runs every agent's commands as the runtime's own user, who can read its keys, "+
			"config and store, and %s: run commands on workspace workers on the container engine (workspace.mode remote), "+
			"or set workspace.local_shared: true to accept that every principal shares that reach", w.Mode, r)
	}
	return nil
}
