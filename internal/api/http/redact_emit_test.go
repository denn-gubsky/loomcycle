package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// emitFixture builds a Server over in-memory sqlite with a session + run, so a
// makeRecordingEmit closure can persist events. redactor may be nil (disabled).
func emitFixture(t *testing.T, redactor *redact.Redactor) (*Server, store.Store, string, context.Context, func()) {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	ctx := context.Background()
	sess, err := st.CreateSession(ctx, "tenant", "agent", "")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_test"})
	if err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	srv := &Server{store: st, redactor: redactor}
	return srv, st, run.ID, ctx, func() { _ = st.Close() }
}

// storedToolResult reads back the single tool_result event's persisted payload,
// decoded into a providers.Event.
func storedToolResult(t *testing.T, st store.Store, ctx context.Context) providers.Event {
	t.Helper()
	evs, _, err := st.ListEvents(ctx, store.EventFilter{Type: string(providers.EventToolResult)}, 100, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evs) != 1 {
		t.Fatalf("expected exactly 1 tool_result event, got %d", len(evs))
	}
	var decoded providers.Event
	if err := json.Unmarshal(evs[0].Payload, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	return decoded
}

const emitSecret = "abc123def456ghi789xyz"

// TestRecordingEmit_RedactsSecretInToolResult is the F32 transcript regression:
// a secret in a tool_result's Text AND in the tool_call Input is masked in the
// PERSISTED event, while the event forwarded to the live SSE stream is left
// intact. Fails on the pre-F32 code, which marshaled ev verbatim.
func TestRecordingEmit_RedactsSecretInToolResult(t *testing.T) {
	redactor := redact.New(map[string]string{"LOOMCYCLE_GITEA_TOKEN": emitSecret}, true)
	srv, st, runID, ctx, cleanup := emitFixture(t, redactor)
	defer cleanup()

	var forwarded providers.Event
	emit := srv.makeRecordingEmit(ctx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(ev providers.Event) { forwarded = ev })

	input := json.RawMessage(`{"command":"curl -H \"Authorization: token ` + emitSecret + `\" https://gitea"}`)
	emit(providers.Event{
		Type:    providers.EventToolResult,
		ToolUse: &providers.ToolUse{ID: "t1", Name: "Bash", Input: input},
		Text:    "ran: Authorization: token " + emitSecret + " -> 200 OK",
	})

	// Persisted copy: the secret is gone from both Text and Input.
	got := storedToolResult(t, st, ctx)
	if strings.Contains(got.Text, emitSecret) {
		t.Errorf("secret survived in persisted Text: %q", got.Text)
	}
	if strings.Contains(string(got.ToolUse.Input), emitSecret) {
		t.Errorf("secret survived in persisted Input: %s", got.ToolUse.Input)
	}
	if !strings.Contains(got.Text, "[redacted:LOOMCYCLE_GITEA_TOKEN]") {
		t.Errorf("expected named redaction marker in Text: %q", got.Text)
	}
	if !json.Valid(got.ToolUse.Input) {
		t.Errorf("persisted Input is not valid JSON: %s", got.ToolUse.Input)
	}

	// Live stream: the forwarded event is UNredacted (caller already holds it).
	if !strings.Contains(forwarded.Text, emitSecret) {
		t.Errorf("forwarded (SSE) event should NOT be redacted; got %q", forwarded.Text)
	}
}

// TestRecordingEmit_NoRedactorWhenDisabled — LOOMCYCLE_REDACT_SECRETS=0 leaves
// s.redactor nil; the payload is persisted verbatim (opt-out works).
func TestRecordingEmit_NoRedactorWhenDisabled(t *testing.T) {
	srv, st, runID, ctx, cleanup := emitFixture(t, nil) // redaction disabled
	defer cleanup()

	emit := srv.makeRecordingEmit(ctx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(providers.Event) {})
	emit(providers.Event{
		Type:    providers.EventToolResult,
		ToolUse: &providers.ToolUse{ID: "t1", Name: "Bash", Input: json.RawMessage(`{"x":"y"}`)},
		Text:    "token " + emitSecret,
	})

	got := storedToolResult(t, st, ctx)
	if !strings.Contains(got.Text, emitSecret) {
		t.Errorf("with redaction disabled the secret should persist verbatim; got %q", got.Text)
	}
}

// TestRecordingEmit_SpawnLedgerStoredNotForwarded is the RFC X Phase 3 review fix
// (#1): the spawn ledger is a STORE-side durability mechanism — it must be
// persisted for the resume reconcile but NOT forwarded to the live SSE/gRPC wire
// (it's not a client-facing event, and the gRPC proto carries no SpawnChild
// payload, so a client would get a typed-but-empty frame). Fails on the
// pre-fix code, which routed ledger events through the generic fwd(ev) tail.
func TestRecordingEmit_SpawnLedgerStoredNotForwarded(t *testing.T) {
	srv, st, runID, ctx, cleanup := emitFixture(t, nil)
	defer cleanup()

	forwarded := 0
	emit := srv.makeRecordingEmit(ctx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(providers.Event) { forwarded++ })

	ledgerTypes := []providers.EventType{providers.EventSpawnChildStarted, providers.EventSpawnChildResult, providers.EventSpawnChildRead}
	for _, typ := range ledgerTypes {
		emit(providers.Event{
			Type:       typ,
			SpawnChild: &providers.SpawnChildEventInfo{ToolUseID: "tu_fan", Index: 0, RunID: "r_child", Agent: "solver", Ok: true, Output: "done"},
		})
	}

	// NOT forwarded to the live stream.
	if forwarded != 0 {
		t.Errorf("spawn ledger events were forwarded to the live wire %d time(s); want 0", forwarded)
	}

	// But DO land in the store (so the resume reconcile can read them back).
	for _, typ := range ledgerTypes {
		evs, _, err := st.ListEvents(ctx, store.EventFilter{Type: string(typ)}, 10, 0)
		if err != nil {
			t.Fatalf("ListEvents(%s): %v", typ, err)
		}
		if len(evs) != 1 {
			t.Fatalf("expected 1 %s event persisted, got %d", typ, len(evs))
		}
		var decoded providers.Event
		if err := json.Unmarshal(evs[0].Payload, &decoded); err != nil {
			t.Fatalf("unmarshal %s payload: %v", typ, err)
		}
		if decoded.SpawnChild == nil || decoded.SpawnChild.ToolUseID != "tu_fan" {
			t.Errorf("%s persisted without its SpawnChild payload: %+v", typ, decoded.SpawnChild)
		}
	}
}

// A poll-mode child's result row holds the answer its parent is handed — the
// copy a tool_result row would hold — so a secret in it is masked in the
// stored row as it is in the tool_result, everywhere it can be: the output,
// the error, the structured state and a walk's answer. The live table keeps
// its own copy, so nothing reaches the wire changed.
func TestRecordingEmit_RedactsSecretInPollChildResult(t *testing.T) {
	redactor := redact.New(map[string]string{"LOOMCYCLE_GITEA_TOKEN": emitSecret}, true)
	srv, st, runID, ctx, cleanup := emitFixture(t, redactor)
	defer cleanup()
	emit := srv.makeRecordingEmit(ctx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(providers.Event) {})
	sc := &providers.SpawnChildEventInfo{RunID: "r_child", Mode: "poll", Ok: true, Ended: "completed",
		Output: "out " + emitSecret, Error: "err " + emitSecret,
		State: map[string]any{"k": emitSecret}, Detail: map[string]any{"final_output": emitSecret}}
	emit(providers.Event{Type: providers.EventSpawnChildResult, SpawnChild: sc})
	evs, _, err := st.ListEvents(ctx, store.EventFilter{Type: string(providers.EventSpawnChildResult)}, 10, 0)
	if err != nil || len(evs) != 1 {
		t.Fatalf("stored results = %d, %v", len(evs), err)
	}
	if strings.Contains(string(evs[0].Payload), emitSecret) {
		t.Errorf("the stored poll result carries the secret: %s", evs[0].Payload)
	}
	if !strings.Contains(sc.Output, emitSecret) {
		t.Error("masking the stored row changed the caller's copy")
	}
}

// ⚠️ F32 MASKED THE TOOL RESULT AND MISSED THE COPY. A stateful run copies what
// a tool returned into Σ, then persists the whole Σ, the step's patch and its
// reasoning on every step, so the secret masked out of tool_result reached
// the events BLOB anyway, one event later. The live event must stay intact.
func TestRecordingEmit_RedactsSecretInContextState(t *testing.T) {
	redactor := redact.New(map[string]string{"LOOMCYCLE_GITEA_TOKEN": emitSecret}, true)
	srv, st, runID, ctx, cleanup := emitFixture(t, redactor)
	defer cleanup()

	var forwarded providers.Event
	emit := srv.makeRecordingEmit(ctx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(ev providers.Event) { forwarded = ev })
	emit(providers.Event{Type: providers.EventContextState, ContextState: &providers.ContextStateEventInfo{
		State:     map[string]any{"creds": map[string]any{"token": emitSecret}, "topic": "gitea"},
		Patch:     map[string]any{"creds": map[string]any{"token": emitSecret}},
		Reasoning: "the token is " + emitSecret,
	}})

	evs, _, err := st.ListEvents(ctx, store.EventFilter{Type: string(providers.EventContextState)}, 100, 0)
	if err != nil || len(evs) != 1 {
		t.Fatalf("ListEvents: %d events, err %v", len(evs), err)
	}
	if strings.Contains(string(evs[0].Payload), emitSecret) {
		t.Errorf("secret persisted in a context_state event: %s", evs[0].Payload)
	}
	var stored providers.Event
	if err := json.Unmarshal(evs[0].Payload, &stored); err != nil || stored.ContextState == nil {
		t.Fatalf("stored context_state did not decode: %v", err)
	}
	if stored.ContextState.State["topic"] != "gitea" {
		t.Errorf("redaction lost the rest of the state: %v", stored.ContextState.State)
	}
	if forwarded.ContextState == nil || !strings.Contains(forwarded.ContextState.Reasoning, emitSecret) {
		t.Error("the LIVE event was mutated — only the persisted copy is to be masked")
	}
}

// The reason of an eviction is the model's own words about a result that may
// hold a secret; the stored event masks one it quotes.
func TestRecordingEmit_RedactsSecretInContextEvictReason(t *testing.T) {
	redactor := redact.New(map[string]string{"LOOMCYCLE_GITEA_TOKEN": emitSecret}, true)
	srv, st, runID, ctx, cleanup := emitFixture(t, redactor)
	defer cleanup()

	var forwarded providers.Event
	emit := srv.makeRecordingEmit(ctx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(ev providers.Event) { forwarded = ev })
	live := &providers.ContextEvictEventInfo{Phase: providers.ContextEvictApplied, ToolUseIDs: []string{"tu_1"},
		Reason: "used the token " + emitSecret}
	emit(providers.Event{Type: providers.EventContextEvict, ContextEvict: live})

	evs, _, err := st.ListEvents(ctx, store.EventFilter{Type: string(providers.EventContextEvict)}, 100, 0)
	if err != nil || len(evs) != 1 {
		t.Fatalf("ListEvents: %d events, err %v", len(evs), err)
	}
	if strings.Contains(string(evs[0].Payload), emitSecret) {
		t.Errorf("secret persisted in a context_evict event: %s", evs[0].Payload)
	}
	var stored providers.Event
	if err := json.Unmarshal(evs[0].Payload, &stored); err != nil || stored.ContextEvict == nil {
		t.Fatalf("stored context_evict did not decode: %v", err)
	}
	if got := stored.ContextEvict; got.Phase != live.Phase || len(got.ToolUseIDs) != 1 || !strings.HasPrefix(got.Reason, "used the token ") {
		t.Errorf("redaction lost the rest of the event: %+v", got)
	}
	if !strings.Contains(live.Reason, emitSecret) || forwarded.ContextEvict != live {
		t.Error("the LIVE event was mutated — only the persisted copy is to be masked")
	}
}

// A pre-signed upload URL an MCP tool returns is a credential: anyone holding
// it can write the file, without signing in, until it expires. The stored
// tool_result and the stored File call that uses it keep the URL but not the
// signature, in the persisted blob itself (where Go escapes & as &); the
// live stream keeps the URL whole so the run can still use it.
func TestRecordingEmit_MasksSignedURLCredentialAtRest(t *testing.T) {
	const tempauth = "v1.eyJGAKEHEADER.eyJGAKEPAYLOADfake.FAKE_sig-0123"
	uploadURL := "https://contoso.sharepoint.com/sites/team/_api/v2.0/drives/b!FAKEdrive/items/01FAKEITEM/uploadSession" +
		"?guid='0f1e2d3c-aaaa-bbbb-cccc-000000000000'&overwrite=False&rename=False&dc=0&tempauth=" + tempauth
	srv, st, runID, ctx, cleanup := emitFixture(t, newAtRestRedactor(nil))
	defer cleanup()

	var forwarded []providers.Event
	emit := srv.makeRecordingEmit(ctx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(ev providers.Event) { forwarded = append(forwarded, ev) })

	resultText := `{"uploadUrl":"` + uploadURL + `","expirationDateTime":"2026-10-24T12:15:00Z"}`
	emit(providers.Event{
		Type:    providers.EventToolResult,
		ToolUse: &providers.ToolUse{ID: "t1", Name: "mcp__ms365__create-upload-session", Input: json.RawMessage(`{"itemPath":"/a.docx"}`)},
		Text:    resultText,
	})
	fileInput, _ := json.Marshal(map[string]string{"op": "upload", "url": uploadURL, "path": "volume:inbox:/a.docx"})
	emit(providers.Event{
		Type:    providers.EventToolCall,
		ToolUse: &providers.ToolUse{ID: "t2", Name: "File", Input: fileInput},
	})

	evs, _, err := st.ListEvents(ctx, store.EventFilter{}, 100, 0)
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(evs) != 2 {
		t.Fatalf("want 2 stored events, got %d", len(evs))
	}
	for _, e := range evs {
		raw := string(e.Payload)
		if strings.Contains(raw, tempauth) {
			t.Errorf("stored %s still holds the signature: %s", e.Type, raw)
		}
		var decoded providers.Event
		if err := json.Unmarshal(e.Payload, &decoded); err != nil {
			t.Fatalf("unmarshal %s: %v", e.Type, err)
		}
		holder := decoded.Text
		if decoded.Type == providers.EventToolCall {
			holder = string(decoded.ToolUse.Input)
			if !json.Valid(decoded.ToolUse.Input) {
				t.Errorf("stored File input is not valid JSON: %s", decoded.ToolUse.Input)
			}
		}
		// The input went through json.Marshal again, so its & is & there.
		holder = strings.ReplaceAll(holder, "\\u0026", "&")
		if !strings.Contains(holder, "guid='0f1e2d3c-aaaa-bbbb-cccc-000000000000'&overwrite=False&rename=False&dc=0&tempauth=[redacted:signed-url]") {
			t.Errorf("stored %s lost the URL around the signature: %s", e.Type, holder)
		}
	}

	if len(forwarded) != 2 || forwarded[0].Text != resultText || string(forwarded[1].ToolUse.Input) != string(fileInput) {
		t.Errorf("the live stream must carry the URL unchanged; got %+v", forwarded)
	}
}

// inputRecordingTool keeps the input it was called with.
type inputRecordingTool struct{ got chan string }

func (inputRecordingTool) Name() string                 { return "Login" }
func (inputRecordingTool) Description() string          { return "" }
func (inputRecordingTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (r inputRecordingTool) Execute(_ context.Context, in json.RawMessage) (tools.Result, error) {
	r.got <- string(in)
	return tools.Result{Text: "ok"}, nil
}

// A secret passed as a member of a tool's input reaches the tool as the model
// wrote it, and is masked by the member's name in the stored tool_call.
func TestRun_ToolGetsTheSecretItsStoredCallMasks(t *testing.T) {
	const input = `{"headers":{"Authorization":"Bearer abc"},"password":"hunter2","user":"alice"}`
	usage := &providers.Usage{InputTokens: 1, OutputTokens: 1}
	prov := &scriptedProvider{scripts: [][]providers.Event{
		{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_1", Name: "Login", Input: json.RawMessage(input)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: usage},
		},
		{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: usage}},
	}}
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents:      map[string]config.AgentDef{"a": {Model: "stub-model", Tools: []string{"Login"}, SystemPrompt: "p"}},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 2, MaxQueueDepth: 2},
		Env:         config.Env{RedactSecrets: true},
	}
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "redact.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tool := inputRecordingTool{got: make(chan string, 1)}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{tool}, concurrency.New(2, 2, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"a","segments":[{"role":"user","content":[{"type":"trusted-text","text":"start"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	select {
	case got := <-tool.got:
		if got != input {
			t.Errorf("the tool got %s, want %s", got, input)
		}
	default:
		t.Fatalf("the tool did not run: %s", body)
	}

	evs, _, err := st.ListEvents(context.Background(), store.EventFilter{Type: string(providers.EventToolCall)}, 100, 0)
	if err != nil || len(evs) != 1 {
		t.Fatalf("stored tool calls: %d, %v", len(evs), err)
	}
	var stored providers.Event
	if err := json.Unmarshal(evs[0].Payload, &stored); err != nil || stored.ToolUse == nil {
		t.Fatalf("stored tool call %s: %v", evs[0].Payload, err)
	}
	if got, want := string(stored.ToolUse.Input), `{"headers":{"Authorization":"Bearer [redacted]"},"password":"[redacted]","user":"alice"}`; got != want {
		t.Errorf("stored %s, want %s", got, want)
	}
}

