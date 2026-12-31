//go:build unix

package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// clusterPauseYAML runs a sleeper made of short commands, so it reaches an
// iteration boundary to park at every moment.
const clusterPauseYAML = `
provider_priority: [mock]
tiers:
  middle:
    - { provider: mock, model: mock-generic }
conversion:
  mode: inprocess
agents:
  sleeper:
    provider: code-js
    tools: [Workspace]
    workspace: { ops: [exec], open: true }
    code: |
      function run(input) {
        Workspace({op: "open", name: "w", toolchain: "python"});
        for (var i = 0; i < 12; i++) {
          Workspace({op: "exec", name: "w", command: "sleep 0.5; echo " + i});
        }
        return "done";
      }
`

// Two real replicas on one Postgres: a pause and a resume asked of one reach a
// run on the other, even when the messages about them are lost.
//
// Needs LOOMCYCLE_TEST_PG_DSN, as the test in
// shutdown_pause_cluster_boot_test.go does.
func TestBoot_ClusterPauseAndResumeReachARunOnAnotherReplica(t *testing.T) {
	dsn := os.Getenv("LOOMCYCLE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("LOOMCYCLE_TEST_PG_DSN not set")
	}
	b := newShutdownPauseBoot(t)
	if err := os.WriteFile(b.cfgPath, []byte(clusterPauseYAML+localWorkspaceYAML(b.volume)), 0o600); err != nil {
		t.Fatal(err)
	}
	clusterDSN := freshClusterDatabase(t, dsn)
	cluster := func(replica string) []string {
		return []string{
			"LOOMCYCLE_PG_DSN=" + clusterDSN,
			"LOOMCYCLE_PG_AUTOMIGRATE=1",
			"LOOMCYCLE_REPLICA_ID=" + replica,
		}
	}
	holder := b.startOn(t, freePort(t), cluster("h4-holder")...)
	other := b.startOn(t, freePort(t), cluster("h4-other")...)
	waitReady(t, holder)
	waitReady(t, other)
	pool := clusterPool(t, clusterDSN)

	loseMessages := func() {
		t.Helper()
		if _, err := pool.Exec(context.Background(),
			`SELECT pg_terminate_backend(pid) FROM pg_stat_activity
			  WHERE datname = current_database() AND query ILIKE 'LISTEN%'`); err != nil {
			t.Fatalf("drop the LISTEN connections: %v", err)
		}
	}
	post := func(path string) {
		t.Helper()
		resp, err := http.Post(other.base+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s = %d %s", path, resp.StatusCode, body)
		}
	}
	waitRun := func(what string, ok func(status, pauseState string) bool) {
		t.Helper()
		var status, pauseState, runErr string
		for deadline := time.Now().Add(40 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if err := pool.QueryRow(context.Background(),
				`SELECT status, COALESCE(pause_state, ''), COALESCE(error, '') FROM runs WHERE agent_id = 'cluster-pause-2'`).
				Scan(&status, &pauseState, &runErr); err != nil {
				t.Fatalf("read run: %v", err)
			}
			if ok(status, pauseState) {
				return
			}
			if status == "failed" || status == "cancelled" {
				break
			}
		}
		t.Fatalf("the run is status %q pause_state %q error %q, want %s\n--- its replica ---\n%s", status, pauseState, runErr, what, holder.out.String())
	}

	holder.startRun(t, "cluster-pause-2")
	loseMessages()
	post("/v1/_pause")
	waitRun("parked", func(_, p string) bool { return p == "paused" })
	loseMessages()
	post("/v1/_resume")
	waitRun("completed", func(s, _ string) bool { return s == "completed" })
}
