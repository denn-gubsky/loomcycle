package config

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The block's presence is the grant, so an empty one has to survive every step
// that treats "nothing set" as absent; a set apply wins per field, and the merge
// aliases neither side.
func TestContextEvict_TheBlockSurvivesCloneAndMerge(t *testing.T) {
	var empty Context
	if err := yaml.Unmarshal([]byte("evict: {}\n"), &empty); err != nil {
		t.Fatal(err)
	}
	if empty.IsZero() {
		t.Error("IsZero drops a context whose only content is evict: {}")
	}
	now := &Context{Evict: &ContextEvict{Apply: new(ContextEvictApplyNow)}}
	deferred := &Context{Evict: &ContextEvict{Apply: new(ContextEvictApplyDeferred)}}
	overridden := MergeContext(now, deferred)
	for _, c := range []struct {
		name string
		got  *Context
		want *ContextEvict
	}{
		{"clone of an empty block", empty.Clone(), &ContextEvict{}},
		{"an empty block onto nothing", MergeContext(nil, &empty), &ContextEvict{}},
		{"an empty block under an unrelated override", MergeContext(&empty, &Context{KeepLastN: new(3)}), &ContextEvict{}},
		{"an empty block over apply: now", MergeContext(now, &empty), now.Evict},
		{"apply: deferred over apply: now", overridden, deferred.Evict},
	} {
		if c.got == nil || !reflect.DeepEqual(c.got.Evict, c.want) {
			t.Errorf("%s: %+v, want evict %+v", c.name, c.got, c.want)
		}
	}
	*overridden.Evict.Apply = "changed"
	if *now.Evict.Apply != ContextEvictApplyNow || *deferred.Evict.Apply != ContextEvictApplyDeferred {
		t.Error("the merge aliases one of its inputs")
	}
}

// The automatic policy is on by the presence of tool_results, with the
// defaults the RFC records; duplicates are on with the block alone.
func TestContextEvict_PolicyAndDuplicatesDefaults(t *testing.T) {
	var none *ContextEvict
	if _, on := none.AutoPolicy(); on || none.DedupeSame() || none.DedupeChanged() {
		t.Error("a run without the block has a policy")
	}
	empty := &ContextEvict{}
	if _, on := empty.AutoPolicy(); on || !empty.DedupeSame() || empty.DedupeChanged() {
		t.Errorf("empty block: policy on=%v same=%v changed=%v", on, empty.DedupeSame(), empty.DedupeChanged())
	}
	p, on := (&ContextEvict{ToolResults: &ContextEvictToolResults{}}).AutoPolicy()
	if !on || p.OlderThanCalls != ContextEvictDefaultOlderThanCalls || p.MinChars != ContextEvictDefaultMinChars || p.KeepLast != ContextEvictDefaultKeepLast {
		t.Errorf("defaults = %+v on=%v", p, on)
	}
	p, _ = (&ContextEvict{ToolResults: &ContextEvictToolResults{OlderThanCalls: new(4), MinChars: new(0), KeepLast: new(0), ExcludeTools: []string{"Path"}}}).AutoPolicy()
	if p.OlderThanCalls != 4 || p.MinChars != 0 || p.KeepLast != 0 || len(p.ExcludeTools) != 1 {
		t.Errorf("set values = %+v", p)
	}
	if (&ContextEvict{Duplicates: new(false)}).DedupeSame() || !(&ContextEvict{DuplicatesChanged: new(true)}).DedupeChanged() {
		t.Error("the duplicates switches are not read")
	}
}

