package http

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// simDecl is the declaration of the RFC HL acceptance job: progress (a
// status channel that keeps one message), done (wakes the run), control
// (the agent's), and quiet (read with subscribe, never listened to).
func simDecl() store.WorkspaceChannels {
	no := false
	return store.WorkspaceChannels{
		"progress": {From: store.WorkspaceChannelFromApp, MaxMessages: 1, TTLSeconds: 3600},
		"done":     {From: store.WorkspaceChannelFromApp, Wake: true, MaxMessages: 16, TTLSeconds: 3600},
		"quiet":    {From: store.WorkspaceChannelFromApp, Listen: &no, MaxMessages: 16, TTLSeconds: 3600},
		"control":  {From: store.WorkspaceChannelFromAgent, MaxMessages: 16, TTLSeconds: 3600},
	}
}

// createSim writes run's ready workspace "sim" (id wsID) with decl.
func createSim(t *testing.T, st store.Store, run store.Run, wsID string, decl store.WorkspaceChannels) store.WorkspaceRow {
	t.Helper()
	var ch *store.WorkspaceChannels
	if decl != nil {
		ch = &decl
	}
	row, err := st.WorkspaceCreate(context.Background(), store.WorkspaceRow{ID: wsID, TenantID: run.TenantID, UserID: run.UserID, Name: "sim",
		WorkerID: "wk1", Engine: "host", OwnerRunID: run.ID, RootRunID: run.ID, State: store.WorkspaceReady, Channels: ch})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// applyFixture is a top-level run's listener with only workspace.link on,
// and the run's workspace "sim".
func applyFixture(t *testing.T) (*listenServer, *runListener, store.Run, store.WorkspaceRow, context.Context) {
	t.Helper()
	h := newLinkServer(t, false, true)
	ctx := listenerCtx(t)
	sess, _ := h.st.CreateSession(ctx, "", "router", "alice")
	run, err := h.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	row := createSim(t, h.st, run, "ws_1", simDecl())
	l := h.srv.newRunListener(ctx, run.ID, "", "alice", false, func(providers.Event) {})
	return h, l, run, row, tools.WithRunID(ctx, run.ID)
}

func listeningNames(l *runListener) string {
	var names []string
	for _, ch := range l.pump.Listening() {
		names = append(names, ch.Name+"="+ch.Stored)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// RFC HL B4: Apply listens to each from: app channel the declaration does
// not mark listen: false, and to _runtime, all waking as declared; a from:
// agent channel is not listened to. The listens are the ordinary rows.
func TestRunListener_ApplyListensToTheDeclaredAppChannels(t *testing.T) {
	h, l, run, row, ctx := applyFixture(t)
	got, err := l.Apply(ctx, row, *row.Channels)
	if err != nil {
		t.Fatal(err)
	}
	if want := "@sim/_runtime,@sim/done,@sim/progress"; strings.Join(got.Listening, ",") != want || got.Off != "" {
		t.Fatalf("applied = %+v, want listening %s", got, want)
	}
	if want := "@sim/_runtime=_ws/ws_1/_runtime,@sim/done=_ws/ws_1/done,@sim/progress=_ws/ws_1/progress"; listeningNames(l) != want {
		t.Fatalf("pump listens to %s, want %s", listeningNames(l), want)
	}
	evs, err := h.st.GetTranscript(ctx, run.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]channelListenRow{}
	for _, r := range listenRowsOf(evs) {
		rows[r.Channel] = r
	}
	if len(rows) != 3 || !rows["@sim/done"].Wake || rows["@sim/progress"].Wake || !rows["@sim/_runtime"].Wake ||
		rows["@sim/done"].Scope != "tenant" || rows["@sim/done"].Stored != "_ws/ws_1/done" {
		t.Fatalf("recorded listens = %+v", rows)
	}
}

// A new listen starts from the oldest message the channel still holds: what
// the application published before the declaration reached the run is still
// ahead of the run's cursor, where a listen from now would have moved the
// cursor past it.
func TestRunListener_ApplyStartsFromTheOldest(t *testing.T) {
	h, l, run, row, ctx := applyFixture(t)
	if _, _, err := h.st.ChannelPublish(ctx, store.ChannelMessage{Channel: "_ws/ws_1/progress", Scope: store.MemoryScopeTenant,
		Payload: json.RawMessage(`{"pct":5}`), PublishedByUserID: wsspec.PublisherApp}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Apply(ctx, row, *row.Channels); err != nil {
		t.Fatal(err)
	}
	// The run is not registered with the steer registry, so the pump's
	// offers are refused and never settled: the cursor moves only by the
	// listen's own start.
	key := store.ChannelCursorKey{Channel: "_ws/ws_1/progress", Scope: store.MemoryScopeTenant, Subscriber: store.ChannelRunSubscriber(run.ID)}
	if c, err := h.st.ChannelCommittedCursorAs(ctx, key); err != nil || c != "" {
		t.Fatalf("cursor = %q, %v; want none, so the earlier message is still ahead", c, err)
	}
}

// A second Apply replaces the first: a dropped channel is unlistened, an
// explicit unlisten of a declared one is undone, an explicit listen of an
// undeclared one is undone; nil drops everything, _runtime included. Other
// channels the run listens to are left alone.
func TestRunListener_ApplyReplacesWhatWasApplied(t *testing.T) {
	h, l, run, row, ctx := applyFixture(t)
	if _, err := l.Apply(ctx, row, *row.Channels); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Unlisten(ctx, "@sim/progress"); err != nil {
		t.Fatal(err)
	}
	if err := l.Listen(ctx, tools.ChannelListenRequest{Name: "@sim/quiet", Stored: "_ws/ws_1/quiet", Scope: "tenant"}); err != nil {
		t.Fatal(err)
	}
	other := createSimNamed(t, h.st, run, "ws_9", "other")
	if _, err := l.Apply(ctx, other, *other.Channels); err != nil {
		t.Fatal(err)
	}

	smaller := simDecl()
	delete(smaller, "done")
	got, err := l.Apply(ctx, row, smaller)
	if err != nil {
		t.Fatal(err)
	}
	if want := "@sim/_runtime,@sim/progress"; strings.Join(got.Listening, ",") != want {
		t.Fatalf("after the drop: %v, want %s", got.Listening, want)
	}
	if _, err := l.Apply(ctx, row, nil); err != nil {
		t.Fatal(err)
	}
	if want := "@other/_runtime=_ws/ws_9/_runtime,@other/done=_ws/ws_9/done,@other/progress=_ws/ws_9/progress"; listeningNames(l) != want {
		t.Fatalf("after nil: %s, want only the other workspace's (%s)", listeningNames(l), want)
	}
	evs, _ := h.st.GetTranscript(ctx, run.SessionID)
	for _, r := range listenRowsOf(evs) {
		if strings.HasPrefix(r.Channel, "@sim/") {
			t.Errorf("the transcript still listens to %s", r.Channel)
		}
	}
}

func createSimNamed(t *testing.T, st store.Store, run store.Run, wsID, name string) store.WorkspaceRow {
	t.Helper()
	decl := simDecl()
	row, err := st.WorkspaceCreate(context.Background(), store.WorkspaceRow{ID: wsID, TenantID: run.TenantID, UserID: run.UserID, Name: name,
		WorkerID: "wk1", Engine: "host", OwnerRunID: run.ID, RootRunID: run.ID, State: store.WorkspaceReady, Channels: &decl})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// Apply refuses another run's workspace, and another tenant's.
func TestRunListener_ApplyRefusesAnotherRunsWorkspace(t *testing.T) {
	_, l, _, row, ctx := applyFixture(t)
	for _, bad := range []store.WorkspaceRow{
		func() store.WorkspaceRow { r := row; r.OwnerRunID = "someone"; return r }(),
		func() store.WorkspaceRow { r := row; r.TenantID = "other"; return r }(),
	} {
		if _, err := l.Apply(ctx, bad, *row.Channels); err == nil {
			t.Errorf("applied %+v", bad)
		}
	}
	if n := len(l.pump.Listening()); n != 0 {
		t.Errorf("listens to %d channels after the refusals", n)
	}
}

// RFC HL P2 ruling 4: a run that may not listen to its workspace's channels
// is told why instead of failing, and a sub-agent (no listener of its own)
// is told it is not top-level.
func TestApplyWorkspaceChannels_SaysWhyARunDoesNotListen(t *testing.T) {
	h := newLinkServer(t, false, true)
	stateful := h.srv.newRunListener(context.Background(), "r1", "", "alice", true, nil)
	ctx := tools.WithChannelListener(tools.WithRunID(context.Background(), "r1"), stateful)
	decl := simDecl()
	row := store.WorkspaceRow{ID: "ws_1", Name: "sim", OwnerRunID: "r1"}
	if got, err := tools.ApplyWorkspaceChannels(ctx, row, decl); err != nil || got.Off != tools.ChannelListenStateful || len(got.Listening) != 0 {
		t.Errorf("stateful: %+v, %v", got, err)
	}
	child := tools.WithRunID(ctx, "child")
	if got, err := tools.ApplyWorkspaceChannels(child, row, decl); err != nil || got.Off != tools.ChannelListenNotTopLevel {
		t.Errorf("sub-agent: %+v, %v", got, err)
	}
	off := newLinkServer(t, false, false).srv.newRunListener(context.Background(), "r1", "", "alice", false, nil)
	if got, err := off.Apply(tools.WithRunID(context.Background(), "r1"), row, decl); err != nil || got.Off != tools.ChannelListenOff {
		t.Errorf("both switches off: %+v, %v", got, err)
	}
}

// applyLinkTool stands in for the Workspace tool's call to Apply (RFC HL P2
// PR 3 adds it): it applies the calling run's workspace "sim" as stored.
type applyLinkTool struct{ st store.Store }

func (applyLinkTool) Name() string                 { return "ws_apply" }
func (applyLinkTool) Description() string          { return "" }
func (applyLinkTool) InputSchema() json.RawMessage { return json.RawMessage(`{}`) }
func (a applyLinkTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	row, err := a.st.WorkspaceGetByName(ctx, tools.RunIdentity(ctx).TenantID, tools.RunID(ctx), "sim")
	if err != nil {
		return tools.Result{IsError: true, Text: err.Error()}, nil
	}
	var decl store.WorkspaceChannels
	if row.Channels != nil {
		decl = *row.Channels
	}
	got, err := tools.ApplyWorkspaceChannels(ctx, row, decl)
	if err != nil {
		return tools.Result{IsError: true, Text: err.Error()}, nil
	}
	b, _ := json.Marshal(got)
	return tools.Result{Text: string(b)}, nil
}

// newLinkE2E is an interactive "router" agent granted ws_apply, with only
// workspace.link on.
func newLinkE2E(t *testing.T) *listenServer {
	t.Helper()
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{"router": {Tier: "middle", Tools: []string{"ws_apply"}, SystemPrompt: "you run jobs"}}
	cfg.Tiers = map[string][]config.TierCandidate{"middle": {{Provider: "primary", Model: "model-a"}}}
	cfg.Workspace.Link.Enabled = true
	prov := &recordingScriptedProvider{defaultS: endTurn()}
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "link.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{applyLinkTool{st: st}}, concurrency.New(4, 4, time.Second), st)
	res := resolve.NewResolver([]string{"primary"}, map[string][]resolve.Candidate{"middle": {{Provider: "primary", Model: "model-a"}}})
	res.SetReachable("primary", true, []string{"model-a"}, "")
	srv.SetResolver(res)
	srv.SetSteerRegistry(steer.NewRegistry(0))
	bus := channels.NewBus()
	srv.SetChannelBus(bus)
	return &listenServer{srv: srv, prov: prov, st: st, bus: bus}
}

// parkedChat seeds a parked interactive chat of "router" and resumes it,
// with extra transcript rows written before the resume.
func (h *listenServer) parkedChat(t *testing.T, seed func(run store.Run)) store.Run {
	t.Helper()
	ctx := context.Background()
	sess, err := h.st.CreateSession(ctx, "", "router", "alice")
	if err != nil {
		t.Fatal(err)
	}
	run, err := h.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_alice", UserID: "alice", Model: "model-a", Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	appendResumeEvent(t, h.srv, run.ID, "user_input", []loop.PromptSegment{
		{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "hi"}}},
	})
	if seed != nil {
		seed(run)
	}
	appendResumeEvent(t, h.srv, run.ID, "text", providers.Event{Type: providers.EventText, Text: "hello"})
	appendResumeEvent(t, h.srv, run.ID, "done", providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}})
	if err := h.st.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	h.resume(t, run)
	return run
}

