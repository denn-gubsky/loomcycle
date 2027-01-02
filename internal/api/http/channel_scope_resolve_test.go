package http

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// TestResolveChannelScope_StaticRuntimeAndPrecedence covers the resolver the
// scheduler's on_complete: channel.publish hook uses (F37 / RFC T): a static
// yaml channel resolves to its declared scope, a runtime-substrate channel
// resolves to its store scope, yaml wins on a name collision, and an
// undeclared channel reports ok=false.
func TestResolveChannelScope_StaticRuntimeAndPrecedence(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	srv := &Server{
		cfgHolder: config.NewHolder(&config.Config{
			Channels: map[string]config.Channel{
				"static-global": {Scope: "global", Semantic: "queue"},
				"static-user":   {Scope: "user", Semantic: "queue"},
				// Same name as a runtime row below — yaml must win.
				"shared": {Scope: "global", Semantic: "queue"},
			},
		}),
		store: st,
	}

	ctx := context.Background()
	// Runtime-substrate channels: one unique, one colliding with yaml.
	if err := st.ChannelsCreate(ctx, store.ChannelRow{Name: "runtime-agent", Scope: "agent", Semantic: "queue"}); err != nil {
		t.Fatalf("ChannelsCreate runtime-agent: %v", err)
	}
	if err := st.ChannelsCreate(ctx, store.ChannelRow{Name: "shared", Scope: "user", Semantic: "queue"}); err != nil {
		t.Fatalf("ChannelsCreate shared: %v", err)
	}

	cases := []struct {
		channel   string
		wantScope string
		wantOK    bool
	}{
		{"static-global", "global", true},
		{"static-user", "user", true},
		{"runtime-agent", "agent", true},
		{"shared", "global", true}, // yaml precedence over the runtime "user" row
		{"undeclared", "", false},
	}
	for _, tc := range cases {
		gotDef, gotOK := srv.ResolveChannelScope(ctx, "", tc.channel)
		if gotDef.Scope != tc.wantScope || gotOK != tc.wantOK {
			t.Errorf("ResolveChannelScope(%q) = (%q, %v), want (%q, %v)",
				tc.channel, gotDef.Scope, gotOK, tc.wantScope, tc.wantOK)
		}
	}
}

// A tenant's runtime channel resolves in that tenant and nowhere else, named
// explicitly rather than read from ctx — the scheduler and the team walks
// resolve on a ctx that carries no identity.
func TestResolveChannelScope_ConfinesRuntimeRowsToTheNamedTenant(t *testing.T) {
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	srv := &Server{cfgHolder: config.NewHolder(&config.Config{}), store: st}
	ctx := context.Background()
	if err := st.ChannelsCreate(ctx, store.ChannelRow{Name: "inbox", TenantID: "t1", Scope: "tenant", Semantic: "queue"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if def, ok := srv.ResolveChannelScope(ctx, "t1", "inbox"); !ok || def.Scope != "tenant" {
		t.Errorf("t1's own channel: got (%+v, %v), want its tenant-scoped def", def, ok)
	}
	for _, other := range []string{"t2", ""} {
		if _, ok := srv.ResolveChannelScope(ctx, other, "inbox"); ok {
			t.Errorf("t1's channel resolved in tenant %q", other)
		}
	}
}
