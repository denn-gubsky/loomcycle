package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func rootMetaOf(m map[string]json.RawMessage, err error) RootMetadata {
	return func(_ context.Context, root string) (map[string]json.RawMessage, error) {
		if root != "r_top" {
			return nil, errors.New("asked for " + root)
		}
		return m, err
	}
}

var topMeta = map[string]json.RawMessage{"project": json.RawMessage(`"atlas"`), "budget": json.RawMessage(`7`)}

var childIdent = Identity{Agent: "w", RunID: "r_child", ParentRunID: "r_top", RootRunID: "r_top"}

// Every hook is told the top run; only one that lists keys is sent metadata,
// and only the keys it lists.
func TestDispatcher_RootMetadataCarriesOnlyListedKeys(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
		want string // "" = the field is absent
	}{
		{"no keys", nil, ""},
		{"one of two", []string{"project"}, `{"project":"atlas"}`},
		{"a missing key is left out", []string{"project", "team"}, `{"project":"atlas"}`},
		{"none present", []string{"team"}, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, got := signedReceiver(t, http.StatusOK)
			s := NewSet()
			for _, p := range []Phase{PhasePre, PhasePost, PhaseAgentStart} {
				mustRegister(t, s, &Hook{Owner: "agent:w", Name: string(p), Phase: p, CallbackURL: srv.URL, RootMetadataKeys: tc.keys})
			}
			d := NewDispatcher(s, nil)
			d.SetRootMetadata(rootMetaOf(topMeta, nil))
			d.RunPre(context.Background(), childIdent, preCall())
			d.RunPost(context.Background(), childIdent, preCall(), ToolResult{Text: "ok"})
			d.RunGate(context.Background(), childIdent, PhaseAgentStart, LifecycleInfo{})
			calls := got()
			if len(calls) != 3 {
				t.Fatalf("calls = %d, want 3", len(calls))
			}
			for _, c := range calls {
				var body map[string]json.RawMessage
				if err := json.Unmarshal(c.body, &body); err != nil {
					t.Fatal(err)
				}
				if string(body["root_run_id"]) != `"r_top"` {
					t.Errorf("root_run_id = %s in %s", body["root_run_id"], c.body)
				}
				if string(body["root_metadata"]) != tc.want {
					t.Errorf("root_metadata = %s, want %q", body["root_metadata"], tc.want)
				}
				if strings.Contains(string(c.body), "budget") {
					t.Errorf("an unlisted key was sent: %s", c.body)
				}
			}
		})
	}
}

// Metadata that cannot be read is not reported as metadata the run lacks: the
// hook is not called, and its fail mode decides.
func TestDispatcher_UnreadableRootMetadataFailsTheCall(t *testing.T) {
	for name, setup := range map[string]func(*Dispatcher) Identity{
		"store fault": func(d *Dispatcher) Identity {
			d.SetRootMetadata(rootMetaOf(nil, errors.New("down")))
			return childIdent
		},
		"no reader": func(*Dispatcher) Identity { return childIdent },
		"a spawned run as its own root": func(d *Dispatcher) Identity {
			d.SetRootMetadata(rootMetaOf(topMeta, nil))
			return Identity{Agent: "w", RunID: "r_top", ParentRunID: "r_gone", RootRunID: "r_top"}
		},
		"unknown root": func(d *Dispatcher) Identity { d.SetRootMetadata(rootMetaOf(topMeta, nil)); return Identity{Agent: "w"} },
	} {
		for _, mode := range []FailMode{FailOpen, FailClosed} {
			srv, got := signedReceiver(t, http.StatusOK)
			s := NewSet()
			mustRegister(t, s, &Hook{Owner: "agent:w", Name: "gate", Phase: PhasePre, CallbackURL: srv.URL, FailMode: mode, RootMetadataKeys: []string{"project"}})
			d := NewDispatcher(s, nil)
			out := d.RunPre(context.Background(), setup(d), preCall())
			if (out.Deny != nil) != (mode == FailClosed) {
				t.Errorf("%s, fail_mode %s: deny = %+v", name, mode, out.Deny)
			}
			if n := len(got()); n != 0 {
				t.Errorf("%s: the hook was called %d times", name, n)
			}
		}
	}
}

func TestDef_RootMetadataKeysValidationAndHash(t *testing.T) {
	def := func(p Phase, keys ...string) Def {
		return Def{Event: p, Body: DefBody{Kind: BodyKindHTTP, URL: "https://h"}, RootMetadataKeys: keys}
	}
	many := strings.Split(strings.Repeat("k,", MaxRootMetadataKeys)+"k", ",")
	for i := range many {
		many[i] += strings.Repeat("x", i)
	}
	if err := def(PhasePre, many[:MaxRootMetadataKeys]...).Validate(); err != nil {
		t.Errorf("%d keys refused: %v", MaxRootMetadataKeys, err)
	}
	for name, d := range map[string]Def{
		"too many": def(PhasePre, many...),
		"empty":    def(PhasePre, ""),
		"long":     def(PhasePre, strings.Repeat("k", MaxRootMetadataKeyBytes+1)),
		"twice":    def(PhasePre, "a", "a"),
		"channel":  def(PhaseChannelPublish, "a"),
	} {
		if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "root_metadata_keys") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if SignDef("g", def(PhasePre)) == SignDef("g", def(PhasePre, "a")) {
		t.Error("root_metadata_keys does not take part in the content hash")
	}
	for _, d := range []Def{def(PhasePre), {Event: PhasePre, Body: def(PhasePre).Body, RootMetadataKeys: []string{}}} {
		if buf, _ := json.Marshal(d); strings.Contains(string(buf), "root_metadata_keys") {
			t.Errorf("an unset root_metadata_keys is serialized, so older hashes change: %s", buf)
		}
	}
}

// An inline webhook of a definition may list keys; a run request's own and a
// channel's may not.
func TestInline_RootMetadataKeysOnlyWhereADefinitionCarriesThem(t *testing.T) {
	entry := Entry{Inline: &Inline{Name: "gate", URL: "https://h", RootMetadataKeys: []string{"project"}}}
	events := EventHooks{PhasePre: {entry}}
	if err := events.Validate(""); err != nil {
		t.Fatalf("a definition's inline webhook refused: %v", err)
	}
	set := NewSet()
	if err := Resolve(context.Background(), Source{Owner: "agent:w"}, events, nil, nil, Permits{}, set); err != nil {
		t.Fatal(err)
	}
	if hs := set.Match("w", "Read", PhasePre); len(hs) != 1 || len(hs[0].RootMetadataKeys) != 1 {
		t.Fatalf("resolved = %+v, want the keys kept", hs)
	}
	for name, a := range map[string]Additions{
		"hooks":      {Hooks: events},
		"tool_hooks": {ToolHooks: ToolHooks{"Read": events}},
	} {
		if err := a.RefuseRootMetadata(); err == nil {
			t.Errorf("%s: a run's own webhook may list keys", name)
		}
	}
	if err := (Additions{Hooks: EventHooks{PhasePre: {{Ref: "gate"}}}}).RefuseRootMetadata(); err != nil {
		t.Errorf("a named HookDef refused: %v", err)
	}
	if err := ValidateChannelHooks(EventHooks{PhaseChannelPublish: {entry}}); err == nil {
		t.Error("a channel's webhook may list keys")
	}
}