func TestContextEvict_Validate(t *testing.T) {
	results := func(r ContextEvictToolResults) *ContextEvict { return &ContextEvict{ToolResults: &r} }
	const excluded, duplicates = "context.evict.tool_results.exclude_tools", "context.evict.duplicates_tools"
	for _, c := range []struct {
		in   *ContextEvict
		want string // "" = accepted
	}{
		{&ContextEvict{}, ""},
		{&ContextEvict{Apply: new(ContextEvictApplyDeferred)}, ""},
		{&ContextEvict{Apply: new(ContextEvictApplyNow)}, ""},
		{&ContextEvict{DuplicatesTools: []string{"mcp__x__plan_get", "-Read", "Document.get_chunk", "-Path.ls"},
			ToolResults: &ContextEvictToolResults{OlderThanCalls: new(1), MinChars: new(0), KeepLast: new(0), ExcludeTools: []string{"Path", "Document.query_documents"}}}, ""},
		{&ContextEvict{Apply: new("")}, `context.evict.apply "" invalid`},
		{&ContextEvict{Apply: new("later")}, `context.evict.apply "later" invalid`},
		{&ContextEvict{Apply: new("Now")}, `context.evict.apply "Now" invalid`},
		{results(ContextEvictToolResults{OlderThanCalls: new(0)}), "context.evict.tool_results.older_than_calls 0 out of range"},
		{results(ContextEvictToolResults{MinChars: new(-1)}), "context.evict.tool_results.min_chars -1 must be >= 0"},
		{results(ContextEvictToolResults{KeepLast: new(-1)}), "context.evict.tool_results.keep_last -1 out of range"},
		{results(ContextEvictToolResults{ExcludeTools: []string{""}}), excluded + ` entry "" invalid`},
		{results(ContextEvictToolResults{ExcludeTools: []string{"-Path"}}), excluded + ` entry "-Path" invalid`},
		{results(ContextEvictToolResults{ExcludeTools: strings.Split(strings.Repeat("T,", 64)+"T", ",")}), excluded + " has 65 entries"},
		{&ContextEvict{DuplicatesTools: []string{"-"}}, duplicates + ` entry "-" invalid`},
		{&ContextEvict{DuplicatesTools: []string{"--Read"}}, duplicates + ` entry "--Read" invalid`},
		{&ContextEvict{DuplicatesTools: []string{"Read Write"}}, duplicates + ` entry "Read Write" invalid`},
	} {
		checkRefusal(t, (&Context{Evict: c.in}).Validate(), c.want)
	}
}

// A per-run override lays its set fields over the agent's, one by one, and an
// empty tool_results turns the policy on without discarding numbers below it.
func TestContextEvict_PolicyMergesPerField(t *testing.T) {
	base := &Context{Evict: &ContextEvict{DuplicatesTools: []string{"A"},
		ToolResults: &ContextEvictToolResults{OlderThanCalls: new(5), ExcludeTools: []string{"Path"}}}}
	out := MergeContext(base, &Context{Evict: &ContextEvict{DuplicatesChanged: new(true),
		ToolResults: &ContextEvictToolResults{MinChars: new(500)}}})
	r := out.Evict.ToolResults
	if *r.OlderThanCalls != 5 || *r.MinChars != 500 || r.KeepLast != nil || len(r.ExcludeTools) != 1 ||
		!out.Evict.DedupeChanged() || len(out.Evict.DuplicatesTools) != 1 {
		t.Errorf("merged = %+v / %+v", out.Evict, r)
	}
	on := MergeContext(&Context{Evict: &ContextEvict{}}, &Context{Evict: &ContextEvict{ToolResults: &ContextEvictToolResults{}}})
	if _, ok := on.Evict.AutoPolicy(); !ok {
		t.Error("an empty tool_results override did not turn the policy on")
	}
	cleared := MergeContext(base, &Context{Evict: &ContextEvict{DuplicatesTools: []string{}, ToolResults: &ContextEvictToolResults{ExcludeTools: []string{}}}})
	if len(cleared.Evict.DuplicatesTools) != 0 || len(cleared.Evict.ToolResults.ExcludeTools) != 0 {
		t.Error("an empty list did not clear the one below")
	}
	// Nothing is shared with the inputs.
	*out.Evict.ToolResults.OlderThanCalls = 99
	out.Evict.ToolResults.ExcludeTools[0] = "changed"
	if *base.Evict.ToolResults.OlderThanCalls != 5 || base.Evict.ToolResults.ExcludeTools[0] != "Path" {
		t.Error("the merge shares memory with its base")
	}
	c := base.Evict.Clone()
	c.DuplicatesTools[0] = "changed"
	if base.Evict.DuplicatesTools[0] != "A" {
		t.Error("Clone shares the list")
	}
}
