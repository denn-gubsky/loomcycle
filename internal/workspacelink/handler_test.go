package workspacelink

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

type linkHarness struct {
	st  teststore.Store
	bus *channels.Bus
	pub *channels.StorePublisher
	h   *Handler
	row store.WorkspaceRow
}

func newLinkHarness(t *testing.T) *linkHarness {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	bus := channels.NewBus()
	pub := &channels.StorePublisher{Store: st, Bus: bus}
	decl, err := ParseDeclaration(json.RawMessage(`{
		"progress": {"from": "app", "max_messages": 1},
		"done":     {"from": "app", "wake": true},
		"pct":      {"from": "app", "max_bytes": 32, "max_per_minute": 2,
		             "schema": {"type": "object", "required": ["pct"], "properties": {"pct": {"type": "integer"}}}},
		"control":  {"from": "agent"}
	}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	return &linkHarness{
		st: st, bus: bus, pub: pub,
		h:   NewHandler(st, pub, bus, 1),
		row: store.WorkspaceRow{ID: "ws1", TenantID: "acme", Name: "sim", State: store.WorkspaceReady, Channels: &decl},
	}
}

func (l *linkHarness) call(c Call) Answer { return l.h.Serve(context.Background(), l.row, c) }

// agentPublish writes on a channel as the agent's run would.
func (l *linkHarness) agentPublish(t *testing.T, tenant, name, payload string) {
	t.Helper()
	if _, err := l.pub.Write(context.Background(), channels.WriteRequest{
		Channel: wsspec.StoredName("ws1", name), TenantID: tenant, Scope: store.MemoryScopeTenant,
		Payload: json.RawMessage(payload), PublishedBy: "alice",
	}); err != nil {
		t.Fatal(err)
	}
}

func errorClass(a Answer) string {
	var e struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(a.Body, &e)
	return e.Error
}

type readBody struct {
	Messages []struct {
		ID      string          `json:"id"`
		Payload json.RawMessage `json:"payload"`
	} `json:"messages"`
	Cursor string `json:"cursor"`
}

func decodeRead(t *testing.T, a Answer) readBody {
	t.Helper()
	if a.Status != http.StatusOK {
		t.Fatalf("read answered %d %s", a.Status, a.Body)
	}
	var r readBody
	if err := json.Unmarshal(a.Body, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// Each publish refusal has its status and class, checked in the plan's
// order (B10), and nothing refused is written.
func TestHandlerPublish_RefusesOutsideTheDeclaration(t *testing.T) {
	l := newLinkHarness(t)
	for _, c := range []struct {
		name, channel, body string
		status              int
		class               string
	}{
		{"undeclared", "nope", `{}`, http.StatusForbidden, "not_declared"},
		{"the runtime's own", wsspec.RuntimeChannel, `{}`, http.StatusForbidden, "not_declared"},
		{"the agent's channel", "control", `{}`, http.StatusForbidden, "wrong_direction"},
		{"over max_bytes", "pct", `{"pct":` + strings.Repeat("1", 40) + `}`, http.StatusRequestEntityTooLarge, "too_large"},
		{"not JSON", "progress", `{"pct":`, http.StatusUnprocessableEntity, "invalid_message"},
		{"not the schema", "pct", `{"pct":"x"}`, http.StatusUnprocessableEntity, "invalid_message"},
	} {
		a := l.call(Call{Name: wsspec.LinkCallPublish, Channel: c.channel, Body: []byte(c.body)})
		if a.Status != c.status || errorClass(a) != c.class {
			t.Errorf("%s: %d %s, want %d %s", c.name, a.Status, a.Body, c.status, c.class)
		}
	}
	for _, ch := range []string{"pct", "progress", "control"} {
		msgs, err := l.st.ChannelPeek(context.Background(), "acme", wsspec.StoredName("ws1", ch), store.MemoryScopeTenant, "", "", 10)
		if err != nil || len(msgs) != 0 {
			t.Errorf("%s holds %d messages after refusals (%v)", ch, len(msgs), err)
		}
	}
}

// A publish within the contract is written on the workspace's own stored
// channel, in its tenant, as the application, with the channel's ttl and
// max_messages; 202 answers its id.
func TestHandlerPublish_WritesAsTheApplication(t *testing.T) {
	l := newLinkHarness(t)
	var last string
	for _, p := range []string{`{"pct":10}`, `{"pct":40}`} {
		a := l.call(Call{Name: wsspec.LinkCallPublish, Channel: "progress", Body: []byte(p)})
		if a.Status != http.StatusAccepted {
			t.Fatalf("publish %s: %d %s", p, a.Status, a.Body)
		}
		var ok struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(a.Body, &ok); err != nil || ok.ID == "" {
			t.Fatalf("publish answered %s", a.Body)
		}
		last = ok.ID
	}
	msgs, err := l.st.ChannelPeek(context.Background(), "acme", "_ws/ws1/progress", store.MemoryScopeTenant, "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	// max_messages: 1 keeps the latest only.
	if len(msgs) != 1 || msgs[0].ID != last || teststore.CanonicalJSON(msgs[0].Payload) != `{"pct":40}` || msgs[0].PublishedByUserID != wsspec.PublisherApp {
		t.Fatalf("stored %+v, want the one latest message by %s", msgs, wsspec.PublisherApp)
	}
	if d := time.Until(msgs[0].ExpiresAt); d < 23*time.Hour || d > 25*time.Hour {
		t.Errorf("expires in %v, want the default ttl of a day", d)
	}
	if other, _ := l.st.ChannelPeek(context.Background(), "other", "_ws/ws1/progress", store.MemoryScopeTenant, "", "", 10); len(other) != 0 {
		t.Errorf("another tenant reads %d messages", len(other))
	}
}

// max_per_minute and the workspace's wake bound answer 429 with how long to
// wait; a waking channel's bound does not hold a quiet channel back.
func TestHandlerPublish_RateAndWakeBoundsAnswer429(t *testing.T) {
	l := newLinkHarness(t)
	pub := func(ch, body string) Answer {
		return l.call(Call{Name: wsspec.LinkCallPublish, Channel: ch, Body: []byte(body)})
	}
	for i := range 2 {
		if a := pub("pct", `{"pct":1}`); a.Status != http.StatusAccepted {
			t.Fatalf("pct publish %d: %d %s", i, a.Status, a.Body)
		}
	}
	if a := pub("pct", `{"pct":1}`); a.Status != http.StatusTooManyRequests || a.RetryAfter < 1 || a.RetryAfter > 60 {
		t.Fatalf("pct over max_per_minute: %d retry %d %s", a.Status, a.RetryAfter, a.Body)
	}
	// WakesPerMinute is 1: the second waking publish is refused.
	if a := pub("done", `{}`); a.Status != http.StatusAccepted {
		t.Fatalf("first wake: %d %s", a.Status, a.Body)
	}
	if a := pub("done", `{}`); a.Status != http.StatusTooManyRequests || a.RetryAfter < 1 || !strings.Contains(string(a.Body), "max_wakes_per_minute") {
		t.Fatalf("over the wake bound: %d retry %d %s", a.Status, a.RetryAfter, a.Body)
	}
	if a := pub("progress", `{}`); a.Status != http.StatusAccepted {
		t.Fatalf("a quiet channel after the wake bound: %d %s", a.Status, a.Body)
	}
}

// A read answers the agent's messages under the workspace's own cursor and
// does not advance it; an ack does. A cursor older than the acked one is a
// conflict, and a cursor no read answered is refused.
func TestHandlerReadAck_ReadDoesNotAdvanceAckDoes(t *testing.T) {
	l := newLinkHarness(t)
	ctx := context.Background()
	l.agentPublish(t, "acme", "control", `{"stop":false}`)
	l.agentPublish(t, "acme", "control", `{"stop":true}`)
	// Another tenant's message on the same stored name is never read.
	l.agentPublish(t, "other", "control", `{"theirs":true}`)
	read := func() readBody {
		return decodeRead(t, l.call(Call{Name: wsspec.LinkCallRead, Channel: "control"}))
	}
	first := read()
	if len(first.Messages) != 2 || string(first.Messages[1].Payload) != `{"stop":true}` {
		t.Fatalf("first read = %+v", first)
	}
	if again := read(); len(again.Messages) != 2 || again.Cursor != first.Cursor {
		t.Fatalf("a second read without ack = %+v, want the same two", again)
	}
	// A read from a cursor reads after it, without acking.
	r := decodeRead(t, l.call(Call{Name: wsspec.LinkCallRead, Channel: "control", Limit: 1}))
	if len(r.Messages) != 1 {
		t.Fatalf("limit 1 = %+v", r)
	}
	after := decodeRead(t, l.call(Call{Name: wsspec.LinkCallRead, Channel: "control", Cursor: r.Cursor}))
	if len(after.Messages) != 1 || after.Messages[0].ID != first.Messages[1].ID {
		t.Fatalf("read after the first cursor = %+v", after)
	}
	if a := l.call(Call{Name: wsspec.LinkCallAck, Channel: "control", Cursor: first.Cursor}); a.Status != http.StatusOK {
		t.Fatalf("ack: %d %s", a.Status, a.Body)
	}
	if empty := read(); len(empty.Messages) != 0 || empty.Cursor != first.Cursor {
		t.Fatalf("a read after the ack = %+v", empty)
	}
	if a := l.call(Call{Name: wsspec.LinkCallAck, Channel: "control", Cursor: r.Cursor}); a.Status != http.StatusConflict {
		t.Errorf("an older cursor: %d %s, want 409", a.Status, a.Body)
	}
	for _, c := range []Call{
		{Name: wsspec.LinkCallAck, Channel: "control"},
		{Name: wsspec.LinkCallAck, Channel: "control", Cursor: "not-a-cursor"},
		{Name: wsspec.LinkCallRead, Channel: "control", Cursor: "not-a-cursor"},
	} {
		if a := l.call(c); a.Status != http.StatusBadRequest || errorClass(a) != "invalid_cursor" {
			t.Errorf("%+v: %d %s, want 400 invalid_cursor", c, a.Status, a.Body)
		}
	}
	// The cursor is the workspace's own: the agent's shared cursor and a
	// listening run's are untouched.
	if cur, err := l.st.ChannelCommittedCursor(ctx, "acme", "_ws/ws1/control", store.MemoryScopeTenant, ""); err != nil || cur != "" {
		t.Errorf("the shared cursor = %q, %v; want untouched", cur, err)
	}
}

// A read or an ack is only of a channel the agent publishes on, and a read
// is bounded by ruling 10.
func TestHandlerRead_RefusesOutsideTheDeclarationAndBounds(t *testing.T) {
	l := newLinkHarness(t)
	for _, c := range []struct {
		call   Call
		status int
		class  string
	}{
		{Call{Name: wsspec.LinkCallRead, Channel: "done"}, http.StatusForbidden, "wrong_direction"},
		{Call{Name: wsspec.LinkCallAck, Channel: "progress", Cursor: "cur_0"}, http.StatusForbidden, "wrong_direction"},
		{Call{Name: wsspec.LinkCallRead, Channel: "nope"}, http.StatusForbidden, "not_declared"},
		{Call{Name: wsspec.LinkCallRead, Channel: "control", Wait: 61 * time.Second}, http.StatusBadRequest, "invalid"},
		{Call{Name: wsspec.LinkCallRead, Channel: "control", Limit: wsspec.MaxLinkReadLimit + 1}, http.StatusBadRequest, "invalid"},
		{Call{Name: "subscribe", Channel: "progress"}, http.StatusNotFound, "unknown_call"},
		{Call{Name: "notice"}, http.StatusBadRequest, "invalid_notice"},
	} {
		if a := l.call(c.call); a.Status != c.status || errorClass(a) != c.class {
			t.Errorf("%+v: %d %s, want %d %s", c.call, a.Status, a.Body, c.status, c.class)
		}
	}
}

// A workspace that declares no channels answers every call 403 not_linked.
func TestHandler_AWorkspaceWithoutChannelsIsNotLinked(t *testing.T) {
	l := newLinkHarness(t)
	l.row.Channels = nil
	for _, name := range []string{wsspec.LinkCallPublish, wsspec.LinkCallRead, wsspec.LinkCallAck, wsspec.LinkCallChannels} {
		if a := l.call(Call{Name: name, Channel: "progress", Body: []byte(`{}`)}); a.Status != http.StatusForbidden || errorClass(a) != "not_linked" {
			t.Errorf("%s: %d %s", name, a.Status, a.Body)
		}
	}
}

// channels answers the declaration as stored.
func TestHandlerChannels_AnswersTheDeclaration(t *testing.T) {
	l := newLinkHarness(t)
	a := l.call(Call{Name: wsspec.LinkCallChannels})
	var got struct {
		Channels store.WorkspaceChannels `json:"channels"`
	}
	if a.Status != http.StatusOK || json.Unmarshal(a.Body, &got) != nil {
		t.Fatalf("channels: %d %s", a.Status, a.Body)
	}
	if len(got.Channels) != 4 || got.Channels["done"].From != "app" || !got.Channels["done"].Wake || got.Channels["progress"].MaxMessages != 1 {
		t.Fatalf("channels = %+v", got.Channels)
	}
}

// A read with a wait is woken by the agent's publish on the bus, well before
// its wait runs out (plan B9).
func TestHandlerRead_IsWokenByAPublish(t *testing.T) {
	l := newLinkHarness(t)
	done := make(chan Answer, 1)
	start := time.Now()
	go func() {
		done <- l.call(Call{Name: wsspec.LinkCallRead, Channel: "control", Wait: 20 * time.Second})
	}()
	time.Sleep(200 * time.Millisecond)
	l.agentPublish(t, "acme", "control", `{"stop":true}`)
	select {
	case a := <-done:
		r := decodeRead(t, a)
		if len(r.Messages) != 1 || string(r.Messages[0].Payload) != `{"stop":true}` {
			t.Fatalf("the woken read = %+v", r)
		}
		if waited := time.Since(start); waited > 10*time.Second {
			t.Fatalf("the read waited %v; the publish did not wake it", waited)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the read was not woken by the publish")
	}
}

// A read whose wait runs out answers no messages and the cursor it read
// from, so acking it is harmless.
func TestHandlerRead_AWaitThatRunsOutAnswersNothing(t *testing.T) {
	l := newLinkHarness(t)
	r := decodeRead(t, l.call(Call{Name: wsspec.LinkCallRead, Channel: "control", Wait: 50 * time.Millisecond}))
	if len(r.Messages) != 0 {
		t.Fatalf("an empty channel's read = %+v", r)
	}
}

// A post to the update address (RFC HL D9, plan B12) publishes on the
// declared update channel, as the application, under every check a publish
// has; a workspace that declares no from: app update channel answers
// not_declared, which the worker takes as "queue it for await".
func TestHandlerUpdate_PublishesOnTheDeclaredUpdateChannel(t *testing.T) {
	l := newLinkHarness(t)
	decl, err := ParseDeclaration(json.RawMessage(`{"update": {"from": "app", "max_bytes": 32}, "done": {"from": "app"}}`), 8)
	if err != nil {
		t.Fatal(err)
	}
	l.row.Channels = &decl
	if a := l.call(Call{Name: wsspec.LinkCallUpdate, Body: []byte(`{"clicked":"ok"}`)}); a.Status != http.StatusAccepted {
		t.Fatalf("update = %d %s, want 202", a.Status, a.Body)
	}
	msgs, err := l.st.ChannelPeek(context.Background(), "acme", wsspec.StoredName("ws1", wsspec.UpdateChannel), store.MemoryScopeTenant, "", "", 10)
	if err != nil || len(msgs) != 1 || teststore.CanonicalJSON(msgs[0].Payload) != `{"clicked":"ok"}` || msgs[0].PublishedByUserID != wsspec.PublisherApp {
		t.Fatalf("the update channel holds %+v (%v), want the application's one message", msgs, err)
	}
	// The channel's own bounds hold: over max_bytes and not JSON.
	if a := l.call(Call{Name: wsspec.LinkCallUpdate, Body: []byte(`{"clicked":"` + strings.Repeat("x", 40) + `"}`)}); a.Status != http.StatusRequestEntityTooLarge {
		t.Errorf("an oversize update = %d %s, want 413", a.Status, a.Body)
	}
	if a := l.call(Call{Name: wsspec.LinkCallUpdate, Body: []byte(`not json`)}); a.Status != http.StatusUnprocessableEntity {
		t.Errorf("a non-JSON update = %d %s, want 422", a.Status, a.Body)
	}
	for name, raw := range map[string]string{
		"no update channel":    `{"done": {"from": "app"}}`,
		"update from: agent":   `{"update": {"from": "agent"}}`,
		"no declaration (nil)": "",
	} {
		l.row.Channels = nil
		if raw != "" {
			d, err := ParseDeclaration(json.RawMessage(raw), 8)
			if err != nil {
				t.Fatal(err)
			}
			l.row.Channels = &d
		}
		if a := l.call(Call{Name: wsspec.LinkCallUpdate, Body: []byte(`{}`)}); a.Status != http.StatusForbidden || errorClass(a) != "not_declared" {
			t.Errorf("%s: %d %s, want 403 not_declared", name, a.Status, a.Body)
		}
	}
}

// The answer's bound is on its encoded size, which is what reaches the
// application: payloads of <, > and & (six bytes each under json.Marshal's
// HTML escaping) are answered unescaped, the answer stays within
// MaxLinkAnswerBytes, and the cursor brings the rest on the next read.
func TestHandlerRead_TheAnswerBoundIsOnItsEncodedSize(t *testing.T) {
	l := newLinkHarness(t)
	payload := `"` + strings.Repeat("<>&", 20_000) + `"`
	for range 30 {
		l.agentPublish(t, "acme", "control", payload)
	}
	got, cursor := 0, ""
	for range 30 {
		a := l.call(Call{Name: wsspec.LinkCallRead, Channel: "control", Cursor: cursor})
		if len(a.Body) > wsspec.MaxLinkAnswerBytes {
			t.Fatalf("an answer of %d bytes, over %d", len(a.Body), wsspec.MaxLinkAnswerBytes)
		}
		r := decodeRead(t, a)
		for _, m := range r.Messages {
			if string(m.Payload) != payload {
				t.Fatalf("a payload came back as %.40q…", m.Payload)
			}
		}
		if len(r.Messages) == 0 {
			break
		}
		got += len(r.Messages)
		cursor = r.Cursor
	}
	if got != 30 {
		t.Fatalf("read %d of 30 messages across the answers", got)
	}
}
