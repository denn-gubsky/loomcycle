package wsspec

import (
	"strings"
	"testing"
)

func TestValidChannelName_AcceptsOnlyTheDeclarableGrammar(t *testing.T) {
	cases := map[string]bool{
		"progress":                    true,
		"done":                        true,
		"a":                           true,
		"0":                           true,
		"job-1_status":                true,
		strings.Repeat("a", 32):       true,
		strings.Repeat("a", 33):       false,
		"":                            false,
		"_runtime":                    false, // the runtime's own, never declared
		"_x":                          false,
		"-x":                          false,
		"Progress":                    false,
		"a/b":                         false,
		"a.b":                         false,
		"a b":                         false,
		"@a":                          false,
		"é":                           false,
		"update":                      true, // D9 gives it a meaning, not a reservation
		strings.Repeat("a", 31) + "-": true,
	}
	for name, want := range cases {
		if got := ValidChannelName(name); got != want {
			t.Errorf("ValidChannelName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestSplit_InvertsStoredNameForWorkspaceChannelsOnly(t *testing.T) {
	for _, c := range []struct {
		stored, id, name string
		ok               bool
	}{
		{"_ws/ws_1/progress", "ws_1", "progress", true},
		{"_ws/ws_1/_runtime", "ws_1", "_runtime", true},
		{"_ws/ws_1/", "", "", false},
		{"_ws/ws_1", "", "", false},
		{"_ws//progress", "", "", false},
		{"_ws/ws_1/a/b", "", "", false},
		{"_ws/ws_1/_other", "", "", false},
		{"_ws/ws_1/Progress", "", "", false},
		{"_team/t/progress", "", "", false},
		{"progress", "", "", false},
		{"", "", "", false},
		{"@sim/progress", "", "", false},
	} {
		id, name, ok := Split(c.stored)
		if id != c.id || name != c.name || ok != c.ok {
			t.Errorf("Split(%q) = (%q, %q, %v), want (%q, %q, %v)", c.stored, id, name, ok, c.id, c.name, c.ok)
		}
	}
	for _, name := range []string{"progress", RuntimeChannel} {
		id, got, ok := Split(StoredName("ws_abc", name))
		if !ok || id != "ws_abc" || got != name {
			t.Errorf("Split(StoredName(ws_abc, %s)) = (%q, %q, %v)", name, id, got, ok)
		}
	}
	if s := StoredName("ws_abc", "done"); s != "_ws/ws_abc/done" || !strings.HasPrefix(s, WorkspaceChannelPrefix("ws_abc")) {
		t.Errorf("StoredName = %q", s)
	}
}

func TestParseRef_ReadsOnlyAWorkspaceAndAChannel(t *testing.T) {
	for _, c := range []struct {
		ref, ws, name string
		ok            bool
	}{
		{"@sim/progress", "sim", "progress", true},
		{"@sim/_runtime", "sim", "_runtime", true},
		{"@My.Work-1/done", "My.Work-1", "done", true},
		{"@sim/", "", "", false},
		{"@sim", "", "", false},
		{"@/progress", "", "", false},
		{"@sim/a/b", "", "", false},
		{"@sim/_x", "", "", false},
		{"sim/progress", "", "", false},
		{"@@sim/progress", "@sim", "progress", true}, // the workspace's own name rule refuses it at lookup
		{"_ws/ws_1/progress", "", "", false},
		{"", "", "", false},
	} {
		ws, name, ok := ParseRef(c.ref)
		if ws != c.ws || name != c.name || ok != c.ok {
			t.Errorf("ParseRef(%q) = (%q, %q, %v), want (%q, %q, %v)", c.ref, ws, name, ok, c.ws, c.name, c.ok)
		}
	}
}

func TestIsReservedChannelName_RefusesBothWorkspaceSpellings(t *testing.T) {
	cases := map[string]bool{
		"_ws/ws_1/progress": true,
		"_ws/":              true,
		"_ws":               false,
		"@sim/progress":     true,
		"@":                 true,
		"progress":          false,
		"_team/t/x":         false, // teamspec's to refuse
		"ws/x":              false,
		"a@b":               false,
	}
	for name, want := range cases {
		if got := IsReservedChannelName(name); got != want {
			t.Errorf("IsReservedChannelName(%q) = %v, want %v", name, got, want)
		}
	}
}
