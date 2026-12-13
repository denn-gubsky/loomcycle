package http

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/codejs"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HV: an agent's `spawn:` list bounds which agents its Agent tool may
// start. Each test runs a real parent whose first turn calls the Agent tool,
// and reads the store afterwards: "refused" means no child row was written,
// not only that an error came back.

func spawnList(entries ...string) *config.SpawnList {
	l := config.SpawnList(entries)
	return &l
}

type spawnListOutcome struct {
	children []store.Run
	results  []string // the parent's tool_result payloads, in order
}

// runSpawnListParent runs "chat/medium" (spawn list `list`) whose first turn
// calls the Agent tool with agentInput. childTurns child answers are queued
// before the parent's last turn.
func runSpawnListParent(t *testing.T, list *config.SpawnList, agentInput string, childTurns int) spawnListOutcome {
	t.Helper()
	done := func(text string) []providers.Event {
		return []providers.Event{
			{Type: providers.EventText, Text: text},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		}
	}
	scripts := [][]providers.Event{{
		{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_spawn", Name: "Agent", Input: json.RawMessage(agentInput)}},
		{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
	}}
	for i := 0; i < childTurns; i++ {
		scripts = append(scripts, done("child answer"))
	}
	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	cfg.Agents = map[string]config.AgentDef{
		"chat/medium":     {Model: "stub-model", Tools: []string{"Agent"}, SystemPrompt: "parent", MaxConcurrentChildren: 4, Spawn: list},
		"chat/local":      {Model: "stub-model", Tools: []string{}, SystemPrompt: "local"},
		"agent/assistant": {Model: "stub-model", Tools: []string{}, SystemPrompt: "assistant"},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "spawn_list.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	prov := &scriptedProvider{scripts: scripts, defaultS: done("parent done")}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(8, 8, 5*time.Second), st)
	srv.SetSteerRegistry(steer.NewRegistry(0)) // resident open parks on it
	stopDetachedOnCleanup(t, srv)
	return runSpawnListOn(t, srv, st, "chat/medium")
}

func runSpawnListOn(t *testing.T, srv *Server, st store.Store, agent string) spawnListOutcome {
	t.Helper()
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	var out spawnListOutcome
	err := srv.RunOnce(ctx, runner.RunInput{
		Agent: agent, AgentID: "a_spawn_parent",
		Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
	}, runner.RunCallbacks{})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	parent, err := st.GetRunByAgentID(ctx, "a_spawn_parent")
	if err != nil {
		t.Fatalf("parent row: %v", err)
	}
	out.children, err = st.ListRunsByParentRunID(ctx, parent.ID)
	if err != nil {
		t.Fatalf("children: %v", err)
	}
	evs, err := st.GetRunEventsSince(ctx, parent.ID, 0, 1000)
	if err != nil {
		t.Fatalf("parent events: %v", err)
	}
	for _, ev := range evs {
		if ev.Type == string(providers.EventToolResult) {
			out.results = append(out.results, string(ev.Payload))
		}
	}
	return out
}

func (o spawnListOutcome) refused() bool {
	for _, r := range o.results {
		if strings.Contains(r, "agent_spawn_refused") {
			return true
		}
	}
	return false
}

func TestSpawnList_ChildNotInTheListIsRefusedBeforeItsRowExists(t *testing.T) {
	o := runSpawnListParent(t, spawnList("chat/*"), `{"name":"agent/assistant","prompt":"hi"}`, 0)
	if len(o.children) != 0 {
		t.Errorf("children started: %d, want 0", len(o.children))
	}
	if !o.refused() {
		t.Errorf("the parent's transcript holds no agent_spawn_refused tool result: %v", o.results)
	}
	// The refusal names the child and the parent, never the list.
	for _, r := range o.results {
		if strings.Contains(r, "agent_spawn_refused") && strings.Contains(r, "chat/*") {
			t.Errorf("the refusal shows the spawn list: %s", r)
		}
	}
}

func TestSpawnList_ChildInTheListStarts(t *testing.T) {
	o := runSpawnListParent(t, spawnList("chat/*"), `{"name":"chat/local","prompt":"hi"}`, 1)
	if len(o.children) != 1 || o.children[0].Agent != "chat/local" {
		t.Fatalf("children = %+v, want one chat/local", o.children)
	}
	if o.refused() {
		t.Errorf("an allowed spawn was refused: %v", o.results)
	}
}

func TestSpawnList_UnsetListStartsAnyChild(t *testing.T) {
	o := runSpawnListParent(t, nil, `{"name":"agent/assistant","prompt":"hi"}`, 1)
	if len(o.children) != 1 || o.children[0].Agent != "agent/assistant" {
		t.Fatalf("children = %+v, want one agent/assistant", o.children)
	}
}

func TestSpawnList_EmptyListStartsNoChild(t *testing.T) {
	o := runSpawnListParent(t, spawnList(), `{"name":"chat/local","prompt":"hi"}`, 0)
	if len(o.children) != 0 || !o.refused() {
		t.Errorf("children %d, refused %v; want 0 and refused (%v)", len(o.children), o.refused(), o.results)
	}
}

func TestSpawnList_DenyEntryBeatsAnAllowEntry(t *testing.T) {
	o := runSpawnListParent(t, spawnList("chat/*", "-chat/local"), `{"name":"chat/local","prompt":"hi"}`, 0)
	if len(o.children) != 0 || !o.refused() {
		t.Errorf("children %d, refused %v; want 0 and refused (%v)", len(o.children), o.refused(), o.results)
	}
}

func TestSpawnList_ParallelSpawnRefusesOnlyTheForbiddenIndex(t *testing.T) {
	o := runSpawnListParent(t, spawnList("chat/*"),
		`{"op":"parallel_spawn","spawns":[{"name":"chat/local","prompt":"one"},{"name":"agent/assistant","prompt":"two"}]}`, 1)
	if len(o.children) != 1 || o.children[0].Agent != "chat/local" {
		t.Fatalf("children = %+v, want only chat/local", o.children)
	}
	if len(o.results) == 0 {
		t.Fatal("no tool result")
	}
	var env struct {
		Results []struct {
			Index int    `json:"index"`
			OK    bool   `json:"ok"`
			Error string `json:"error"`
		} `json:"results"`
	}
	var payload struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal([]byte(o.results[0]), &payload)
	if err := json.Unmarshal([]byte(payload.Text), &env); err != nil {
		t.Fatalf("envelope: %v (%s)", err, o.results[0])
	}
	if len(env.Results) != 2 || !env.Results[0].OK || env.Results[1].OK || !strings.Contains(env.Results[1].Error, "agent_spawn_refused") {
		t.Errorf("envelope = %+v, want index 0 ok and index 1 refused", env.Results)
	}
}

func TestSpawnList_ResidentOpenIsRefusedAlike(t *testing.T) {
	o := runSpawnListParent(t, spawnList("chat/*"), `{"op":"open","name":"agent/assistant","prompt":"hi"}`, 0)
	if len(o.children) != 0 || !o.refused() {
		t.Errorf("children %d, refused %v; want 0 and refused (%v)", len(o.children), o.refused(), o.results)
	}
}

// A code-js agent's Agent.spawn reaches the same admission as a model's call.
func TestSpawnList_CodeJSAgentSpawnIsRefusedAlike(t *testing.T) {
	root := t.TempDir()
	write := func(name, js string) {
		dir := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "index.js"), []byte(js), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("chat/coder", `
function run(input) {
  var got;
  try { Agent.spawn({name: "agent/assistant", prompt: "hi"}); got = "started"; } catch (e) { got = "refused: " + e.message; }
  return { final_text: got };
}`)
	write("agent/assistant", `function run(input) { return { final_text: "assistant" }; }`)
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "code-js", Model: "code-js"},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 8, MaxQueueDepth: 8},
		Agents: map[string]config.AgentDef{
			"chat/coder":      {Provider: "code-js", Model: "code-js", Tools: []string{"Agent"}, Spawn: spawnList("chat/*")},
			"agent/assistant": {Provider: "code-js", Model: "code-js"},
		},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "spawn_codejs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: codejs.New(codejs.Config{CodeRoot: root, RunTimeout: 10 * time.Second})}, []tools.Tool{}, concurrency.New(8, 8, 5*time.Second), st)
	stopDetachedOnCleanup(t, srv)
	o := runSpawnListOn(t, srv, st, "chat/coder")
	if len(o.children) != 0 || !o.refused() {
		t.Errorf("children %d, refused %v; want 0 and refused (%v)", len(o.children), o.refused(), o.results)
	}
}
