package config

import (
	"reflect"
	"testing"
)

// MergeCompaction overlays `over` onto `base` per field, the building block for
// the spawn precedence blend (per-spawn > parent-inherited > child def).
func TestMergeCompaction_PerFieldAndPrecedence(t *testing.T) {
	childDef := &Compaction{KeepLastN: new(8), TargetPercentage: new(20), KeepFirst: new(false)}
	parent := &Compaction{Enabled: new(true), KeepLastN: new(4)}
	override := &Compaction{TargetPercentage: new(30)}
	// What the parent set wins, the child fills the gaps the parent left unset,
	// the per-spawn override wins over both.
	want := &Compaction{Enabled: new(true), KeepLastN: new(4), KeepFirst: new(false), TargetPercentage: new(30)}
	if got := MergeCompaction(MergeCompaction(childDef, parent), override); !reflect.DeepEqual(got, want) {
		t.Errorf("merged = %+v, want %+v", got, want)
	}
	if MergeCompaction(nil, nil) != nil || !reflect.DeepEqual(MergeCompaction(nil, parent), parent) {
		t.Error("nil must merge as nothing set: merge(nil, nil) = nil, merge(nil, x) = x")
	}
}

func TestCompaction_Validate(t *testing.T) {
	for _, c := range []struct {
		in   *Compaction
		want string // "" = accepted
	}{
		{nil, ""},
		{&Compaction{Enabled: new(true), TargetPercentage: new(10), KeepLastN: new(4), AutoCompactAtPct: new(80), Model: new("haiku")}, ""},
		{&Compaction{TargetPercentage: new(5)}, "compaction.target_percentage 5 out of range [10,50]"},
		{&Compaction{TargetPercentage: new(60)}, "compaction.target_percentage 60 out of range"},
		{&Compaction{AutoCompactAtPct: new(40)}, "compaction.autocompact_at_pct 40 out of range [50,95]"},
		{&Compaction{AutoCompactAtPct: new(99)}, "compaction.autocompact_at_pct 99 out of range"},
		{&Compaction{KeepLastN: new(-1)}, "compaction.keep_last_n -1 must be >= 0"},
	} {
		checkRefusal(t, c.in.Validate(), c.want)
	}
}

// allFieldsSet sets EVERY field of T to a non-zero value that validates, by
// reflection, so a newly added field is populated without anyone remembering to
// add it here. A hand-written literal is exactly what goes stale. enums names
// the value of a string field that takes one of a few.
func allFieldsSet[T any](t *testing.T, enums map[string]string) *T {
	t.Helper()
	out := new(T)
	v := reflect.ValueOf(out).Elem()
	for i := 0; i < v.NumField(); i++ {
		f, name := v.Field(i), v.Type().Field(i).Name
		switch f.Kind() {
		case reflect.Pointer:
			elem := reflect.New(f.Type().Elem())
			switch elem.Elem().Kind() {
			case reflect.Bool:
				elem.Elem().SetBool(true)
			case reflect.Int:
				elem.Elem().SetInt(50) // in range for every int field, percentages included
			case reflect.Float64:
				elem.Elem().SetFloat(0.5) // in range for every sampling field
			case reflect.String:
				value := "x"
				if enums[name] != "" {
					value = enums[name]
				}
				elem.Elem().SetString(value)
			case reflect.Struct:
				// An empty block: its presence is the setting.
			default:
				t.Fatalf("%T.%s is a pointer to a %s: extend this helper", *out, name, elem.Elem().Kind())
			}
			f.Set(elem)
		case reflect.Slice: // stop sequences
			f.Set(reflect.ValueOf([]string{"x"}))
		case reflect.Map: // a JSON schema
			f.Set(reflect.ValueOf(map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}}))
		default:
			t.Fatalf("%T.%s is a %s, which cannot tell unset from zero: extend this helper if that is meant", *out, name, f.Kind())
		}
	}
	return out
}

// coversEveryField guards the sub-struct drift the AgentDef-level coverage test
// cannot see. mergeAgentDef and lookup.SubstrateAgentDef carry the sub-struct
// WHOLESALE, so a field added to it but forgotten in Clone, the merge or IsZero
// is silently dropped on every fork and every spawn-inherited override, with no
// compile error and no warning: the failure mode that cost twelve AgentDef
// fields once.
func coversEveryField[T any](t *testing.T, full *T, clone func(*T) *T, merge func(base, over *T) *T, isZero func(*T) bool) {
	t.Helper()
	want := reflect.ValueOf(full).Elem()
	cloned, merged := reflect.ValueOf(clone(full)).Elem(), reflect.ValueOf(merge(new(T), full)).Elem()
	for i := 0; i < want.NumField(); i++ {
		name, w := want.Type().Field(i).Name, want.Field(i)
		if got := cloned.Field(i); !reflect.DeepEqual(got.Interface(), w.Interface()) {
			t.Errorf("Clone gives %s = %v, want %v: a fork of an agent setting it loses the setting", name, got, w)
		} else if got.Pointer() == w.Pointer() {
			t.Errorf("Clone aliases %s instead of copying it", name)
		}
		if got := merged.Field(i); !reflect.DeepEqual(got.Interface(), w.Interface()) {
			t.Errorf("the merge gives %s = %v, want %v: an override of it is SILENTLY DISCARDED", name, got, w)
		}
		// Each field ALONE must defeat IsZero, or a def that sets only it collapses
		// to nil, hashes as one without the block, and deduplicates away.
		only := new(T)
		reflect.ValueOf(only).Elem().Field(i).Set(w)
		if isZero(only) {
			t.Errorf("IsZero ignores %s", name)
		}
	}
	if !isZero(new(T)) || !isZero(nil) {
		t.Error("an all-unset or nil block must be zero, or every agent without one re-hashes")
	}
}

func TestCompaction_CloneAndMergeCoverEveryField(t *testing.T) {
	full := allFieldsSet[Compaction](t, nil)
	coversEveryField(t, full, (*Compaction).Clone, MergeCompaction, (*Compaction).IsZero)
	if err := full.Validate(); err != nil {
		t.Errorf("the all-fields-set Compaction failed Validate: %v", err)
	}
}
