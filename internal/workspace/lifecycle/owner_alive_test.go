package lifecycle

import (
	"context"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// Every lifecycle entry point that acts for a run's owner refuses a run
// that outlived its user's deletion, even once a user is made again under
// the subject (ownerAlive). A new entry point joins this table.
func TestOwnerAlive_EveryEntryPointRefusesARunThatOutlivedItsUser(t *testing.T) {
	p := newPersistFixtureWith(t, true, true)
	ctx := context.Background()
	p.endRun(t, p.o)
	o2 := p.run(t, "alice")
	r2 := p.openBoard(t, o2)
	deleteAlice(t, p)
	recreateAlice(t, p)
	for name, call := range map[string]func() error{
		"open durable": func() error {
			_, err := p.m.Open(ctx, o2, OpenRequest{Name: "board", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable})
			return err
		},
		"discard parked": func() error { return p.m.DiscardParked(ctx, o2, "board", "", nil, nil) },
		"get durable": func() error {
			_, err := p.m.GetDurable(ctx, o2, "board")
			return err
		},
		"list parked": func() error {
			_, _, err := p.m.ListParked(ctx, o2)
			return err
		},
		"expose": func() error {
			_, err := p.m.Expose(ctx, o2, "board", 8001, "More", "", 0)
			return err
		},
		"persist": func() error {
			_, err := p.m.PersistSurface(ctx, o2, r2, p.row(t), persistAgent, "", false)
			return err
		},
		"adopt": func() error {
			_, err := p.m.AdoptSurface(ctx, o2, r2, persistAgent)
			return err
		},
		"open ephemeral": func() error {
			_, err := p.m.Open(ctx, o2, OpenRequest{Name: "scratch", Toolchains: []string{"python", "node"}})
			return err
		},
		"open root": func() error {
			_, err := p.m.Open(ctx, o2, OpenRequest{Name: "home", Root: "projects"})
			return err
		},
		"save template": func() error {
			_, err := p.m.SaveTemplate(ctx, o2, r2, "", "tpl", store.WorkspaceTemplateUser)
			return err
		},
		"find template": func() error {
			_, err := p.m.FindTemplate(ctx, o2, "tpl")
			return err
		},
		"get template": func() error {
			_, err := p.m.GetTemplate(ctx, o2, store.WorkspaceTemplateUser, "tpl")
			return err
		},
		"list templates": func() error {
			_, err := p.m.Templates(ctx, o2)
			return err
		},
		"delete template": func() error {
			return p.m.DeleteTemplate(ctx, o2, store.WorkspaceTemplateRow{TenantID: "acme", Scope: store.WorkspaceTemplateUser, ScopeID: "alice", Name: "tpl"})
		},
	} {
		if err := call(); !errors.Is(err, ErrOwnerGone) {
			t.Errorf("%s by a run that outlived its user = %v; want ErrOwnerGone", name, err)
		}
	}
}

// With a deletion mark, a run whose spawn tree cannot be found is never
// read as alive.
func TestOwnerAlive_AMissingRootRunFailsClosed(t *testing.T) {
	p := newPersistFixtureWith(t, true, false)
	deleteAlice(t, p)
	recreateAlice(t, p)
	late := p.run(t, "alice")
	late.RootRunID = "r_missing"
	if err := p.m.ownerAlive(context.Background(), late); !errors.Is(err, ErrOwnerGone) {
		t.Fatalf("a run under a missing root = %v; want ErrOwnerGone", err)
	}
}
