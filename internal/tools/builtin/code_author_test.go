package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor/stored"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// fixedCodeAuthors is a policy with one value in effect.
type fixedCodeAuthors struct {
	value codeauthor.Value
	err   error
}

func (f fixedCodeAuthors) InEffect(context.Context) (codeauthor.Decision, error) {
	return codeauthor.Decide(f.value, codeauthor.Count{}), f.err
}

// anyCodeAuthor is for the fixtures whose subject is another gate: a caller
// that holds the grants may author code, as before RFC JF.
var anyCodeAuthor CodeAuthorPolicy = fixedCodeAuthors{value: codeauthor.Member}

const (
	codeOne = "function run(input) { return { final: 'one' }; }"
	codeTwo = "function run(input) { return { final: 'two' }; }"
	// codeBroken does not parse, so an answer that names a syntax error shows
	// the body reached the parser.
	codeBroken = "function run( {"
)

// codeAuthorFix is the three tools that store code over one store, for one tenant.
type codeAuthorFix struct {
	st       teststore.Store
	agents   *AgentDef
	teams    *TeamDef
	hooks    *HookDef
	compiled []string
}

func newCodeAuthorFix(t *testing.T, p CodeAuthorPolicy) *codeAuthorFix {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{config.CodeJSProvider: {}},
		Agents: map[string]config.AgentDef{
			"bundled": {Provider: config.CodeJSProvider, Code: codeOne, MaxIterations: 3},
		},
	}
	f := &codeAuthorFix{st: st}
	compile := func(_ context.Context, src string) error {
		f.compiled = append(f.compiled, src)
		if src == codeBroken {
			return errors.New("SyntaxError")
		}
		return nil
	}
	f.agents = &AgentDef{Store: st, Cfg: cfg, MaxDefinitionBytes: 131072, MaxDescriptionBytes: 8192, MaxCodeBytes: 262144, CodeAuthors: p, CompileCode: compile}
	f.teams = &TeamDef{Store: st, MaxDefinitionBytes: 1 << 20, MaxDescriptionBytes: 8192, Agents: f.agents}
	f.hooks = &HookDef{Store: st, Cfg: cfg, MaxDescriptionBytes: 8192, CodeAuthors: p, CompileCode: compile}
	return f
}

func (f *codeAuthorFix) allow(v codeauthor.Value) {
	f.agents.CodeAuthors, f.hooks.CodeAuthors = fixedCodeAuthors{value: v}, fixedCodeAuthors{value: v}
}

// codeCaller is who calls. A run is anybody's: what started it does not count.
type codeCaller string

const (
	callerAdmin    codeCaller = "admin"
	callerLegacy   codeCaller = "legacy token"
	callerOpen     codeCaller = "open mode"
	callerTenantOp codeCaller = "tenant operator"
	callerMember   codeCaller = "member"
	callerIsolated codeCaller = "isolated member"
)

func (c codeCaller) ctx(t *testing.T, mode authz.Mode, inRun bool, rules ...authz.Rule) context.Context {
	t.Helper()
	const tenant = "acme"
	ctx := authz.WithMode(context.Background(), mode)
	// The rules, and what a member of the tenant holds by default.
	rules = append(rules, authz.Baselines()[authz.BaselineMember].Rules...)
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: tenant, ID: "someone"},
		Bindings: []authz.Binding{{ACL: "all", SubjectKind: authz.SubjectTenant}},
		ACLs:     map[string]authz.ACLVersion{"all": {ACL: authz.ACL{Name: "all", Rules: rules}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	p := auth.Principal{TenantID: tenant, Subject: "someone", Effective: eff}
	tier := tools.TierMember
	switch c {
	case callerAdmin:
		p.Scopes, tier = []string{auth.ScopeAdmin}, tools.TierOperatorPlane
	case callerLegacy:
		p.Scopes, p.Legacy, tier = []string{auth.ScopeAdmin}, true, tools.TierOperatorPlane
	case callerTenantOp:
		p.Scopes, tier = []string{auth.ScopeTenant}, tools.TierOperatorPlane
	case callerIsolated:
		tier = tools.TierIsolated
	}
	if c == callerOpen {
		ctx, tier = tools.WithUnauthenticatedOperator(ctx), tools.TierOperatorPlane
	} else {
		ctx = auth.WithPrincipal(ctx, p)
	}
	if inRun {
		ctx, tier = tools.WithRunID(ctx, "r_author"), tools.TierRun
	}
	ctx = tools.WithCallerTier(ctx, tier)
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a_author", UserID: "someone", TenantID: tenant})
	ctx = tools.WithAgentName(ctx, "author")
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}, SelfName: "author"}
		rp.Skill = tools.SkillPolicyValue{Granted: true}
		rp.Tools = []string{"*"}
		// What an agent that leaves these unset gets, so the capability ceiling
		// has nothing to say to a run.
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"agent", "user"}}
		rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"agent", "user"}}
		rp.History = tools.HistoryPolicyValue{Scopes: []string{"self", "user"}}
		rp.Volumes = tools.VolumePolicyValue{Active: true, Bindings: []tools.VolumeBinding{{Name: "default"}}}
		rp.ACL = eff
	})
}

