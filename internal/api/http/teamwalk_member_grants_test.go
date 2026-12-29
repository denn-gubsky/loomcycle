package http

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// oneMemberTeam runs the agent `dev` once.
const oneMemberTeam = `{"entry":"a","states":[{"state":"a","handler":{"kind":"agent","agent":"dev"}},` +
	`{"state":"done","handler":{"kind":"terminal"}}],"transitions":[{"from":"a","to":"done","on":"success"}]}`

// policyProvider records the policy of every run that reaches the model.
type policyProvider struct {
	mu   sync.Mutex
	seen []tools.RunPolicy
}

func (p *policyProvider) ID() string                  { return "stub" }
func (p *policyProvider) Probe(context.Context) error { return nil }
func (p *policyProvider) ListModels(context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (p *policyProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (p *policyProvider) Call(ctx context.Context, _ providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	p.seen = append(p.seen, tools.PolicyOf(ctx))
	p.mu.Unlock()
	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Type: providers.EventText, Text: "done"}
	ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}}
	close(ch)
	return ch, nil
}

func (p *policyProvider) only(t *testing.T) tools.RunPolicy {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.seen) != 1 {
		t.Fatalf("%d runs reached the model, want 1", len(p.seen))
	}
	return p.seen[0]
}

// grantedDev is an agent holding one of every grant a parent narrows.
func grantedDev() config.AgentDef {
	return config.AgentDef{Model: "stub-model", SystemPrompt: "work",
		GitRemote: []string{"fetch", "push"}, CryptoScopes: []string{"user"},
		RestoreScopes: []string{"user"}, ReleaseScopes: []string{"user"},
		DocumentSync: []string{"pull", "push"}, Webhooks: []string{"deploy"},
		DesignDefScopes: []string{"any"},
		Workspace:       &config.AgentWorkspace{Open: true, Ops: []string{"read", "write", "exec"}, Durable: true},
	}
}

func newMemberGrantHarness(t *testing.T) (*walkHarness, *policyProvider) {
	t.Helper()
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "stub", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"dev": grantedDev()},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "member_grants.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	prov := &policyProvider{}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	srv.SetTeamDefTool(&builtin.TeamDef{Store: st})
	seedTenantTeam(t, st, "acme", "one", oneMemberTeam)
	return &walkHarness{t: t, srv: srv, st: st}, prov
}

func compatCtx() context.Context { return authz.WithMode(context.Background(), authz.ModeCompat) }

// startInRun starts the team from a run holding policy pol.
func startInRun(t *testing.T, h *walkHarness, ctx context.Context) {
	t.Helper()
	res, err := h.srv.TeamDef(ctx, json.RawMessage(`{"op":"run","name":"one","input":"go"}`))
	if err != nil || res.IsError {
		t.Fatalf("op=run: %v %s", err, res.Text)
	}
}

// narrowedFields are the RunPolicy fields a parent narrows for its child.
func narrowedFields() []string {
	var out []string
	typ := reflect.TypeOf(tools.RunPolicy{})
	for i := 0; i < typ.NumField(); i++ {
		if tools.InheritRule(typ.Field(i).Name) == "narrow" {
			out = append(out, typ.Field(i).Name)
		}
	}
	return out
}

