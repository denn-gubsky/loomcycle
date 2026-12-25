package http

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// A run a webhook starts as its user (act_as_user) is bound by that user's
// access rules and by the webhook author's: neither can widen the other, live
// or after a resume. The member dev of the fixture is bound to a list that
// withholds Bash; eve is bound to none.

func (e *aclResumeEnv) addUser(t *testing.T, subject, access, status string) {
	t.Helper()
	if err := e.st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: subject, AccessMode: access, Status: status}); err != nil {
		t.Fatal(err)
	}
}

func (e *aclResumeEnv) webhookCtx() context.Context {
	return authz.WithTransport(context.Background(), "webhook")
}

func (e *aclResumeEnv) runAs(user string, owner *authz.SubjectRef) error {
	in := runner.RunInput{
		Agent: "worker", AgentID: "a_acts", TenantID: "acme", UserID: user, ACLOwner: owner,
		ActsAsUser: &runner.ActsAsUser{Trigger: "webhook:w", DefID: "whd_1"},
		Segments:   []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
	}
	return e.srv.RunOnce(e.webhookCtx(), in, runner.RunCallbacks{})
}

var ownerRef = map[string]*authz.SubjectRef{
	"dev": {TenantID: "acme", Subject: "dev", Class: "member"},
	"eve": {TenantID: "acme", Subject: "eve", Class: "member"},
}

func TestActsAsUser_TheRunIsHeldToTheUsersAndTheAuthorsRules(t *testing.T) {
	for name, tc := range map[string]struct {
		user  string
		owner *authz.SubjectRef
		held  bool // Bash is withheld
	}{
		"the user's rules, operator yaml":     {"dev", nil, true},
		"the user's rules, a free author":     {"dev", ownerRef["eve"], true},
		"the author's rules, a free user":     {"eve", ownerRef["dev"], true},
		"neither is limited":                  {"eve", nil, false},
		"the author acts as the author alone": {"dev", ownerRef["dev"], true},
	} {
		t.Run(name, func(t *testing.T) {
			e := aclResumeFixture(t, true, map[string][][]providers.Event{
				"worker": {probeTurn("tu_live"), endTurn(), probeTurn("tu_resumed"), endTurn()},
			})
			e.addUser(t, "dev", "tenant", "active")
			e.addUser(t, "eve", "tenant", "active")
			if err := e.runAs(tc.user, tc.owner); err != nil {
				t.Fatal(err)
			}
			run, err := e.st.GetRunByAgentID(context.Background(), "a_acts")
			if err != nil {
				t.Fatal(err)
			}
			if run.CredentialsNoUserScope || run.UserID != tc.user {
				t.Errorf("the run does not act as its user: user %q, no user scope %v", run.UserID, run.CredentialsNoUserScope)
			}
			if !slices.ContainsFunc(e.audit.events, func(ev audit.Event) bool {
				return ev.Action == "trigger_acts_as_user" && ev.TargetSubject == tc.user && ev.TargetName == "webhook:w" && ev.TargetDefID == "whd_1" && ev.AclRunID == run.ID
			}) {
				t.Errorf("no audit record of the run: %+v", e.audit.events)
			}
			parkForResume(t, e.srv, run.ID)
			resumeOne(t, e.srv)
			for i, p := range e.waitProbes(t, 2) {
				got := aclNarrowingOf(p)
				if got.ACLSubject != "acme/"+tc.user || slices.Contains(got.Tools, "Bash") == tc.held {
					t.Errorf("probe %d (0 live, 1 resumed): %+v, want the rules of %s and Bash withheld: %v", i, got, tc.user, tc.held)
				}
			}
		})
	}
}

