package builtin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// triggerGuardPathFamilies are the families with no promote op: a schedule, a
// webhook, an A2A peer, an A2A server card, a memory backend and a document
// source.
func triggerGuardPathFamilies(t *testing.T) []guardPathFamily {
	run := execOn(t)
	found := func(err error) bool {
		t.Helper()
		var nf *store.ErrNotFound
		if err != nil && !errors.As(err, &nf) {
			t.Fatal(err)
		}
		return err == nil
	}
	count := func(n int, err error) int {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	sched, schedCtx, schedDone := scheduleDefFixture(t)
	t.Cleanup(schedDone)
	hook, hookCtx, hookDone := webhookDefFixture(t)
	t.Cleanup(hookDone)
	peer, peerCtx, peerDone := a2aAgentDefFixture(t)
	t.Cleanup(peerDone)
	card, cardCtx, cardDone := a2aServerCardDefFixture(t)
	t.Cleanup(cardDone)
	backendTool, backendToolCtx, backendToolDone := memoryBackendDefFixture(t)
	t.Cleanup(backendToolDone)
	sourceTool, sourceToolCtx, sourceToolDone := documentSourceDefFixture(t)
	t.Cleanup(sourceToolDone)
	// The operator's own key would refuse a member's fork before the holder.
	backend := backendTool.Cfg.MemoryBackends["primary"]
	backend.Config.APIKeyEnv = ""
	backendTool.Cfg.MemoryBackends["primary"] = backend
	source := sourceTool.Cfg.DocumentSources["primary"]
	source.Config.APIKeyEnv = ""
	sourceTool.Cfg.DocumentSources["primary"] = source
	return []guardPathFamily{
		{name: "schedule", noPromoteOp: true, base: schedCtx, exec: run(sched), static: "job-search-template", staticFork: `{"user_credentials":{"jobs":"$cred:mine","slack":"$cred:mine"}}`,
			overlay:     `{"agent":"job-search-batch","schedule":"0 6 * * *","on_complete":[{"kind":"memory.set","scope":"user","key":"k"}]}`,
			other:       `{"agent":"job-search-batch","schedule":"0 7 * * *"}`,
			forkOverlay: `{"user_id":"dev"}`,
			// A hook edit always makes its version the active one.
			extra: []func(string, string) string{
				func(id, _ string) string {
					return `{"op":"add_hook","def_id":"` + id + `","hook":{"kind":"memory.set","scope":"user","key":"k2"}}`
				},
				func(id, _ string) string { return `{"op":"remove_hook","def_id":"` + id + `","hook_index":0}` },
			},
			versions: func(n string) int {
				r, err := sched.Store.ScheduleDefListByName(context.Background(), n)
				return count(len(r), err)
			},
			active: func(tenant, n string) bool {
				_, err := sched.Store.ScheduleDefGetActive(context.Background(), tenant, n)
				return found(err)
			}},
		{name: "webhook", noPromoteOp: true, base: hookCtx, exec: run(hook), static: "gh-push", staticFork: `{"agent":"y"}`,
			overlay: `{"enabled":true,"delivery":"spawn","agent":"a","auth":{"signing_secret_env":"LOOMCYCLE_WH_SECRET"}}`,
			other:   `{"enabled":true,"delivery":"spawn","agent":"b","auth":{"signing_secret_env":"LOOMCYCLE_WH_SECRET"}}`,
			versions: func(n string) int {
				r, err := hook.Store.WebhookDefListByName(context.Background(), n)
				return count(len(r), err)
			},
			active: func(tenant, n string) bool {
				_, err := hook.Store.WebhookDefGetActive(context.Background(), tenant, n)
				return found(err)
			}},
		{name: "a2a_agent", noPromoteOp: true, base: peerCtx, exec: run(peer), static: "peer-jobs", staticFork: `{"expected_skills":[{"id":"other"}]}`,
			overlay: `{"agent_card_url":"https://peer.example.com/card.json"}`,
			other:   `{"agent_card_url":"https://other.example.com/card.json"}`,
			versions: func(n string) int {
				r, err := peer.Store.A2AAgentDefListByName(context.Background(), n)
				return count(len(r), err)
			},
			active: func(tenant, n string) bool {
				_, err := peer.Store.A2AAgentDefGetActive(context.Background(), tenant, n)
				return found(err)
			}},
		{name: "a2a_server_card", noPromoteOp: true, base: cardCtx, exec: run(card), static: "jobs-card", staticFork: `{"description":"d"}`,
			overlay: `{"name":"c","exposed_agents":[{"agent_name":"a"}]}`,
			other:   `{"name":"c","exposed_agents":[{"agent_name":"b"}]}`,
			versions: func(n string) int {
				r, err := card.Store.A2AServerCardDefListByName(context.Background(), n)
				return count(len(r), err)
			},
			active: func(tenant, n string) bool {
				_, err := card.Store.A2AServerCardDefGetActive(context.Background(), tenant, n)
				return found(err)
			}},
		{name: "memory_backend", noPromoteOp: true, base: backendToolCtx, exec: run(backendTool), static: "primary", staticFork: `{"config":{"api_version":"v2"}}`,
			overlay: `{"kind":"inprocess"}`,
			other:   `{"kind":"inprocess","config":{"timeout_ms":5}}`,
			versions: func(n string) int {
				r, err := backendTool.Store.MemoryBackendDefListByName(context.Background(), n)
				return count(len(r), err)
			},
			active: func(tenant, n string) bool {
				_, err := backendTool.Store.MemoryBackendDefGetActive(context.Background(), tenant, n)
				return found(err)
			}},
		{name: "document_source", noPromoteOp: true, base: sourceToolCtx, exec: run(sourceTool), static: "primary", staticFork: `{"config":{"api_version":"v2"}}`,
			overlay: `{"kind":"git","config":{"base_url":"https://git.example.com/acme/docs.git"}}`,
			other:   `{"kind":"git","config":{"base_url":"https://git.example.com/acme/other.git"}}`,
			versions: func(n string) int {
				r, err := sourceTool.Store.DocumentSourceDefListByName(context.Background(), n)
				return count(len(r), err)
			},
			active: func(tenant, n string) bool {
				_, err := sourceTool.Store.DocumentSourceDefGetActive(context.Background(), tenant, n)
				return found(err)
			}},
	}
}

// TestDefHolder_AMemberForkOfAYamlNameLeavesTheOperatorsDefinitionInService: a
// fork of a name the yaml defines first writes the yaml entry as the parent
// version. That used to become the tenant's active version, promoted by the
// forking member, who then held the operator's name. Without promote nothing
// becomes active; with it, a member's or a run's fork is refused before any
// version is written.
func TestDefHolder_AMemberForkOfAYamlNameLeavesTheOperatorsDefinitionInService(t *testing.T) {
	member := []string{auth.ScopeRunsCreate}
	for _, f := range triggerGuardPathFamilies(t) {
		t.Run(f.name, func(t *testing.T) {
			dev := signIn(f.base, tools.TierMember, "dev", member)
			callers := map[string]context.Context{"a member": dev, "a member's run": tools.WithRunID(signIn(f.base, tools.TierRun, "dev", member), "r_dev")}
			fork := func(promote string) string {
				return `{"op":"fork","name":"` + f.static + `","promote":` + promote + `,"overlay":` + f.staticFork + `}`
			}
			noneActive := func(when string) {
				t.Helper()
				for _, tenant := range []string{"acme", ""} {
					if f.active(tenant, f.static) {
						t.Errorf("%s: tenant %q has an active version of the operator's yaml name", when, tenant)
					}
				}
			}
			refused := func(when string) {
				t.Helper()
				for who, ctx := range callers {
					before := f.versions(f.static)
					if _, text, no := f.exec(ctx, fork("true")); !no || !strings.Contains(text, "held by an operator") {
						t.Errorf("%s, %s's fork with promote: refused=%v %s", when, who, no, text)
					}
					if after := f.versions(f.static); after != before {
						t.Errorf("%s, %s's refused fork wrote a version (%d to %d)", when, who, before, after)
					}
				}
				noneActive(when)
			}
			refused("before any version")
			for who, ctx := range callers {
				if _, text, no := f.exec(ctx, fork("false")); no {
					t.Fatalf("%s's fork without promote: %s", who, text)
				}
			}
			noneActive("after a fork without promote")
			refused("after a fork without promote")

			ops := signIn(f.base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})
			if _, text, no := f.exec(ops, fork("true")); no {
				t.Errorf("the operator's fork of its own yaml name: %s", text)
			}
			if !f.active("acme", f.static) {
				t.Error("the operator's fork is not active")
			}
		})
	}
}

