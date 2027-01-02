package builtin

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// internalAgentFixture wires a History tool over a config that declares
// `memory/extractor` internal, and seeds one ordinary chat plus one extractor
// chat under the same user. Both are titled so `search` can reach them.
func internalAgentFixture(t *testing.T) (*History, string, string) {
	t.Helper()
	h, s := historyFixture(t)
	h.Cfg = &config.Config{Agents: map[string]config.AgentDef{
		"chat":             {},
		"memory/extractor": {Internal: true},
	}}
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	human := seedChat(t, s, "t1", "chat", "alice")
	maintenance := seedChat(t, s, "t1", "memory/extractor", "alice")
	for _, id := range []string{human, maintenance} {
		if err := s.SetSessionMeta(ctx, id, store.SessionMetaPatch{Title: strptr("berlin deploy")}); err != nil {
			t.Fatalf("SetSessionMeta: %v", err)
		}
	}
	return h, human, maintenance
}

func historyChatIDs(t *testing.T, h *History, req string) []string {
	t.Helper()
	res, _ := h.Execute(histCtx([]string{"user"}, "chat", "alice", "t1"), json.RawMessage(req))
	return chatIDs(t, res)
}

// A consolidation pass spawns one `memory/extractor` child per chat it reads,
// and every child is a session: on the live store 7 of the last 8 chats were
// extractor sessions. A person's chat list must not be mostly the runtime's own
// bookkeeping. An extractor's transcript contains the chat it read, so a search
// would match it too. They hold nothing sensitive, so a caller may ask for them
// (an operator debugging a bad pass).
func TestHistory_InternalAgentChatsAreHiddenUnlessAskedFor(t *testing.T) {
	h, human, maintenance := internalAgentFixture(t)
	noConfig := *h
	noConfig.Cfg = nil // as a bare History is built; nothing is declared internal
	for _, tc := range []struct {
		rule string
		h    *History
		call string
		want []string
	}{
		{"list", h, `{"op":"list","scope":"user"}`, []string{human}},
		{"search", h, `{"op":"search","scope":"user","query":"berlin"}`, []string{human}},
		{"list with include_internal", h, `{"op":"list","scope":"user","include_internal":true}`, []string{human, maintenance}},
		{"list without a config", &noConfig, `{"op":"list","scope":"user"}`, []string{human, maintenance}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			got := historyChatIDs(t, tc.h, tc.call)
			slices.Sort(got)
			slices.Sort(tc.want)
			if !slices.Equal(got, tc.want) {
				t.Errorf("chats = %v, want %v (human %s, maintenance %s)", got, tc.want, human, maintenance)
			}
		})
	}
	// Who listed one must be able to open it without asking again.
	mustDef(t, h, histCtx([]string{"user"}, "chat", "alice", "t1"), chatCall("get", "user", maintenance, ""))
}

// TestWithInternalAgents_UnionsAndDeduplicates covers the helper both tools
// share: the caller's own name must survive alongside the declared set, and a
// caller that IS internal must not appear twice (a duplicate in a NOT IN list is
// harmless in SQL but makes the placeholder run longer than the caller expects).
func TestWithInternalAgents_UnionsAndDeduplicates(t *testing.T) {
	cfg := &config.Config{Agents: map[string]config.AgentDef{
		"memory/consolidator": {Internal: true},
		"memory/extractor":    {Internal: true},
		"chat":                {},
	}}
	got := withInternalAgents(cfg, "memory/consolidator", "", "custom")
	want := []string{"custom", "memory/consolidator", "memory/extractor"}
	if len(got) != len(want) {
		t.Fatalf("withInternalAgents = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("withInternalAgents = %v, want %v (sorted, deduped, empties dropped)", got, want)
		}
	}
	if n := len(withInternalAgents(nil, "solo")); n != 1 {
		t.Errorf("nil config yielded %d names, want just the caller's own", n)
	}
}
