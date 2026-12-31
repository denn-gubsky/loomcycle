package http

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// deltaFixture is emitFixture with the store handle a Server really has. It
// returns the store under that handle too: what is on disk, whatever waits.
func deltaFixture(t *testing.T) (srv *Server, raw store.Store, runID string, ctx context.Context) {
	t.Helper()
	srv, raw, runID, ctx, cleanup := emitFixture(t, nil)
	t.Cleanup(cleanup)
	srv.store = wrapStore(raw)
	return srv, raw, runID, ctx
}

func storedRows(t *testing.T, st store.Store, runID string) []store.Event {
	t.Helper()
	evs, err := st.GetRunEventsSince(context.Background(), runID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// joinedRows is the rows as "type:text", neighbours of one delta kind joined.
func joinedRows(t *testing.T, evs []store.Event) []string {
	t.Helper()
	var out []string
	last := ""
	for _, ev := range evs {
		var pe providers.Event
		if err := json.Unmarshal(ev.Payload, &pe); err != nil {
			t.Fatal(err)
		}
		if ev.Type == last && (ev.Type == "text" || ev.Type == "thinking") {
			out[len(out)-1] += pe.Text
			continue
		}
		last = ev.Type
		out = append(out, ev.Type+":"+pe.Text)
	}
	return out
}

// An answer's deltas take far fewer rows than deltas, and nothing a reader
// makes of the transcript changes: the order, the text, the conversation a
// continuation is given, and the live stream.
func TestRecordingEmit_JoinsStreamedDeltasInTheStoreOnly(t *testing.T) {
	srv, raw, runID, ctx := deltaFixture(t)
	var live []providers.Event
	emit := srv.makeRecordingEmit(ctx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(ev providers.Event) { live = append(live, ev) })

	const n = 60
	var sent []providers.Event
	for _, typ := range []providers.EventType{providers.EventThinking, providers.EventText} {
		for i := range n {
			sent = append(sent, providers.Event{Type: typ, Text: fmt.Sprintf(`%s %d "q" <b> é\`, typ, i)})
		}
	}
	call := &providers.ToolUse{ID: "tu_1", Name: "Read", Input: json.RawMessage(`{"path":"a"}`)}
	sent = append(sent,
		providers.Event{Type: providers.EventToolCall, ToolUse: call},
		providers.Event{Type: providers.EventDone, StopReason: "tool_use"},
		providers.Event{Type: providers.EventToolResult, ToolUse: call, Text: "file"},
		providers.Event{Type: providers.EventText, Text: "the "},
		providers.Event{Type: providers.EventText, Text: "end"},
		providers.Event{Type: providers.EventDone, StopReason: "end_turn"},
	)
	var oneByOne []store.Event // a row per event, as stored before joining
	for i, ev := range sent {
		emit(ev)
		if len(live) != i+1 || !reflect.DeepEqual(live[i], ev) {
			t.Fatalf("event %d was not forwarded as it was emitted", i)
		}
		payload, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		oneByOne = append(oneByOne, store.Event{Type: string(ev.Type), Payload: payload})
	}

	rows := storedRows(t, raw, runID)
	if got, want := joinedRows(t, rows), joinedRows(t, oneByOne); !reflect.DeepEqual(got, want) {
		t.Errorf("stored transcript = %q\nwant %q", got, want)
	}
	if got, want := replayTranscript(rows), replayTranscript(oneByOne); !reflect.DeepEqual(got, want) {
		t.Errorf("rebuilt conversation = %+v\nwant %+v", got, want)
	}
	// How many rows depends on how long the loop above took.
	if os.Getenv("LOOMCYCLE_TEST_SKIP_TIMING") == "" && len(rows) >= n {
		t.Errorf("%d events were stored as %d rows: the deltas were not joined", len(sent), len(rows))
	}
}

// Each thing after which a reader takes the transcript as settled stores the
// waiting text first.
func TestRecordingEmit_WaitingTextIsStoredBeforeTheRunMovesOn(t *testing.T) {
	for name, next := range map[string]func(*Server, context.Context, string) error{
		"another writer's event": func(s *Server, ctx context.Context, id string) error {
			return s.store.AppendEvent(ctx, id, "user_input", []byte(`[]`))
		},
		"the run ends": func(s *Server, ctx context.Context, id string) error {
			return s.store.FinishRun(ctx, id, store.RunCancelled, "cancelled", store.Usage{}, "")
		},
		"the run pauses": func(s *Server, ctx context.Context, id string) error {
			return s.store.SetRunPauseState(ctx, id, store.PauseStatePaused)
		},
		"a viewer reads": func(s *Server, ctx context.Context, id string) error {
			_, err := s.store.GetRunEventsSince(ctx, id, 0, 0)
			return err
		},
		"the server shuts down": func(s *Server, ctx context.Context, _ string) error {
			s.FlushEventDeltas(ctx)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, raw, runID, ctx := deltaFixture(t)
			runCtx, cancel := context.WithCancel(ctx)
			emit := srv.makeRecordingEmit(runCtx, runID, tools.RunIdentityValue{}, "", runStateMeta{}, func(providers.Event) {})
			for _, s := range []string{"a", "b", "c"} {
				emit(providers.Event{Type: providers.EventText, Text: s})
			}
			cancel() // a cancelled run keeps what it had streamed
			if err := next(srv, ctx, runID); err != nil {
				t.Fatal(err)
			}
			rows := storedRows(t, raw, runID)
			for len(rows) > 0 && rows[len(rows)-1].Type != "text" {
				rows = rows[:len(rows)-1]
			}
			if got := joinedRows(t, rows); !reflect.DeepEqual(got, []string{"text:abc"}) {
				t.Errorf("stored = %q, want all of the text", got)
			}
		})
	}
}

func TestRecordingEmit_JoinedTextOfANoTraceRunIsStillAMarker(t *testing.T) {
	srv, raw, _, ctx := deltaFixture(t)
	sess, err := srv.store.CreateSession(ctx, "tenant", "agent", "")
	if err != nil {
		t.Fatal(err)
	}
	run, err := srv.store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_quiet", Retention: retentionmode.None})
	if err != nil {
		t.Fatal(err)
	}
	emit := srv.makeRecordingEmit(ctx, run.ID, tools.RunIdentityValue{}, sess.ID, runStateMeta{}, func(providers.Event) {})
	for range 5 {
		emit(providers.Event{Type: providers.EventText, Text: canary})
	}
	emit(providers.Event{Type: providers.EventDone})
	rows := storedRows(t, raw, run.ID)
	if len(rows) < 2 {
		t.Fatalf("%d rows stored, want markers", len(rows))
	}
	for _, ev := range rows {
		if strings.Contains(string(ev.Payload), canary) || !strings.Contains(string(ev.Payload), `"retained":false`) {
			t.Errorf("%s row is not a marker: %s", ev.Type, ev.Payload)
		}
	}
}

// A joined delta stored by the buffer's own timer wakes a tailing viewer, as
// an event stored directly does. The tail here never polls, so only a wake-up
// can bring it a frame, and only the timer can store a delta that waits.
func TestStreamRunEvents_ADeltaStoredByTheTimerWakesAViewer(t *testing.T) {
	f := newTailFixture(t)
	tm := defaultRunTailTiming()
	var ticks atomic.Int64
	start := time.Now()
	tm.base = time.Nanosecond // every wait below is for a wake-up, none to pace reads
	tm.now = func() time.Time { return start.Add(time.Duration(ticks.Add(1)) * time.Microsecond) }
	tm.after = func(time.Duration) (<-chan time.Time, func()) { return nil, func() {} }
	tl := f.open(t, "bob-token", tm)
	tl.next(t)
	tl.next(t)

	emit := f.srv.makeRecordingEmit(context.Background(), f.run.ID, tools.RunIdentityValue{}, f.run.SessionID, runStateMeta{}, func(providers.Event) {})
	for i := range 100 {
		text := fmt.Sprintf("delta %d", i)
		emit(providers.Event{Type: providers.EventText, Text: text})
		// Read past the Server's handle, whose reads would store it. The first
		// delta is stored at once, as is one a slow machine sends late.
		rows := storedRows(t, f.st, f.run.ID)
		waited := !strings.Contains(string(rows[len(rows)-1].Payload), text)
		if ev := tl.next(t); ev.Text != text {
			t.Fatalf("frame = %+v, want %q", ev, text)
		}
		if waited {
			return
		}
	}
	t.Fatal("no delta ever waited for the timer")
}
