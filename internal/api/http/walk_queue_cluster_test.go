package http

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/postgres"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// Two replicas on one Postgres hold one limit, start every walk once, and
// start them in the order they came.
func TestWalkQueueCluster_TwoReplicasHoldOneLimit(t *testing.T) {
	dsn := os.Getenv("LOOMCYCLE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("LOOMCYCLE_TEST_PG_DSN not set; runs in the CI job \"Go (Postgres tiers)\"")
	}
	ctx := context.Background()
	schema := fmt.Sprintf("walkq_%d", time.Now().UnixNano())
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `DROP SCHEMA `+schema+` CASCADE`)
		admin.Close()
	})
	if _, err := admin.Exec(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	prov := &stepProvider{open: true} // shared, so it counts over both replicas
	replica := func(id string) *queueHarness {
		st, err := postgres.Open(ctx, postgres.Config{DSN: dsn + sep + "search_path=" + schema + ",public", MaxOpenConns: 12, AutoMigrate: true})
		if err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{
			Defaults:    config.Defaults{Provider: "stub", Model: "stub-model"},
			Agents:      map[string]config.AgentDef{"worker": {Model: "stub-model", SystemPrompt: "work"}},
			Concurrency: config.Concurrency{MaxConcurrentRuns: 64, MaxQueueDepth: 4, MaxQueuedWalksPerGroup: 100},
		}
		h := &queueHarness{t: t, st: st, prov: prov, board: &fakeBoard{}}
		h.srv = New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(64, 4, time.Second), st)
		h.srv.SetCoord(&memBackplane{}, liveReplicaList{}, id)
		h.srv.SetTeamDefTool(&builtin.TeamDef{Store: st, Board: h.board})
		h.runQueue()
		t.Cleanup(h.shutdown)
		return h
	}
	a := replica("replica-a")
	b := replica("replica-b")
	both := []*queueHarness{a, b}

	a.setMax(3)
	teams := []string{"dev", "docs", "ops"}
	for _, team := range teams {
		seedTenantTeam(t, a.st, "acme", team, groupTeam(""))
	}
	ids := make([]string, 20)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() {
			if code, out := both[i%2].run(teams[i%3], fmt.Sprintf("w%d", i), detached); code == http.StatusOK {
				ids[i] = out.RunID
			} else {
				t.Errorf("start %d = %d %+v", i, code, out)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	for i, id := range ids {
		waitRunEndedWithin(t, a.st, id, 40*time.Second) // some moves wait for the two-second tick
		if run := a.get(id); run.Status != store.RunCompleted {
			t.Errorf("walk %d = %s (%s)", i, run.Status, run.ErrorMsg)
		}
	}
	started := prov.startedNow()
	slices.Sort(started)
	if prov.most > 3 || len(started) != 20 || len(slices.Compact(started)) != 20 {
		t.Errorf("%d walks at once, %d members started; want at most 3, and 20 each once", prov.most, len(started))
	}
}

type liveReplicaList struct{ aliveReplicas }

func (liveReplicaList) ListReplicas(context.Context) ([]coord.Replica, error) { return nil, nil }
