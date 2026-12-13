package http

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/mock"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HZ: the ledger records the caller's parent_context.function_key of the
// run each call is charged to, and GET /v1/_usage groups and filters by it.

const fkAlpha = "app:project:alpha"

// postRun starts a run over HTTP and drains it to completion.
func postFKRun(t *testing.T, ts *httptest.Server, body string) {
	t.Helper()
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	slurp, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, slurp)
	}
}

// TestUsageLedger_RecordsFunctionKeyOfRun — a run started with a
// parent_context.function_key records it on its own turns' ledger rows; a run
// started without one records none.
func TestUsageLedger_RecordsFunctionKeyOfRun(t *testing.T) {
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"solo": {Model: "stub-model", SystemPrompt: "you are solo"}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	done := []providers.Event{
		{Type: providers.EventText, Text: "hi"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 10, OutputTokens: 5, Model: "stub-model"}},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := New(cfg, &stubResolver{p: &scriptedProvider{defaultS: done}}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	for _, tc := range []struct{ agentID, pc, want string }{
		{"a-keyed", `"parent_context":{"function_key":"` + fkAlpha + `"},`, fkAlpha},
		{"a-plain", ``, ""},
	} {
		postFKRun(t, ts, `{"agent":"solo","agent_id":"`+tc.agentID+`","user_id":"u1","tenant_id":"acme",`+tc.pc+
			`"segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`)
		run, err := st.GetRunByAgentID(context.Background(), tc.agentID)
		if err != nil {
			t.Fatalf("GetRunByAgentID(%s): %v", tc.agentID, err)
		}
		rows, err := st.TokenUsageForRun(context.Background(), run.ID)
		if err != nil || len(rows) != 1 {
			t.Fatalf("%s rows = %+v, %v; want 1", tc.agentID, rows, err)
		}
		if rows[0].FunctionKey != tc.want {
			t.Errorf("%s row function key = %q, want %q", tc.agentID, rows[0].FunctionKey, tc.want)
		}
	}
}

// TestUsageLedger_SubAgentInheritsFunctionKey — a sub-agent's turns are
// charged under the function key its parent run was started with, so a whole
// spawn tree lands in one bucket.
func TestUsageLedger_SubAgentInheritsFunctionKey(t *testing.T) {
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{
		"parent": {Model: "stub-model", Tools: []string{"Agent"}, SystemPrompt: "you are the parent"},
		"child":  {Model: "stub-model", Tools: []string{}, SystemPrompt: "you are the child"},
	}
	prov := &scriptedProvider{scripts: [][]providers.Event{
		{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{
				ID: "tu1", Name: "Agent", Input: json.RawMessage(`{"name":"child","prompt":"go"}`)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 10, OutputTokens: 2}},
		},
		{
			{Type: providers.EventText, Text: "child done"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 3, OutputTokens: 2}},
		},
		{
			{Type: providers.EventText, Text: "parent done"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 12, OutputTokens: 3}},
		},
	}}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "subagent_fk.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()

	postFKRun(t, ts, `{"agent":"parent","agent_id":"parent-fk","parent_context":{"function_key":"`+fkAlpha+`"},`+
		`"segments":[{"role":"user","content":[{"type":"trusted-text","text":"start"}]}]}`)

	ctx := context.Background()
	parent, err := st.GetRunByAgentID(ctx, "parent-fk")
	if err != nil {
		t.Fatal(err)
	}
	children, err := st.ListRunsByParentAgentID(ctx, "parent-fk")
	if err != nil || len(children) != 1 {
		t.Fatalf("children = %+v, %v; want one", children, err)
	}
	for name, runID := range map[string]string{"parent": parent.ID, "child": children[0].ID} {
		rows, err := st.TokenUsageForRun(ctx, runID)
		if err != nil || len(rows) == 0 {
			t.Fatalf("%s rows = %+v, %v; want its turns", name, rows, err)
		}
		for _, r := range rows {
			if r.FunctionKey != fkAlpha {
				t.Errorf("%s row %d function key = %q, want %q", name, r.Iteration, r.FunctionKey, fkAlpha)
			}
		}
	}
}

