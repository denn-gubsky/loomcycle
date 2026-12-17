package http

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IL: a run may choose its own prompt_cache, merged per field over its
// agent's block, as it chooses its sampling.

// promptCacheAgent caches no conversation, for an hour: a run that sets one
// field must keep the other, and neither value is the default.
func promptCacheAgent() config.AgentDef {
	return config.AgentDef{
		Model: "stub-model", SystemPrompt: "hi",
		PromptCache: &config.PromptCache{Conversation: config.PromptCacheConversationOff, TTL: config.PromptCacheTTL1h},
	}
}

func promptCacheServer(t *testing.T) (*Server, *httptest.Server, *recordingProvider, *storesqlite.Store) {
	t.Helper()
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"agent": promptCacheAgent()},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	cfg.Env.AuthToken = ""
	prov := &recordingProvider{}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "promptcache.db"))
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(4, 4, 100*time.Millisecond), st)
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)
	return srv, ts, prov, st
}

// The run's conversation wins; the agent's ttl, which the run left unset,
// rides along. Both reach the provider request and the run's record.
func TestHandleRuns_PerRunPromptCacheWinsPerField(t *testing.T) {
	_, ts, prov, st := promptCacheServer(t)
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"agent","prompt_cache":{"conversation":"auto"},"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
	))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	if prov.last == nil {
		t.Fatal("provider received no request")
	}
	if got := prov.last.PromptCache; !got.Conversation || got.TTL != config.PromptCacheTTL1h {
		t.Errorf("provider saw prompt cache %+v, want the conversation cached (the run's auto) for 1h (the agent's ttl)", got)
	}
	run := onlyRun(t, st, extractSessionID(string(body)))
	rec, ok := decodeRunConfig(run.RunConfig)
	if !ok || rec.PromptCache == nil || rec.PromptCache.Conversation != "auto" || rec.PromptCache.TTL != "1h" {
		t.Errorf("persisted prompt_cache = %+v, want {auto 1h}", rec.PromptCache)
	}
}

// With no prompt_cache on the run, the agent's block is what the run uses.
func TestHandleRuns_AgentPromptCacheWhenTheRunSetsNone(t *testing.T) {
	_, ts, prov, _ := promptCacheServer(t)
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"agent","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`,
	))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if prov.last == nil {
		t.Fatal("provider received no request")
	}
	if got := prov.last.PromptCache; got.Conversation || got.TTL != config.PromptCacheTTL1h {
		t.Errorf("provider saw prompt cache %+v, want the agent's: no conversation, 1h", got)
	}
}

// A value outside the enum is refused, not read as the default: on POST
// /v1/runs, on a continuation, and at RunOnce, which gRPC and the MCP spawn
// tools reach.
func TestRunIntake_RefusesAnInvalidPromptCache(t *testing.T) {
	srv, ts, prov, _ := promptCacheServer(t)
	for _, tc := range []struct{ url, body, want string }{
		{"/v1/runs", `{"agent":"agent","prompt_cache":{"ttl":"2h"},"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`, "prompt_cache.ttl"},
		{"/v1/sessions/s_any/messages", `{"prompt_cache":{"conversation":"always"},"segments":[{"role":"user","content":[{"type":"trusted-text","text":"hi"}]}]}`, "prompt_cache.conversation"},
	} {
		resp, err := http.Post(ts.URL+tc.url, "application/json", strings.NewReader(tc.body))
		if err != nil {
			t.Fatalf("post %s: %v", tc.url, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), tc.want) {
			t.Errorf("POST %s = %d %s, want a 400 naming %s", tc.url, resp.StatusCode, body, tc.want)
		}
	}
	if prov.last != nil {
		t.Error("the provider was called for a refused run")
	}

	err := srv.RunOnce(context.Background(), runner.RunInput{
		Agent:       "agent",
		PromptCache: &config.PromptCache{TTL: "24h"},
	}, runner.RunCallbacks{})
	if !errors.Is(err, runner.ErrInvalidArgument) {
		t.Errorf("RunOnce = %v, want ErrInvalidArgument", err)
	}
}

