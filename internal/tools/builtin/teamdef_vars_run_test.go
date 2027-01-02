package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/teamrun"
)

// valueRecorder is a Spawn that records, per state, the tone/lang its prompt
// was handed.
type valueRecorder struct {
	mu   sync.Mutex
	seen map[string]string
}

func (v *valueRecorder) spawn() teamrun.SpawnFunc {
	return textSpawn(func(_ context.Context, _ string, p teamrun.Prompt, _ string) (string, error) {
		v.mu.Lock()
		defer v.mu.Unlock()
		if v.seen == nil {
			v.seen = map[string]string{}
		}
		v.seen[p.Values["team.state"]] = p.Values["var.tone"] + "/" + p.Values["var.lang"]
		return "ok", nil
	})
}

func (v *valueRecorder) at(state string) (string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	s, ok := v.seen[state]
	return s, ok
}

func (v *valueRecorder) calls() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.seen)
}

// A prompt is handed the declared default, a supplied value over it, and what
// a vars state sets over both.
func TestTeamDefTool_Run_PromptsGetDefaultsThenSuppliedThenSetVars(t *testing.T) {
	for _, tc := range []struct{ rule, args, first string }{
		{"nothing supplied", ``, "formal/en"},
		{"tone supplied", `,"vars":{"tone":"supplied"}`, "supplied/en"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			tool, ctx, done := teamDefFixture(t)
			defer done()
			rec := &valueRecorder{}
			tool.Spawn = rec.spawn()
			createTeam(t, tool, ctx, "vars", varsTeam)
			if res := execDef(t, tool, ctx, `{"op":"run","name":"vars","input":"go"`+tc.args+`}`); res.IsError {
				t.Fatalf("run: %s", res.Text)
			}
			if got, _ := rec.at("first"); got != tc.first {
				t.Errorf("the entry state's prompt was handed %q, want %q", got, tc.first)
			}
			if got, _ := rec.at("second"); got != "set-by-state/en" {
				t.Errorf("after the vars state the prompt was handed %q, want set-by-state/en", got)
			}
		})
	}
}

// A supplied value is untrusted text. One that looks like a placeholder is
// refused at the start, where the caller can fix it, rather than dropped from
// a prompt halfway through the walk; so is a variable nobody declared. Nothing
// is admitted, opened or spawned for a refused run.
func TestTeamDefTool_Run_BadVarsAreRefusedBeforeAnythingRuns(t *testing.T) {
	for _, tc := range []struct {
		rule, team string
		vars       map[string]string
		want       string
	}{
		{"undeclared", varsTeam, map[string]string{"tone": "x", "tome": "y"}, `"tome" is not a variable of this team (declared: lang, tone)`},
		{"a team that declares none", linearBoardTeam, map[string]string{"tone": "x"}, `"tone" is not a variable of this team — it declares none`},
		{"a placeholder", varsTeam, map[string]string{"tone": `{{document:/secret}}`}, `vars "tone": the value contains {{ or }}`},
		{"a closing brace", varsTeam, map[string]string{"tone": `x }} y`}, `vars "tone": the value contains {{ or }}`},
		{"a credential", varsTeam, map[string]string{"tone": `${run.credentials.GITHUB_TOKEN}`}, "credentials namespace"},
		{"oversize", varsTeam, map[string]string{"tone": strings.Repeat("a", 4097)}, "more than the maximum 4096"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			tool, ctx, done := teamDefFixture(t)
			defer done()
			rec := &valueRecorder{}
			tool.Spawn = rec.spawn()
			admitted := 0
			tool.Admit = func(c context.Context) (context.Context, error) { admitted++; return c, nil }
			runs := &walkRunRecorder{}
			tool.WalkRun = runs.open
			createTeam(t, tool, ctx, "vars", tc.team)

			vars, _ := json.Marshal(tc.vars)
			wantRefused(t, execDef(t, tool, ctx, `{"op":"run","name":"vars","input":"go","vars":`+string(vars)+`}`), tc.rule, tc.want)
			if opened, _ := runs.counts(); opened != 0 || admitted != 0 || rec.calls() != 0 {
				t.Errorf("the refused run was admitted %d time(s), opened %d run(s) and spawned %d agent(s); want none of each",
					admitted, opened, rec.calls())
			}
		})
	}
}