// TestUsageLedger_BackgroundCallChargedToRunCarriesKey — calls a run makes
// outside its own turns and charges to itself (a side call such as a rerank,
// a compaction or recap summary, a tool's OCR pass, an embedding) carry the
// run's function key, as does a manual compaction of a finished run.
func TestUsageLedger_BackgroundCallChargedToRunCarriesKey(t *testing.T) {
	t.Setenv("LOOMCYCLE_MOCK_LATENCY_MS", "0")
	t.Setenv("LOOMCYCLE_MOCK_LATENCY_JITTER_MS", "0")
	srv, st := newUsageTestServer(t)
	const runID = "run-bg"
	ctx := tools.WithRunID(context.Background(), runID)
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{TenantID: "t1", UserID: "u1", AgentID: "clerk", SessionID: "s1",
		ParentContext: &store.ParentContext{FunctionKey: fkAlpha}})

	srv.SideCallUsage(store.UsagePurposeRerank)(ctx, &providers.Usage{InputTokens: 4, Provider: "p", Model: "m"})
	sumCtx := providers.WithCallObserver(ctx, srv.callObserver(runID))
	msgs := []providers.Message{{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: "a long conversation"}}}}
	if _, err := loop.Summarize(sumCtx, mock.New(), "mock-generic", msgs, 30); err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if _, err := loop.Recap(sumCtx, mock.New(), "mock-generic", msgs); err != nil {
		t.Fatalf("Recap: %v", err)
	}
	if err := srv.RecordTranscriptionUsage(ctx, TranscriptionUsage{Purpose: store.UsagePurposeOCR,
		Provider: "p", Model: "vision", InputTokens: 9}); err != nil {
		t.Fatal(err)
	}
	srv.RecordEmbedCall(ctx, providers.EmbedCall{Provider: "p", Model: "embed", Chars: 12, InputTokens: 3, TokensReported: true})

	rows, err := st.TokenUsageForRun(context.Background(), runID)
	if err != nil || len(rows) != 5 {
		t.Fatalf("rows = %+v, %v; want rerank, compaction, recap, ocr and embedding", rows, err)
	}
	for _, r := range rows {
		if r.FunctionKey != fkAlpha {
			t.Errorf("%s row function key = %q, want %q", r.Purpose, r.FunctionKey, fkAlpha)
		}
	}

	// A manual compaction of a finished run is a summary made outside any
	// loop, charged to the run by its stored row.
	csrv, cst := compactFunctionKeyFixture(t)
	finished := seedKeyedConversation(t, csrv, &store.ParentContext{FunctionKey: fkAlpha})
	if rec := doJSON(t, csrv, "POST", "/v1/runs/"+finished+"/compact", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("compact status = %d; body=%s", rec.Code, rec.Body.String())
	}
	rows, err = cst.TokenUsageForRun(context.Background(), finished)
	if err != nil || len(rows) != 1 || rows[0].Purpose != store.UsagePurposeCompaction {
		t.Fatalf("manual compaction rows = %+v, %v; want one compaction row", rows, err)
	}
	if rows[0].FunctionKey != fkAlpha {
		t.Errorf("manual compaction row function key = %q, want %q", rows[0].FunctionKey, fkAlpha)
	}
}

// compactFunctionKeyFixture is compactFixture with a provider that reports
// tokens, so the summary's ledger row has something to carry.
func compactFunctionKeyFixture(t *testing.T) (*Server, store.Store) {
	t.Helper()
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"compactor": {Provider: "scripted", Model: "stub-model", Tools: []string{}}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 8, MaxQueueDepth: 8},
	}
	cfg.Env.AuthToken = ""
	prov := &scriptedProvider{defaultS: []providers.Event{
		{Type: providers.EventText, Text: "COMPACTED SUMMARY"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 7, OutputTokens: 3, Provider: "scripted", Model: "stub-model"}},
	}}
	srv, _ := makeServer(t, prov, cfg)
	return srv, srv.store
}

// seedKeyedConversation is seedConversation (terminal) for a run started with
// pc as its parent_context.
func seedKeyedConversation(t *testing.T, srv *Server, pc *store.ParentContext) string {
	t.Helper()
	ctx := context.Background()
	sess, err := srv.store.CreateSession(ctx, "", "compactor", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := srv.store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_fk", UserID: "alice", Model: "stub-model", ParentContext: pc})
	if err != nil {
		t.Fatal(err)
	}
	bulk := strings.Repeat("with enough substance that summarising it is a saving. ", 6)
	for i := 1; i <= 8; i++ {
		appendResumeEvent(t, srv, run.ID, "user_input", []loop.PromptSegment{{Role: "user",
			Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: fmt.Sprintf("question %d %s", i, bulk)}}}})
		appendResumeEvent(t, srv, run.ID, "text", providers.Event{Type: providers.EventText, Text: fmt.Sprintf("answer %d %s", i, bulk)})
		appendResumeEvent(t, srv, run.ID, "done", providers.Event{Type: providers.EventDone, StopReason: "end_turn"})
	}
	if err := srv.store.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	return run.ID
}