// A run that follows rules live follows the author's too, and reads an
// unchanged pair as unchanged.
func TestActsAsUser_LiveRulesFollowBothSubjects(t *testing.T) {
	e := aclResumeFixtureIn(t, authz.ModeEnforce, false, nil)
	ctx := authz.WithMode(context.Background(), authz.ModeEnforce)
	start, err := authz.ResolveHeld(ctx, e.srv.aclResolver.ResolveSubject, ownerRef["eve"].AsSubject(), []authz.SubjectRef{*ownerRef["dev"]})
	if err != nil {
		t.Fatal(err)
	}
	if e.srv.liveACLFor(start) == nil {
		t.Fatal("the run has no live view")
	}
	read := e.srv.liveHeld(start.HeldTo())
	first, err := read(ctx, start.Subject)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := read(ctx, start.Subject); err != nil || again != first {
		t.Errorf("an unchanged reading is a new set (%v)", err)
	}
	bash := authz.Surface{Action: "invoke", Type: "tool", Name: "Bash"}
	if !authz.EvaluateSurface(ctx, first, bash, true).Allowed {
		t.Fatal("fixture: Bash is refused before the author is bound")
	}
	bindACL(t, e.st, "dev-limits")
	if now, err := read(ctx, start.Subject); err != nil || authz.EvaluateSurface(ctx, now, bash, true).Allowed {
		t.Errorf("a deny bound to the author does not reach the live reading (%v)", err)
	}
}

func TestActsAsUser_AUserWhoIsNotActiveStartsNothing(t *testing.T) {
	e := aclResumeFixture(t, false, map[string][][]providers.Event{"worker": {endTurn()}})
	e.addUser(t, "gone", "tenant", "disabled")
	for _, user := range []string{"gone", "nobody", ""} {
		if err := e.runAs(user, nil); !errors.Is(err, runner.ErrAgentNotAllowed) {
			t.Errorf("user %q: %v, want ErrAgentNotAllowed", user, err)
		}
	}
	if n := e.prov.callsOf("worker"); n != 0 {
		t.Errorf("a refused run made %d model call(s)", n)
	}
}

// An isolated user's run is isolated, whoever wrote the webhook.
func TestActsAsUser_AnIsolatedUsersRunIsIsolated(t *testing.T) {
	e := aclResumeFixture(t, false, map[string][][]providers.Event{"worker": {endTurn()}})
	e.addUser(t, "iso", "isolated", "active")
	if err := e.runAs("iso", ownerRef["dev"]); err != nil {
		t.Fatal(err)
	}
	if run, err := e.st.GetRunByAgentID(context.Background(), "a_acts"); err != nil || !run.Isolated {
		t.Errorf("isolated = %v (%v), want true", run.Isolated, err)
	}
}