func (c codeCaller) operator() bool {
	return c == callerAdmin || c == callerLegacy || c == callerOpen
}

// mayAuthor is the rule of RFC JF 4.2 written out.
func (c codeCaller) mayAuthor(v codeauthor.Value, inRun bool) bool {
	switch {
	case inRun:
		return v == codeauthor.Member
	case c.operator():
		return true
	case c == callerTenantOp:
		return v != codeauthor.Admin
	case c == callerMember:
		return v == codeauthor.Member
	}
	return false
}

func callTool(t *testing.T, tool tools.Tool, ctx context.Context, in map[string]any) tools.Result {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tool.Execute(ctx, raw)
	if err != nil {
		t.Fatalf("%s %s: %v", tool.Name(), raw, err)
	}
	return res
}

func mustCall(t *testing.T, tool tools.Tool, ctx context.Context, in map[string]any) map[string]any {
	t.Helper()
	res := callTool(t, tool, ctx, in)
	if res.IsError {
		t.Fatalf("%s %v: %s", tool.Name(), in["op"], res.Text)
	}
	return decodeResult(t, res.Text)
}

// restricted reports a refusal carrying the code every transport reads.
func restricted(res tools.Result) bool {
	code, ok := tools.ACLRefusalCode(res.Text, res.Error)
	return res.IsError && ok && code == tools.CodeAuthoringRestricted
}

func agentOverlay(code string) map[string]any {
	return map[string]any{"provider": config.CodeJSProvider, "code_body": code}
}