// publishApp publishes as the workspace's application on _ws/<id>/<name>.
func (h *listenServer) publishApp(t *testing.T, wsID, name, payload string, maxMessages int) {
	t.Helper()
	stored := wsspec.StoredName(wsID, name)
	if _, _, err := h.st.ChannelPublish(context.Background(), store.ChannelMessage{
		Channel: stored, Scope: store.MemoryScopeTenant, Payload: json.RawMessage(payload), PublishedByUserID: wsspec.PublisherApp,
	}, maxMessages); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	h.bus.Notify(stored)
}

// RFC HL acceptance 1-2, end to end with only workspace.link on: the run
// applies its workspace's declaration and parks. A progress message (no
// wake) makes no model call; done (wake), published by the workspace's
// application, wakes the parked run; the woken turn carries done and the
// latest progress, and the trusted line names the application.
func TestWorkspaceChannels_DoneWakesAParkedRunWithTheLatestProgress(t *testing.T) {
	h := newLinkE2E(t)
	h.prov.scripts = [][]providers.Event{toolCallTurn("tu1", "ws_apply", `{}`), endTurn()}
	run := h.parkedChat(t, nil)
	createSim(t, h.st, run, "ws_1", simDecl())

	ts := httptest.NewServer(h.srv.Mux())
	t.Cleanup(ts.Close)
	if code, body := postInput(t, ts, run.ID, `{"text":"start the job"}`); code != 200 {
		t.Fatalf("operator turn: %d %s", code, body)
	}
	h.prov.waitForRequests(t, 2)
	waitFor(t, "the run to park after applying", func() bool { return h.srv.steerReg.IsParked(run.ID) })
	if tr := runTranscriptText(t, h.st, run.SessionID, run.ID); !strings.Contains(tr, `@sim/done`) {
		t.Fatalf("the transcript has no listen of @sim/done:\n%s", tr)
	}

	h.publishApp(t, "ws_1", "progress", `{"pct":10}`, 1)
	h.publishApp(t, "ws_1", "progress", `{"pct":90}`, 1)
	h.publishApp(t, "ws_1", "quiet", `{"q":1}`, 16)
	time.Sleep(300 * time.Millisecond)
	if n := len(h.prov.requests()); n != 2 {
		t.Fatalf("a message without wake made a model call (%d requests)", n)
	}

	h.publishApp(t, "ws_1", "done", `{"result":"ok"}`, 16)
	text := listenRequestText(h.prov.waitForRequests(t, 3)[2])
	for _, want := range []string{`"@sim/done", which you listen to`, "published by the workspace's application"} {
		if !strings.Contains(text, want) {
			t.Errorf("the woken turn lacks %q:\n%s", want, text)
		}
	}
	for payload, want := range map[string]int{`{"result":"ok"}`: 1, `{"pct":90}`: 1, `{"pct":10}`: 0, `{"q":1}`: 0} {
		if got := countJSON(t, text, payload); got != want {
			t.Errorf("the woken turn carries %s %d times, want %d:\n%s", payload, got, want, text)
		}
	}
	if strings.Contains(text, wsspec.PublisherApp) {
		t.Errorf("the woken turn carries %q:\n%s", wsspec.PublisherApp, text)
	}
	waitFor(t, "the delivery's row to keep its stored name", func() bool {
		evs, err := h.st.GetTranscript(context.Background(), run.SessionID)
		if err != nil {
			return false
		}
		for _, ev := range evs {
			var row channelInputRow
			if ev.Type == rowChannelInput && json.Unmarshal(ev.Payload, &row) == nil && row.Channel == "@sim/done" && row.Stored == "_ws/ws_1/done" {
				return true
			}
		}
		return false
	})
}

