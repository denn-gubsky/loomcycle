package builtin

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// channelFixture builds a Channel tool over an in-memory SQLite store
// + a fresh Bus. The returned ctx has a sensible agent name + user_id
// + a default policy granting both publish and subscribe on
// "findings" (agent-scoped, queue, no TTL) and "alerts" (global,
// broadcast, 1h TTL). Tests override the policy when they want to
// exercise refusals.
func channelFixture(t *testing.T) (*Channel, context.Context, func()) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	tool := &Channel{
		Store:         s,
		Bus:           channels.NewBus(),
		MaxValueBytes: 65536,
		LongPollCapMS: 30000,
	}
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "researcher")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "alice", AgentID: "a_test"})
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Channel = tools.ChannelPolicyValue{
			Publish:   []string{"findings", "alerts"},
			Subscribe: []string{"findings", "alerts", "findings/*"},
			Channels: map[string]tools.ChannelDef{
				"findings":       {Name: "findings", Scope: "agent", MaxMessages: 1000, Semantic: "queue"},
				"alerts":         {Name: "alerts", Scope: "global", DefaultTTL: 3600, Semantic: "broadcast"},
				"findings/alpha": {Name: "findings/alpha", Scope: "agent", Semantic: "queue"},
			},
		}
	})
	return tool, ctx, func() { _ = s.Close() }
}

const drainFindings = `{"op":"subscribe","channel":"findings","max_messages":10}`

// messagesIn is the messages of a subscribe or peek answer.
func messagesIn(out map[string]any) []any {
	msgs, _ := out["messages"].([]any)
	return msgs
}

// publishN publishes {"i":0}, {"i":1}, … on findings. Message ids sort by
// time, so each waits for the clock to move.
func publishN(t *testing.T, tool *Channel, ctx context.Context, n int) {
	t.Helper()
	for i := range n {
		mustDef(t, tool, ctx, `{"op":"publish","channel":"findings","value":{"i":`+intToStr(i)+`}}`)
		time.Sleep(time.Microsecond)
	}
}

func TestChannelTool_SubscribeDrainsInOrder(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	publishN(t, tool, ctx, 3)

	// Peek does not advance the cursor.
	for _, op := range []string{"peek", "subscribe"} {
		out := mustDef(t, tool, ctx, `{"op":"`+op+`","channel":"findings","max_messages":10}`)
		var got []any
		for _, m := range messagesIn(out) {
			got = append(got, atPath(m, "value.i"))
		}
		if want := []any{0.0, 1.0, 2.0}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %v, want %v", op, got, want)
		}
		if next, _ := out["next_cursor"].(string); !strings.HasPrefix(next, "cur_") {
			t.Errorf("%s next_cursor = %q", op, next)
		}
	}
	if left := messagesIn(mustDef(t, tool, ctx, drainFindings)); len(left) != 0 {
		t.Errorf("a second subscribe got %d messages, want 0", len(left))
	}
}

func TestChannelTool_WildcardAllowlist(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	// Only findings/* on the subscribe allowlist covers findings/alpha.
	mustDef(t, tool, ctx, `{"op":"subscribe","channel":"findings/alpha","max_messages":10}`)
}

// A global channel has no owner (scope_id = ""): another user's agent reads
// what this one publishes.
func TestChannelTool_GlobalChannelIsSharedByUsers(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	mustDef(t, tool, ctx, `{"op":"publish","channel":"alerts","value":{"level":"warn"}}`)
	bob := tools.WithRunIdentity(tools.WithAgentName(ctx, "writer"), tools.RunIdentityValue{UserID: "bob", AgentID: "a_bob"})
	if msgs := messagesIn(mustDef(t, tool, bob, `{"op":"subscribe","channel":"alerts","max_messages":10}`)); len(msgs) != 1 {
		t.Errorf("bob got %d messages, want 1", len(msgs))
	}
}