// TestUsageLedger_CallOutsideRunHasNoKey — a call charged to no run carries no
// function key, even when the identity on its ctx happens to hold a
// parent_context: a gateway call, an off-run decision, a document job.
func TestUsageLedger_CallOutsideRunHasNoKey(t *testing.T) {
	srv, st := newUsageTestServer(t)
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "t-off", UserID: "u1",
		ParentContext: &store.ParentContext{FunctionKey: fkAlpha}})
	srv.BackgroundCallObserver(store.UsagePurposeUnitGeneration)(ctx, &providers.Usage{InputTokens: 4, Provider: "p", Model: "m"})
	srv.RecordEmbedCall(ctx, providers.EmbedCall{Provider: "p", Model: "embed", Chars: 12})
	_ = srv.recordCallUsage(ctx, "", tools.RunIdentityValue{TenantID: "t-off", UserID: "u1"}, "", 0,
		&providers.Usage{InputTokens: 6, Provider: "p", Model: "m"}, store.UsagePurposeGateway)
	offRun := tools.WithMeteredOffRunCall(ctx, tools.MeteredOffRunCallValue{TenantID: "t-off", UserID: "u1"})
	srv.SideCallUsage(store.UsagePurposeDecision)(offRun, &providers.Usage{InputTokens: 2, Provider: "p", Model: "m"})

	rows, err := st.TokenUsageForRun(context.Background(), "")
	if err != nil || len(rows) != 4 {
		t.Fatalf("rows = %+v, %v; want unit generation, embedding, gateway and decision", rows, err)
	}
	for _, r := range rows {
		if r.FunctionKey != "" {
			t.Errorf("%s row charged to no run has function key %q, want none", r.Purpose, r.FunctionKey)
		}
	}
}

// fkReportRows is a ledger of two tenants: acme's alice and bob spend under two
// keys and none, and globex spends under alpha too.
func fkReportRows() []store.TokenUsageRow {
	now := time.Now().UTC().Add(-time.Hour)
	mk := func(tenant, user, key string, in int) store.TokenUsageRow {
		return store.TokenUsageRow{RunID: "r-" + tenant + "-" + user, TenantID: tenant, UserID: user, Provider: "p", Model: "m",
			CredentialSource: "operator", InputTokens: in, Cost: float64(in), CostCurrency: "USD", TS: now, FunctionKey: key}
	}
	return []store.TokenUsageRow{
		mk("acme", "alice", fkAlpha, 1),
		mk("acme", "bob", fkAlpha, 10),
		mk("acme", "bob", "app:project:beta", 100),
		mk("acme", "alice", "", 1000),
		mk("globex", "gus", fkAlpha, 10000),
	}
}

func inputByKey(rows []store.UsageAggregate) map[string]int64 {
	out := map[string]int64{}
	for _, r := range rows {
		out[r.FunctionKey] += r.InputTokens
	}
	return out
}

// TestUsageReport_GroupByFunctionKey — group_by=function_key returns one row
// per key with the key on it, and the calls with no key as the "" row.
func TestUsageReport_GroupByFunctionKey(t *testing.T) {
	ts, _ := usageReportServer(t, fkReportRows())
	code, body := bearerCall(t, ts, "tok-acme-op", "GET", "/v1/_usage?group_by=function_key", "")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	if !strings.Contains(body, `"function_key":"`+fkAlpha+`"`) {
		t.Errorf("body %s does not carry function_key on the grouped rows", body)
	}
	var rep usageReportResponse
	if err := json.Unmarshal([]byte(body), &rep); err != nil {
		t.Fatal(err)
	}
	got := inputByKey(rep.Rows)
	want := map[string]int64{fkAlpha: 11, "app:project:beta": 100, "": 1000}
	if len(got) != len(want) || got[fkAlpha] != 11 || got["app:project:beta"] != 100 || got[""] != 1000 {
		t.Errorf("acme by function key = %v, want %v", got, want)
	}
	if len(rep.GroupBy) != 1 || rep.GroupBy[0] != "function_key" {
		t.Errorf("group_by echoed = %v", rep.GroupBy)
	}
}

// TestUsageReport_FilterByFunctionKey_ExactMatch — ?function_key= keeps the
// rows of exactly that key: a prefix matches nothing.
func TestUsageReport_FilterByFunctionKey_ExactMatch(t *testing.T) {
	ts, _ := usageReportServer(t, fkReportRows())
	for path, want := range map[string]int64{
		"/v1/_usage?group_by=model&function_key=" + fkAlpha:                       11,
		"/v1/_usage?group_by=model&function_key=app:project":                      0,
		"/v1/_usage?group_by=model&function_key=" + fkAlpha + ",app:project:beta": 111,
	} {
		code, rep := decodeUsage(t, ts, "tok-acme-op", path)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", path, code)
		}
		var got int64
		for _, r := range rep.Rows {
			got += r.InputTokens
		}
		if got != want {
			t.Errorf("%s = %d tokens, want %d", path, got, want)
		}
	}
	// The speed figures take the same filter.
	if code, body := bearerCall(t, ts, "tok-acme-op", "GET", "/v1/_usage/speed?function_key="+fkAlpha, ""); code != http.StatusOK {
		t.Errorf("speed with a function_key filter = %d %s", code, body)
	}
}

