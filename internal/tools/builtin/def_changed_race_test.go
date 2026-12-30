package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// changesAfterRead makes a change by somebody else right after the at-th read
// of what a name holds now. Both guards decide on such reads before the write,
// so trying every read in turn covers every point between them.
type changesAfterRead struct {
	store.Store
	at, reads int
	change    func()
}

func (s *changesAfterRead) read() {
	s.reads++
	if s.reads == s.at {
		s.change()
	}
}

func (s *changesAfterRead) fired() bool { return s.reads >= s.at }

func (s *changesAfterRead) AgentDefGetActive(ctx context.Context, tenantID, name string) (store.AgentDefRow, error) {
	row, err := s.Store.AgentDefGetActive(ctx, tenantID, name)
	s.read()
	return row, err
}

func (s *changesAfterRead) TeamDefGetActive(ctx context.Context, tenantID, name string) (store.TeamDefRow, error) {
	row, err := s.Store.TeamDefGetActive(ctx, tenantID, name)
	s.read()
	return row, err
}

func (s *changesAfterRead) HookDefGetActive(ctx context.Context, tenantID, name string) (store.HookDefRow, error) {
	row, err := s.Store.HookDefGetActive(ctx, tenantID, name)
	s.read()
	return row, err
}

func (s *changesAfterRead) DynamicAgentGet(ctx context.Context, tenantID, name string) (store.DynamicAgent, error) {
	row, err := s.Store.DynamicAgentGet(ctx, tenantID, name)
	s.read()
	return row, err
}

func (f *codeAuthorFix) use(st store.Store) {
	f.agents.Store, f.teams.Store, f.hooks.Store = st, st, st
}

// nowActive is what the tenant's pointer of a name says.
type nowActive struct {
	defID   string // "" = no active version
	retired bool
}

// operatorWrites are an operator's writes to one family, made on the store.
type operatorWrites struct {
	active  func(t *testing.T, f *codeAuthorFix) nowActive
	promote func(t *testing.T, f *codeAuthorFix, defID string)
	// add stores a version defID with from's definition.
	add    func(t *testing.T, f *codeAuthorFix, from, defID string)
	retire func(t *testing.T, f *codeAuthorFix, defID string)
}

func operatorWritesOf(t *testing.T, family string) operatorWrites {
	t.Helper()
	ctx := context.Background()
	by := store.DefPromoter{Class: store.DefPromoterOperator, Subject: &authz.SubjectRef{TenantID: "acme", Subject: "ops", Class: "operator"}}
	active := func(t *testing.T, id string, retired bool, err error) nowActive {
		t.Helper()
		if isNotFound(err) {
			return nowActive{}
		}
		must(t, err)
		return nowActive{defID: id, retired: retired}
	}
	switch family {
	case "agent":
		return operatorWrites{
			active: func(t *testing.T, f *codeAuthorFix) nowActive {
				r, err := f.st.AgentDefGetActive(ctx, "acme", "coded")
				return active(t, r.DefID, r.Retired, err)
			},
			promote: func(t *testing.T, f *codeAuthorFix, id string) {
				must(t, f.st.AgentDefSetActive(ctx, "acme", "coded", id, "", by))
			},
			add: func(t *testing.T, f *codeAuthorFix, from, id string) {
				r, err := f.st.AgentDefGet(ctx, from)
				must(t, err)
				_, err = f.st.AgentDefCreate(ctx, store.AgentDefRow{DefID: id, TenantID: "acme", Name: "coded", Definition: r.Definition, OperatorAuthored: true})
				must(t, err)
			},
			retire: func(t *testing.T, f *codeAuthorFix, id string) { must(t, f.st.AgentDefSetRetired(ctx, id, true)) },
		}
	case "team":
		return operatorWrites{
			active: func(t *testing.T, f *codeAuthorFix) nowActive {
				r, err := f.st.TeamDefGetActive(ctx, "acme", "coded")
				return active(t, r.DefID, r.Retired, err)
			},
			promote: func(t *testing.T, f *codeAuthorFix, id string) {
				must(t, f.st.TeamDefSetActive(ctx, "acme", "coded", id, "", store.TeamDefPromoter{ACLOwner: by.Subject, Class: by.Class}))
			},
			add: func(t *testing.T, f *codeAuthorFix, from, id string) {
				r, err := f.st.TeamDefGet(ctx, from)
				must(t, err)
				_, err = f.st.TeamDefCreate(ctx, store.TeamDefRow{DefID: id, TenantID: "acme", Name: "coded", Definition: r.Definition})
				must(t, err)
			},
			retire: func(t *testing.T, f *codeAuthorFix, id string) { must(t, f.st.TeamDefSetRetired(ctx, id, true)) },
		}
	case "hook":
		return operatorWrites{
			active: func(t *testing.T, f *codeAuthorFix) nowActive {
				r, err := f.st.HookDefGetActive(ctx, "acme", "coded")
				return active(t, r.DefID, r.Retired, err)
			},
			promote: func(t *testing.T, f *codeAuthorFix, id string) {
				must(t, f.st.HookDefSetActive(ctx, "acme", "coded", id, "", by))
			},
			add: func(t *testing.T, f *codeAuthorFix, from, id string) {
				r, err := f.st.HookDefGet(ctx, from)
				must(t, err)
				_, err = f.st.HookDefCreate(ctx, store.HookDefRow{DefID: id, TenantID: "acme", Name: "coded", Definition: r.Definition})
				must(t, err)
			},
			retire: func(t *testing.T, f *codeAuthorFix, id string) { must(t, f.st.HookDefSetRetired(ctx, id, true)) },
		}
	}
	t.Fatalf("no operator writes for family %q", family)
	return operatorWrites{}
}

