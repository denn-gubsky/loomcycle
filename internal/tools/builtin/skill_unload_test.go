package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// fakeUnloader is the loop's side of Skill op=unload.
type fakeUnloader struct {
	loaded []tools.LoadedSkill
	out    tools.SkillUnloadOutcome
	asked  []string
	now    []bool
}

func (f *fakeUnloader) LoadedSkills() []tools.LoadedSkill { return f.loaded }
func (f *fakeUnloader) UnloadSkill(name string, now bool) tools.SkillUnloadOutcome {
	f.asked, f.now = append(f.asked, name), append(f.now, now)
	return f.out
}

func unloadCtx(u tools.SkillUnloader) context.Context {
	ctx := tools.UpdateRunPolicy(allSkills(), func(rp *tools.RunPolicy) { rp.Skill = tools.SkillPolicyValue{Granted: true} })
	ctx = tools.WithRunID(ctx, "run-1")
	if u != nil {
		ctx = tools.WithSkillUnloader(ctx, u)
	}
	return ctx
}

func TestSkillTool_UnloadAsksTheLoopAndReportsWhen(t *testing.T) {
	for _, tc := range []struct {
		out      tools.SkillUnloadOutcome
		unloaded bool
		note     string
	}{
		{tools.SkillUnloadOutcome{Results: 2, Chars: 900, Applied: "next_call"}, true, "before your next model call"},
		{tools.SkillUnloadOutcome{Results: 1, Chars: 400, Applied: "deferred"}, true, "at a later moment"},
		{tools.SkillUnloadOutcome{Pending: 1}, false, "already accepted"},
		{tools.SkillUnloadOutcome{TooSmall: 1}, false, "shorter than the note"},
		{tools.SkillUnloadOutcome{}, false, "Nothing to unload"},
	} {
		u := &fakeUnloader{out: tc.out}
		res, err := (&SkillTool{}).Execute(unloadCtx(u), json.RawMessage(`{"op":"unload","name":" doc/redactor "}`))
		if err != nil || res.IsError {
			t.Fatalf("%+v: %v, %s", tc.out, err, res.Text)
		}
		var got skillUnloadAnswer
		if err := json.Unmarshal([]byte(res.Text), &got); err != nil {
			t.Fatal(err)
		}
		if len(u.asked) != 1 || u.asked[0] != "doc/redactor" {
			t.Errorf("the loop was asked for %q", u.asked)
		}
		if got.Name != "doc/redactor" || got.Unloaded != tc.unloaded || got.Applied != tc.out.Applied ||
			got.FreedChars != tc.out.Chars || !strings.Contains(got.Note, tc.note) {
			t.Errorf("%+v: answer = %+v", tc.out, got)
		}
	}
}

func TestSkillTool_UnloadRefusedWhereThereIsNoContextToEdit(t *testing.T) {
	tool := &SkillTool{}
	if res, _ := tool.Execute(unloadCtx(&fakeUnloader{}), json.RawMessage(`{"op":"unload"}`)); !res.IsError || !strings.Contains(res.Text, "name") {
		t.Errorf("no name: %+v", res)
	}
	if res, _ := tool.Execute(unloadCtx(nil), json.RawMessage(`{"op":"unload","name":"a"}`)); !res.IsError || !strings.Contains(res.Text, "not available for this run") {
		t.Errorf("no unloader: %+v", res)
	}
	if res, _ := tool.Execute(unloadCtx(&fakeUnloader{}), json.RawMessage(`{"op":"unload","name":"a","when":"later"}`)); !res.IsError || !strings.Contains(res.Text, "when") {
		t.Errorf("when later: %+v", res)
	}
	offRun := tools.WithSkillUnloader(allSkills(), &fakeUnloader{})
	if res, _ := tool.Execute(offRun, json.RawMessage(`{"op":"unload","name":"a"}`)); !res.IsError || !strings.Contains(res.Text, "only inside an agent run") {
		t.Errorf("outside a run: %+v", res)
	}
}

func TestSkillTool_ListMarksTheLoadedSkills(t *testing.T) {
	tool := &SkillTool{Set: groupedSet(t)}
	u := &fakeUnloader{loaded: []tools.LoadedSkill{{Name: "doc/redactor", Chars: 1234, UnloadPending: true}, {Name: "not/listed", Chars: 5}}}
	res, _ := tool.Execute(unloadCtx(u), json.RawMessage(`{"op":"list"}`))
	var out struct {
		Skills []struct {
			Name          string `json:"name"`
			Loaded        bool   `json:"loaded"`
			LoadedChars   int    `json:"loaded_chars"`
			UnloadPending bool   `json:"unload_pending"`
		} `json:"skills"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("%v: %s", err, res.Text)
	}
	marked := 0
	for _, s := range out.Skills {
		if s.Name == "doc/redactor" {
			if !s.Loaded || s.LoadedChars != 1234 || !s.UnloadPending {
				t.Errorf("doc/redactor = %+v", s)
			}
			marked++
		} else if s.Loaded || s.LoadedChars != 0 {
			t.Errorf("%s is marked loaded", s.Name)
		}
	}
	if marked != 1 || len(out.Skills) < 2 {
		t.Errorf("skills = %+v", out.Skills)
	}
	// Without an unloader the listing is as before: no marks, no new keys.
	plain, _ := tool.Execute(tools.UpdateRunPolicy(allSkills(), func(rp *tools.RunPolicy) { rp.Skill = tools.SkillPolicyValue{Granted: true} }), json.RawMessage(`{"op":"list"}`))
	if strings.Contains(plain.Text, "loaded") {
		t.Errorf("a listing outside a run carries marks: %s", plain.Text)
	}
}

func TestSkillTool_UnloadPassesWhenNow(t *testing.T) {
	u := &fakeUnloader{out: tools.SkillUnloadOutcome{Results: 1, Applied: "next_call"}}
	for _, in := range []string{`{"op":"unload","name":"a"}`, `{"op":"unload","name":"a","when":"now"}`} {
		if res, _ := (&SkillTool{}).Execute(unloadCtx(u), json.RawMessage(in)); res.IsError {
			t.Fatalf("%s: %s", in, res.Text)
		}
	}
	if len(u.now) != 2 || u.now[0] || !u.now[1] {
		t.Errorf("now passed to the loop = %v, want [false true]", u.now)
	}
}