// TestUsageReport_FunctionKeySpansDetailAndArchive — a key's archived days and
// its recent calls are one figure over HTTP, unlike the agent dimension.
func TestUsageReport_FunctionKeySpansDetailAndArchive(t *testing.T) {
	old := time.Now().UTC().Add(-40 * 24 * time.Hour)
	rows := fkReportRows()
	rows = append(rows, store.TokenUsageRow{RunID: "r-old", TenantID: "acme", UserID: "bob", Provider: "p", Model: "m",
		CredentialSource: "operator", InputTokens: 20000, TS: old, FunctionKey: fkAlpha})
	ts, srv := usageReportServer(t, rows)
	if _, err := srv.store.RollupAndPruneUsage(context.Background(), time.Now().Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	code, rep := decodeUsage(t, ts, "tok-acme-op", "/v1/_usage?group_by=function_key&function_key="+fkAlpha)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if got := inputByKey(rep.Rows); len(got) != 1 || got[fkAlpha] != 20011 {
		t.Errorf("alpha across detail and archive = %v, want 20011", got)
	}
}

// TestUsageReport_MemberStillPinnedToOwnRows_WithFunctionKey — a member asking
// for a key gets only its own spend under it, never a colleague's, whatever it
// groups by.
func TestUsageReport_MemberStillPinnedToOwnRows_WithFunctionKey(t *testing.T) {
	ts, srv := usageReportServer(t, fkReportRows())
	seedToken(t, srv.store, "tok-alice", "acme", "alice", []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, time.Time{})
	for _, path := range []string{
		"/v1/_usage?group_by=function_key&function_key=" + fkAlpha,
		"/v1/_usage?group_by=user,function_key&function_key=" + fkAlpha + "&user=bob",
		"/v1/_usage?group_by=function_key",
	} {
		code, rep := decodeUsage(t, ts, "tok-alice", path)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", path, code)
		}
		for _, r := range rep.Rows {
			if r.UserID == "bob" || (r.FunctionKey == fkAlpha && r.InputTokens != 1) || r.InputTokens == 10 || r.InputTokens == 100 {
				t.Errorf("%s: a member read a colleague's spend %+v", path, r)
			}
		}
	}
}

// TestUsageReport_FunctionKeyNeverCrossesTenants — the same key in another
// tenant is never reached: not by the filter, not by naming the tenant.
func TestUsageReport_FunctionKeyNeverCrossesTenants(t *testing.T) {
	ts, _ := usageReportServer(t, fkReportRows())
	for _, path := range []string{
		"/v1/_usage?group_by=tenant,function_key&function_key=" + fkAlpha,
		"/v1/_usage?group_by=tenant,function_key&function_key=" + fkAlpha + "&tenant=globex",
	} {
		code, rep := decodeUsage(t, ts, "tok-acme-op", path)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", path, code)
		}
		if got := inputByKey(rep.Rows); got[fkAlpha] != 11 {
			t.Errorf("%s: acme under alpha = %v, want 11", path, got)
		}
		for _, r := range rep.Rows {
			if r.TenantID != "acme" {
				t.Errorf("%s: row %+v reaches beyond acme", path, r)
			}
		}
	}
}

// TestUsageReport_FunctionKeyFilterTooLongRefused — a filter value longer than
// a function key may be is a 400, on the report and the speed figures.
func TestUsageReport_FunctionKeyFilterTooLongRefused(t *testing.T) {
	ts, _ := usageReportServer(t, fkReportRows())
	long := strings.Repeat("k", store.UsageFunctionKeyMaxLen+1)
	for _, path := range []string{"/v1/_usage?function_key=" + long, "/v1/_usage/speed?function_key=" + long} {
		if code, body := bearerCall(t, ts, "tok-acme-op", "GET", path, ""); code != http.StatusBadRequest || !strings.Contains(body, "function_key") {
			t.Errorf("%s = %d %s, want 400 naming function_key", path[:20], code, body)
		}
	}
	if code, _ := decodeUsage(t, ts, "tok-acme-op", "/v1/_usage?function_key="+strings.Repeat("k", store.UsageFunctionKeyMaxLen)); code != http.StatusOK {
		t.Errorf("a key at the cap = %d, want 200", code)
	}
}