func teamOverlay(t *testing.T, code string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(localTeam(`{"provider":"code-js","code_body":`+mustJSON(code)+`}`)), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func hookOverlay(code string) map[string]any {
	return map[string]any{"event": "pre", "body": map[string]any{"kind": "code-js", "code": code}}
}

// codeFamily is one definition family that holds code.
type codeFamily struct {
	name    string
	tool    func(*codeAuthorFix) tools.Tool
	overlay func(t *testing.T, code string) map[string]any
	// inRuns: an agent can hold the tool.
	inRuns bool
	// other is an overlay that changes a field beside the code.
	other func(t *testing.T, code string) map[string]any
	// field is such a change alone, as a fork sends one.
	field map[string]any
	class func(t *testing.T, f *codeAuthorFix, defID string) string
	count func(t *testing.T, f *codeAuthorFix, name string) int
}

func codeFamilies() []codeFamily {
	with := func(o map[string]any, k string, v any) map[string]any { o[k] = v; return o }
	return []codeFamily{
		{name: "agent", inRuns: true, field: map[string]any{"max_iterations": 8},
			tool:    func(f *codeAuthorFix) tools.Tool { return f.agents },
			overlay: func(_ *testing.T, c string) map[string]any { return agentOverlay(c) },
			other:   func(_ *testing.T, c string) map[string]any { return with(agentOverlay(c), "max_iterations", 7) },
			class: func(t *testing.T, f *codeAuthorFix, id string) string {
				row, err := f.st.AgentDefGet(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				return row.CodeAuthorClass
			},
			count: func(t *testing.T, f *codeAuthorFix, name string) int {
				rows, err := f.st.AgentDefListByName(context.Background(), name)
				if err != nil {
					t.Fatal(err)
				}
				return len(rows)
			}},
		{name: "team", inRuns: true, field: map[string]any{"max_iterations": 8},
			tool:    func(f *codeAuthorFix) tools.Tool { return f.teams },
			overlay: teamOverlay,
			other: func(t *testing.T, c string) map[string]any {
				return with(teamOverlay(t, c), "max_iterations", 7)
			},
			class: func(t *testing.T, f *codeAuthorFix, id string) string {
				row, err := f.st.TeamDefGet(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				return row.CodeAuthorClass
			},
			count: func(t *testing.T, f *codeAuthorFix, name string) int {
				rows, err := f.st.TeamDefListByName(context.Background(), name)
				if err != nil {
					t.Fatal(err)
				}
				return len(rows)
			}},
		{name: "hook", field: map[string]any{"timeout_ms": 800},
			tool:    func(f *codeAuthorFix) tools.Tool { return f.hooks },
			overlay: func(_ *testing.T, c string) map[string]any { return hookOverlay(c) },
			other:   func(_ *testing.T, c string) map[string]any { return with(hookOverlay(c), "timeout_ms", 700) },
			class: func(t *testing.T, f *codeAuthorFix, id string) string {
				row, err := f.st.HookDefGet(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				return row.CodeAuthorClass
			},
			count: func(t *testing.T, f *codeAuthorFix, name string) int {
				rows, err := f.st.HookDefListByName(context.Background(), name)
				if err != nil {
					t.Fatal(err)
				}
				return len(rows)
			}},
	}
}

// Who may store new code, per caller, setting, family and rollout mode, on or
// off a run (RFC JF 4.2). A refusal stores nothing.
func TestCodeAuthoring_OnlyAnAuthorStoresNewCode(t *testing.T) {
	callers := []codeCaller{callerAdmin, callerLegacy, callerOpen, callerTenantOp, callerMember, callerIsolated}
	for _, fam := range codeFamilies() {
		for _, mode := range []authz.Mode{authz.ModeCompat, authz.ModeShadow, authz.ModeEnforce} {
			for _, v := range []codeauthor.Value{codeauthor.Admin, codeauthor.Tenant, codeauthor.Member} {
				// One store for the callers of a cell, each with its own name.
				f := newCodeAuthorFix(t, fixedCodeAuthors{value: v})
				for i, caller := range callers {
					for _, inRun := range []bool{false, true} {
						if inRun && !fam.inRuns {
							continue
						}
						name := strings.Join([]string{fam.name, string(mode), string(v), string(caller)}, "/")
						def := fmt.Sprintf("coded%d", i)
						if inRun {
							name += "/in a run"
							def += "run"
						}
						t.Run(name, func(t *testing.T) {
							res := callTool(t, fam.tool(f), caller.ctx(t, mode, inRun),
								map[string]any{"op": "create", "name": def, "promote": false, "overlay": fam.overlay(t, codeOne)})
							if want := caller.mayAuthor(v, inRun); want != !res.IsError {
								t.Fatalf("admitted = %v, want %v: %s", !res.IsError, want, res.Text)
							}
							if !res.IsError {
								return
							}
							if !restricted(res) {
								t.Errorf("the refusal has another code: %s", res.Text)
							}
							if !strings.Contains(res.Text, codeauthor.EnvVar) {
								t.Errorf("the refusal does not name the setting: %s", res.Text)
							}
							if n := fam.count(t, f, def); n != 0 {
								t.Errorf("a refused write stored %d versions", n)
							}
						})
					}
				}
			}
		}
	}
}

// The body is judged before it is parsed: a refused one that does not parse is
// refused for its author, and never reaches the parser, a dry check included.
func TestCodeAuthoring_ARefusedBodyIsNeverParsed(t *testing.T) {
	for _, fam := range codeFamilies() {
		t.Run(fam.name, func(t *testing.T) {
			f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Admin})
			member := callerMember.ctx(t, authz.ModeCompat, false)
			ops := []string{"create"}
			if fam.name == "team" {
				ops = append(ops, "verify")
			}
			for _, op := range ops {
				res := callTool(t, fam.tool(f), member, map[string]any{"op": op, "name": "coded", "overlay": fam.overlay(t, codeBroken)})
				if op == "create" && !restricted(res) {
					t.Errorf("%s: %s", op, res.Text)
				}
				if !strings.Contains(res.Text, tools.CodeAuthoringRestricted) || strings.Contains(res.Text, "compile") || strings.Contains(res.Text, "SyntaxError") {
					t.Errorf("%s: the answer shows the body was parsed, or does not name the rule: %s", op, res.Text)
				}
			}
			if len(f.compiled) != 0 {
				t.Errorf("a refused body was compiled: %q", f.compiled)
			}
		})
	}
}

// The refusal names a team's agent, and the wider group when the setting
// admits one.
func TestCodeAuthoring_TheRefusalSaysWhoMayAndWhere(t *testing.T) {
	f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Tenant})
	member := callerMember.ctx(t, authz.ModeCompat, false)
	res := callTool(t, f.teams, member, map[string]any{"op": "create", "name": "sdlc", "overlay": teamOverlay(t, codeOne)})
	for _, want := range []string{"reviewer", "a tenant's operators"} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("the refusal should mention %q: %s", want, res.Text)
		}
	}
	var recorded []string
	ctx := tools.WithACLRecorder(member, func(_ context.Context, event string, s authz.Surface, _ authz.Decision) {
		recorded = append(recorded, event+" "+s.Type+":"+s.Name)
	})
	callTool(t, f.agents, ctx, map[string]any{"op": "create", "name": "coded", "overlay": agentOverlay(codeOne)})
	if !slices.Contains(recorded, "code_authoring_restricted def:agent/coded") {
		t.Errorf("the refusal was not recorded: %q", recorded)
	}
}

