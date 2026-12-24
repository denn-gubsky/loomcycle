package teamgraph

import (
	"strings"
	"testing"
)

const limitedLoop = `{"entry":"develop","states":[
 {"state":"develop","handler":{"kind":"agent","agent":"dev"}STATE},
 {"state":"review","handler":{"kind":"consolidator","agent":"rev"}},
 {"state":"ask","handler":{"kind":"agent","agent":"lead"}},
 {"state":"done","handler":{"kind":"terminal"}TERM}],
 "transitions":[
 {"from":"develop","to":"review","on":"success"},
 {"from":"review","to":"develop","on":"pushback:rework"EDGE},
 {"from":"review","to":"done","on":"success"},
 {"from":"ask","to":"done","on":"success"}]}`

func limited(t *testing.T, state, term, edge string) Definition {
	t.Helper()
	d, err := Parse([]byte(strings.NewReplacer("STATE", state, "TERM", term, "EDGE", edge).Replace(limitedLoop)))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A state reached only through on_exhausted is reachable: it is where the
// walk goes when the loop does not converge.
func TestValidate_AcceptsALimitAndItsRoute(t *testing.T) {
	for name, d := range map[string]Definition{
		"transition": limited(t, "", "", `,"max_takes":3,"on_exhausted":"ask"`),
		"state":      limited(t, `,"max_iterations":4,"on_exhausted":"ask"`, "", ""),
	} {
		if err := Validate(d); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValidate_RefusesALimitThatCannotWork(t *testing.T) {
	const route = `,"max_takes":3,"on_exhausted":"ask"` // keeps `ask` reachable
	for _, c := range []struct{ name, state, term, edge, path, want string }{
		{"negative takes", "", "", `,"max_takes":-1`, "transitions[1].max_takes", "outside 0 to 1000"},
		{"too many takes", "", "", `,"max_takes":1001`, "transitions[1].max_takes", "outside 0 to 1000"},
		{"route without a limit", "", "", `,"on_exhausted":"ask"`, "transitions[1].on_exhausted", "without max_takes"},
		{"route to nowhere", "", "", `,"max_takes":3,"on_exhausted":"ghost"`, "transitions[1].on_exhausted", "does not resolve"},
		{"route back to the same state", "", "", `,"max_takes":3,"on_exhausted":"develop"`, "transitions[1].on_exhausted", "limit nothing"},
		{"state cap too high", `,"max_iterations":1001`, "", route, "states[0].max_iterations", "outside 0 to 1000"},
		{"state routes to itself", `,"on_exhausted":"develop"`, "", route, "states[0].on_exhausted", "names itself"},
		{"state routes to nowhere", `,"on_exhausted":"ghost"`, "", route, "states[0].on_exhausted", "does not resolve"},
		{"terminal state", "", `,"max_iterations":2`, route, "states[3].handler.kind", "is terminal"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for _, is := range ValidateAll(limited(t, c.state, c.term, c.edge)) {
				if is.Path == c.path && strings.Contains(is.Msg, c.want) {
					return
				}
				got = append(got, is.Path+": "+is.Msg)
			}
			t.Errorf("want %s: …%s…, got %q", c.path, c.want, got)
		})
	}
}

func TestValidate_RefusesARouteIntoAStarterThatReadsTheInput(t *testing.T) {
	d := limited(t, "", "", `,"max_takes":3,"on_exhausted":"develop"`)
	d.States[0].Handler = Handler{Kind: HandlerStarter, Source: &StarterSource{Kind: SourceInput}}
	states := map[string]State{}
	for _, s := range d.States {
		states[s.ID] = s
	}
	if why := badRoute(states, "develop"); !strings.Contains(why, "cannot be entered again") {
		t.Errorf("badRoute = %q", why)
	}
}

// A definition that sets no limit keeps the hash it had before limits existed.
func TestSign_LimitsAreContentAndTheirAbsenceChangesNothing(t *testing.T) {
	bare := limited(t, "", "", "")
	if got := Sign("t", bare); got != "sha256:b3473080e46f1818f5c2b5844204676c0e84ce7ace3e0dd05920b94c2fa2567a" {
		t.Errorf("Sign = %s", got)
	}
	if Sign("t", bare) == Sign("t", limited(t, "", "", `,"max_takes":3`)) ||
		Sign("t", bare) == Sign("t", limited(t, `,"max_iterations":3`, "", "")) {
		t.Error("a limit did not change the hash")
	}
}

func TestWithLimits_ReplacesNumbersAndLeavesTheDefinitionAlone(t *testing.T) {
	d := limited(t, `,"max_iterations":4`, "", `,"max_takes":3,"on_exhausted":"ask"`)
	l, err := ParseLimits([]byte(`{"max_iterations":7,"states":{"develop":9},"transitions":[{"from":"review","on":"pushback:rework","max_takes":1}]}`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := WithLimits(d, l)
	if err != nil {
		t.Fatal(err)
	}
	if got.MaxIterations != 7 || got.States[0].MaxIterations != 9 || got.Transitions[1].MaxTakes != 1 || got.Transitions[1].OnExhausted != "ask" {
		t.Errorf("limits not applied: %+v", got)
	}
	if d.MaxIterations != 0 || d.States[0].MaxIterations != 4 || d.Transitions[1].MaxTakes != 3 {
		t.Errorf("the definition itself changed: %+v", d)
	}
}

func TestWithLimits_RefusesWhatTheTeamDoesNotHave(t *testing.T) {
	d := limited(t, "", "", `,"max_takes":3,"on_exhausted":"ask"`)
	for raw, want := range map[string]string{
		`{"max_iteration":3}`:      "unknown field",
		`{"max_iterations":1001}`:  "outside 1 to 1000",
		`{"states":{"ghost":3}}`:   `no state "ghost"`,
		`{"states":{"develop":0}}`: "outside 1 to 1000",
		`{"states":{"done":3}}`:    "is terminal",
		`{"transitions":[{"from":"review","on":"pushback:x","max_takes":1}]}`:         "the team has no transition",
		`{"transitions":[{"from":"review","on":"pushback:rework"}]}`:                  "outside 1 to 1000",
		`{"transitions":[{"from":"a","on":"b","max_takes":1,"on_exhausted":"done"}]}`: "unknown field",
	} {
		l, err := ParseLimits([]byte(raw))
		if err == nil {
			_, err = WithLimits(d, l)
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want …%s…", raw, err, want)
		}
	}
}