func TestChannelTool_ListChannelsReportsPolicy(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	got := mustDef(t, tool, ctx, `{"op":"list_channels"}`)
	want := map[string]any{"publish": []any{"findings", "alerts"}, "subscribe": []any{"findings", "alerts", "findings/*"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("list_channels = %v, want %v", got, want)
	}
}

func TestChannelTool_Refusals(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	tool.MaxValueBytes = 32
	ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
		rp.Channel.Publish = []string{"findings", "_system/heartbeat-1m", "_system/alarms/info"}
		rp.Channel.Channels["_system/heartbeat-1m"] = tools.ChannelDef{Name: "_system/heartbeat-1m", Scope: "global", Publisher: "system"}
		// Here the operator forgot `publisher: system`; the prefix blocks the
		// agent all the same.
		rp.Channel.Channels["_system/alarms/info"] = tools.ChannelDef{Name: "_system/alarms/info", Scope: "global"}
	})
	wantCallsRefused(t, tool, ctx, []refusedCall{
		{"a channel nobody declared", `{"op":"publish","channel":"nonexistent","value":{}}`, "not declared"},
		{"a channel the agent may only read", `{"op":"publish","channel":"alerts","value":{}}`, `publish not allowed on channel "alerts"`},
		{"a publisher: system channel", `{"op":"publish","channel":"_system/heartbeat-1m","value":{}}`, "publisher: system"},
		{"a channel with the _system/ prefix", `{"op":"publish","channel":"_system/alarms/info","value":{}}`, "reserved prefix"},
		{"a value that is not JSON", `{"op":"publish","channel":"findings","value":not_json}`, "invalid input JSON"},
		{"a value over the size limit", `{"op":"publish","channel":"findings","value":{"x":"` + strings.Repeat("a", 50) + `"}}`, "exceeds max 32 bytes"},
		{"a deliver_at that is no time", `{"op":"publish","channel":"findings","value":{},"deliver_at":"not-a-timestamp"}`, "deliver_at"},
		{"ack without a cursor", `{"op":"ack","channel":"findings"}`, "missing required field: cursor"},
		// v0.8.4 cursors were raw message ids.
		{"ack with a cursor of the old form", `{"op":"ack","channel":"findings","cursor":"msg_18aec3225c5a78b03dd59623"}`, "invalid channel cursor"},
	})
	if msgs := messagesIn(mustDef(t, tool, ctx, drainFindings)); len(msgs) != 0 {
		t.Errorf("the refused calls published %v", msgs)
	}

	noPublish := tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) { rp.Channel.Publish = nil })
	wantCallsRefused(t, tool, noPublish, []refusedCall{
		{"no publish allowlist", `{"op":"publish","channel":"findings","value":{"x":1}}`, "no publish allowlist"},
	})
}

// A model picks an op from the schema, so one missing there is never called.
func TestChannelTool_SchemaListsEveryOp(t *testing.T) {
	var schema any
	must(t, json.Unmarshal([]byte(channelInputSchema), &schema))
	listed, _ := atPath(schema, "properties.op.enum").([]any)
	for _, op := range []string{"publish", "subscribe", "ack", "peek", "release", "list_channels", "await", "broadcast", "listen", "unlisten"} {
		if !slices.Contains(listed, any(op)) {
			t.Errorf("op enum %v is missing %q", listed, op)
		}
	}
}

// ---- helpers ----

func decodeResult(t *testing.T, body string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("decode result %q: %v", body, err)
	}
	return out
}

func intToStr(i int) string { return strconv.Itoa(i) }

// ---- v0.8.4 typed-audit-event tests ----

// captureEvents returns an EventEmitter that records every event
// into a slice so tests can assert on the structured payload.
func captureEvents() (tools.EventEmitterFunc, *[]providers.Event) {
	var got []providers.Event
	emit := func(ev providers.Event) { got = append(got, ev) }
	return emit, &got
}

// channelEvents runs call and returns the channel events of type typ it emits.
func channelEvents(t *testing.T, tool *Channel, ctx context.Context, typ providers.EventType, call string) []*providers.ChannelEventInfo {
	t.Helper()
	emit, got := captureEvents()
	mustDef(t, tool, tools.WithEventEmitter(ctx, emit), call)
	var out []*providers.ChannelEventInfo
	for _, ev := range *got {
		if ev.Type != typ {
			continue
		}
		if ev.Channel == nil {
			t.Fatalf("%s without its Channel", typ)
		}
		out = append(out, ev.Channel)
	}
	return out
}

func TestChannelTool_PublishEmitsOneEventWithThePayload(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	got := channelEvents(t, tool, ctx, providers.EventChannelPublish, `{"op":"publish","channel":"findings","value":{"i":42}}`)
	if len(got) != 1 || got[0].MessageID == "" {
		t.Fatalf("got %d publish events (%+v), want 1 with its message id", len(got), got)
	}
	// An agent channel's scope id is the agent's name.
	want := providers.ChannelEventInfo{Channel: "findings", Scope: "agent", ScopeID: "researcher",
		MessageID: got[0].MessageID, PayloadBytes: len(`{"i":42}`), PayloadPreview: `{"i":42}`}
	if !reflect.DeepEqual(*got[0], want) {
		t.Errorf("event = %+v, want %+v", *got[0], want)
	}
}

