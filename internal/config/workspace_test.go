package config

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// Absent, the runtime serves no workspaces, at the documented defaults.
func TestWorkspaceConfig_AbsentIsOffAtTheDefaults(t *testing.T) {
	cfg, err := loadConversion(t, "")
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Workspace.Resolved()
	want := WorkspaceConfig{Mode: WorkspaceModeOff, MaxPerRun: 4, Exec: WorkspaceExecConfig{DefaultTimeoutS: 120, MaxTimeoutS: 900}, LostAfterS: 300,
		DiskQuotaMB: 2048, Copy: WorkspaceCopyConfig{MaxFiles: 2000, MaxBytes: 1 << 30},
		Checkout: WorkspaceCheckoutConfig{MaxDocuments: 500, MaxBytes: 256 << 20}, Convert: WorkspaceConvertConfig{MemoryLimitMB: 1024},
		Kernel: WorkspaceKernelConfig{InterruptGraceSeconds: 5}, Checkpoint: WorkspaceCheckpointConfig{MaxPerWorkspace: 8},
		Template: WorkspaceTemplateConfig{MaxMB: 1024, MaxPerTenant: 20, MaxPerUser: 5},
		Push:     WorkspacePushConfig{RefPrefixes: []string{"refs/heads/"}, MaxBytes: 64 << 20},
		Git:      WorkspaceGitConfig{MirrorMaxMB: 4096, MirrorIdleS: 3600},
		Egress:   WorkspaceEgressConfig{Limits: WorkspaceEgressLimits{RatePerMinute: 600, MaxBytes: 4 << 30}},
		MCP:      WorkspaceMCPConfig{Ops: []string{"read", "write"}, IdleReleaseS: 3600, MaxLifetimeS: 86400},
		Expose: WorkspaceExposeConfig{MaxPerWorkspace: 2, MaxConnections: 32, IdleTimeoutS: 900, MaxIdleTimeoutS: 900, MaxLeaseS: intPtr(28800),
			RequestsPerSecond: 20, BytesPerSecond: 8 << 20, MaxMessageBytes: 16 << 20, SocketLifetimeS: 14400},
		Durable: WorkspaceDurableConfig{MaxPerUser: 8},
		Link:    WorkspaceLinkConfig{MaxHoldS: intPtr(86400), MaxChannels: 8},
		Surface: WorkspaceSurfaceConfig{MaxTreeBytes: 256 << 10, MaxNodes: 2000, MaxDataBytes: 64 << 10, MaxFeeds: 8, FeedMinIntervalS: 10, MaxFeedCalls: 16,
			Snapshot: WorkspaceSurfaceSnapshot{MaxHeightPx: 4000, MaxPerMinute: 12}, Sharing: resolvedSharing, Persist: resolvedPersist, Media: resolvedMedia},
		App: WorkspaceAppConfig{MaxModelTokensPerBinding: DefaultWorkspaceAppMaxModelTokens}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolved = %+v, want %+v", got, want)
	}
	if got.RemoteWorkers() || got.LocalWorker() || got.Serves() {
		t.Fatal("an absent block attaches workers")
	}
}