// Code in force asks for nothing, and what stores it, forks it or brings an
// older version back is judged by whether the code that runs changes (4.1).
func TestCodeAuthoring_CodeInForceAsksForNoAuthor(t *testing.T) {
	for _, fam := range codeFamilies() {
		t.Run(fam.name, func(t *testing.T) {
			f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Member})
			tool := fam.tool(f)
			member := callerMember.ctx(t, authz.ModeCompat, false)
			first := mustCall(t, tool, member, map[string]any{"op": "create", "name": "coded", "promote": true, "overlay": fam.overlay(t, codeOne)})
			second := mustCall(t, tool, member, map[string]any{"op": "fork", "name": "coded", "promote": true, "overlay": fam.overlay(t, codeTwo)})
			oldID, _ := first["def_id"].(string)
			nowID, _ := second["def_id"].(string)
			if oldID == "" || nowID == "" || fam.class(t, f, nowID) != store.CodeAuthorMember {
				t.Fatalf("setup: old %q, now %q", oldID, nowID)
			}
			if !slices.Contains(f.compiled, codeTwo) {
				t.Fatalf("an author's new code was not compiled (%q): the check below proves nothing", f.compiled)
			}
			f.allow(codeauthor.Admin)
			f.compiled = nil

			kept := mustCall(t, tool, member, map[string]any{"op": "fork", "name": "coded", "promote": true, "overlay": fam.other(t, codeTwo)})
			keptID, _ := kept["def_id"].(string)
			if got := fam.class(t, f, keptID); got != store.CodeAuthorMember {
				t.Errorf("a version keeping the code records the author %q, want the code's own", got)
			}
			if len(f.compiled) != 0 {
				t.Errorf("unchanged code was compiled for a caller who may not author: %q", f.compiled)
			}
			for what, in := range map[string]map[string]any{
				"a changed byte":             {"op": "fork", "name": "coded", "overlay": fam.overlay(t, codeTwo+" ")},
				"the same code, a new name":  {"op": "create", "name": "coded2", "overlay": fam.overlay(t, codeTwo)},
				"a fork of an older version": {"op": "fork", "name": "coded", "parent_def_id": oldID, "overlay": fam.field},
				"promoting an older version": {"op": "promote", "def_id": oldID},
			} {
				if res := callTool(t, tool, member, in); !restricted(res) {
					t.Errorf("%s: want the refusal, got %s", what, res.Text)
				}
			}
			// Retiring stays today's; bringing it back changes what runs only when
			// the code differs.
			operator := callerAdmin.ctx(t, authz.ModeCompat, false)
			mustCall(t, tool, operator, map[string]any{"op": "retire", "def_id": oldID, "retired": true})
			if res := callTool(t, tool, member, map[string]any{"op": "retire", "def_id": oldID, "retired": false}); !restricted(res) {
				t.Errorf("un-retiring other code: want the refusal, got %s", res.Text)
			}
		})
	}
}

