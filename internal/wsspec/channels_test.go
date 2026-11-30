package wsspec

import "testing"

func TestIsWorkspaceChannelPrefix_AcceptsOnlyOneWholeWorkspace(t *testing.T) {
	cases := map[string]bool{
		"_ws/ws_1/":     true,
		"_ws/a/":        true,
		"_ws/ws_%_1/":   true, // wildcards are the store's to escape, not refused here
		"_ws/":          false,
		"_ws//":         false,
		"_ws/ws_1":      false,
		"_ws/ws_1/x":    false,
		"_ws/ws_1/x/":   false,
		"_ws/a/b/":      false,
		"ws/ws_1/":      false,
		"_team/ws_1/":   false,
		"":              false,
		"/_ws/ws_1/":    false,
		"_WS/ws_1/":     false,
		"_ws/ws_1//":    false,
		"_ws/ws 1/":     true, // the id's own rule is the workspace's, not the prefix's
		"_ws/ws_1/_ws/": false,
	}
	for p, want := range cases {
		if got := IsWorkspaceChannelPrefix(p); got != want {
			t.Errorf("IsWorkspaceChannelPrefix(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestWorkspaceChannelPrefix_IsAcceptedForAnID(t *testing.T) {
	p := WorkspaceChannelPrefix("ws_abc")
	if p != "_ws/ws_abc/" || !IsWorkspaceChannelPrefix(p) {
		t.Fatalf("WorkspaceChannelPrefix = %q", p)
	}
}
