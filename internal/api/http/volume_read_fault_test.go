package http

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// mustVolumes unwraps a volume policy whose reads cannot fail in a test.
func mustVolumes(p tools.VolumePolicyValue, err error) tools.VolumePolicyValue {
	if err != nil {
		panic(err)
	}
	return p
}

// faultingVolumeStore fails stored-volume reads while failing is set.
type faultingVolumeStore struct {
	store.Store
	failing *atomic.Bool
}

func (s faultingVolumeStore) VolumeDefGetByName(ctx context.Context, tenantID, name string) (store.VolumeDefRow, error) {
	if s.failing.Load() {
		return store.VolumeDefRow{}, errors.New("connection reset")
	}
	return s.Store.VolumeDefGetByName(ctx, tenantID, name)
}

// volumeFaultServer is a server whose "worker" agent binds a stored volume.
func volumeFaultServer(t *testing.T) (*Server, *recordingScriptedProvider, *atomic.Bool, *httptest.Server) {
	t.Helper()
	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	cfg.Volumes = map[string]config.Volume{"pool": {Path: filepath.Clean(t.TempDir()), Mode: "rw", DynamicRoot: true}}
	cfg.Agents = map[string]config.AgentDef{
		"worker": {Model: "stub-model", Tools: []string{}, Volumes: []string{"stored"}, SystemPrompt: "role:worker."},
	}
	prov := &recordingScriptedProvider{defaultS: endTurn()}
	srv, st, ts := spawnCeilingServer(t, cfg, prov, nil)
	failing := &atomic.Bool{}
	srv.store = faultingVolumeStore{Store: st, failing: failing}
	return srv, prov, failing, ts
}

func postWorker(t *testing.T, ts *httptest.Server, agentID string) (int, string) {
	t.Helper()
	resp, err := ts.Client().Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"worker","agent_id":"`+agentID+`","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// A run whose bound volume cannot be read is not started: a 503, no model
// call, and nothing from the store's error in the answer.
func TestRunStart_UnreadableVolumeRefusesTheRun(t *testing.T) {
	_, prov, failing, ts := volumeFaultServer(t)
	failing.Store(true)

	code, body := postWorker(t, ts, "a_fault")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "volume_unavailable") {
		t.Fatalf("status = %d body = %q, want 503 volume_unavailable", code, body)
	}
	if strings.Contains(body, "connection reset") {
		t.Errorf("the store's error reaches the caller: %q", body)
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.reqs) != 0 {
		t.Errorf("the model was called %d times for a refused run", len(prov.reqs))
	}
}

// A sub-run is refused the same way, before its rows are written.
func TestSubRunPolicy_UnreadableVolumeRefusesTheChild(t *testing.T) {
	srv, _, failing, _ := volumeFaultServer(t)
	failing.Store(true)

	def := srv.cfg().Agents["worker"]
	_, _, _, err := srv.decideSubRunPolicy(authz.WithMode(context.Background(), srv.aclMode()), "worker", def, false, tools.RunPolicy{}, runConfigRecord{})
	if !errors.Is(err, store.ErrVolumeUnavailable) {
		t.Fatalf("err = %v, want ErrVolumeUnavailable", err)
	}
}

// A paused run whose volume cannot be read stays paused for a later pass, and
// resumes once it can be read.
func TestResume_UnreadableVolumeLeavesTheRunPaused(t *testing.T) {
	srv, _, failing, ts := volumeFaultServer(t)
	if code, body := postWorker(t, ts, "a_resume"); code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, body)
	}
	run, err := srv.store.GetRunByAgentID(context.Background(), "a_resume")
	if err != nil {
		t.Fatal(err)
	}
	parkForResume(t, srv, run.ID)

	failing.Store(true)
	report := srv.resumePausedRunsReport(context.Background())
	if report.Resumed != 0 || len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "volume_unavailable") {
		t.Fatalf("report = %+v, want one volume_unavailable warning and nothing resumed", report)
	}
	after, err := srv.store.GetRun(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != store.RunRunning || after.PauseState != store.PauseStatePaused {
		t.Fatalf("run is %s/%s, want running/paused", after.Status, after.PauseState)
	}

	failing.Store(false)
	if report := srv.resumePausedRunsReport(context.Background()); report.Resumed != 1 {
		t.Fatalf("report = %+v, want the run resumed", report)
	}
	waitFor(t, "the resumed run to finish", func() bool {
		_, live := srv.cancelReg.Get(run.AgentID)
		return !live
	})
}