// Code stored before the author was recorded is of an unknown author, though the
// row says an operator wrote it: that may be the tenant's. It is listed, and
// stays unknown when an operator of the tenant saves it on; the deployment's
// operator saving it vouches for it.
func TestCodeAuthoring_CodeOfAnUnknownAuthorStaysReported(t *testing.T) {
	ctx := context.Background()
	for _, fam := range codeFamilies() {
		for _, marked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/operator-marked=%v", fam.name, marked), func(t *testing.T) {
				f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Admin})
				raw, err := json.Marshal(fam.overlay(t, codeOne))
				if err != nil {
					t.Fatal(err)
				}
				by := store.DefPromoter{Class: store.DefPromoterMember, Subject: &authz.SubjectRef{TenantID: "acme", Subject: "bob", Class: "member"}}
				if marked {
					by = store.DefPromoter{Class: store.DefPromoterOperator, Subject: &authz.SubjectRef{TenantID: "acme", Subject: "ops", Class: "operator"}}
				}
				switch fam.name {
				case "agent":
					_, err = f.st.AgentDefCreate(ctx, store.AgentDefRow{DefID: "old", OperatorAuthored: marked, TenantID: "acme", Name: "coded", Definition: raw})
					err = errors.Join(err, f.st.AgentDefSetActive(ctx, "acme", "coded", "old", "", by))
				case "team":
					_, err = f.st.TeamDefCreate(ctx, store.TeamDefRow{DefID: "old", OperatorAuthored: marked, TenantID: "acme", Name: "coded", Definition: raw})
					err = errors.Join(err, f.st.TeamDefSetActive(ctx, "acme", "coded", "old", "", store.TeamDefPromoter{}))
				case "hook":
					_, err = f.st.HookDefCreate(ctx, store.HookDefRow{DefID: "old", TenantID: "acme", Name: "coded", Definition: raw})
					err = errors.Join(err, f.st.HookDefSetActive(ctx, "acme", "coded", "old", "", by))
				default:
					t.Fatalf("no row for family %q", fam.name)
				}
				if err != nil {
					t.Fatal(err)
				}
				listed := func(id string) {
					t.Helper()
					rep, err := stored.Read(ctx, f.st, codeauthor.Admin)
					if err != nil || len(rep.Unvouched) != 1 || rep.Unvouched[0].DefID != id || rep.Unvouched[0].Author != store.CodeAuthorUnknown {
						t.Errorf("report = %+v (%v), want %q listed as unknown", rep, err, id)
					}
				}
				listed("old")
				out := mustCall(t, fam.tool(f), callerTenantOp.ctx(t, authz.ModeCompat, false),
					map[string]any{"op": "fork", "name": "coded", "promote": true, "overlay": fam.other(t, codeOne)})
				id, _ := out["def_id"].(string)
				if got := fam.class(t, f, id); id == "" || id == "old" || got != store.CodeAuthorUnknown {
					t.Errorf("version %q records the author %q, want unknown", id, got)
				}
				listed(id)
				mustCall(t, fam.tool(f), callerAdmin.ctx(t, authz.ModeCompat, false),
					map[string]any{"op": "fork", "name": "coded", "promote": true, "overlay": fam.field})
				if rep, err := stored.Read(ctx, f.st, codeauthor.Admin); err != nil || rep.Total != 1 || len(rep.Unvouched) != 0 {
					t.Errorf("after the operator saved it: %+v (%v), want it vouched for", rep, err)
				}
			})
		}
	}
}