// A resume re-resolves each "@" listen against the workspace row: a channel
// the declaration dropped while the run was away no longer wakes it, and
// one it still declares does.
func TestWorkspaceChannels_AResumeDropsAChannelTheDeclarationDropped(t *testing.T) {
	h := newLinkE2E(t)
	var wsRow store.WorkspaceRow
	h.parkedChat(t, func(run store.Run) {
		decl := simDecl()
		decl["alerts"] = store.WorkspaceChannel{From: store.WorkspaceChannelFromApp, Wake: true, MaxMessages: 16, TTLSeconds: 3600}
		wsRow = createSim(t, h.st, run, "ws_1", decl)
		for _, name := range []string{"done", "alerts"} {
			appendResumeEvent(t, h.srv, run.ID, rowChannelListen, channelListenRow{
				Channel: "@sim/" + name, Stored: wsspec.StoredName("ws_1", name), Scope: "tenant", Wake: true,
			})
		}
		// The declaration drops done before the resume.
		cur, err := h.st.WorkspaceGet(context.Background(), "", wsRow.ID)
		if err != nil {
			t.Fatal(err)
		}
		smaller := store.WorkspaceChannels{}
		for name, ch := range *cur.Channels {
			if name != "done" {
				smaller[name] = ch
			}
		}
		if ok, err := h.st.WorkspaceSetChannels(context.Background(), "", "ws_1", cur.Channels, &smaller); err != nil || !ok {
			t.Fatalf("set channels: %v %v", ok, err)
		}
	})

	h.publishApp(t, "ws_1", "done", `{"late":1}`, 16)
	time.Sleep(500 * time.Millisecond)
	if n := len(h.prov.requests()); n != 0 {
		t.Fatalf("a dropped channel woke the resumed run (%d call(s))", n)
	}
	h.publishApp(t, "ws_1", "alerts", `{"a":1}`, 16)
	text := listenRequestText(h.prov.waitForRequests(t, 1)[0])
	if countJSON(t, text, `{"a":1}`) != 1 || countJSON(t, text, `{"late":1}`) != 0 {
		t.Fatalf("woken turn:\n%s", text)
	}
}