// Each member of a walk that acts as its user is bound by both sets, and keeps
// both for its own resume.
func TestActsAsUser_AWalksMembersAreHeldToBothRules(t *testing.T) {
	e := aclResumeFixture(t, true, map[string][][]providers.Event{"worker": {probeTurn("tu_w"), endTurn()}})
	e.withProbeTeam(t)
	e.addUser(t, "eve", "tenant", "active")
	walkID, err := e.srv.StartTeamWalk(e.webhookCtx(), runner.TeamWalkInput{Team: "probe-team", TenantID: "acme", UserID: "eve",
		ACLOwner: ownerRef["dev"], ActsAsUser: &runner.ActsAsUser{Trigger: "webhook:w"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := aclNarrowingOf(e.waitProbes(t, 1)[0]); got.ACLSubject != "acme/eve" || slices.Contains(got.Tools, "Bash") {
		t.Errorf("the member: %+v, want eve's run without Bash", got)
	}
	member := e.memberOf(t, walkID)
	rec, ok := decodeRunConfig(member.RunConfig)
	if !ok || member.CredentialsNoUserScope || rec.ACLOrigin == nil || rec.ACLOrigin.Subject != "eve" || len(rec.ACLOrigin.HeldTo) != 1 || !rec.ACLOrigin.HeldTo[0].Same(*ownerRef["dev"]) {
		b, _ := json.Marshal(rec.ACLOrigin)
		t.Errorf("the member's record: %s, no user scope %v", b, member.CredentialsNoUserScope)
	}
}

// What a run that acts as its user leaves behind to start runs later (a
// schedule, a webhook, a team subscription, a parked surface) is held to the
// webhook author's rules as the run was, live and after a resume.
func TestActsAsUser_WhatItsRunLeavesBehindIsHeldToBothRules(t *testing.T) {
	type env = *aclResumeEnv
	refire := func(e env, owner *authz.SubjectRef) runner.RunInput {
		b, _ := json.Marshal(owner) // as a definition stores it
		var stored *authz.SubjectRef
		_ = json.Unmarshal(b, &stored)
		return runner.RunInput{Agent: "worker", TenantID: "acme", UserID: "eve", ACLOwner: stored,
			Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}}}
	}
	for name, fire := range map[string]func(*testing.T, env, context.Context) string{
		"a trigger's run": func(t *testing.T, e env, author context.Context) string {
			in := refire(e, tools.AuthorACLOwner(author))
			in.AgentID = "a_later"
			if err := e.srv.RunOnce(authz.WithTransport(context.Background(), "schedule"), in, runner.RunCallbacks{}); err != nil {
				t.Fatal(err)
			}
			run, err := e.st.GetRunByAgentID(context.Background(), "a_later")
			if err != nil {
				t.Fatal(err)
			}
			return run.ID
		},
		"a surface's start": func(t *testing.T, e env, author context.Context) string {
			b, _ := json.Marshal(tools.SurfaceStarter(author, false))
			var st store.WorkspaceSurfaceStarter
			_ = json.Unmarshal(b, &st)
			in := refire(e, surfaceStartInput(lifecycle.SurfaceStart{Agent: "worker", TenantID: "acme", UserID: "eve", Starter: st}).ACLOwner)
			in.AgentID = "a_later"
			if err := e.srv.RunOnce(context.Background(), in, runner.RunCallbacks{}); err != nil {
				t.Fatal(err)
			}
			run, err := e.st.GetRunByAgentID(context.Background(), "a_later")
			if err != nil {
				t.Fatal(err)
			}
			return run.ID
		},
		"a team walk's member": func(t *testing.T, e env, author context.Context) string {
			e.withProbeTeam(t)
			walk, err := e.srv.StartTeamWalk(e.webhookCtx(), runner.TeamWalkInput{Team: "probe-team", TenantID: "acme", UserID: "eve", ACLOwner: tools.AuthorACLOwner(author)})
			if err != nil {
				t.Fatal(err)
			}
			e.waitProbes(t, 1)
			return e.memberOf(t, walk).ID
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := aclResumeFixture(t, true, map[string][][]providers.Event{"worker": {probeTurn("tu_live"), endTurn(), probeTurn("tu_resumed"), endTurn()}})
			e.addUser(t, "eve", "tenant", "active")
			eff, err := authz.ResolveHeld(context.Background(), e.srv.aclResolver.ResolveSubject, ownerRef["eve"].AsSubject(), []authz.SubjectRef{*ownerRef["dev"]})
			if err != nil {
				t.Fatal(err)
			}
			id := fire(t, e, tools.UpdateRunPolicy(context.Background(), func(p *tools.RunPolicy) { p.ACL = eff }))
			got := aclNarrowingOf(e.waitProbes(t, 1)[0])
			if got.ACLSubject != "acme/eve" || slices.Contains(got.Tools, "Bash") {
				t.Errorf("the later run: %+v, want eve's without Bash", got)
			}
			run, err := e.st.GetRun(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			rec, ok := decodeRunConfig(run.RunConfig)
			if !ok || rec.ACLOrigin == nil || len(rec.ACLOrigin.HeldTo) != 1 || !rec.ACLOrigin.HeldTo[0].Same(*ownerRef["dev"]) {
				t.Errorf("the later run's own record does not name dev: %+v", rec.ACLOrigin)
			}
		})
	}
}

// A webhook such a run wrote, set to act as a third user, is held to its
// author and to whom the author is held.
func TestTriggerOrigin_KeepsWhomTheOwnerIsHeldTo(t *testing.T) {
	owner := *ownerRef["eve"]
	owner.HeldTo = []authz.SubjectRef{*ownerRef["dev"]}
	third := &authz.SubjectRef{TenantID: "acme", Subject: "zoe", Class: "member"}
	for name, tc := range map[string]struct {
		acting *authz.SubjectRef
		who    string
		held   []string
	}{
		"as its owner":          {nil, "eve", []string{"dev"}},
		"acting as the owner":   {ownerRef["eve"], "eve", []string{"dev"}},
		"acting as another one": {third, "zoe", []string{"eve", "dev"}},
	} {
		o := triggerOrigin(context.Background(), &owner, tc.acting)
		var held []string
		for _, h := range o.HeldTo {
			held = append(held, h.Subject)
		}
		if o.Subject != tc.who || !slices.Equal(held, tc.held) {
			t.Errorf("%s: %s held to %v, want %s held to %v", name, o.Subject, held, tc.who, tc.held)
		}
	}
}
