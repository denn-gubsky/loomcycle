package loop

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// context_evict_skill.go — skills in a run's context (RFC JN, phase 3). A
// skill is loaded while a result of its Skill op=invoke is in the history in
// full. Skill op=unload replaces those results through the eviction core, with
// a note of its own; a compaction that removes them says so in its summary.

const (
	skillToolName = "Skill"

	skillUnloadStubOpen  = "[skill "
	skillUnloadStubClose = " was loaded here and unloaded. Its instructions no longer apply. Load it again with Skill op=invoke if you need it.]"

	skillsNoteOpen  = "Skills loaded before this point whose text is no longer in context: "
	skillsNoteClose = ". Load one again with Skill op=invoke before relying on it."
)

// skillUnloadStub is the text that stands in for an unloaded skill.
func skillUnloadStub(name string) string {
	return skillUnloadStubOpen + clipWords(name, evictToolNameMaxChars) + skillUnloadStubClose
}

// invokedSkill is the skill a tool call loads: a Skill call whose op is invoke
// (the default) and that names one. The name is read the way the tool reads it.
func invokedSkill(tool string, input json.RawMessage) (string, bool) {
	if tool != skillToolName {
		return "", false
	}
	var in struct {
		Op   string `json:"op"`
		Name string `json:"name"`
	}
	if json.Unmarshal(input, &in) != nil {
		return "", false
	}
	if op := strings.TrimSpace(in.Op); op != "" && op != "invoke" {
		return "", false
	}
	name := strings.TrimSpace(in.Name)
	return name, name != ""
}

// isSkillUnloadStub reports whether a tool_result is the note of its own
// call's unloaded skill.
func isSkillUnloadStub(c, call providers.ContentBlock) bool {
	name, ok := invokedSkill(call.ToolName, call.ToolInput)
	return ok && c.Text == skillUnloadStub(name)
}

// loadedSkill is the skill r holds in full, if it holds one. A refused invoke
// loaded nothing.
func (r toolResultRef) loadedSkill() (string, bool) {
	if r.evicted || r.failed {
		return "", false
	}
	return invokedSkill(r.tool, r.input)
}

// canUnloadSkills reports whether the run can take a skill out of its
// context: it holds the Skill tool, and its results are what the model is
// sent (evictionGranted says why code-js is left out).
func (s *runState) canUnloadSkills() bool {
	if s.opts.Provider.ID() == codeJSProviderID {
		return false
	}
	for _, t := range s.toolSpecs {
		if t.Name == skillToolName {
			return true
		}
	}
	return false
}

var _ tools.SkillUnloader = (*contextEvictor)(nil)

// LoadedSkills implements tools.SkillUnloader: the skills in context, in the
// order they were first loaded.
func (e *contextEvictor) LoadedSkills() []tools.LoadedSkill {
	e.mu.Lock()
	msgs, pending := e.messages, e.pending
	e.mu.Unlock()
	waiting := map[string]bool{}
	for _, p := range pending {
		waiting[p.ToolUseID] = true
	}
	var out []tools.LoadedSkill
	at := map[string]int{}
	for _, r := range evictableResults(msgs) {
		name, ok := r.loadedSkill()
		if !ok {
			continue
		}
		i, seen := at[name]
		if !seen {
			i = len(out)
			at[name] = i
			out = append(out, tools.LoadedSkill{Name: name, UnloadPending: true})
		}
		out[i].Chars += utf8.RuneCountInString(r.text)
		// Pending only while every copy waits: a skill loaded again after an
		// unload was asked is loaded.
		out[i].UnloadPending = out[i].UnloadPending && waiting[r.id]
	}
	return out
}

// UnloadSkill implements tools.SkillUnloader. Every copy of the skill in
// context is taken, under the timing rule every eviction follows; now forces
// it, also for copies an earlier request left waiting.
func (e *contextEvictor) UnloadSkill(name string, now bool) tools.SkillUnloadOutcome {
	var out tools.SkillUnloadOutcome
	req := providers.ContextEvictEventInfo{Phase: providers.ContextEvictRequested, Trigger: evictTriggerUnload, Now: now}

	e.mu.Lock()
	msgs, timing, pending := e.messages, e.timing, e.pending
	e.mu.Unlock()
	waiting := map[string]bool{}
	for _, p := range pending {
		waiting[p.ToolUseID] = true
	}
	stub := skillUnloadStub(name)
	for _, r := range evictableResults(msgs) {
		if got, ok := r.loadedSkill(); !ok || got != name {
			continue
		}
		if waiting[r.id] && !now {
			out.Pending++
			continue
		}
		chars, shrinks := r.freesWith(stub)
		if !shrinks {
			out.TooSmall++
			continue
		}
		out.Results++
		out.Chars += chars
		req.ToolUseIDs = append(req.ToolUseIDs, r.id)
	}
	if len(req.ToolUseIDs) > 0 {
		out.Applied = e.ask(req, msgs, timing, pending)
	}
	return out
}

// SkillsNote is the line a compaction or recap adds to its summary when the
// span it removes, msgs[:cut], holds skills whose text the kept tail does not:
// the agent would otherwise go on working from a paraphrase of instructions it
// believes it still has. "" when there is none. A skill the agent unloaded is
// not named; its note already says so.
func SkillsNote(msgs []providers.Message, cut int) string {
	var names []string
	gone, kept := map[string]bool{}, map[string]bool{}
	for _, r := range evictableResults(msgs) {
		name, ok := r.loadedSkill()
		switch {
		case !ok:
		case r.msg >= cut:
			kept[name] = true
		case !gone[name]:
			gone[name] = true
			names = append(names, name)
		}
	}
	out := names[:0]
	for _, n := range names {
		if !kept[n] {
			out = append(out, clipWords(n, evictToolNameMaxChars))
		}
	}
	if len(out) == 0 {
		return ""
	}
	return skillsNoteOpen + strings.Join(out, ", ") + skillsNoteClose
}

// WithSkillsNote is summary followed by SkillsNote, when there is one.
func WithSkillsNote(summary string, msgs []providers.Message, cut int) string {
	if note := SkillsNote(msgs, cut); note != "" {
		return summary + "\n\n" + note
	}
	return summary
}