// A walk no run started has no parent to narrow its members by: a member holds
// what a direct run of its agent holds, whoever pressed start.
func TestTeamWalk_WithoutAStartingRunAMemberHoldsItsOwnGrants(t *testing.T) {
	h, prov := newMemberGrantHarness(t)
	if err := h.srv.RunOnce(compatCtx(), runner.RunInput{Agent: "dev", TenantID: "acme", UserID: "alice",
		Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
	}, runner.RunCallbacks{}); err != nil {
		t.Fatal(err)
	}
	direct := prov.only(t)

	for name, start := range map[string]func(*walkHarness) string{
		"over HTTP": func(h *walkHarness) string {
			return h.postTeamDef(alicePrincipal, `{"op":"run","name":"one","input":"go"}`)
		},
		"over HTTP, detached": func(h *walkHarness) string {
			return h.postTeamDef(alicePrincipal, `{"op":"run","name":"one","input":"go","mode":"detach"}`)
		},
		"by a trigger": func(h *walkHarness) string {
			id, err := h.srv.StartTeamWalk(compatCtx(), runner.TeamWalkInput{Team: "one", TenantID: "acme", UserID: "alice", Input: "go"})
			if err != nil {
				t.Fatal(err)
			}
			return id
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, prov := newMemberGrantHarness(t)
			walkID := start(h)
			waitRunStatus(t, h.st, walkID, store.RunCompleted)
			member := prov.only(t)
			for _, f := range narrowedFields() {
				want := reflect.ValueOf(direct).FieldByName(f)
				if f != "ToolModes" && f != "Volumes" && f != "FanoutCap" && want.IsZero() {
					t.Fatalf("the direct run holds no %s: the fixture proves nothing about it", f)
				}
				if got := reflect.ValueOf(member).FieldByName(f); !reflect.DeepEqual(got.Interface(), want.Interface()) {
					t.Errorf("%s = %+v, want the direct run's %+v", f, got, want)
				}
			}
			if member.NoStarter {
				t.Error("the member passes the walk's no-parent mark on: its own children would not be narrowed by it")
			}

			// A resumed member is narrowed by its record, its parent's ctx gone.
			runs, _, err := h.st.ListRunsByUser(context.Background(), "acme", "alice", nil, 10, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range runs {
				if r.Agent != "dev" {
					continue
				}
				rec, ok := decodeRunConfig(r.RunConfig)
				if !ok || rec.Spawn == nil {
					t.Fatalf("the member has no spawn record: %s", r.RunConfig)
				}
				if got := resumedWorkspace(r, rec.Spawn, grantedDev()); !reflect.DeepEqual(*got, member.Workspace) {
					t.Errorf("resumed workspace = %+v, want the live %+v", *got, member.Workspace)
				}
				if got := resumedGitRemote(r, rec.Spawn, grantedDev()); *got != member.GitRemote {
					t.Errorf("resumed git_remote = %+v, want the live %+v", *got, member.GitRemote)
				}
				return
			}
			t.Fatal("no member run found")
		})
	}
}

// A walk a run starts is narrowed by that run, detached or not.
func TestTeamWalk_StartedByARunStaysNarrowedByIt(t *testing.T) {
	h, prov := newMemberGrantHarness(t)
	ctx := tools.WithRunID(substrateAdminCtx(alicePrincipal(compatCtx())), "r_starter")
	ctx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.GitRemote = tools.GitRemotePolicyValue{Fetch: true} })
	startInRun(t, h, ctx)
	member := prov.only(t)
	if want := (tools.GitRemotePolicyValue{Fetch: true}); member.GitRemote != want {
		t.Errorf("git_remote = %+v, want the starter's %+v", member.GitRemote, want)
	}
	if member.Workspace.Grants() || member.Workspace.Open {
		t.Errorf("workspace = %+v from a starter that holds none", member.Workspace)
	}
	if !member.Declared.GitRemote.Push || !member.Declared.Workspace.Open {
		t.Errorf("declared = %+v, want the definition's own grants, which a refusal names", member.Declared)
	}
}

// Any run that may publish to a subscribed channel starts its walk, so the
// members hold none of the grants the publisher may lack.
func TestTeamWalk_StartedByASubscriptionGainsNoGrants(t *testing.T) {
	h, prov := newMemberGrantHarness(t)
	row, err := builtin.ActiveTeam(context.Background(), h.st, "acme", "one")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.srv.runSubscribedTeam(compatCtx(), teamSubscription{DefID: row.DefID, Name: "one", TenantID: "acme",
		Promoter: &store.TeamDefPromoter{}}); err != nil {
		t.Fatal(err)
	}
	member := prov.only(t)
	if member.Workspace.Open || member.GitRemote.Fetch || len(member.Crypto.Scopes) > 0 || len(member.Webhooks.Names) > 0 {
		t.Errorf("a subscribed walk's member holds workspace %+v, git_remote %+v, crypto %v, webhooks %v; want none",
			member.Workspace, member.GitRemote, member.Crypto.Scopes, member.Webhooks.Names)
	}
}
