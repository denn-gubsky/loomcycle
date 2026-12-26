package http

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// A walk started over HTTP has no run above it. Its members once had no run
// tree at all: no root id, no ephemeral volumes, no inbox.

// threeStepTeam runs maker, then writer, then reader, one after the other.
const threeStepTeam = `{"entry":"make","states":[` +
	`{"state":"make","handler":{"kind":"agent","agent":"maker"}},` +
	`{"state":"write","handler":{"kind":"agent","agent":"writer"}},` +
	`{"state":"read","handler":{"kind":"agent","agent":"reader"}},` +
	`{"state":"done","handler":{"kind":"terminal"}}],` +
	`"transitions":[{"from":"make","to":"write","on":"success"},` +
	`{"from":"write","to":"read","on":"success"},{"from":"read","to":"done","on":"success"}]}`

// memberStep is what one member saw and what its tools answered.
type memberStep struct {
	ident   tools.RunIdentityValue
	results []tools.Result
}

// treeUserProvider has the walk's first member make the ephemeral volume
// `work`, and every member write a file of its own into it, all through the
// real tools on the member's own ctx.
type treeUserProvider struct {
	volumeDef tools.Tool

	mu    sync.Mutex
	steps []memberStep
}

func (p *treeUserProvider) ID() string                  { return "stub" }
func (p *treeUserProvider) Probe(context.Context) error { return nil }
func (p *treeUserProvider) ListModels(context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (p *treeUserProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}

func (p *treeUserProvider) Call(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	step := memberStep{ident: tools.RunIdentity(ctx)}
	if len(p.steps) == 0 {
		res, _ := p.volumeDef.Execute(ctx, json.RawMessage(`{"op":"create","name":"work","ephemeral":true,"mode":"rw"}`))
		step.results = append(step.results, res)
	}
	name := string(rune('a' + len(p.steps)))
	res, _ := (&builtin.Write{}).Execute(ctx, json.RawMessage(`{"path":"`+name+`.txt","content":"x","volume":"work"}`))
	step.results = append(step.results, res)
	p.steps = append(p.steps, step)

	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Type: providers.EventText, Text: "done"}
	ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}
	close(ch)
	return ch, nil
}

func (p *treeUserProvider) seen() []memberStep {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]memberStep(nil), p.steps...)
}

// newOwnTreeHarness is a server with the three-step team, a dynamic root for
// ephemeral volumes, and a reader whose definition makes them read-only.
func newOwnTreeHarness(t *testing.T) (*walkHarness, *treeUserProvider, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	agent := func(ephemeral string) config.AgentDef {
		return config.AgentDef{Model: "stub-model", SystemPrompt: "work", VolumeDefScopes: []string{"any"}, EphemeralVolumes: ephemeral}
	}
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"maker": agent(""), "writer": agent(""), "reader": agent(config.EphemeralVolumesReadOnly),
		},
		Volumes:     map[string]config.Volume{"pool": {Path: root, Mode: "rw", DynamicRoot: true}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "own_tree.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	prov := &treeUserProvider{volumeDef: &builtin.VolumeDef{Cfg: cfg, Store: st, MaxNameLen: 64}}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	srv.SetTeamDefTool(&builtin.TeamDef{Store: st})
	seedTenantTeam(t, st, "acme", "steps", threeStepTeam)
	return &walkHarness{t: t, srv: srv, st: st}, prov, root
}

func TestTeamWalk_StartedOverHTTPIsTheRootOfItsMembersTree(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"waited for", `{"op":"run","name":"steps","input":"go"}`},
		{"detached", `{"op":"run","name":"steps","input":"go","mode":"detach"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, prov, root := newOwnTreeHarness(t)
			walkID := h.postTeamDef(alicePrincipal, tc.body)
			waitRunStatus(t, h.st, walkID, store.RunCompleted)

			steps := prov.seen()
			if len(steps) != 3 {
				t.Fatalf("%d members ran, want 3", len(steps))
			}
			for i, s := range steps {
				if s.ident.RootRunID != walkID {
					t.Errorf("member %d: root run = %q, want the walk %q", i, s.ident.RootRunID, walkID)
				}
			}
			for i, s := range steps[:2] {
				for _, r := range s.results {
					if r.IsError {
						t.Errorf("member %d on the walk's volume: %s", i, r.Text)
					}
				}
			}
			if !steps[2].results[0].IsError {
				t.Errorf("an agent with ephemeral_volumes: ro wrote to the walk's volume: %s", steps[2].results[0].Text)
			}

			waitVolumePurged(t, h.st, walkID, filepath.Join(root, "_ephemeral", walkID))
			if _, _, live := h.srv.treeSets.live(walkID); live {
				t.Error("the walk ended and its tree's volume set is still held in memory")
			}
		})
	}
}

// Another walk's end leaves this one's volumes alone, and so does a member's.
func TestTeamWalk_OwnTreeIsPurgedByItsOwnEndOnly(t *testing.T) {
	h, _, root := newOwnTreeHarness(t)
	other := filepath.Join(root, "_ephemeral", "r_other", "work")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"steps","input":"go"}`)
	waitVolumePurged(t, h.st, walkID, filepath.Join(root, "_ephemeral", walkID))
	if _, err := os.Stat(other); err != nil {
		t.Errorf("the walk's end removed another tree's volume: %v", err)
	}
}