func TestWorkspaceConfig_RemoteKeepsWhatIsWritten(t *testing.T) {
	cfg, err := loadConversion(t, "conversion:\n  mode: inprocess\nworker_endpoint:\n  listen: 127.0.0.1:7788\n"+
		"workspace:\n  mode: remote\n  max_per_run: 2\n  max_per_tenant: 10\n  exec:\n    default_timeout_s: 30\n    max_timeout_s: 60\n  lost_after_s: 90\n"+
		"  disk_quota_mb: 16777216\n  copy:\n    max_files: 50\n    max_bytes: 4096\n  checkout:\n    max_documents: 20\n    max_bytes: 9000\n  convert:\n    memory_limit_mb: 512\n"+
		"  kernel:\n    interrupt_grace_seconds: 12\n  checkpoint:\n    max_per_workspace: 3\n  template:\n    max_mb: 512\n    max_per_tenant: 5\n    max_per_user: 2\n  mcp:\n    enabled: true\n    ops: [read, exec]\n    idle_release_s: 600\n    max_lifetime_s: 7200\n"+
		"  expose:\n    enabled: true\n    max_per_workspace: 4\n    max_connections: 8\n    idle_timeout_s: 60\n    max_idle_timeout_s: 28800\n    max_lease_s: 0\n    requests_per_second: 5\n    bytes_per_second: 1024\n"+
		"    max_message_bytes: 4096\n    socket_lifetime_s: 600\n  durable:\n    enabled: true\n    max_per_user: 3\n"+
		"  git:\n    mirror_max_mb: 512\n    mirror_idle_s: 60\n  link:\n    enabled: true\n    max_hold_s: 0\n    max_channels: 32\n"+
		"  surface:\n    enabled: true\n    max_tree_bytes: 1048576\n    max_nodes: 50\n    max_data_bytes: 2048\n    max_feeds: 3\n    feed_min_interval_s: 2\n    max_feed_calls: 4\n"+
		"    snapshot:\n      enabled: true\n      max_height_px: 2000\n      max_per_minute: 6\n")
	if err != nil {
		t.Fatal(err)
	}
	want := WorkspaceConfig{Mode: WorkspaceModeRemote, MaxPerRun: 2, MaxPerTenant: 10, Exec: WorkspaceExecConfig{DefaultTimeoutS: 30, MaxTimeoutS: 60}, LostAfterS: 90,
		DiskQuotaMB: 16 << 20, Copy: WorkspaceCopyConfig{MaxFiles: 50, MaxBytes: 4096},
		Checkout: WorkspaceCheckoutConfig{MaxDocuments: 20, MaxBytes: 9000}, Convert: WorkspaceConvertConfig{MemoryLimitMB: 512},
		Kernel: WorkspaceKernelConfig{InterruptGraceSeconds: 12}, Checkpoint: WorkspaceCheckpointConfig{MaxPerWorkspace: 3},
		Template: WorkspaceTemplateConfig{MaxMB: 512, MaxPerTenant: 5, MaxPerUser: 2},
		Egress:   WorkspaceEgressConfig{Limits: WorkspaceEgressLimits{RatePerMinute: 600, MaxBytes: 4 << 30}},
		MCP:      WorkspaceMCPConfig{Enabled: true, Ops: []string{"read", "exec"}, IdleReleaseS: 600, MaxLifetimeS: 7200},
		Expose: WorkspaceExposeConfig{Enabled: true, MaxPerWorkspace: 4, MaxConnections: 8, IdleTimeoutS: 60, MaxIdleTimeoutS: 28800, MaxLeaseS: intPtr(0),
			RequestsPerSecond: 5, BytesPerSecond: 1024, MaxMessageBytes: 4096, SocketLifetimeS: 600},
		Push:    WorkspacePushConfig{RefPrefixes: []string{"refs/heads/"}, MaxBytes: 64 << 20},
		Git:     WorkspaceGitConfig{MirrorMaxMB: 512, MirrorIdleS: 60},
		Durable: WorkspaceDurableConfig{Enabled: true, MaxPerUser: 3},
		Link:    WorkspaceLinkConfig{Enabled: true, MaxHoldS: intPtr(0), MaxChannels: 32},
		Surface: WorkspaceSurfaceConfig{Enabled: true, MaxTreeBytes: 1 << 20, MaxNodes: 50, MaxDataBytes: 2048, MaxFeeds: 3, FeedMinIntervalS: 2, MaxFeedCalls: 4,
			Snapshot: WorkspaceSurfaceSnapshot{Enabled: true, MaxHeightPx: 2000, MaxPerMinute: 6}, Sharing: resolvedSharing, Persist: resolvedPersist, Media: resolvedMedia},
		App: WorkspaceAppConfig{MaxModelTokensPerBinding: DefaultWorkspaceAppMaxModelTokens}}
	if got := cfg.Workspace.Resolved(); !reflect.DeepEqual(got, want) {
		t.Fatalf("resolved = %+v, want %+v", got, want)
	}
}