// raceCase is one call of a member that both guards admit on what they read,
// and the operator's change that lands before the call's write.
type raceCase struct {
	what     string
	families []string // nil: all
	// in is the call; v1 is the member's active version, v2 a later one of its
	// own that is not active.
	in     func(fam codeFamily, t *testing.T, v1, v2 string) map[string]any
	change func(t *testing.T, f *codeAuthorFix, op operatorWrites, v1, v2 string)
	// want is what the operator's change left, which must stand.
	want func(fam codeFamily, v1, v2 string) nowActive
	// alone is what the call leaves with no change in between. "new" stands for
	// the version the call made.
	alone func(fam codeFamily, v1, v2 string) nowActive
}

func (c raceCase) covers(family string) bool {
	if c.families == nil {
		return true
	}
	for _, f := range c.families {
		if f == family {
			return true
		}
	}
	return false
}

// runRace makes the call once per read it does, with the operator's change
// after that read, and once more with no change at all.
func runRace(t *testing.T, fam codeFamily, c raceCase, setting codeauthor.Value) {
	op := operatorWritesOf(t, fam.name)
	member := callerMember.ctx(t, authz.ModeCompat, false)
	told := false
	for at := 1; ; at++ {
		if at > 200 {
			t.Fatal("the call never stops reading")
		}
		f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Member})
		tool := fam.tool(f)
		v1, _ := mustCall(t, tool, member, map[string]any{"op": "create", "name": "coded", "overlay": fam.overlay(t, codeOne), "promote": true})["def_id"].(string)
		v2, _ := mustCall(t, tool, member, map[string]any{"op": "fork", "name": "coded", "overlay": fam.field, "promote": false})["def_id"].(string)
		if v1 == "" || v2 == "" || op.active(t, f).defID != v1 {
			t.Fatalf("setup: v1 %q, v2 %q, active %+v", v1, v2, op.active(t, f))
		}
		f.allow(setting)
		st := &changesAfterRead{Store: f.st, at: at, change: func() { c.change(t, f, op, v1, v2) }}
		f.use(st)
		res := callTool(t, tool, member, c.in(fam, t, v1, v2))
		got := op.active(t, f)
		if !st.fired() {
			// Uncontended: the call does what it did before.
			if res.IsError {
				t.Errorf("with no change in between: %s", res.Text)
			}
			want := c.alone(fam, v1, v2)
			if want.defID == "new" {
				want.defID, _ = decodeResult(t, res.Text)["def_id"].(string)
			}
			if got != want {
				t.Errorf("with no change in between the active version is %+v, want %+v", got, want)
			}
			break
		}
		if want := c.want(fam, v1, v2); got != want {
			t.Errorf("change after read %d: the active version is %+v, want what the operator left, %+v (the call answered: %s)", at, got, want, res.Text)
		}
		if res.IsError && res.Error != nil && res.Error.Category == tools.CategoryTransient && res.Error.Retryable {
			told = true
		}
	}
	if !told {
		t.Error("no refusal says the definition changed and the call can be made again")
	}
}