// TestDefHolder_WhatTheBootSeedsIsHeldByNobodyNotByARun: the boot and the
// config reload write the yaml's schedules and webhooks with no caller tier on
// ctx, which reads as a run. A version recorded as promoted by a run is one a
// later run may replace, once the yaml entry is gone.
func TestDefHolder_WhatTheBootSeedsIsHeldByNobodyNotByARun(t *testing.T) {
	sched, _, done := scheduleDefFixture(t)
	t.Cleanup(done)
	if n, err := sched.BootstrapStaticSchedules(context.Background()); err != nil || n != 1 {
		t.Fatalf("seeded %d schedules: %v", n, err)
	}
	s, err := sched.Store.ScheduleDefGetActive(context.Background(), "", "job-search-template")
	must(t, err)
	hook, _, done := webhookDefFixture(t)
	t.Cleanup(done)
	if n, err := hook.BootstrapStaticWebhooks(context.Background()); err != nil || n != 1 {
		t.Fatalf("seeded %d webhooks: %v", n, err)
	}
	w, err := hook.Store.WebhookDefGetActive(context.Background(), "", "gh-push")
	must(t, err)
	for what, p := range map[string]*store.DefPromoter{"schedule": s.ActivePromoter, "webhook": w.ActivePromoter} {
		if p == nil || p.Class != store.DefPromoterNobody {
			t.Errorf("the seeded %s's promoter is %+v, want class %q", what, p, store.DefPromoterNobody)
		}
	}
}

