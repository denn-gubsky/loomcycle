package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/memory/eval"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// historyFixture opens an in-memory sqlite store and returns a wired History
// tool alongside it.
func historyFixture(t *testing.T) (*History, store.Store) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return &History{Store: s}, s
}

// histCtx builds a run ctx with the given identity + granted history scopes.
func histCtx(scopes []string, agent, user, tenant string) context.Context {
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{
		AgentID:  "a_caller",
		UserID:   user,
		TenantID: tenant,
	})
	ctx = tools.WithAgentName(ctx, agent)
	return tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.History = tools.HistoryPolicyValue{Scopes: scopes} })
}

// seedChat creates a session (a "chat") owned by (tenant, agent, user).
func seedChat(t *testing.T, s store.Store, tenant, agent, user string) string {
	t.Helper()
	sess, err := s.CreateSession(context.Background(), tenant, agent, user)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return sess.ID
}

func chatIDs(t *testing.T, res tools.Result) []string {
	t.Helper()
	if res.IsError {
		t.Fatalf("list: %s", res.Text)
	}
	var out struct {
		Chats []struct {
			SessionID string `json:"session_id"`
		} `json:"chats"`
		Total int64 `json:"total"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode list: %v (%s)", err, res.Text)
	}
	ids := make([]string, 0, len(out.Chats))
	for _, c := range out.Chats {
		ids = append(ids, c.SessionID)
	}
	return ids
}

// alice is the caller most tests use: her run of agentA in t1, which may see
// that agent's own chats.
func alice() context.Context { return histCtx([]string{"self"}, "agentA", "alice", "t1") }

// chatCall is op on one chat, in scope; more is further arguments, each with
// its comma.
func chatCall(op, scope, id, more string) string {
	return fmt.Sprintf(`{"op":%q,"scope":%q,"session_id":%q%s}`, op, scope, id, more)
}

func TestHistory_Refusals(t *testing.T) {
	h, s := historyFixture(t)
	id := seedChat(t, s, "t1", "agentA", "alice")
	wantCallsRefused(t, h, alice(), []refusedCall{
		{"a scope there is not", `{"op":"list","scope":"planet"}`, "planet"},
		{"an op there is not", `{"op":"frobnicate","scope":"self"}`, `unknown op "frobnicate"`},
		// A typo like "complete" gave an empty page.
		{"a status there is not", `{"op":"list","scope":"self","status":"complete"}`, `"complete"`},
		{"search without a query", `{"op":"search","scope":"self"}`, "search requires a non-empty query"},
		{"recap without a summarizer", chatCall("recap", "self", id, ""), "recap not configured"},
		{"related without an embedder", chatCall("related", "self", id, ""), "related requires an embedder"},
	})
	h.Embedder = eval.NewDeterministicEmbedder(64)
	wantCallsRefused(t, h, alice(), []refusedCall{
		{"related to nothing", `{"op":"related","scope":"self"}`, "related requires session_id or query"},
	})
	wantCallsRefused(t, &History{}, alice(), []refusedCall{{"no store", `{"op":"list"}`, "not configured (no Store backend)"}})
}

// Which chats each scope lists, and that a scope whose identity the run does
// not carry, or that it was not granted, is refused.
func TestHistory_ScopeDecidesWhichChatsAreListed(t *testing.T) {
	h, s := historyFixture(t)
	names := map[string]string{}
	for _, c := range [][3]string{{"t1", "agentA", "alice"}, {"t1", "agentB", "alice"}, {"t1", "agentA", "bob"}, {"t2", "agentA", "alice"}} {
		names[seedChat(t, s, c[0], c[1], c[2])] = strings.Join(c[:], "/")
	}
	every := []string{"self", "user", "tenant", "global"}
	for _, tc := range []struct {
		rule        string
		granted     []string
		agent, user string
		scope       string
		want        []string
		refused     string
	}{
		{"self is the agent's own", every, "agentA", "alice", "self", []string{"t1/agentA/alice", "t1/agentA/bob"}, ""},
		{"user is the user's, by any agent", every, "agentA", "alice", "user", []string{"t1/agentA/alice", "t1/agentB/alice"}, ""},
		{"tenant is the whole tenant", every, "agentA", "alice", "tenant", []string{"t1/agentA/alice", "t1/agentA/bob", "t1/agentB/alice"}, ""},
		{"global is every tenant", every, "agentA", "alice", "global", []string{"t1/agentA/alice", "t1/agentA/bob", "t1/agentB/alice", "t2/agentA/alice"}, ""},

		{"nothing granted", nil, "agentA", "alice", "self", nil, "no history_scope policy (default-deny)"},
		// Policy resolution takes global from a caller that is no admin.
		{"global not granted", []string{"self", "user", "tenant"}, "agentA", "alice", "global", nil, `scope "global" not permitted`},
		// An empty user dropped the owner filter, so the list had every
		// user's chats in the tenant.
		{"user scope without a user", every, "agentA", "", "user", nil, "user scope needs a user identity"},
		// An operator's call outside a run.
		{"self scope without an agent", every, "", "alice", "self", nil, "self scope needs an agent identity"},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			res := execDef(t, h, histCtx(tc.granted, tc.agent, tc.user, "t1"), `{"op":"list","scope":"`+tc.scope+`"}`)
			if tc.refused != "" {
				wantRefused(t, res, "list", tc.refused)
				return
			}
			var got []string
			for _, id := range chatIDs(t, res) {
				got = append(got, names[id])
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("chats = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestHistory_ListPagesSmallInsideARun: inside a run an omitted limit is 10, not
// 50 — measured on local models, the 50-chat page was 16-17K characters of
// metadata for a question the first rows answer — and the page says how to read on.
func TestHistory_ListPagesSmallInsideARun(t *testing.T) {
	h, s := historyFixture(t)
	for i := 0; i < 12; i++ {
		seedChat(t, s, "t1", "agentA", "alice")
	}
	list := func(ctx context.Context, req string) map[string]any { return mustDef(t, h, ctx, req) }
	// The limit applied is echoed, not the 0 asked for: a client pages by it.
	if got := list(alice(), `{"op":"list","scope":"self"}`); got["limit"] != float64(50) || len(got["chats"].([]any)) != 12 {
		t.Errorf("off-run page: limit=%v chats=%d, want 50 and all 12", got["limit"], len(got["chats"].([]any)))
	}
	inRun := tools.WithRunID(alice(), "r_reader")

	first := list(inRun, `{"op":"list","scope":"self"}`)
	if first["limit"] != float64(10) || len(first["chats"].([]any)) != 10 ||
		first["has_more"] != true || first["next_offset"] != float64(10) {
		t.Errorf("in-run first page: limit=%v chats=%d has_more=%v next_offset=%v",
			first["limit"], len(first["chats"].([]any)), first["has_more"], first["next_offset"])
	}
	rest := list(inRun, `{"op":"list","scope":"self","offset":10}`)
	if len(rest["chats"].([]any)) != 2 || rest["has_more"] != false || rest["next_offset"] != nil {
		t.Errorf("in-run second page: chats=%d has_more=%v next_offset=%v",
			len(rest["chats"].([]any)), rest["has_more"], rest["next_offset"])
	}
	// An explicit limit is honoured inside a run too.
	if got := list(inRun, `{"op":"list","scope":"self","limit":12}`); len(got["chats"].([]any)) != 12 {
		t.Errorf("explicit limit 12 returned %d chats", len(got["chats"].([]any)))
	}
}

// Another tenant's chat, and under self scope another agent's, reads to every
// op as an id that does not exist: the message repeats only what the caller
// sent, so it does not tell that the chat is there. Nothing is written, and the
// costly summarizer is not started.
func TestHistory_AnOutOfScopeChatReadsAsMissing(t *testing.T) {
	h, s := historyFixture(t)
	h.Recap = func(context.Context, string) (string, error) {
		t.Error("the summarizer ran for a chat out of scope")
		return "should not happen", nil
	}
	elsewhere := seedChat(t, s, "t2", "agentB", "bob")
	sibling := seedChat(t, s, "t1", "agentB", "alice")
	ctx := histCtx([]string{"self", "tenant"}, "agentA", "alice", "t1")
	missing := execDef(t, h, ctx, chatCall("get", "tenant", "does-not-exist", ""))
	for _, tc := range []struct{ rule, op, scope, id, more string }{
		{"a missing id", "get", "tenant", "does-not-exist", ""},
		{"get in another tenant", "get", "tenant", elsewhere, ""},
		{"rename in another tenant", "rename", "tenant", elsewhere, `,"title":"pwned"`},
		{"recap in another tenant", "recap", "tenant", elsewhere, ""},
		{"resume in another tenant", "resume", "tenant", elsewhere, ""},
		{"get of another agent's chat", "get", "self", sibling, ""},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			res := execDef(t, h, ctx, chatCall(tc.op, tc.scope, tc.id, tc.more))
			if want := fmt.Sprintf("history: chat %q not found", tc.id); !res.IsError || res.Text != want {
				t.Errorf("answer = %q (error %v), want %q", res.Text, res.IsError, want)
			}
			// A permission category, or another next step, would say that the
			// row exists.
			if res.Error == nil || missing.Error == nil || res.Error.Category != missing.Error.Category ||
				res.Error.Description != missing.Error.Description || res.Error.Category == tools.CategoryPermission {
				t.Errorf("classified as %+v, a missing chat as %+v", res.Error, missing.Error)
			}
		})
	}
	sess, err := s.GetSession(context.Background(), elsewhere)
	if err != nil || sess.Title != "" {
		t.Errorf("the refused rename left title %q (%v)", sess.Title, err)
	}
}

// What a write to a chat's metadata does to the lists that follow. other is a
// chat of the same owner that is not written.
func TestHistory_AWriteShowsInTheList(t *testing.T) {
	for _, tc := range []struct {
		rule, op, more string
		list           string
		want           []string
	}{
		{"rename", "rename", `,"title":"Launch planning"`, `"title_contains":"launch"`, []string{"chat"}},
		{"annotate", "annotate", `,"description":"Q3 roadmap","tags":["q3","planning"]`, `"tag":"q3"`, []string{"chat"}},
		{"search by title", "rename", `,"title":"Launch planning"`, `"query":"planning"`, []string{"chat"}},
		// The newest chat is first, unless an older one is pinned.
		{"not pinned", "rename", `,"title":"x"`, `"include_archived":false`, []string{"other", "chat"}},
		{"pin", "pin", "", `"include_archived":false`, []string{"chat", "other"}},
		{"archive hides", "archive", "", `"include_archived":false`, []string{"other"}},
		{"archived when asked for", "archive", "", `"include_archived":true`, []string{"other", "chat"}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			h, s := historyFixture(t)
			id := seedChat(t, s, "t1", "agentA", "alice")
			names := map[string]string{id: "chat"}
			time.Sleep(2 * time.Millisecond) // the lists sort by time
			names[seedChat(t, s, "t1", "agentA", "alice")] = "other"
			mustDef(t, h, alice(), chatCall(tc.op, "self", id, tc.more))
			op := "list"
			if strings.Contains(tc.list, "query") {
				op = "search"
			}
			var got []string
			for _, id := range chatIDs(t, execDef(t, h, alice(), `{"op":"`+op+`","scope":"self",`+tc.list+`}`)) {
				got = append(got, names[id])
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("%s with %s = %v, want %v", op, tc.list, got, tc.want)
			}
		})
	}
}

func TestHistory_AnnotateStoresDescriptionAndTags(t *testing.T) {
	h, s := historyFixture(t)
	id := seedChat(t, s, "t1", "agentA", "alice")
	mustDef(t, h, alice(), chatCall("annotate", "self", id, `,"description":"Q3 roadmap","tags":["q3","planning"]`))
	sess, err := s.GetSession(context.Background(), id)
	if err != nil || sess.Description != "Q3 roadmap" || !slices.Equal(sess.Tags, []string{"q3", "planning"}) {
		t.Errorf("stored %q %v (%v), want Q3 roadmap [q3 planning]", sess.Description, sess.Tags, err)
	}
}

// seedFinishedChat is one of alice's chats with one finished run.
func seedFinishedChat(t *testing.T, s store.Store) string {
	t.Helper()
	bg := context.Background()
	id := seedChat(t, s, "t1", "agentA", "alice")
	run, err := s.CreateRun(bg, id, store.RunIdentity{AgentID: "a_run", UserID: "alice", TenantID: "t1"})
	must(t, err)
	must(t, s.AppendEvent(bg, run.ID, "text", []byte(`{"text":"hello world"}`)))
	must(t, s.FinishRun(bg, run.ID, store.RunCompleted, "end_turn", store.Usage{InputTokens: 10, OutputTokens: 5}, ""))
	return id
}

func TestHistory_GetReturnsTheTranscriptAndTheRunTotals(t *testing.T) {
	h, s := historyFixture(t)
	id := seedFinishedChat(t, s)
	out := mustDef(t, h, alice(), chatCall("get", "self", id, ""))
	for path, want := range map[string]float64{"chat.run_count": 1, "chat.input_tokens": 10, "chat.output_tokens": 5} {
		if got := atPath(out, path); got != want {
			t.Errorf("%s = %v, want %v", path, got, want)
		}
	}
	if events, _ := out["transcript"].([]any); len(events) != 1 || atPath(events[0], "type") != "text" {
		t.Errorf("transcript = %v, want the one text event", out["transcript"])
	}
	md, _ := mustDef(t, h, alice(), chatCall("get", "self", id, `,"format":"markdown"`))["markdown"].(string)
	if !strings.Contains(md, "hello world") {
		t.Errorf("markdown = %q, want the run's text in it", md)
	}
}

// Recap asks the summarizer each time and keeps the newest summary in place of
// the one before; get then shows it.
func TestHistory_RecapStoresTheNewestSummary(t *testing.T) {
	h, s := historyFixture(t)
	id := seedChat(t, s, "t1", "agentA", "alice")
	calls := 0
	h.Recap = func(_ context.Context, sessionID string) (string, error) {
		if sessionID != id {
			t.Errorf("summarizer asked for %q, want %q", sessionID, id)
		}
		calls++
		return fmt.Sprintf("summary v%d", calls), nil
	}
	for _, want := range []string{"summary v1", "summary v2"} {
		out := mustDef(t, h, alice(), chatCall("recap", "self", id, ""))
		if out["summary"] != want || atPath(out, "chat.summary") != want {
			t.Errorf("recap = %v, want %s in summary and chat.summary", out, want)
		}
		if got := atPath(mustDef(t, h, alice(), chatCall("get", "self", id, "")), "chat.summary"); got != want {
			t.Errorf("get's summary = %v, want %s", got, want)
		}
	}
	if sess, err := s.GetSession(context.Background(), id); err != nil || sess.SummaryUpdatedAt.IsZero() {
		t.Errorf("summary_updated_at = %v (%v), want it set", sess.SummaryUpdatedAt, err)
	}
}

// Resume gives what is needed to continue the chat; it starts no run.
func TestHistory_ResumeReturnsTheHandle(t *testing.T) {
	h, s := historyFixture(t)
	id := seedFinishedChat(t, s)
	got, _ := mustDef(t, h, alice(), chatCall("resume", "self", id, ""))["resume"].(map[string]any)
	for key, want := range map[string]string{"session_id": id, "agent": "agentA", "tenant_id": "t1", "user_id": "alice", "status": string(store.RunCompleted)} {
		if got[key] != want {
			t.Errorf("%s = %v, want %s", key, got[key], want)
		}
	}
	if hint, _ := got["hint"].(string); hint == "" {
		t.Error("the handle has no hint")
	}
	if chat := mustDef(t, h, alice(), chatCall("get", "self", id, "")); atPath(chat, "chat.run_count") != float64(1) {
		t.Errorf("run_count = %v after resume, want 1", atPath(chat, "chat.run_count"))
	}
}

func strptr(s string) *string { return &s }

// seedEmbedding indexes a chat with the vector emb produces for text — the
// direct way to populate the op=related index across tenants in a test (the
// store copies the owning tenant/user/agent from the session itself).
func seedEmbedding(t *testing.T, s store.Store, emb providers.Embedder, sessionID, text string) {
	t.Helper()
	vecs, err := emb.Embed(context.Background(), []string{text})
	if err != nil || len(vecs) == 0 {
		t.Fatalf("embed: %v", err)
	}
	if err := s.SessionEmbedUpsert(context.Background(), sessionID, store.SessionEmbedding{
		Provider: emb.Provider(), Model: emb.Model(), Dimension: len(vecs[0]), Vector: vecs[0],
	}); err != nil {
		t.Fatalf("SessionEmbedUpsert: %v", err)
	}
}

// relatedResult decodes the op=related response envelope.
type relatedResult struct {
	Related []struct {
		SessionID string  `json:"session_id"`
		Score     float64 `json:"score"`
	} `json:"related"`
	Count           int    `json:"count"`
	SourceSessionID string `json:"source_session_id"`
	Query           string `json:"query"`
}

func decodeRelated(t *testing.T, res tools.Result) relatedResult {
	t.Helper()
	if res.IsError {
		t.Fatalf("related: %s", res.Text)
	}
	var out relatedResult
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatalf("decode related: %v (%s)", err, res.Text)
	}
	return out
}

func relatedIDs(r relatedResult) []string {
	ids := make([]string, 0, len(r.Related))
	for _, x := range r.Related {
		ids = append(ids, x.SessionID)
	}
	return ids
}

// Related ranks the chats in scope by likeness to a chat or to a text.
func TestHistory_RelatedRanksTheChatsInScope(t *testing.T) {
	h, s := historyFixture(t)
	emb := eval.NewDeterministicEmbedder(64)
	h.Embedder = emb
	// A chat is matched by its title and summary: src shares words with near
	// and none with far.
	const text = "kubernetes deployment\nrollout strategy"
	src := seedChat(t, s, "t1", "agentA", "alice")
	must(t, s.SetSessionMeta(context.Background(), src, store.SessionMetaPatch{Title: strptr("kubernetes deployment"), Summary: strptr("rollout strategy")}))
	near, far := seedChat(t, s, "t1", "agentA", "alice"), seedChat(t, s, "t1", "agentA", "alice")
	// The same text in another tenant: the scope comes before likeness.
	elsewhere := seedChat(t, s, "t2", "agentB", "bob")
	seedEmbedding(t, s, emb, src, text)
	seedEmbedding(t, s, emb, near, "kubernetes deployment scaling and rollout")
	seedEmbedding(t, s, emb, far, "grocery shopping list milk eggs bread")
	seedEmbedding(t, s, emb, elsewhere, text)

	for _, tc := range []struct {
		rule, scope, args string
		without           []string
	}{
		{"to a chat, which is not its own match", "self", `"session_id":"` + src + `"`, []string{src, elsewhere}},
		{"to a chat, in the whole tenant", "tenant", `"session_id":"` + src + `"`, []string{src, elsewhere}},
		{"to a text", "self", `"query":"scaling a kubernetes deployment"`, []string{elsewhere}},
	} {
		t.Run(tc.rule, func(t *testing.T) {
			ctx := histCtx([]string{"self", "tenant"}, "agentA", "alice", "t1")
			out := decodeRelated(t, execDef(t, h, ctx, `{"op":"related","scope":"`+tc.scope+`",`+tc.args+`}`))
			ids := relatedIDs(out)
			if len(ids) == 0 || ids[0] != near {
				t.Errorf("related = %v, want %s first", ids, near)
			}
			for _, id := range tc.without {
				if contains(ids, id) {
					t.Errorf("related = %v, must not hold %s", ids, id)
				}
			}
			if !strings.Contains(tc.args, out.SourceSessionID) || !strings.Contains(tc.args, out.Query) || out.SourceSessionID+out.Query == "" {
				t.Errorf("echoed source %q and query %q, want those of %s", out.SourceSessionID, out.Query, tc.args)
			}
		})
	}
}

func indexOf(ids []string, want string) int {
	for i, id := range ids {
		if id == want {
			return i
		}
	}
	return -1
}

// A no-trace chat holds markers, not a conversation: nothing may put words
// on it, and there is nothing in it to resume from. Reading it is allowed.
func TestHistory_ANoTraceChatTakesNoTitleNoteOrSummary(t *testing.T) {
	h, s := historyFixture(t)
	bg := context.Background()
	id := seedChat(t, s, "t1", "agentA", "alice")
	_, err := s.CreateRun(bg, id, store.RunIdentity{AgentID: "a_quiet", Retention: retentionmode.None})
	must(t, err)
	for op, more := range map[string]string{"rename": `,"title":"a secret title"`, "annotate": `,"description":"a secret note"`, "recap": "", "resume": ""} {
		wantRefused(t, execDef(t, h, alice(), chatCall(op, "self", id, more)), op, "not retained")
	}
	if sess, err := s.GetSession(bg, id); err != nil || sess.Title != "" || sess.Description != "" || sess.Summary != "" {
		t.Errorf("a refused write changed the chat: %+v (%v)", sess, err)
	}
	mustDef(t, h, alice(), chatCall("get", "self", id, ""))
}

func TestHistory_ListPagesByCursor(t *testing.T) {
	h, s := historyFixture(t)
	for range 5 {
		seedChat(t, s, "t1", "a", "u")
	}
	ctx := histCtx([]string{"tenant"}, "a", "u", "t1")
	seen, input := 0, `{"op":"list","scope":"tenant","limit":2}`
	for page := 0; ; page++ {
		res, _ := h.Execute(ctx, json.RawMessage(input))
		if res.IsError {
			t.Fatalf("%s: %s", input, res.Text)
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(res.Text), &out)
		if _, ok := out["total"]; ok != (page == 0) {
			t.Errorf("page %d: total present = %v, want it on the first only", page, ok)
		}
		seen += len(out["chats"].([]any))
		if out["has_more"] != true {
			break
		}
		input = fmt.Sprintf(`{"op":"list","scope":"tenant","limit":2,"cursor":%q}`, out["next_cursor"])
	}
	if seen != 5 {
		t.Errorf("the pages hold %d chats, want 5", seen)
	}
	for _, bad := range []string{`"cursor":"nonsense"`, `"cursor":"chat_0_0000000000000001_a","offset":2`} {
		if res, _ := h.Execute(ctx, json.RawMessage(`{"op":"list","scope":"tenant",`+bad+`}`)); !res.IsError {
			t.Errorf("%s was accepted: %s", bad, res.Text)
		}
	}
}
