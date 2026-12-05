package http

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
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
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// listenServer is routedServer with channel_listen as given, a steer
// registry and a channel bus.
type listenServer struct {
	srv  *Server
	prov *recordingScriptedProvider
	st   store.Store
	bus  *channels.Bus
}

func newListenServer(t *testing.T, enabled bool) *listenServer {
	t.Helper()
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{"router": {Tier: "middle", Tools: []string{}, SystemPrompt: "you route",
		Channels: config.AgentChannelACL{Listen: []string{"app/events"}}}}
	cfg.Channels = map[string]config.Channel{"app/events": {Scope: "tenant"}, "app/other": {Scope: "tenant"}}
	cfg.Tiers = map[string][]config.TierCandidate{"middle": {{Provider: "primary", Model: "model-a"}}}
	cfg.ChannelListen = config.ChannelListenConfig{Enabled: enabled}
	prov := &recordingScriptedProvider{defaultS: endTurn()}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "listen.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	res := resolve.NewResolver([]string{"primary"}, map[string][]resolve.Candidate{"middle": {{Provider: "primary", Model: "model-a"}}})
	res.SetReachable("primary", true, []string{"model-a"}, "")
	srv.SetResolver(res)
	srv.SetSteerRegistry(steer.NewRegistry(0))
	bus := channels.NewBus()
	srv.SetChannelBus(bus)
	return &listenServer{srv: srv, prov: prov, st: st, bus: bus}
}

// parkedListener seeds an interactive chat that listens to app/events and
// sits parked waiting for its operator, and returns it once a resume has
// brought it back: the listen comes from its transcript, as after a restart.
func (h *listenServer) parkedListener(t *testing.T, user string, wake bool) store.Run {
	t.Helper()
	ctx := context.Background()
	sess, err := h.st.CreateSession(ctx, "", "router", user)
	if err != nil {
		t.Fatal(err)
	}
	run, err := h.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_" + user, UserID: user, Model: "model-a", Interactive: true})
	if err != nil {
		t.Fatal(err)
	}
	appendResumeEvent(t, h.srv, run.ID, "user_input", []loop.PromptSegment{
		{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "hi"}}},
	})
	appendResumeEvent(t, h.srv, run.ID, rowChannelListen, channelListenRow{
		Channel: "app/events", Stored: "app/events", Scope: "tenant", Wake: wake,
	})
	appendResumeEvent(t, h.srv, run.ID, "text", providers.Event{Type: providers.EventText, Text: "hello"})
	appendResumeEvent(t, h.srv, run.ID, "done", providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}})
	if err := h.st.SetRunPauseState(ctx, run.ID, store.PauseStatePaused); err != nil {
		t.Fatal(err)
	}
	return run
}

// resume brings back every seeded run and waits for each to park.
func (h *listenServer) resume(t *testing.T, runs ...store.Run) {
	t.Helper()
	if n, warns := h.srv.ResumePausedRuns(context.Background()); n != len(runs) {
		t.Fatalf("resumed %d, want %d (warnings: %v)", n, len(runs), warns)
	}
	for _, run := range runs {
		waitFor(t, "the restored chat to park", func() bool {
			return h.srv.steerReg.IsParked(run.ID)
		})
	}
}

func (h *listenServer) publish(t *testing.T, payload string) {
	t.Helper()
	if _, _, err := h.st.ChannelPublish(context.Background(), store.ChannelMessage{
		Channel: "app/events", Scope: store.MemoryScopeTenant,
		Payload: json.RawMessage(payload), PublishedByUserID: "bob",
	}, 0); err != nil {
		t.Fatal(err)
	}
	h.bus.Notify("app/events")
}