func raceFamilies(t *testing.T, cases []raceCase, setting codeauthor.Value) {
	for _, fam := range codeFamilies() {
		for _, c := range cases {
			if c.covers(fam.name) {
				t.Run(fam.name+"/"+c.what, func(t *testing.T) { runRace(t, fam, c, setting) })
			}
		}
	}
}

func madeNew(codeFamily, string, string) nowActive      { return nowActive{defID: "new"} }
func firstOne(_ codeFamily, v1, _ string) nowActive     { return nowActive{defID: v1} }
func secondOne(_ codeFamily, _, v2 string) nowActive    { return nowActive{defID: v2} }
func nothingActive(_ codeFamily, _, _ string) nowActive { return nowActive{} }
func operatorsOne(_ codeFamily, _, _ string) nowActive  { return nowActive{defID: "ops"} }
func retiredFirst(f codeFamily, v1, _ string) nowActive { // retiring an agent's version clears its pointer
	if f.name == "agent" {
		return nowActive{}
	}
	return nowActive{defID: v1, retired: true}
}

// A member saves the code in force again while the operator retires it. The
// save was admitted because the code was in force; it must not put it back.
func TestCodeAuthoring_SavingRetiredCodeAgainDoesNotRestoreIt(t *testing.T) {
	retire := func(t *testing.T, f *codeAuthorFix, op operatorWrites, v1, _ string) { op.retire(t, f, v1) }
	raceFamilies(t, []raceCase{
		{what: "create", change: retire, want: retiredFirst, alone: madeNew,
			in: func(fam codeFamily, t *testing.T, _, _ string) map[string]any {
				return map[string]any{"op": "create", "name": "coded", "overlay": fam.other(t, codeOne), "promote": true}
			}},
		{what: "the same content again, retiring the others", families: []string{"agent"}, change: retire, want: retiredFirst, alone: firstOne,
			in: func(fam codeFamily, t *testing.T, _, _ string) map[string]any {
				return map[string]any{"op": "create", "name": "coded", "overlay": fam.overlay(t, codeOne), "retire_others": true}
			}},
		{what: "fork", change: retire, want: retiredFirst, alone: madeNew,
			in: func(fam codeFamily, t *testing.T, v1, _ string) map[string]any {
				return map[string]any{"op": "fork", "name": "coded", "parent_def_id": v1, "overlay": fam.field, "promote": true}
			}},
		{what: "promote", change: retire, want: retiredFirst, alone: secondOne,
			in: func(_ codeFamily, _ *testing.T, _, v2 string) map[string]any {
				return map[string]any{"op": "promote", "def_id": v2}
			}},
		{what: "promote, retiring the others", families: []string{"agent"}, change: retire, want: retiredFirst, alone: secondOne,
			in: func(_ codeFamily, _ *testing.T, _, v2 string) map[string]any {
				return map[string]any{"op": "promote", "def_id": v2, "retire_others": true}
			}},
		// Un-retiring a version that is live already changes nothing, until the
		// operator retires it.
		{what: "un-retire", families: []string{"team", "hook"}, change: retire, want: retiredFirst, alone: firstOne,
			in: func(_ codeFamily, _ *testing.T, v1, _ string) map[string]any {
				return map[string]any{"op": "retire", "def_id": v1, "retired": false}
			}},
	}, codeauthor.Admin)
}

// The code in force can be a registered agent's. Once the operator removed the
// registration, saving that code must not make it the name's active version.
func TestCodeAuthoring_SavingAnUnregisteredAgentsCodeDoesNotRestoreIt(t *testing.T) {
	ctx := context.Background()
	member := callerMember.ctx(t, authz.ModeCompat, false)
	body, err := json.Marshal(config.AgentDef{Provider: config.CodeJSProvider, Code: codeOne})
	must(t, err)
	for at := 1; ; at++ {
		f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Admin})
		made := time.Now()
		if ok, err := f.st.DynamicAgentPut(ctx, store.DynamicAgent{TenantID: "acme", Name: "coded", Definition: body, CreatedAt: made}, time.Time{}); err != nil || !ok {
			t.Fatalf("register: %v, %v", ok, err)
		}
		st := &changesAfterRead{Store: f.st, at: at, change: func() {
			if ok, err := f.st.DynamicAgentDelete(ctx, "acme", "coded", made); err != nil || !ok {
				t.Fatalf("unregister: %v, %v", ok, err)
			}
		}}
		f.use(st)
		res := callTool(t, f.agents, member, map[string]any{"op": "create", "name": "coded", "overlay": agentOverlay(codeOne)})
		if row, err := f.st.AgentDefGetActive(ctx, "acme", "coded"); !isNotFound(err) {
			t.Errorf("change after read %d: version %q is active (%v), want none (the call answered: %s)", at, row.DefID, err, res.Text)
		}
		if !st.fired() {
			if at < 3 {
				t.Fatalf("the call made %d reads: nothing was raced", st.reads)
			}
			return
		}
	}
}