// admitCode admits only what it names: every value it does not know, and every
// caller the value leaves out, is refused.
func TestAdmitCode_AnythingItDoesNotNameIsRefused(t *testing.T) {
	inForce := func(context.Context) (codeInForce, error) {
		return codeInForce{code: codeOne, author: store.CodeAuthorAdmin}, nil
	}
	write := codeWrite{op: "create", family: "agent", name: "coded", code: codeTwo, inForce: inForce}
	for what, p := range map[string]CodeAuthorPolicy{
		"no policy":         nil,
		"an unlisted value": fixedCodeAuthors{value: codeauthor.Value("everyone")},
		"admin, not one":    fixedCodeAuthors{value: codeauthor.Admin},
		"tenant, a member":  fixedCodeAuthors{value: codeauthor.Tenant},
	} {
		v, err := admitCode(callerMember.ctx(t, authz.ModeCompat, false), p, write)
		var refused *codeAuthorError
		if !errors.As(err, &refused) || refused.transient || v != (codeVerdict{}) {
			t.Errorf("%s: verdict %+v, err %v, want the refusal", what, v, err)
		}
	}
}

// An application that pushes its code agent at every start with a tenant token
// keeps starting while the code stays the same (the clients' ensureCodeAgent).
func TestCodeAuthoring_PushingTheSameCodeAgainSucceeds(t *testing.T) {
	f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Tenant})
	op := callerTenantOp.ctx(t, authz.ModeCompat, false)
	in := map[string]any{"op": "create", "name": "pushed", "overlay": agentOverlay(codeOne)}
	first := mustCall(t, f.agents, op, in)
	f.allow(codeauthor.Admin)
	if again := mustCall(t, f.agents, op, in); again["deduplicated"] != true || again["def_id"] != first["def_id"] {
		t.Errorf("the same content answered %v, want the version already in force", again)
	}
	in["overlay"] = agentOverlay(codeTwo)
	if res := callTool(t, f.agents, op, in); !restricted(res) {
		t.Errorf("new content: want the refusal, got %s", res.Text)
	}
}

// Taking the code out is never an authoring of code.
func TestCodeAuthoring_RemovingCodeIsAllowed(t *testing.T) {
	f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Member})
	member := callerMember.ctx(t, authz.ModeCompat, false)
	mustCall(t, f.agents, member, map[string]any{"op": "create", "name": "coded", "promote": true, "overlay": agentOverlay(codeOne)})
	f.allow(codeauthor.Admin)
	mustCall(t, f.agents, member, map[string]any{"op": "fork", "name": "coded", "promote": true,
		"overlay": map[string]any{"provider": "anthropic", "model": "m", "code_body": "", "system_prompt": "s"}})
}

// The operator's yaml code is in force under its name, so an override of its
// other fields stays open to whoever may fork it.
func TestCodeAuthoring_AnOverrideOfAYamlCodeAgentKeepsItsCode(t *testing.T) {
	f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Admin})
	op := callerTenantOp.ctx(t, authz.ModeCompat, false)
	out := mustCall(t, f.agents, op, map[string]any{"op": "fork", "name": "bundled", "promote": true, "overlay": map[string]any{"max_iterations": 9}})
	id, _ := out["def_id"].(string)
	if row, err := f.st.AgentDefGet(context.Background(), id); err != nil || row.CodeAuthorClass != store.CodeAuthorAdmin {
		t.Errorf("author %q (%v), want the operator, whose code it is", row.CodeAuthorClass, err)
	}
	if res := callTool(t, f.agents, op, map[string]any{"op": "fork", "name": "bundled", "overlay": map[string]any{"code_body": codeTwo}}); !restricted(res) {
		t.Errorf("changing the yaml code: want the refusal, got %s", res.Text)
	}
}

