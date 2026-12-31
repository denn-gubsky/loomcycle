package builtin

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// Every field of the context block changes what a run does, so each one must
// reach the content hash: a create that changes only that field is compared
// with the active row by hash, and an unhashed field makes it a "duplicate"
// that silently keeps the old value. Walks config.Context by reflection so a
// field added later fails here until signFromMergedDef maps it.
func TestSignFromMergedDef_EveryContextFieldIsContent(t *testing.T) {
	base := staticToMergedDef(config.AgentDef{Tier: "middle", SystemPrompt: "s", Tools: []string{"Read"}})
	before := signFromMergedDef("a", base)

	typ := reflect.TypeOf(config.Context{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		cx := &config.Context{}
		fv := reflect.ValueOf(cx).Elem().Field(i)
		switch f.Type.Kind() {
		case reflect.Pointer:
			p := reflect.New(f.Type.Elem())
			switch p.Elem().Kind() {
			case reflect.String:
				p.Elem().SetString("x")
			case reflect.Int:
				p.Elem().SetInt(1)
			case reflect.Bool:
				p.Elem().SetBool(true)
			}
			fv.Set(p)
		case reflect.Map:
			fv.Set(reflect.ValueOf(map[string]any{"type": "object"}))
		default:
			t.Fatalf("context.%s has kind %s: teach this test to set it", f.Name, f.Type.Kind())
		}
		def := base
		def.Context = cx
		if got := signFromMergedDef("a", def); got == before {
			t.Errorf("context.%s is not in the content hash: a create changing only it would be deduplicated", f.Name)
		}
	}
}

// The path the hash gap broke: a second create that differs only in
// context.recall must mint a new version, not return the active one.
func TestAgentDef_CreateChangingOnlyContextRecallIsANewVersion(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()

	first, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"rc","overlay":{"tier":"middle","system_prompt":"s","context":{"mode":"recap"}}}`))
	if first.IsError {
		t.Fatalf("create: %s", first.Text)
	}
	second, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"rc","overlay":{"tier":"middle","system_prompt":"s","context":{"mode":"recap","recall":true}}}`))
	if second.IsError {
		t.Fatalf("second create: %s", second.Text)
	}
	a, b := decodeResult(t, first.Text), decodeResult(t, second.Text)
	if d, _ := b["deduplicated"].(bool); d || a["def_id"] == b["def_id"] {
		t.Errorf("a create that turns context.recall on was deduplicated: %s", second.Text)
	}
}

// The same for the fields inside context.evict: each changes what a run
// evicts, so a create that changes only one is new content.
func TestSignFromMergedDef_EveryEvictFieldIsContent(t *testing.T) {
	base := staticToMergedDef(config.AgentDef{Tier: "middle", SystemPrompt: "s", Tools: []string{"Read"}})
	base.Context = &config.Context{Evict: &config.ContextEvict{}}
	seen := map[string]string{"": signFromMergedDef("a", base)}
	check := func(name string, ev *config.ContextEvict) {
		t.Helper()
		def := base
		def.Context = &config.Context{Evict: ev}
		got := signFromMergedDef("a", def)
		for other, h := range seen {
			if h == got {
				t.Errorf("context.evict.%s hashes like %q: a create changing only it would be deduplicated", name, other)
			}
		}
		seen[name] = got
	}
	set := func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Pointer:
			p := reflect.New(v.Type().Elem())
			switch p.Elem().Kind() {
			case reflect.String:
				p.Elem().SetString("now")
			case reflect.Int:
				p.Elem().SetInt(7)
			case reflect.Bool:
				p.Elem().SetBool(true)
			}
			v.Set(p)
		case reflect.Slice:
			v.Set(reflect.ValueOf([]string{"T"}))
		default:
			t.Fatalf("kind %s: teach this test to set it", v.Kind())
		}
	}
	typ := reflect.TypeOf(config.ContextEvict{})
	for i := 0; i < typ.NumField(); i++ {
		ev := &config.ContextEvict{}
		set(reflect.ValueOf(ev).Elem().Field(i))
		check(typ.Field(i).Name, ev)
	}
	rt := reflect.TypeOf(config.ContextEvictToolResults{})
	for i := 0; i < rt.NumField(); i++ {
		r := &config.ContextEvictToolResults{}
		set(reflect.ValueOf(r).Elem().Field(i))
		check("tool_results."+rt.Field(i).Name, &config.ContextEvict{ToolResults: r})
	}
}