// An operator takes over a name a member holds while the member's write is on
// its way. The guard passed on the earlier holder; the operator's version stays.
func TestMemberPromoteGuard_AnOperatorsPromoteInBetweenStands(t *testing.T) {
	takeOver := func(t *testing.T, f *codeAuthorFix, op operatorWrites, v1, _ string) {
		op.add(t, f, v1, "ops")
		op.promote(t, f, "ops")
	}
	promoteV2 := func(_ codeFamily, _ *testing.T, _, v2 string) map[string]any {
		return map[string]any{"op": "promote", "def_id": v2}
	}
	raceFamilies(t, []raceCase{
		{what: "create", change: takeOver, want: operatorsOne, alone: madeNew,
			in: func(fam codeFamily, t *testing.T, _, _ string) map[string]any {
				return map[string]any{"op": "create", "name": "coded", "overlay": fam.other(t, codeOne), "promote": true}
			}},
		{what: "fork", change: takeOver, want: operatorsOne, alone: madeNew,
			in: func(fam codeFamily, t *testing.T, v1, _ string) map[string]any {
				return map[string]any{"op": "fork", "name": "coded", "parent_def_id": v1, "overlay": fam.field, "promote": true}
			}},
		{what: "promote", change: takeOver, want: operatorsOne, alone: secondOne, in: promoteV2},
		// The version stays the same one; only its holder changes.
		{what: "promote, the operator takes the same version", want: firstOne, alone: secondOne, in: promoteV2,
			change: func(t *testing.T, f *codeAuthorFix, op operatorWrites, v1, _ string) { op.promote(t, f, v1) }},
		{what: "retire a version the operator makes active", want: secondOne, alone: firstOne,
			change: func(t *testing.T, f *codeAuthorFix, op operatorWrites, _, v2 string) { op.promote(t, f, v2) },
			in: func(_ codeFamily, _ *testing.T, _, v2 string) map[string]any {
				return map[string]any{"op": "retire", "def_id": v2, "retired": true}
			}},
		{what: "retire by name", families: []string{"agent"}, want: secondOne, alone: nothingActive,
			change: func(t *testing.T, f *codeAuthorFix, op operatorWrites, _, v2 string) { op.promote(t, f, v2) },
			in: func(codeFamily, *testing.T, string, string) map[string]any {
				return map[string]any{"op": "retire", "name": "coded"}
			}},
		{what: "delete", families: []string{"team", "hook"}, change: takeOver, want: operatorsOne, alone: nothingActive,
			in: func(codeFamily, *testing.T, string, string) map[string]any {
				return map[string]any{"op": "delete", "name": "coded"}
			}},
	}, codeauthor.Member)
}

// An operator's own save is judged by neither guard, so a change in between
// does not refuse it: the last write wins, as before.
func TestMemberPromoteGuard_AnOperatorsSaveIsNotHeldToWhatItSaw(t *testing.T) {
	for _, fam := range codeFamilies() {
		t.Run(fam.name, func(t *testing.T) {
			op := operatorWritesOf(t, fam.name)
			admin := callerAdmin.ctx(t, authz.ModeCompat, false)
			for at := 1; at <= 3; at++ {
				f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Admin})
				tool := fam.tool(f)
				v1, _ := mustCall(t, tool, admin, map[string]any{"op": "create", "name": "coded", "overlay": fam.overlay(t, codeOne), "promote": true})["def_id"].(string)
				f.use(&changesAfterRead{Store: f.st, at: at, change: func() { op.add(t, f, v1, "ops"); op.promote(t, f, "ops") }})
				out := mustCall(t, tool, admin, map[string]any{"op": "fork", "name": "coded", "parent_def_id": v1, "overlay": fam.field, "promote": true})
				if got := op.active(t, f); got.defID == "" || got.defID != fmt.Sprint(out["def_id"]) {
					t.Errorf("change after read %d: active %+v, want the operator's save %v", at, got, out["def_id"])
				}
			}
		})
	}
}