// The operator saving code somebody else stored is how the operator vouches
// for it: a no-op answer would leave the report listing it (5.2).
func TestCodeAuthoring_TheOperatorSavingItAgainVouchesForIt(t *testing.T) {
	f := newCodeAuthorFix(t, fixedCodeAuthors{value: codeauthor.Member})
	in := map[string]any{"op": "create", "name": "coded", "promote": true, "overlay": agentOverlay(codeOne)}
	mustCall(t, f.agents, callerMember.ctx(t, authz.ModeCompat, false), in)
	operator := callerAdmin.ctx(t, authz.ModeCompat, false)
	mustCall(t, f.agents, operator, in)
	row, err := f.st.AgentDefGetActive(context.Background(), "acme", "coded")
	if err != nil || row.CodeAuthorClass != store.CodeAuthorAdmin {
		t.Fatalf("author %q (%v), want admin", row.CodeAuthorClass, err)
	}
	if again := mustCall(t, f.agents, operator, in); again["deduplicated"] != true {
		t.Errorf("the operator's own code saved a third time minted a version: %v", again)
	}
}

// A count that fails refuses the write, as something to retry, and leaves the
// operator alone.
func TestCodeAuthoring_AStoreThatCannotCountRefusesTheWrite(t *testing.T) {
	f := newCodeAuthorFix(t, fixedCodeAuthors{err: errors.New("store down")})
	in := map[string]any{"op": "create", "name": "coded", "overlay": agentOverlay(codeOne)}
	res := callTool(t, f.agents, callerMember.ctx(t, authz.ModeCompat, false), in)
	if !res.IsError || res.Error == nil || res.Error.Category != tools.CategoryTransient {
		t.Errorf("want a transient refusal, got %s (%+v)", res.Text, res.Error)
	}
	if n := codeFamilies()[0].count(t, f, "coded"); n != 0 {
		t.Errorf("%d versions stored", n)
	}
	mustCall(t, f.agents, callerAdmin.ctx(t, authz.ModeCompat, false), in)
}

// An access-control deny still narrows what the setting opened.
func TestCodeAuthoring_ADenyRuleHoldsUnderMember(t *testing.T) {
	deny := authz.Rule{Effect: authz.Deny, Actions: []string{"author"}, Resources: []string{"def:agent/*"}}
	ctx := callerMember.ctx(t, authz.ModeCompat, false, deny)
	res, refused := tools.AuthorizeDefOp(ctx, "agent", "create", "coded")
	if !refused || !strings.Contains(res.Text, "acl_denied") {
		t.Errorf("refused = %v: %s", refused, res.Text)
	}
}

// op=self tells an agent that can write definitions whether its save of new
// code would be admitted, and says nothing to one that cannot.
func TestContextSelf_ReportsCodeAuthoring(t *testing.T) {
	self := func(v codeauthor.Value, held ...string) any {
		f := newCodeAuthorFix(t, fixedCodeAuthors{value: v})
		c := &Context{Tools: []tools.Tool{f.agents, f.teams}, CodeAuthors: fixedCodeAuthors{value: v}}
		ctx := tools.UpdateRunPolicy(callerAdmin.ctx(t, authz.ModeCompat, true), func(rp *tools.RunPolicy) { rp.Tools = held })
		return mustCall(t, c, ctx, map[string]any{"op": "self"})["code_authoring"]
	}
	for v, want := range map[codeauthor.Value]bool{codeauthor.Admin: false, codeauthor.Tenant: false, codeauthor.Member: true} {
		got, _ := self(v, "AgentDef").(map[string]any)
		if got["allowed"] != want {
			t.Errorf("%s: code_authoring = %v, want allowed %v (a run, whoever started it)", v, got, want)
		}
	}
	if got := self(codeauthor.Member, "Context"); got != nil {
		t.Errorf("an agent without the def tools was told %v", got)
	}
}