// workspace.mode remote serves the endpoint, so the warning that nothing
// listens on it would be false and is not given.
func TestWorkspaceConfig_RemoteModeUsesTheEndpointWithoutTheUnusedWarning(t *testing.T) {
	cfg, err := loadConversion(t, "conversion:\n  mode: inprocess\nworker_endpoint:\n  listen: 127.0.0.1:7788\nworkspace:\n  mode: remote\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range cfg.Warnings {
		if strings.Contains(w, "worker_endpoint is set") {
			t.Fatalf("warned the endpoint is unused: %q", w)
		}
	}
}

func TestWorkspaceConfig_RefusesWhatItCannotServe(t *testing.T) {
	for _, c := range []struct{ block, want string }{
		{"workspace:\n  mode: remote+local\n", `unknown mode "remote+local"`},
		{"workspace:\n  mode: remote\n  local:\n    tenant: acme\n", "starts no local worker"},
		{"workspace:\n  mode: local\n  local:\n    tenants: [acme]\n", `unknown key "tenants"`},
		{"conversion:\n  mode: inprocess\nworkspace:\n  mode: local+remote\n", "workspace mode local+remote needs the host:port"},
		{"workspace:\n  mode: cloud\n", `unknown mode "cloud"`},
		{"conversion:\n  mode: inprocess\nworkspace:\n  mode: remote\n", "workspace mode remote needs the host:port"},
		{"workspace:\n  mode: off\n  max_per_run: -1\n", "may not be negative"},
		{"workspace:\n  exec:\n    default_timeout_s: 1000\n", "is over max_timeout_s"},
		{"workspace:\n  mode: off\n  share: true\n", `unknown key "share"`},
		{"workspace:\n  exec:\n    timeout: 5\n", `unknown key "timeout"`},
		{"workspace:\n  disk_quota_mb: 16777217\n", "workspace.disk_quota_mb: 16777217 is out of range"},
		{"workspace:\n  disk_quota_mb: -1\n", "workspace.disk_quota_mb: -1 is out of range"},
		{"workspace:\n  template:\n    max_per_tenant: 3\n    max_per_user: 4\n", "workspace.template.max_per_user: 4 is out of range"},
		{"workspace:\n  template:\n    max_per_user: -1\n", "workspace.template.max_per_user: -1 is out of range"},
		{"workspace:\n  expose:\n    max_per_workspace: 17\n", "workspace.expose.max_per_workspace: 17 is out of range"},
		{"workspace:\n  expose:\n    bytes_per_second: -1\n", "workspace.expose.bytes_per_second: -1 is out of range"},
		{"workspace:\n  expose:\n    max_message_bytes: 67108865\n", "workspace.expose.max_message_bytes: 67108865 is out of range"},
		{"workspace:\n  expose:\n    socket_lifetime_s: 86401\n", "workspace.expose.socket_lifetime_s: 86401 is out of range"},
		{"workspace:\n  expose:\n    max_idle_timeout_s: 86401\n", "workspace.expose.max_idle_timeout_s: 86401 is out of range"},
		{"workspace:\n  expose:\n    max_idle_timeout_s: 600\n", "workspace.expose.max_idle_timeout_s: 600 is below idle_timeout_s (900)"},
		{"workspace:\n  expose:\n    idle_timeout_s: 3600\n    max_idle_timeout_s: 1800\n", "workspace.expose.max_idle_timeout_s: 1800 is below idle_timeout_s (3600)"},
		{"workspace:\n  expose:\n    max_lease_s: 86401\n", "workspace.expose.max_lease_s: 86401 is out of range (0 to 86400"},
		{"workspace:\n  expose:\n    max_lease_s: -1\n", "workspace.expose.max_lease_s: -1 is out of range"},
		{"workspace:\n  expose:\n    open: true\n", "workspace.expose"},
		{"workspace:\n  durable:\n    max_per_user: 1025\n", "workspace.durable.max_per_user: 1025"},
		{"workspace:\n  durable:\n    ttl_days: 3\n", "workspace.durable"},
		{"workspace:\n  link:\n    max_channels: 33\n", "workspace.link.max_channels: 33 is out of range (0 for the default 8, or 1 to 32)"},
		{"workspace:\n  link:\n    max_channels: -1\n", "workspace.link.max_channels: -1 is out of range"},
		{"workspace:\n  link:\n    max_hold_s: 2592001\n", "workspace.link.max_hold_s: 2592001 is out of range (0 to 2592000"},
		{"workspace:\n  link:\n    max_hold_s: -1\n", "workspace.link.max_hold_s: -1 is out of range"},
		{"workspace:\n  link:\n    max_wakes: 5\n", `unknown key "max_wakes"`},
		{"workspace:\n  link: true\n", "config.WorkspaceLinkConfig"},
		{"workspace:\n  surface:\n    max_tree_bytes: 1048577\n", "workspace.surface.max_tree_bytes: 1048577 is out of range (0 for the default 262144, or 1024 to 1048576)"},
		{"workspace:\n  surface:\n    max_tree_bytes: 100\n", "workspace.surface.max_tree_bytes: 100 is out of range"},
		{"workspace:\n  surface:\n    max_nodes: 10001\n", "workspace.surface.max_nodes: 10001 is out of range (0 for the default 2000, or 1 to 10000)"},
		{"workspace:\n  surface:\n    max_nodes: -1\n", "workspace.surface.max_nodes: -1 is out of range"},
		{"workspace:\n  surface:\n    max_data_bytes: 1048577\n", "workspace.surface.max_data_bytes: 1048577 is out of range (0 for the default 65536, or 1024 to 1048576)"},
		{"workspace:\n  surface:\n    max_data_bytes: 100\n", "workspace.surface.max_data_bytes: 100 is out of range"},
		{"workspace:\n  surface:\n    max_feeds: 65\n", "workspace.surface.max_feeds: 65 is out of range (0 for the default 8, or 1 to 64)"},
		{"workspace:\n  surface:\n    max_feeds: -1\n", "workspace.surface.max_feeds: -1 is out of range"},
		{"workspace:\n  surface:\n    feed_min_interval_s: 1\n", "workspace.surface.feed_min_interval_s: 1 is out of range (0 for the default 10, or 2 to 86400)"},
		{"workspace:\n  surface:\n    feed_min_interval_s: -1\n", "workspace.surface.feed_min_interval_s: -1 is out of range"},
		{"workspace:\n  surface:\n    max_feed_calls: 257\n", "workspace.surface.max_feed_calls: 257 is out of range (0 for the default 16, or 1 to 256)"},
		{"workspace:\n  surface:\n    max_feed_calls: -1\n", "workspace.surface.max_feed_calls: -1 is out of range"},
		{"workspace:\n  surface:\n    max_wakes: 5\n", `unknown key "max_wakes"`},
		{"workspace:\n  surface:\n    snapshot:\n      max_height_px: 100\n", "workspace.surface.snapshot.max_height_px: 100 is out of range (0 for the default 4000, or 200 to 16000)"},
		{"workspace:\n  surface:\n    snapshot:\n      max_height_px: 16001\n", "workspace.surface.snapshot.max_height_px: 16001 is out of range"},
		{"workspace:\n  surface:\n    snapshot:\n      max_per_minute: 601\n", "workspace.surface.snapshot.max_per_minute: 601 is out of range (0 for the default 12, or 1 to 600)"},
		{"workspace:\n  surface:\n    snapshot:\n      max_per_minute: -1\n", "workspace.surface.snapshot.max_per_minute: -1 is out of range"},
		{"workspace:\n  copy:\n    max_files: -1\n", "workspace.copy.max_files: -1 is out of range"},
		{"workspace:\n  copy:\n    max_bytes: 17592186044417\n", "workspace.copy.max_bytes: 17592186044417 is out of range"},
		{"workspace:\n  convert:\n    memory_limit_mb: 32\n", "workspace.convert.memory_limit_mb: 32 is out of range"},
		{"workspace:\n  checkout:\n    max_documents: 100001\n", "workspace.checkout.max_documents: 100001 is out of range"},
		{"workspace:\n  checkout:\n    max_bytes: -1\n", "workspace.checkout.max_bytes: -1 is out of range"},
		{"workspace:\n  kernel:\n    interrupt_grace_seconds: 301\n", "workspace.kernel.interrupt_grace_seconds: 301 is out of range"},
		{"workspace:\n  kernel:\n    grace: 5\n", `unknown key "grace"`},
		{"workspace:\n  checkpoint:\n    max_per_workspace: 101\n", "workspace.checkpoint.max_per_workspace: 101 is out of range"},
		{"workspace:\n  checkpoint:\n    mechanism: overlay\n", `unknown key "mechanism"`},
		{"workspace:\n  mcp:\n    ops: [read, open]\n", `workspace.mcp.ops: "open" is not read, write or exec`},
		{"workspace:\n  mcp:\n    idle_release_s: -1\n", "workspace.mcp.idle_release_s: -1 is out of range"},
		{"workspace:\n  mcp:\n    max_lifetime_s: 2592001\n", "workspace.mcp.max_lifetime_s: 2592001 is out of range"},
		{"workspace:\n  mcp:\n    share: true\n", `unknown key "share"`},
		{"workspace:\n  convert:\n    memory_mb: 512\n", "memory_mb"},
		{"workspace:\n  copy:\n    files: 5\n", `unknown key "files"`},
		// The endpoint is checked as for conversion.
		{"conversion:\n  mode: inprocess\nworker_endpoint:\n  listen: 0.0.0.0:7788\nworkspace:\n  mode: remote\n", "set worker_endpoint.tls"},
	} {
		if _, err := loadConversion(t, c.block); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want one saying %q", c.block, err, c.want)
		}
	}
}

