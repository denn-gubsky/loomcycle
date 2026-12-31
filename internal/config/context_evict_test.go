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