// TestDefHolder_AfterTheUpgradeAnAuthorKeepsItsOwnScheduleAndWebhook: one
// active before the promoter was recorded is held by its stored author. The
// member who wrote it still changes and retires it, a colleague does not, a
// tenant operator does; an operator's, or one with no stored author, is the
// operator's alone. Run on a database upgraded from before the record.
func TestDefHolder_AfterTheUpgradeAnAuthorKeepsItsOwnScheduleAndWebhook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.db")
	st, err := teststore.SQLite(t, path)
	must(t, err)
	must(t, st.Close())
	raw, err := sql.Open("sqlite", path)
	must(t, err)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := raw.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	authors := map[string]string{
		"dev-wrote":     `,"acl_owner":{"tenant_id":"acme","subject":"dev","token_def_id":"def_dev_1","class":"member"}`,
		"ops-wrote":     `,"acl_owner":{"tenant_id":"acme","subject":"ops","token_def_id":"def_ops_1","class":"tenant"}`,
		"nobody-stored": ``,
	}
	bodies := map[string]string{
		"schedule_def": `{"agent":"job-search-batch","schedule":"0 6 * * *","tenant_id":"acme","user_id":"dev"`,
		"webhook_def":  `{"enabled":true,"delivery":"spawn","agent":"a","tenant_id":"acme","auth":{"kind":"hmac","signing_secret_env":"LOOMCYCLE_WH_SECRET"}`,
	}
	for fam, body := range bodies {
		exec(`ALTER TABLE ` + fam + `_active DROP COLUMN promoter_subject`)
		exec(`ALTER TABLE ` + fam + `_active DROP COLUMN promoter_class`)
		for name, owner := range authors {
			exec(`INSERT INTO `+fam+`s(def_id, name, version, definition, created_at, tenant_id) VALUES (?, ?, 1, ?, 1, 'acme')`, fam+name, name, body+owner+`}`)
			exec(`INSERT INTO `+fam+`_active(name, def_id, promoted_at, tenant_id) VALUES (?, ?, 1, 'acme')`, name, fam+name)
		}
	}
	must(t, raw.Close())
	st, err = teststore.SQLite(t, path)
	must(t, err)
	t.Cleanup(func() { _ = st.Close() })

	sched, schedCtx, done := scheduleDefFixture(t)
	t.Cleanup(done)
	hook, hookCtx, done := webhookDefFixture(t)
	t.Cleanup(done)
	sched.Store, hook.Store = st, st
	for fam, f := range map[string]struct {
		tool tools.Tool
		base context.Context
	}{"schedule_def": {sched, schedCtx}, "webhook_def": {hook, hookCtx}} {
		member := []string{auth.ScopeRunsCreate}
		dev := signIn(f.base, tools.TierMember, "dev", member)
		carol := signIn(f.base, tools.TierMember, "carol", member)
		ops := signIn(f.base, tools.TierOperatorPlane, "ops2", []string{auth.ScopeTenant})
		try := func(ctx context.Context, input string) (string, bool) {
			t.Helper()
			res, err := f.tool.Execute(ctx, json.RawMessage(input))
			must(t, err)
			return res.Text, !res.IsError
		}
		retire := func(name, to string) string {
			return `{"op":"retire","def_id":"` + fam + name + `","retired":` + to + `}`
		}
		fork := func(name string) string { return `{"op":"fork","name":"` + name + `","overlay":{}}` }
		refused := func(who string, ctx context.Context, name, holder string) {
			t.Helper()
			for _, input := range []string{retire(name, "true"), fork(name)} {
				if text, ok := try(ctx, input); ok || !strings.Contains(text, "held by "+holder) {
					t.Errorf("%s: %s over %s: ok=%v %s, want it held by %s", fam, who, name, ok, text, holder)
				}
			}
		}
		allowed := func(who string, ctx context.Context, name string) {
			t.Helper()
			for _, input := range []string{retire(name, "true"), retire(name, "false"), fork(name)} {
				if text, ok := try(ctx, input); !ok {
					t.Errorf("%s: %s refused %s: %s", fam, who, input, text)
				}
			}
		}
		refused("a colleague", carol, "dev-wrote", "another member")
		refused("the author's run", tools.WithRunID(signIn(f.base, tools.TierRun, "dev", member), "r_dev"), "dev-wrote", "a member")
		refused("a member", dev, "ops-wrote", "an operator")
		refused("a member", dev, "nobody-stored", "an unknown holder")
		allowed("the author", dev, "dev-wrote")
		for name := range authors {
			allowed("a tenant operator", ops, name)
		}
	}
}