// requestText is every text block a provider request carried.
func listenRequestText(req providers.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		for _, c := range m.Content {
			b.WriteString(c.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// RFC HL acceptance 1: a parked chat takes a turn when a message arrives on a
// channel it listens to with wake. The message reaches the model fenced, the
// transcript records the delivery, and the run's cursor moves past it.
func TestChannelListen_AWakingMessageWakesAParkedRun(t *testing.T) {
	h := newListenServer(t, true)
	run := h.parkedListener(t, "alice", true)
	h.resume(t, run)
	if n := len(h.prov.requests()); n != 0 {
		t.Fatalf("the parked run called the provider %d time(s) before any message", n)
	}

	h.publish(t, `{"guess":"owl"}`)
	req := h.prov.waitForRequests(t, 1)[0]
	text := listenRequestText(req)
	if !strings.Contains(text, `"app/events", which you listen to`) || !strings.Contains(text, `{"guess":"owl"}`) || !strings.Contains(text, "published by bob") {
		t.Fatalf("the woken turn did not carry the delivery:\n%s", text)
	}
	if !strings.Contains(text, "channel_message") {
		t.Errorf("the payload is not fenced as channel_message:\n%s", text)
	}
	waitFor(t, "the run to park again", func() bool { return h.srv.steerReg.IsParked(run.ID) })
	tr := runTranscriptText(t, h.st, run.SessionID, run.ID)
	if !strings.Contains(tr, rowChannelInput) || !strings.Contains(tr, `"listener":true`) {
		t.Errorf("the transcript lacks the channel_input row or a listener's channel_delivery:\n%s", tr)
	}
	// RFC HL Amendment 1: the delivery names its publisher and carries the
	// whole payload, so a client can show who woke the run and what they said.
	for _, want := range []string{`"publisher":"bob"`, `"publisher_kind":"subject"`, `"payload":{"guess":"owl"}`} {
		if !strings.Contains(tr, want) {
			t.Errorf("the listener's channel_delivery lacks %s:\n%s", want, tr)
		}
	}
	key := store.ChannelCursorKey{Channel: "app/events", Scope: store.MemoryScopeTenant, Subscriber: store.ChannelRunSubscriber(run.ID)}
	waitFor(t, "the run's cursor to move", func() bool {
		c, err := h.st.ChannelCommittedCursorAs(context.Background(), key)
		return err == nil && c != ""
	})

	// A second message wakes it again, and the first is not delivered twice.
	h.publish(t, `{"guess":"fox"}`)
	second := listenRequestText(h.prov.waitForRequests(t, 2)[1])
	if strings.Count(second, `{"guess":"owl"}`) != 1 || !strings.Contains(second, `{"guess":"fox"}`) {
		t.Errorf("second turn: want owl once (history) and fox:\n%s", second)
	}
}

// RFC HL acceptance 2: without wake, a message makes no model call; it
// arrives with the run's next turn, whatever starts it.
func TestChannelListen_ANonWakingMessageComesWithTheNextTurn(t *testing.T) {
	h := newListenServer(t, true)
	run := h.parkedListener(t, "alice", false)
	h.resume(t, run)

	h.publish(t, `{"status":"green"}`)
	time.Sleep(300 * time.Millisecond)
	if n := len(h.prov.requests()); n != 0 {
		t.Fatalf("a message without wake made %d model call(s)", n)
	}
	ts := httptest.NewServer(h.srv.Mux())
	t.Cleanup(ts.Close)
	if code, body := postInput(t, ts, run.ID, `{"text":"what is the status?"}`); code != 200 {
		t.Fatalf("operator turn: %d %s", code, body)
	}
	text := listenRequestText(h.prov.waitForRequests(t, 1)[0])
	if !strings.Contains(text, "what is the status?") || !strings.Contains(text, `{"status":"green"}`) {
		t.Fatalf("the operator's turn did not bring the waiting message:\n%s", text)
	}
}

// RFC HL acceptance 3: a second run listening to the same channel gets
// every message too.
func TestChannelListen_EveryListenerGetsEveryMessage(t *testing.T) {
	h := newListenServer(t, true)
	a := h.parkedListener(t, "alice", true)
	b := h.parkedListener(t, "carol", true)
	h.resume(t, a, b)

	h.publish(t, `{"n":1}`)
	reqs := h.prov.waitForRequests(t, 2)
	for i, req := range reqs[:2] {
		if !strings.Contains(listenRequestText(req), `{"n":1}`) {
			t.Errorf("request %d lacks the message:\n%s", i, listenRequestText(req))
		}
	}
}

// RFC HL acceptance 4: with channel_listen off nothing listens, even a run
// whose transcript says it did.
func TestChannelListen_TheSwitchOffListensToNothing(t *testing.T) {
	h := newListenServer(t, false)
	run := h.parkedListener(t, "alice", true)
	h.resume(t, run)

	h.publish(t, `{"n":1}`)
	time.Sleep(300 * time.Millisecond)
	if n := len(h.prov.requests()); n != 0 {
		t.Fatalf("with the switch off a message made %d model call(s)", n)
	}
	if tr := runTranscriptText(t, h.st, run.SessionID, run.ID); strings.Contains(tr, rowChannelInput) {
		t.Errorf("with the switch off a delivery was recorded:\n%s", tr)
	}
}

// A recorded delivery is replayed as the same fenced turn: a continuation of
// the conversation reads it exactly as the run did.
func TestReplayTranscript_AChannelInputIsTheSameFencedTurn(t *testing.T) {
	row := channelInputRow{Channel: "app/events", Wake: true, Messages: []channelInputRowEntry{{ID: "m1", Publisher: "bob", Payload: `{"a":1}`}}}
	payload, _ := json.Marshal(row)
	msgs := replayTranscript([]store.Event{{Type: rowChannelInput, Payload: payload}})
	if len(msgs) != 1 || msgs[0].Role != "user" {
		t.Fatalf("replayed %+v, want one user turn", msgs)
	}
	want := loop.ChannelTurnContent(row.batch())
	got := msgs[0].Content
	if len(got) != len(want) {
		t.Fatalf("replayed %d blocks, live %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Text != want[i].Text {
			t.Errorf("block %d: replayed %q, live %q", i, got[i].Text, want[i].Text)
		}
	}
}

// The three rows are store-only: a re-attaching client sees the
// channel_delivery events, not the rows.
func TestRunEventToFrame_SkipsTheChannelRows(t *testing.T) {
	for _, typ := range []string{rowChannelListen, rowChannelUnlisten, rowChannelInput} {
		if _, ok := runEventToFrame(store.Event{Type: typ, Payload: json.RawMessage(`{"channel":"x"}`)}); ok {
			t.Errorf("%s reached the re-attach stream", typ)
		}
	}
}

// What a transcript says a run listens to: the last listen of each channel
// not followed by its unlisten.
func TestListenRowsOf_FollowsListenAndUnlisten(t *testing.T) {
	ev := func(typ string, v any) store.Event {
		b, _ := json.Marshal(v)
		return store.Event{Type: typ, Payload: b}
	}
	got := listenRowsOf([]store.Event{
		ev(rowChannelListen, channelListenRow{Channel: "a", Stored: "a", Scope: "user"}),
		ev(rowChannelListen, channelListenRow{Channel: "b", Stored: "b", Scope: "user"}),
		ev(rowChannelUnlisten, map[string]string{"channel": "a"}),
		ev(rowChannelListen, channelListenRow{Channel: "b", Stored: "b", Scope: "user", Wake: true}),
	})
	if len(got) != 1 || got[0].Channel != "b" || !got[0].Wake {
		t.Fatalf("listening = %+v, want b with wake", got)
	}
}

// A fresh run's listen goes to the pump and is recorded as a channel_listen
// row, which is what a resume reads back.
func TestRunListener_ListenIsRecordedForAResume(t *testing.T) {
	h := newListenServer(t, true)
	ctx := context.Background()
	sess, _ := h.st.CreateSession(ctx, "", "router", "alice")
	run, err := h.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	rctx, cancel := context.WithCancel(ctx)
	l := h.srv.newRunListener(rctx, run.ID, "", "alice", false, func(providers.Event) {})
	t.Cleanup(func() { cancel(); joinPump(t, l) })
	if l.Refusal() != "" {
		t.Fatalf("refusal = %q", l.Refusal())
	}
	req := tools.ChannelListenRequest{Name: "app/events", Stored: "app/events", Scope: "user", ScopeID: "shared", Wake: true, From: "now"}
	if err := l.Listen(ctx, req); err != nil {
		t.Fatal(err)
	}
	if was, err := l.Unlisten(ctx, "nope"); err != nil || was {
		t.Errorf("unlisten of a channel not listened to: %v %v", was, err)
	}
	evs, err := h.st.GetTranscript(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := listenRowsOf(evs)
	if len(got) != 1 || got[0].Channel != "app/events" || !got[0].Wake || got[0].ScopeID != "shared" {
		t.Fatalf("recorded listening = %+v", got)
	}
}

// Off, or for a stateful run, the listener refuses and starts no pump.
func TestRunListener_RefusesWhenOffOrStateful(t *testing.T) {
	off := newListenServer(t, false).srv.newRunListener(context.Background(), "r1", "", "alice", false, nil)
	if off.Refusal() != tools.ChannelListenOff || off.pump != nil {
		t.Errorf("switch off: refusal %q, pump %v", off.Refusal(), off.pump)
	}
	st := newListenServer(t, true).srv.newRunListener(context.Background(), "r1", "", "alice", true, nil)
	if st.Refusal() != tools.ChannelListenStateful || st.pump != nil {
		t.Errorf("stateful: refusal %q, pump %v", st.Refusal(), st.pump)
	}
}

// joinPump waits for the listener's pump goroutine to return once its run
// context is cancelled. Until it has, the pump may still be mid-read in the
// test's SQLite store, and an in-flight connection that outlives the store's
// Close writes into t.TempDir while its RemoveAll runs ("directory not
// empty").
func joinPump(t *testing.T, l *runListener) {
	t.Helper()
	if l.pumpDone == nil {
		return
	}
	select {
	case <-l.pumpDone:
	case <-time.After(10 * time.Second):
		t.Fatal("the listener's pump did not stop after its run context was cancelled")
	}
}

// A run's cursors go when it has ended, and stay while it has not: a paused
// run resumed elsewhere reads on from them.
func TestRunListener_StopDeletesOnlyAnEndedRunsCursors(t *testing.T) {
	h := newListenServer(t, true)
	ctx := context.Background()
	sess, _ := h.st.CreateSession(ctx, "", "router", "alice")
	h.publish(t, `{"n":1}`)
	for _, ended := range []bool{false, true} {
		run, err := h.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a1", UserID: "alice"})
		if err != nil {
			t.Fatal(err)
		}
		rctx, cancel := context.WithCancel(ctx)
		l := h.srv.newRunListener(rctx, run.ID, "", "alice", false, func(providers.Event) {})
		if err := l.Listen(ctx, tools.ChannelListenRequest{Name: "app/events", Stored: "app/events", Scope: "tenant"}); err != nil {
			t.Fatal(err)
		}
		cancel()
		joinPump(t, l)
		if ended {
			if err := h.st.FinishRun(ctx, run.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
				t.Fatal(err)
			}
		}
		l.stop()
		key := store.ChannelCursorKey{Channel: "app/events", Scope: store.MemoryScopeTenant, Subscriber: store.ChannelRunSubscriber(run.ID)}
		c, err := h.st.ChannelCommittedCursorAs(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		if ended && c != "" {
			t.Errorf("an ended run kept its cursor %q", c)
		}
		if !ended && c == "" {
			t.Error("a run that has not ended lost its cursor")
		}
	}
}

// A listen is read on and on, so a resume checks it again: a channel the
// agent's listen allowlist no longer grants is not listened to after the
// resume, while one it still grants is (RFC HL §1).
func TestChannelListen_AResumeDropsAListenTheAllowlistNoLongerGrants(t *testing.T) {
	h := newListenServer(t, true)
	run := h.parkedListener(t, "alice", true)
	appendResumeEvent(t, h.srv, run.ID, rowChannelListen, channelListenRow{
		Channel: "app/other", Stored: "app/other", Scope: "tenant", Wake: true,
	})
	h.resume(t, run)

	if _, _, err := h.st.ChannelPublish(context.Background(), store.ChannelMessage{
		Channel: "app/other", Scope: store.MemoryScopeTenant,
		Payload: json.RawMessage(`{"secret":1}`), PublishedByUserID: "bob",
	}, 0); err != nil {
		t.Fatal(err)
	}
	h.bus.Notify("app/other")
	time.Sleep(500 * time.Millisecond)
	if n := len(h.prov.requests()); n != 0 {
		t.Fatalf("a channel the allowlist does not grant woke the resumed run (%d call(s))", n)
	}

	h.publish(t, `{"guess":"owl"}`)
	waitFor(t, "the granted channel to wake the run", func() bool { return len(h.prov.requests()) == 1 })
	if text := listenRequestText(h.prov.requests()[0]); strings.Contains(text, "secret") {
		t.Errorf("the turn carried the ungranted channel's message:\n%s", text)
	}
}