// Mode local needs no worker endpoint: the runtime starts its worker on a
// private socket, keeping its workspaces in a directory of the data dir
// unless the block says otherwise.
func TestWorkspaceConfig_LocalNeedsNoEndpointAndHasDefaults(t *testing.T) {
	cfg, err := loadConversion(t, "conversion:\n  mode: inprocess\nworkspace:\n  mode: local\n")
	if err != nil {
		t.Fatal(err)
	}
	ws := cfg.Workspace.Resolved()
	if !ws.LocalWorker() || ws.RemoteWorkers() || !ws.Serves() {
		t.Fatalf("mode local: local=%v remote=%v serves=%v", ws.LocalWorker(), ws.RemoteWorkers(), ws.Serves())
	}
	if want := filepath.Join(cfg.Env.DataDir, "workspaces"); cfg.WorkspaceLocalRoot() != want {
		t.Fatalf("root = %q, want %q", cfg.WorkspaceLocalRoot(), want)
	}

	cfg, err = loadConversion(t, "conversion:\n  mode: inprocess\nworker_endpoint:\n  listen: 127.0.0.1:7788\n"+
		"workspace:\n  mode: local+remote\n  local:\n    tenant: acme\n    root: /srv/ws\n")
	if err != nil {
		t.Fatal(err)
	}
	ws = cfg.Workspace.Resolved()
	if !ws.LocalWorker() || !ws.RemoteWorkers() || ws.Local.Tenant != "acme" || cfg.WorkspaceLocalRoot() != "/srv/ws" {
		t.Fatalf("local+remote: %+v root %q", ws, cfg.WorkspaceLocalRoot())
	}
}