// What the runtime reads back and works with is stored as it was: a member with
// a secret name keeps its value in a run's result, the metadata its hooks read,
// a stateful run's state and a poll child's answer.
func TestStoredValuesReadBackAreNotMaskedByName(t *testing.T) {
	rd := newAtRestRedactor(nil)
	values := func() map[string]any {
		return map[string]any{"password_policy": "strict", "session_token": "cursor-1", "token": "cursor-2"}
	}
	check := func(what string, got map[string]any) {
		t.Helper()
		if !reflect.DeepEqual(got, values()) {
			t.Errorf("%s: %v, want %v", what, got, values())
		}
	}

	var res runResultRecord
	if err := json.Unmarshal(runResultJSON(rd, loop.RunResult{FinalText: "ok", State: values(), Structured: values()}), &res); err != nil {
		t.Fatal(err)
	}
	check("the result's state", res.State)
	check("the structured result", res.Structured)

	kept, omitted := runMetadataRecord(rd, values())
	var meta map[string]any
	if err := json.Unmarshal(kept, &meta); err != nil || omitted {
		t.Fatalf("metadata %s: %v, omitted %v", kept, err, omitted)
	}
	check("the root metadata", meta)

	srv, st, runID, ctx, cleanup := emitFixture(t, rd)
	defer cleanup()
	emit := srv.makeRecordingEmit(ctx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(providers.Event) {})
	emit(providers.Event{Type: providers.EventContextState, ContextState: &providers.ContextStateEventInfo{State: values(), Patch: values()}})
	emit(providers.Event{Type: providers.EventSpawnChildResult, SpawnChild: &providers.SpawnChildEventInfo{
		RunID: "r_child", Mode: "poll", Ok: true, Ended: "completed", State: values(), Detail: values()}})
	stored := func(typ providers.EventType) providers.Event {
		t.Helper()
		evs, _, err := st.ListEvents(ctx, store.EventFilter{Type: string(typ)}, 10, 0)
		if err != nil || len(evs) != 1 {
			t.Fatalf("%s: %d events, %v", typ, len(evs), err)
		}
		var ev providers.Event
		if err := json.Unmarshal(evs[0].Payload, &ev); err != nil {
			t.Fatal(err)
		}
		return ev
	}
	cs := stored(providers.EventContextState).ContextState
	check("the state", cs.State)
	check("the state's patch", cs.Patch)
	sc := stored(providers.EventSpawnChildResult).SpawnChild
	check("the poll child's state", sc.State)
	check("the poll child's detail", sc.Detail)
}

// A program's call and a traced call's arguments are records of a tool input,
// so they are masked by name as the stored call is.
func TestToolInputRecordsAreMaskedByName(t *testing.T) {
	rd := newAtRestRedactor(nil)
	const input, want = `{"password":"hunter2"}`, `{"password":"[redacted]"}`
	if got := string(redactToolArgs(rd, "Login", []byte(input))); got != want {
		t.Errorf("traced arguments %s, want %s", got, want)
	}
	if got := (&appRuns{redactJSON: rd.ToolInput, redact: rd.String}).summary([]byte(input)); got != want {
		t.Errorf("app call %s, want %s", got, want)
	}
}