// The same crossing TestResumedRun_KeepsItsOwnSampling makes: the run's own
// choice is written with the run and read back on resume, rather than
// re-derived from the definition, which here says the opposite.
func TestResumedRun_KeepsItsOwnPromptCache(t *testing.T) {
	def := promptCacheAgent()
	def.Provider, def.Tools = "scripted", []string{}
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"cached": def},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	cfg.Env.AuthToken = ""

	prov := &recordingScriptedProvider{defaultS: endTurn()}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "runcfg_pc.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() }) // before the drain below registers, so it closes after it
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	stopDetachedOnCleanup(t, srv)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"cached","prompt_cache":{"conversation":"auto","ttl":"5m"},"segments":[{"role":"user","content":[{"type":"trusted-text","text":"start"}]}]}`,
	))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d: %s", resp.StatusCode, body)
	}
	want := providers.PromptCacheOptions{Conversation: true}
	if first := prov.waitForRequests(t, 1)[0]; first.PromptCache != want {
		t.Fatalf("fixture drifted: the original run sent %+v, want %+v", first.PromptCache, want)
	}

	run := onlyRun(t, st, extractSessionID(string(body)))
	parkForResume(t, srv, run.ID)
	n, warns := srv.ResumePausedRuns(context.Background())
	if n == 0 {
		t.Fatalf("nothing resumed (warnings: %v)", warns)
	}
	if resumed := prov.waitForRequests(t, 2)[1]; resumed.PromptCache != want {
		t.Errorf("the resumed turn sent %+v, want the run's own %+v — it reverted to its definition's", resumed.PromptCache, want)
	}
}

// A run's resolved prompt_cache flows down the spawn tree as its compaction
// does: the parent's fields win, the child's own fill what the parent left
// unset, and a child that runs on its definition only keeps its own.
func TestPrepareSubRun_ChildInheritsItsParentsPromptCache(t *testing.T) {
	h := newReviewHarness(t)
	cfg := h.srv.cfg()
	locked := false
	cfg.Agents["child"] = config.AgentDef{Model: "stub-model", SystemPrompt: "c",
		PromptCache: &config.PromptCache{Conversation: config.PromptCacheConversationOff, TTL: config.PromptCacheTTL5m}}
	cfg.Agents["locked"] = config.AgentDef{Model: "stub-model", SystemPrompt: "l", AllowOverrides: &locked,
		PromptCache: &config.PromptCache{Conversation: config.PromptCacheConversationOff}}
	parent := tools.UpdateRunPolicy(tools.WithRunID(authz.WithMode(context.Background(), authz.ModeCompat), "r_parent"),
		func(rp *tools.RunPolicy) { rp.PromptCache = &config.PromptCache{TTL: config.PromptCacheTTL1h} })

	prep, err := h.srv.prepareSubRunValues(parent, "child", nameFromAgentTool, "", "go", "", false, func(providers.Event) {}, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer prep.cleanup()
	if got := prep.Opts.PromptCache; got == nil || got.Conversation != "off" || got.TTL != "1h" {
		t.Errorf("the child runs with prompt_cache %+v, want {off 1h}: its own conversation, its parent's ttl", got)
	}
	if got := tools.PolicyOf(prep.LoopCtx).PromptCache; got == nil || got.TTL != "1h" {
		t.Errorf("the child's policy carries %+v; its own children would not inherit the 1h ttl", got)
	}
	// Recorded, so a resumed child keeps it with no parent ctx to read.
	if r, err := h.srv.store.GetRun(context.Background(), prep.RunID); err != nil {
		t.Fatalf("GetRun: %v", err)
	} else if rec, ok := decodeRunConfig(r.RunConfig); !ok || rec.PromptCache == nil || rec.PromptCache.TTL != "1h" {
		t.Errorf("the child's record holds prompt_cache %+v, want the inherited 1h ttl", rec.PromptCache)
	}

	lockedPrep, err := h.srv.prepareSubRunValues(parent, "locked", nameFromAgentTool, "", "go", "", false, func(providers.Event) {}, nil, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer lockedPrep.cleanup()
	if got := lockedPrep.Opts.PromptCache; got == nil || got.Conversation != "off" || got.TTL != "" {
		t.Errorf("a child that allows no overrides runs with %+v, want its own {off}", got)
	}
}