// Unset, the local worker serves the tenant a run of this install carries
// when its request names none: "" in open mode, "default" under the legacy
// secret, the principals' one tenant; written, what is written.
func TestWorkspaceLocalTenant_IsTheTenantARunWithNoneNamedCarries(t *testing.T) {
	for _, c := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"open mode", Config{}, ""},
		{"legacy secret", Config{Env: Env{AuthToken: "s"}}, "default"},
		{"one principal tenant", Config{Principals: map[string]PrincipalDef{"a": {Tenant: "acme"}, "b": {Tenant: "acme"}}}, "acme"},
		{"principals of two tenants", Config{Principals: map[string]PrincipalDef{"a": {Tenant: "acme"}, "b": {Tenant: "zed"}}}, "default"},
		{"written", Config{Env: Env{AuthToken: "s"}, Workspace: WorkspaceConfig{Local: WorkspaceLocalConfig{Tenant: "lab"}}}, "lab"},
	} {
		if got, why := c.cfg.WorkspaceLocalTenant(); got != c.want || why == "" {
			t.Errorf("%s: tenant = %q (%q), want %q", c.name, got, why, c.want)
		}
	}
}

// A grant on an agent holding the tool still reaches nothing while the
// runtime serves no workspaces: advised at boot, never refused.
func TestWorkspaceWarnings_AdviseAGrantWhileTheModeIsOff(t *testing.T) {
	def := AgentDef{Tools: []string{"Workspace"}, Workspace: &AgentWorkspace{Ops: []string{"exec"}, Open: true}}
	if got := strings.Join(workspaceWarnings("a", def, WorkspaceModeOff), "\n"); !strings.Contains(got, "workspace.mode is off") {
		t.Errorf("mode off: advisory = %q, want one naming workspace.mode", got)
	}
	if got := workspaceWarnings("a", def, WorkspaceModeRemote); len(got) != 0 {
		t.Errorf("mode remote: advisory = %q, want none", got)
	}
}