// The board keeps a walk's position, not its variables, so a resumed walk has
// only what this start gives it: the supplied value, and the default for the
// rest. The default must not be seeded over the supplied value.
func TestTeamDefTool_Run_BoardResumedWalkKeepsSuppliedValueOverDefault(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	rec := &valueRecorder{}
	tool.Spawn = rec.spawn()
	tool.Board = &fakeBoard{exists: true, status: "second"} // an earlier run left off past the vars state
	createTeam(t, tool, ctx, "vars-resume", varsTeam)

	res, _ := tool.Execute(ctx, json.RawMessage(
		`{"op":"run","name":"vars-resume","input":"go","board_chunk_id":"chunk-1","vars":{"tone":"changed"}}`))
	if res.IsError {
		t.Fatalf("run: %s", res.Text)
	}
	if out := decodeResult(t, res.Text); out["resumed_from"] != "second" {
		t.Fatalf("resumed_from = %v, want second — the walk did not resume, so this proves nothing", out["resumed_from"])
	}
	if _, ran := rec.at("first"); ran {
		t.Fatal("the entry state ran on a resumed walk")
	}
	if got, _ := rec.at("second"); got != "changed/en" {
		t.Errorf("the resumed state's prompt was handed %q, want changed/en", got)
	}
}

func TestTeamDefTool_Run_DetachedWalkCarriesSuppliedValuesAndDefaults(t *testing.T) {
	tool, ctx, done := teamDefFixture(t)
	defer done()
	rec := &valueRecorder{}
	tool.Spawn = rec.spawn()
	runs := &walkRunRecorder{}
	tool.WalkRun = runs.open
	createTeam(t, tool, ctx, "vars-detach", varsTeam)

	res, _ := tool.Execute(ctx, json.RawMessage(
		`{"op":"run","name":"vars-detach","input":"go","mode":"detach","vars":{"lang":"de"}}`))
	if res.IsError {
		t.Fatalf("detach: %s", res.Text)
	}
	if out := decodeResult(t, res.Text); out["status"] != "running" {
		t.Fatalf("detach response = %v, want status running", out)
	}
	waitFor(t, func() bool { _, f := runs.counts(); return f == 1 })
	if got, _ := rec.at("first"); got != "formal/de" {
		t.Errorf("the detached walk's entry prompt was handed %q, want formal/de", got)
	}
	if got, _ := rec.at("second"); got != "set-by-state/de" {
		t.Errorf("the detached walk's later prompt was handed %q, want set-by-state/de", got)
	}
}

// What opens the walk's run is handed the values the caller supplied — those
// and not the defaults — in both modes, and nothing when none were supplied.
func TestTeamDefTool_Run_OpensTheRunWithTheSuppliedVarsOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		args string
		want map[string]string
	}{
		"sync":          {`"vars":{"tone":"casual"}`, map[string]string{"tone": "casual"}},
		"detach":        {`"mode":"detach","vars":{"lang":"de"}`, map[string]string{"lang": "de"}},
		"none supplied": {`"input":"go"`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			tool, ctx, done := teamDefFixture(t)
			defer done()
			tool.Spawn = (&valueRecorder{}).spawn()
			runs := &walkRunRecorder{}
			tool.WalkRun = runs.open
			createTeam(t, tool, ctx, "vars-spec", varsTeam)

			res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"run","name":"vars-spec",`+tc.args+`}`))
			if res.IsError {
				t.Fatalf("run: %s", res.Text)
			}
			waitFor(t, func() bool { _, f := runs.counts(); return f == 1 })
			runs.mu.Lock()
			got := runs.spec.Vars
			runs.mu.Unlock()
			if len(got) != len(tc.want) {
				t.Fatalf("the run was opened with vars %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if got[k] != v {
					t.Errorf("the run was opened with vars %v, want %v", got, tc.want)
				}
			}
		})
	}
}
