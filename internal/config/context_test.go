package config

import (
	"reflect"
	"testing"
)

// MergeContext overlays `over` onto `base` per field, as MergeCompaction does.
func TestMergeContext_PerFieldAndPrecedence(t *testing.T) {
	childDef := &Context{KeepLastN: new(8), RecapMaxChars: new(256), Reasoning: new("drop")}
	parent := &Context{Mode: new(ContextModeRecap), KeepLastN: new(4)}
	override := &Context{RecapMaxChars: new(512)}
	want := &Context{Mode: new(ContextModeRecap), KeepLastN: new(4), Reasoning: new("drop"), RecapMaxChars: new(512)}
	if got := MergeContext(MergeContext(childDef, parent), override); !reflect.DeepEqual(got, want) {
		t.Errorf("merged = %+v, want %+v", got, want)
	}
	if MergeContext(nil, nil) != nil || !reflect.DeepEqual(MergeContext(nil, parent), parent) {
		t.Error("nil must merge as nothing set: merge(nil, nil) = nil, merge(nil, x) = x")
	}
}

func TestContext_Validate(t *testing.T) {
	for _, c := range []struct {
		in   *Context
		want string // "" = accepted
	}{
		{nil, ""},
		{&Context{Mode: new(ContextModeAppend)}, ""},
		{&Context{Mode: new(ContextModeRecap)}, ""},
		{&Context{Mode: new(ContextModeAuto)}, ""},
		{&Context{Mode: new(ContextModeStateful), OnInvalidPatch: new("fail"), MaxPatchRetries: new(3), StateSchema: map[string]any{
			"type": "object", "properties": map[string]any{"count": map[string]any{"type": "integer"}}, "required": []any{"count"}}}, ""},
		{&Context{Reasoning: new("recap")}, ""},
		{&Context{Reasoning: new("drop")}, ""},
		{&Context{Reasoning: new("keep")}, ""},
		{&Context{Mode: new("bogus")}, `context.mode "bogus" invalid`},
		{&Context{Reasoning: new("summarize")}, `context.reasoning "summarize" invalid`},
		{&Context{KeepLastN: new(-1)}, "context.keep_last_n -1 must be >= 0"},
		{&Context{RecapMaxChars: new(-1)}, "context.recap_max_chars -1 must be >= 0"},
		{&Context{AutoRecapAtPct: new(40)}, "context.autorecap_at_pct 40 out of range [50,95]"},
		{&Context{AutoRecapAtPct: new(99)}, "context.autorecap_at_pct 99 out of range"},
		{&Context{OnInvalidPatch: new("ignore")}, `context.on_invalid_patch "ignore" invalid`},
		{&Context{MaxPatchRetries: new(-1)}, "context.max_patch_retries -1 must be >= 0"},
		{&Context{StateSchema: map[string]any{"type": "array"}}, `context.state_schema type "array" unsupported`},
		{&Context{StateSchema: map[string]any{"properties": "no"}}, "context.state_schema properties must be an object"},
	} {
		checkRefusal(t, c.in.Validate(), c.want)
	}
}

func TestContext_CloneAndMergeCoverEveryField(t *testing.T) {
	full := allFieldsSet[Context](t, map[string]string{"Mode": ContextModeStateful, "Reasoning": "recap", "OnInvalidPatch": "retry"})
	coversEveryField(t, full, (*Context).Clone, MergeContext, (*Context).IsZero)
	if err := full.Validate(); err != nil {
		t.Errorf("the all-fields-set Context failed Validate: %v", err)
	}
}