// Each message of a batch has its own delivery event, in order, whose cursor
// is that message's id.
func TestChannelTool_SubscribeEmitsOneDeliveryPerMessage(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	publishN(t, tool, ctx, 3)
	got := channelEvents(t, tool, ctx, providers.EventChannelDelivery, drainFindings)
	if len(got) != 3 {
		t.Fatalf("got %d deliveries, want 3", len(got))
	}
	last := ""
	for i, ev := range got {
		if ev.Channel != "findings" || ev.MessageID <= last || ev.Cursor != ev.MessageID {
			t.Errorf("delivery %d = %+v, want findings, an id after %q, and the cursor equal to the id", i, *ev, last)
		}
		last = ev.MessageID
	}
}

// TestChannelTool_PayloadPreviewIsValidUTF8AfterTruncation pins
// the UTF-8 safety contract: truncating a payload whose
// multi-byte rune straddles the byte cut MUST stop at the
// previous rune boundary, never produce invalid UTF-8.
//
// Without this guarantee, JSON consumers (the TS adapter's
// TextDecoder; strict json.Unmarshal in Go) would reject the
// preview as malformed.
func TestChannelTool_PayloadPreviewIsValidUTF8AfterTruncation(t *testing.T) {
	// 3-byte UTF-8 character (CJK). 100 of them = 300 bytes.
	// With max=200, naive byte-slicing would cut in the middle of
	// rune 67 (byte index 198..200 holds half of a 3-byte char).
	payload := strings.Repeat("漢", 100)
	got := truncateForEvent(payload, 200)
	if !utf8.ValidString(got) {
		t.Fatalf("truncated preview is not valid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("expected ellipsis suffix on truncated preview; got %q", got[len(got)-5:])
	}
	// Should hold floor(200/3) = 66 runes + ellipsis = 67 runes,
	// 66*3 = 198 bytes + 3-byte ellipsis = 201 bytes total.
	if len(got) > 203 {
		t.Errorf("truncated length = %d bytes; want <= 203", len(got))
	}
}

// A large payload must not blow up the SSE wire: the preview is cut, the size
// is the whole payload's.
func TestChannelTool_PayloadPreviewTruncatedAt200Chars(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	got := channelEvents(t, tool, ctx, providers.EventChannelPublish, `{"op":"publish","channel":"findings","value":"`+strings.Repeat("a", 500)+`"}`)
	if len(got) != 1 {
		t.Fatalf("got %d publish events, want 1", len(got))
	}
	if want := `"` + strings.Repeat("a", 199) + "…"; got[0].PayloadPreview != want {
		t.Errorf("PayloadPreview = %q, want %q", got[0].PayloadPreview, want)
	}
	if got[0].PayloadBytes != 502 {
		t.Errorf("PayloadBytes = %d, want 502, the full size", got[0].PayloadBytes)
	}
}

func TestChannelTool_DeliverAt(t *testing.T) {
	publish := func(at time.Time) string {
		return `{"op":"publish","channel":"findings","value":{"k":"v"},"deliver_at":"` + at.UTC().Format(time.RFC3339Nano) + `"}`
	}
	t.Run("a message for later is hidden", func(t *testing.T) {
		tool, ctx, cleanup := channelFixture(t)
		defer cleanup()
		if out := mustDef(t, tool, ctx, publish(time.Now().Add(time.Hour))); out["visible_at"] == nil {
			t.Errorf("no visible_at: %v", out)
		}
		if msgs := messagesIn(mustDef(t, tool, ctx, drainFindings)); len(msgs) != 0 {
			t.Errorf("visible too early: %v", msgs)
		}
	})
	t.Run("a waiting reader gets it when its time comes", func(t *testing.T) {
		tool, ctx, cleanup := channelFixture(t)
		defer cleanup()
		tool.Scheduler = channels.NewScheduler(tool.Bus, 100)
		at := time.Now().Add(50 * time.Millisecond)
		mustDef(t, tool, ctx, publish(at))
		msgs := messagesIn(mustDef(t, tool, ctx, `{"op":"subscribe","channel":"findings","max_messages":10,"wait_ms":10000}`))
		if len(msgs) != 1 || time.Now().Before(at) {
			t.Errorf("got %v at %s, want the message, not before %s", msgs, time.Now(), at)
		}
	})
	t.Run("a time in the past is now", func(t *testing.T) {
		tool, ctx, cleanup := channelFixture(t)
		defer cleanup()
		if out := mustDef(t, tool, ctx, publish(time.Now().Add(-10*time.Second))); out["visible_at"] != nil {
			t.Errorf("visible_at on an immediate message: %v", out)
		}
		if msgs := messagesIn(mustDef(t, tool, ctx, drainFindings)); len(msgs) != 1 {
			t.Errorf("got %d messages, want 1", len(msgs))
		}
	})
}

func TestChannelTool_PublishedByUserIDFromCtx(t *testing.T) {
	tool, ctx, cleanup := channelFixture(t)
	defer cleanup()
	publishN(t, tool, ctx, 1)
	msgs, _, err := tool.Store.ChannelSubscribe(ctx, "", "findings", store.MemoryScopeAgent, "researcher", "", 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("read back: msgs=%d err=%v", len(msgs), err)
	}
	if msgs[0].PublishedByUserID != "alice" {
		t.Errorf("PublishedByUserID = %q, want alice (from ctx)", msgs[0].PublishedByUserID)
	}
}

// TestReadWithRetry covers the residual-race defensive retry that
// runs after Bus.Wait fires the waker. Three scenarios:
//
//  1. read succeeds on the first attempt — no retry cost.
//  2. read returns empty initially, then non-empty on attempt 2 —
//     retry saves the subscriber from a silent miss.
//  3. read returns empty on all 3 attempts — the function returns
//     empty (current behaviour); the caller decides.
//
// This is the safety net for the unexplained ~2% subscribe miss
// observed in x50 load testing: a publish committed, Bus.Notify
// fired, the waker woke, but an immediate re-read returned empty.
// The retry covers any commit/visibility window without making
// strong claims about the root mechanism.
func TestReadWithRetry(t *testing.T) {
	makeMsg := func(id string) store.ChannelMessage {
		return store.ChannelMessage{ID: id}
	}

	t.Run("succeeds_on_first_attempt", func(t *testing.T) {
		calls := 0
		read := func() ([]store.ChannelMessage, string, error) {
			calls++
			return []store.ChannelMessage{makeMsg("m1")}, "cur_x", nil
		}
		msgs, next, err := readWithRetry(read, "test", retryDiagnostics{})
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 1 || msgs[0].ID != "m1" {
			t.Errorf("msgs = %v, want [{m1}]", msgs)
		}
		if next != "cur_x" {
			t.Errorf("next = %q, want cur_x", next)
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (no retries needed)", calls)
		}
	})

	t.Run("retry_finds_message_on_second_attempt", func(t *testing.T) {
		calls := 0
		read := func() ([]store.ChannelMessage, string, error) {
			calls++
			if calls == 1 {
				return nil, "", nil // initial empty (the race)
			}
			return []store.ChannelMessage{makeMsg("m2")}, "cur_y", nil
		}
		msgs, _, err := readWithRetry(read, "test", retryDiagnostics{})
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 1 || msgs[0].ID != "m2" {
			t.Errorf("retry should have returned the message; got %v", msgs)
		}
		if calls != 2 {
			t.Errorf("calls = %d, want 2", calls)
		}
	})

	t.Run("all_three_attempts_empty_returns_empty", func(t *testing.T) {
		calls := 0
		read := func() ([]store.ChannelMessage, string, error) {
			calls++
			return nil, "", nil // always empty
		}
		msgs, next, err := readWithRetry(read, "test", retryDiagnostics{})
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 0 {
			t.Errorf("msgs should be empty, got %v", msgs)
		}
		if next != "" {
			t.Errorf("next should be empty, got %q", next)
		}
		if calls != 3 {
			t.Errorf("calls = %d, want 3 (full retry budget exhausted)", calls)
		}
	})

	t.Run("error_propagates_without_retry", func(t *testing.T) {
		calls := 0
		read := func() ([]store.ChannelMessage, string, error) {
			calls++
			return nil, "", errSentinel
		}
		_, _, err := readWithRetry(read, "test", retryDiagnostics{})
		if err != errSentinel {
			t.Errorf("err = %v, want %v", err, errSentinel)
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (errors don't retry)", calls)
		}
	})
}

// errSentinel — fixed sentinel error for the propagate-without-retry
// subtest above. Identity comparison only.
var errSentinel = sentinelErr{}

type sentinelErr struct{}

func (sentinelErr) Error() string { return "sentinel" }