// The agents whose grant allows nothing are named, sorted: one without the
// tool whatever the mode, every granted one while the mode is off.
func TestInertWorkspaceGrants_NamesTheAgentsWhoseGrantAllowsNothing(t *testing.T) {
	grant := &AgentWorkspace{Ops: []string{"exec"}, Open: true}
	cfg := &Config{Agents: map[string]AgentDef{
		"zed":     {Tools: []string{"Read"}, Workspace: grant},
		"builder": {Tools: []string{"Workspace"}, Workspace: grant},
		"plain":   {Tools: []string{"Workspace"}},
	}}
	if got := strings.Join(cfg.InertWorkspaceGrants(), ","); got != "builder,zed" {
		t.Errorf("mode off: inert = %q, want builder,zed", got)
	}
	cfg.Workspace.Mode = WorkspaceModeLocal
	if got := strings.Join(cfg.InertWorkspaceGrants(), ","); got != "zed" {
		t.Errorf("mode local: inert = %q, want zed", got)
	}
}

// max_per_user defaults to 5, or to max_per_tenant when that is lower, so a
// small tenant bound alone never makes the default invalid.
func TestWorkspaceTemplateConfig_PerUserDefaultFitsTheTenantBound(t *testing.T) {
	cfg, err := loadConversion(t, "workspace:\n  template:\n    max_per_tenant: 3\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Workspace.Resolved().Template.MaxPerUser; got != 3 {
		t.Errorf("max_per_user = %d, want 3", got)
	}
}

