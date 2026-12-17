package teamrun

import (
	"context"
	"strings"
	"testing"
)

// The three shapes in which a consolidator picks the edge. "critic" is the
// consolidator in each; %s takes extra handler fields.
var signalShapes = map[string]string{
	"standalone": `{"kind":"consolidator","agent":"critic"%s}`,
	"one agent":  `{"kind":"agent","agent":"author","consolidator":"critic"%s}`,
	"fan-out":    `{"kind":"parallel","agents":["author","author2"],"consolidator":"critic"%s}`,
}

const requireSignal = `,"require_signal":true`

// walkCritique walks a two-state team whose first state has the given handler.
// The critic answers the given texts in turn, the last one repeating.
func walkCritique(t *testing.T, handler, extra string, answers ...string) (*Task, []StepRecord, error) {
	t.Helper()
	d := mustParse(t, `{"entry":"critique","states":[
	  {"state":"critique","handler":`+strings.Replace(handler, "%s", extra, 1)+`},
	  {"state":"done","handler":{"kind":"terminal"}}],
	 "transitions":[
	  {"from":"critique","to":"done","on":"success"},
	  {"from":"critique","to":"critique","on":"pushback:revise"}]}`)
	visit := 0
	spawn := func(_ context.Context, agent string, _ Prompt, _ string) (SpawnResult, error) {
		if agent != "critic" {
			return SpawnResult{Output: "draft", RunID: "r_" + agent}, nil
		}
		a := answers[min(visit, len(answers)-1)]
		visit++
		return SpawnResult{Output: a, FinalText: a, RunID: "r_critic"}, nil
	}
	task := &Task{Input: "x"}
	trace, err := Walk(context.Background(), d, task, NewAgentRunner(spawn))
	return task, trace, err
}

func TestRequireSignal_AnswerWithoutASignalFailsTheState(t *testing.T) {
	for shape, handler := range signalShapes {
		for name, answer := range map[string]string{
			"missing":   "SECRET-TEXT the design is mostly",
			"empty":     "SECRET-TEXT\nsignal:   ",
			"no answer": "",
		} {
			t.Run(shape+"/"+name, func(t *testing.T) {
				task, _, err := walkCritique(t, handler, requireSignal+`,"capture":{"verdict":"$"}`, answer)
				if err == nil {
					t.Fatal("the walk passed an answer that names no edge")
				}
				const want = `state "critique": consolidator "critic" answered without a signal line, and the state requires one (run r_critic)`
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want it to contain %q", err, want)
				}
				if strings.Contains(err.Error(), "SECRET-TEXT") {
					t.Errorf("error %q repeats the consolidator's answer", err)
				}
				if v, bound := task.Vars["verdict"]; bound {
					t.Errorf("verdict = %q was captured from a refused answer", v)
				}
			})
		}
	}
}

func TestRequireSignal_ASignalStillRoutes(t *testing.T) {
	for shape, handler := range signalShapes {
		t.Run(shape, func(t *testing.T) {
			task, trace, err := walkCritique(t, handler, requireSignal+`,"capture":{"verdict":"$"}`,
				"redo it\nsignal: pushback:revise", "fine\nSignal: success")
			if err != nil {
				t.Fatalf("Walk: %v", err)
			}
			if len(trace) < 2 || trace[0].Edge != "pushback:revise" || trace[1].Edge != "success" {
				t.Errorf("trace = %+v, want pushback:revise then success", trace)
			}
			if task.Vars["verdict"] != "fine" {
				t.Errorf("verdict = %q, want the accepted answer without its signal line", task.Vars["verdict"])
			}
		})
	}
}

func TestRequireSignal_UnsetOrFalseAdvancesOnSuccess(t *testing.T) {
	for shape, handler := range signalShapes {
		for _, extra := range []string{"", `,"require_signal":false`} {
			t.Run(shape+extra, func(t *testing.T) {
				_, trace, err := walkCritique(t, handler, extra, "merged")
				if err != nil {
					t.Fatalf("Walk: %v", err)
				}
				if trace[0].Edge != "success" {
					t.Errorf("edge = %q, want success", trace[0].Edge)
				}
			})
		}
	}
}

// A spawner with no run behind the call has no id to name.
func TestRequireSignal_ErrorWithoutARunIDNamesNone(t *testing.T) {
	d := mustParse(t, `{"entry":"critique","states":[
	  {"state":"critique","handler":{"kind":"consolidator","agent":"critic","require_signal":true}},
	  {"state":"done","handler":{"kind":"terminal"}}],
	 "transitions":[{"from":"critique","to":"done","on":"success"}]}`)
	spawn := textSpawn(func(context.Context, string, Prompt, string) (string, error) { return "cut", nil })
	_, err := Walk(context.Background(), d, &Task{}, NewAgentRunner(spawn))
	if err == nil || !strings.HasSuffix(err.Error(), "the state requires one") {
		t.Errorf("error = %v, want it to end without a run id", err)
	}
}
