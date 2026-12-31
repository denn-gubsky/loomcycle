package config

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func evictApply(t *testing.T, c *Context) string {
	t.Helper()
	if c == nil || c.Evict == nil {
		t.Fatalf("the evict block is gone: %+v", c)
	}
	if c.Evict.Apply == nil {
		return ""
	}
	return *c.Evict.Apply
}

// The block's presence is the grant, so an empty one has to survive every
// step that treats "nothing set" as absent.
func TestContextEvict_EmptyBlockSurvivesYAMLCloneAndMerge(t *testing.T) {
	var c Context
	if err := yaml.Unmarshal([]byte("evict: {}\n"), &c); err != nil {
		t.Fatal(err)
	}
	if c.IsZero() {
		t.Error("IsZero drops a context whose only content is evict: {}")
	}
	if got := evictApply(t, c.Clone()); got != "" {
		t.Errorf("clone apply = %q, want unset", got)
	}
	if got := evictApply(t, MergeContext(nil, &c)); got != "" {
		t.Errorf("merge onto nothing: apply = %q, want unset", got)
	}
	keep := 3
	if got := evictApply(t, MergeContext(&c, &Context{KeepLastN: &keep})); got != "" {
		t.Errorf("merge under an unrelated override: apply = %q, want unset", got)
	}
}

func TestContextEvict_MergesPerField(t *testing.T) {
	now, deferred := ContextEvictApplyNow, ContextEvictApplyDeferred
	base := &Context{Evict: &ContextEvict{Apply: &now}}
	if got := evictApply(t, MergeContext(base, &Context{Evict: &ContextEvict{}})); got != now {
		t.Errorf("an empty block over apply=now: %q, want now kept", got)
	}
	out := MergeContext(base, &Context{Evict: &ContextEvict{Apply: &deferred}})
	if got := evictApply(t, out); got != deferred {
		t.Errorf("apply = %q, want the override's deferred", got)
	}
	*out.Evict.Apply = "changed"
	if *base.Evict.Apply != ContextEvictApplyNow || deferred != ContextEvictApplyDeferred {
		t.Error("the merge aliases one of its inputs")
	}
}

func TestContextEvict_ValidateAcceptsOnlyKnownApply(t *testing.T) {
	for _, ok := range []string{ContextEvictApplyDeferred, ContextEvictApplyNow} {
		if err := (&Context{Evict: &ContextEvict{Apply: &ok}}).Validate(); err != nil {
			t.Errorf("apply %q refused: %v", ok, err)
		}
	}
	if err := (&Context{Evict: &ContextEvict{}}).Validate(); err != nil {
		t.Errorf("an empty block is refused: %v", err)
	}
	for _, bad := range []string{"", "later", "Now"} {
		if err := (&Context{Evict: &ContextEvict{Apply: &bad}}).Validate(); err == nil {
			t.Errorf("apply %q accepted", bad)
		}
	}
}

func eint(v int) *int    { return &v }
func ebool(v bool) *bool { return &v }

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
	p, _ = (&ContextEvict{ToolResults: &ContextEvictToolResults{OlderThanCalls: eint(4), MinChars: eint(0), KeepLast: eint(0), ExcludeTools: []string{"Path"}}}).AutoPolicy()
	if p.OlderThanCalls != 4 || p.MinChars != 0 || p.KeepLast != 0 || len(p.ExcludeTools) != 1 {
		t.Errorf("set values = %+v", p)
	}
	if (&ContextEvict{Duplicates: ebool(false)}).DedupeSame() || !(&ContextEvict{DuplicatesChanged: ebool(true)}).DedupeChanged() {
		t.Error("the duplicates switches are not read")
	}
}

func TestContextEvict_ValidateRefusesBadPolicyValues(t *testing.T) {
	long := make([]string, 65)
	for i := range long {
		long[i] = "T"
	}
	for name, e := range map[string]*ContextEvict{
		"age 0":                {ToolResults: &ContextEvictToolResults{OlderThanCalls: eint(0)}},
		"negative size":        {ToolResults: &ContextEvictToolResults{MinChars: eint(-1)}},
		"negative keep":        {ToolResults: &ContextEvictToolResults{KeepLast: eint(-1)}},
		"empty excluded name":  {ToolResults: &ContextEvictToolResults{ExcludeTools: []string{""}}},
		"signed excluded name": {ToolResults: &ContextEvictToolResults{ExcludeTools: []string{"-Path"}}},
		"too many names":       {ToolResults: &ContextEvictToolResults{ExcludeTools: long}},
		"bare minus":           {DuplicatesTools: []string{"-"}},
		"double minus":         {DuplicatesTools: []string{"--Read"}},
		"name with a space":    {DuplicatesTools: []string{"Read Write"}},
	} {
		if err := (&Context{Evict: e}).Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	ok := &ContextEvict{DuplicatesTools: []string{"mcp__x__plan_get", "-Read", "Document.get_chunk", "-Path.ls"},
		ToolResults: &ContextEvictToolResults{OlderThanCalls: eint(1), MinChars: eint(0), KeepLast: eint(0), ExcludeTools: []string{"Path", "Document.query_documents"}}}
	if err := (&Context{Evict: ok}).Validate(); err != nil {
		t.Errorf("valid block refused: %v", err)
	}
}

// A per-run override lays its set fields over the agent's, one by one, and an
// empty tool_results turns the policy on without discarding numbers below it.
func TestContextEvict_PolicyMergesPerField(t *testing.T) {
	base := &Context{Evict: &ContextEvict{DuplicatesTools: []string{"A"},
		ToolResults: &ContextEvictToolResults{OlderThanCalls: eint(5), ExcludeTools: []string{"Path"}}}}
	out := MergeContext(base, &Context{Evict: &ContextEvict{DuplicatesChanged: ebool(true),
		ToolResults: &ContextEvictToolResults{MinChars: eint(500)}}})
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