// RFC GW §11 "Personal workers", D32: with workspace.personal_workers on, a
// configuration whose worker endpoint is not on loopback is refused, so the
// core never starts with a user's own machine reachable as a worker from
// elsewhere. It also needs a mode that accepts workers over the endpoint.
func TestWorkspaceConfig_PersonalWorkersNeedALoopbackWorkerEndpoint(t *testing.T) {
	head := "conversion:\n  mode: inprocess\n"
	for _, tc := range []struct {
		name, yaml, want string
	}{
		{"every interface", head + "worker_endpoint:\n  listen: 0.0.0.0:7788\n  insecure: true\nworkspace:\n  mode: remote\n  personal_workers: true\n", "loopback"},
		{"no host", head + "worker_endpoint:\n  listen: \":7788\"\n  insecure: true\nworkspace:\n  mode: remote\n  personal_workers: true\n", "loopback"},
		{"a hostname", head + "worker_endpoint:\n  listen: workers.example:7788\n  insecure: true\nworkspace:\n  mode: local+remote\n  personal_workers: true\n", "loopback"},
		{"no remote workers", head + "workspace:\n  mode: local\n  personal_workers: true\n", "workspace.personal_workers"},
		{"workspaces off", head + "workspace:\n  personal_workers: true\n", "workspace.personal_workers"},
	} {
		_, err := loadConversion(t, tc.yaml)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want a refusal naming %q", tc.name, err, tc.want)
		}
	}
	for _, listen := range []string{"127.0.0.1:7788", "[::1]:7788", "localhost:7788"} {
		cfg, err := loadConversion(t, head+"worker_endpoint:\n  listen: \""+listen+"\"\nworkspace:\n  mode: remote\n  personal_workers: true\n")
		if err != nil {
			t.Errorf("%s: %v", listen, err)
			continue
		}
		if !cfg.Workspace.Resolved().PersonalWorkers {
			t.Errorf("%s: personal_workers not kept", listen)
		}
	}
}

// workspace.git (RFC GW P11): a mirror's cap and idle end, refused out of
// range and as unknown keys.
func TestWorkspaceGitConfig_RefusesOutOfRangeAndUnknownKeys(t *testing.T) {
	for _, body := range []string{
		"workspace:\n  git:\n    mirror_max_mb: -1\n",
		"workspace:\n  git:\n    mirror_max_mb: 2000000\n",
		"workspace:\n  git:\n    mirror_idle_s: -5\n",
		"workspace:\n  git:\n    mirror_idle_s: 9999999\n",
		"workspace:\n  git:\n    mirror_mb: 10\n",
	} {
		if _, err := loadConversion(t, body); err == nil {
			t.Errorf("accepted: %q", body)
		}
	}
}

// workspace.link (RFC HL §5, §7): max_hold_s unset is the default and 0 is
// the hold off, as expose.max_lease_s is; the largest values load.
func TestWorkspaceLinkConfig_HoldIsDefaultUnsetAndOffAtZero(t *testing.T) {
	for _, c := range []struct {
		block    string
		hold     int
		channels int
	}{
		{"", 86400, 8},
		{"workspace:\n  link:\n    enabled: true\n", 86400, 8},
		{"workspace:\n  link:\n    max_hold_s: 0\n", 0, 8},
		{"workspace:\n  link:\n    max_hold_s: 2592000\n    max_channels: 32\n", 2592000, 32},
		{"workspace:\n  link:\n    max_channels: 1\n", 86400, 1},
	} {
		cfg, err := loadConversion(t, c.block)
		if err != nil {
			t.Fatalf("%q: %v", c.block, err)
		}
		l := cfg.Workspace.Resolved().Link
		if l.MaxHoldSeconds() != c.hold || l.MaxChannels != c.channels {
			t.Errorf("%q: hold %d, channels %d; want %d, %d", c.block, l.MaxHoldSeconds(), l.MaxChannels, c.hold, c.channels)
		}
		if got := cfg.Workspace.Link.MaxHoldSeconds(); got != c.hold {
			t.Errorf("%q: unresolved MaxHoldSeconds = %d, want %d", c.block, got, c.hold)
		}
	}
}