// A recorded delivery keeps the name its channel is stored under, so the
// replayed turn names the sentinels only where the live one did: as the
// application on a workspace's channel, as stored anywhere else.
func TestReplayTranscript_NamesTheSentinelsOnlyOnAWorkspacesChannel(t *testing.T) {
	replay := func(row channelInputRow) string {
		payload, _ := json.Marshal(row)
		var b strings.Builder
		for _, c := range replayTranscript([]store.Event{{Type: rowChannelInput, Payload: payload}})[0].Content {
			b.WriteString(c.Text)
		}
		return b.String()
	}
	msg := []channelInputRowEntry{{ID: "m1", Publisher: wsspec.PublisherApp, Payload: `{}`}}
	if got := replay(channelInputRow{Channel: "@sim/done", Stored: "_ws/ws_1/done", Messages: msg}); !strings.Contains(got, "published by the workspace's application") {
		t.Errorf("workspace channel replayed as:\n%s", got)
	}
	if got := replay(channelInputRow{Channel: "app/events", Stored: "app/events", Messages: msg}); !strings.Contains(got, "published by "+wsspec.PublisherApp) {
		t.Errorf("ordinary channel replayed as:\n%s", got)
	}
}

// A workspace's channels are exempt from max_per_run, so what bounds them is
// that a run listens only to its live workspaces' channels: adding a listen
// of one prunes those of every workspace that no longer resolves for the
// run (gone, or not ready), with the ordinary unlisten rows. Three
// workspaces opened, listened to and released in turn leave only the live
// one's listens.
func TestRunListener_AWorkspaceListenPrunesReleasedWorkspaces(t *testing.T) {
	h, l, run, _, ctx := applyFixture(t)
	release := []func(id string){
		func(id string) { // its row deleted
			if _, err := h.st.WorkspaceDelete(context.Background(), "", id); err != nil {
				t.Fatal(err)
			}
		},
		func(id string) { // its row releasing
			if ok, err := h.st.WorkspaceSetState(context.Background(), "", id, store.WorkspaceReady, store.WorkspaceReleasing); err != nil || !ok {
				t.Fatalf("release: %v %v", ok, err)
			}
		},
		nil, // the last stays live
	}
	for i, rel := range release {
		id, name := "ws_p"+strconv.Itoa(i), "job"+strconv.Itoa(i)
		row := createSimNamed(t, h.st, run, id, name)
		if _, err := l.Apply(ctx, row, *row.Channels); err != nil {
			t.Fatal(err)
		}
		if rel != nil {
			rel(id)
		}
	}
	want := "@job2/_runtime=_ws/ws_p2/_runtime,@job2/done=_ws/ws_p2/done,@job2/progress=_ws/ws_p2/progress"
	if got := listeningNames(l); got != want {
		t.Fatalf("listening = %s, want only the live workspace's: %s", got, want)
	}
	evs, err := h.st.GetTranscript(ctx, run.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range listenRowsOf(evs) {
		if !strings.HasPrefix(r.Channel, "@job2/") {
			t.Errorf("the transcript still listens to %s", r.Channel)
		}
	}

	// An explicit listen prunes too: job2 released, a listen of sim's done
	// leaves only that.
	if ok, err := h.st.WorkspaceSetState(context.Background(), "", "ws_p2", store.WorkspaceReady, store.WorkspaceLost); err != nil || !ok {
		t.Fatalf("lose: %v %v", ok, err)
	}
	if err := l.Listen(ctx, tools.ChannelListenRequest{Name: "@sim/done", Stored: "_ws/ws_1/done", TenantID: "", Scope: "tenant", From: "oldest"}); err != nil {
		t.Fatal(err)
	}
	if got := listeningNames(l); got != "@sim/done=_ws/ws_1/done" {
		t.Fatalf("after an explicit listen: %s", got)
	}
}
