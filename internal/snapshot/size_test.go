package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// readWhole are the kinds of growingTables that are read as one list and
// counted after it.
var readWhole = map[string]bool{"agent_defs": true, "channel_defs": true, "channel_cursors": true, "webhook_defs": true, "outbound_webhook_defs": true, "schedule_defs": true}

// growingTables writes n rows of each kind the capture counts, by the table's
// name. paused_run_events writes one paused run with n events.
func growingTables(ctx context.Context, s store.Store, n int, body string) map[string]func() error {
	val, _ := json.Marshal(body)
	each := func(write func(i int) error) func() error {
		return func() error {
			for i := range n {
				if err := write(i); err != nil {
					return err
				}
			}
			return nil
		}
	}
	now := time.Now().UTC()
	def := json.RawMessage(`{"x":` + string(val) + `}`)
	return map[string]func() error{
		"agent_defs": each(func(i int) error {
			_, err := s.SnapshotRestoreAgentDef(ctx, store.AgentDefRow{DefID: fmt.Sprintf("ad%04d", i), TenantID: "acme", Name: "a", Version: i + 1, Definition: def, CreatedAt: now})
			return err
		}),
		"channel_defs": each(func(i int) error {
			return s.ChannelsCreate(ctx, store.ChannelRow{Name: fmt.Sprintf("c%04d", i), TenantID: "acme", Description: body, Scope: "global", Semantic: "queue", CreatedAt: now})
		}),
		"channel_cursors": each(func(i int) error {
			_, err := s.SnapshotRestoreChannelCursor(ctx, store.ChannelCursorEntry{Channel: "c", TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: fmt.Sprintf("u%04d-%s", i, body), Cursor: "1", UpdatedAt: now})
			return err
		}),
		"webhook_defs": each(func(i int) error {
			_, err := s.SnapshotRestoreWebhookDef(ctx, store.WebhookDefRow{DefID: fmt.Sprintf("wd%04d", i), TenantID: "acme", Name: "w", Version: i + 1, Definition: def, CreatedAt: now})
			return err
		}),
		"outbound_webhook_defs": each(func(i int) error {
			_, err := s.SnapshotRestoreOutboundWebhookDef(ctx, store.OutboundWebhookDefRow{DefID: fmt.Sprintf("od%04d", i), TenantID: "acme", Scope: "tenant", Name: "o", Version: i + 1, Definition: def, ContentSHA256: "x", CreatedAt: now})
			return err
		}),
		"schedule_defs": each(func(i int) error {
			_, err := s.SnapshotRestoreScheduleDef(ctx, store.ScheduleDefRow{DefID: fmt.Sprintf("sd%04d", i), TenantID: "acme", Name: "s", Version: i + 1, Definition: def, CreatedAt: now})
			return err
		}),
		"queued_runs": func() error {
			sess, err := s.CreateSession(ctx, "acme", "a", "alice")
			if err != nil {
				return err
			}
			return each(func(i int) error {
				run, err := s.CreateQueuedRun(ctx, sess.ID, store.RunIdentity{AgentID: fmt.Sprintf("a_q%04d", i), TenantID: "acme", UserID: "alice"})
				if err != nil {
					return err
				}
				return s.SetQueuedInput(ctx, run.ID, def)
			})()
		},
		"memory": each(func(i int) error {
			return s.MemorySet(ctx, "acme", store.MemoryScopeUser, "alice", fmt.Sprintf("k%04d", i), val, 0)
		}),
		"memory_previous": each(func(i int) error {
			_, err := s.SnapshotRestoreMemoryPrevious(ctx, store.MemoryPreviousSnapshotEntry{
				TenantID: "acme", Scope: store.MemoryScopeUser, ScopeID: "alice",
				MemoryPrevious: store.MemoryPrevious{Key: fmt.Sprintf("k%04d", i), Value: val, CreatedAt: now, UpdatedAt: now, ReplacedAt: now},
			})
			return err
		}),
		"memory_pending": each(func(i int) error {
			return s.MemoryPendingEnqueue(ctx, store.MemoryPendingRow{ID: fmt.Sprintf("p%04d", i), TenantID: "acme",
				Scope: store.MemoryScopeUser, ScopeID: "alice", Payload: pendingPayload(body)})
		}),
		"channel_messages": each(func(i int) error {
			_, _, err := s.ChannelPublish(ctx, store.ChannelMessage{Channel: "c", TenantID: "acme", Scope: store.MemoryScopeGlobal, Payload: val}, 0)
			return err
		}),
		"evaluations": func() error {
			run, err := pausedRun(ctx, s, "")
			if err != nil {
				return err
			}
			return each(func(i int) error {
				_, err := s.EvaluationSubmit(ctx, store.EvaluationRow{EvalID: fmt.Sprintf("e%04d", i), RunID: run, Score: 0.5, Rationale: body, EmitterRole: "external"})
				return err
			})()
		},
		"dirents": each(func(i int) error {
			_, err := s.SnapshotRestoreDirent(ctx, store.DirentRow{TenantID: "acme", Scope: "user", ScopeID: "alice",
				ParentPath: "/", Name: fmt.Sprintf("n%04d-%s", i, body), Kind: "document"})
			return err
		}),
		"paused_run_events": func() error {
			run, err := pausedRun(ctx, s, store.PauseStatePaused)
			if err != nil {
				return err
			}
			return each(func(int) error {
				return s.AppendEvent(ctx, run, "text", []byte(`{"type":"text","text":`+string(val)+`}`))
			})()
		},
	}
}

// pausedRun starts a run and, with a state, marks it paused.
func pausedRun(ctx context.Context, s store.Store, state string) (string, error) {
	sess, err := s.CreateSession(ctx, "acme", "a", "alice")
	if err != nil {
		return "", err
	}
	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{TenantID: "acme", UserID: "alice"})
	if err != nil || state == "" {
		return run.ID, err
	}
	return run.ID, s.SetRunPauseState(ctx, run.ID, state)
}

// countingStore counts the payload bytes the bulk reads hand over.
type countingStore struct {
	store.Store
	rows int
}

func counted[R any](c *countingStore, check []func(R) error) func(R) error {
	return func(r R) error {
		c.rows++
		return store.CheckRow(r, check)
	}
}

func (c *countingStore) SnapshotReadMemory(ctx context.Context, check ...func(store.MemorySnapshotEntry) error) ([]store.MemorySnapshotEntry, error) {
	return c.Store.SnapshotReadMemory(ctx, counted(c, check))
}
func (c *countingStore) SnapshotReadMemoryPrevious(ctx context.Context, check ...func(store.MemoryPreviousSnapshotEntry) error) ([]store.MemoryPreviousSnapshotEntry, error) {
	return c.Store.SnapshotReadMemoryPrevious(ctx, counted(c, check))
}
func (c *countingStore) SnapshotReadMemoryPending(ctx context.Context, check ...func(store.MemoryPendingRow) error) ([]store.MemoryPendingRow, error) {
	return c.Store.SnapshotReadMemoryPending(ctx, counted(c, check))
}
func (c *countingStore) SnapshotReadChannelMessages(ctx context.Context, check ...func(store.ChannelMessage) error) ([]store.ChannelMessage, error) {
	return c.Store.SnapshotReadChannelMessages(ctx, counted(c, check))
}
func (c *countingStore) SnapshotReadEvaluations(ctx context.Context, check ...func(store.EvaluationRow) error) ([]store.EvaluationRow, error) {
	return c.Store.SnapshotReadEvaluations(ctx, counted(c, check))
}
func (c *countingStore) SnapshotReadDirents(ctx context.Context, check ...func(store.DirentRow) error) ([]store.DirentRow, error) {
	return c.Store.SnapshotReadDirents(ctx, counted(c, check))
}
func (c *countingStore) ListQueuedRuns(ctx context.Context, replicaID string, before time.Time, check ...func(store.QueuedRun) error) ([]store.QueuedRun, error) {
	return c.Store.ListQueuedRuns(ctx, replicaID, before, counted(c, check))
}
func (c *countingStore) GetRunEventsSince(ctx context.Context, runID string, after int64, limit int) ([]store.Event, error) {
	evs, err := c.Store.GetRunEventsSince(ctx, runID, after, limit)
	c.rows += len(evs)
	return evs, err
}
func (c *countingStore) GetTranscript(ctx context.Context, sessionID string) ([]store.Event, error) {
	evs, err := c.Store.GetTranscript(ctx, sessionID)
	c.rows += len(evs)
	return evs, err
}

// TestCapture_StopsReadingAtTheCap: whichever table holds too much, the capture
// refuses after about a cap's worth of rows and never reads the rest of it. A
// list read whole is refused right after it, before the document is built.
func TestCapture_StopsReadingAtTheCap(t *testing.T) {
	const rows, rowBytes, maxBytes = 1200, 1000, 64 << 10
	ctx := context.Background()
	for name := range growingTables(ctx, nil, 0, "") {
		t.Run(name, func(t *testing.T) {
			s, cleanup := newTestStore(t)
			defer cleanup()
			if err := growingTables(ctx, s, rows, strings.Repeat("x", rowBytes))[name](); err != nil {
				t.Fatal(err)
			}
			c := &countingStore{Store: s}
			_, _, err := Capture(ctx, c, CaptureOptions{MaxBytes: maxBytes})
			var tooLarge *ErrSnapshotTooLarge
			if !errors.As(err, &tooLarge) {
				t.Fatalf("err = %v, want *ErrSnapshotTooLarge", err)
			}
			if !tooLarge.AtLeast || tooLarge.SizeBytes <= maxBytes || !strings.Contains(err.Error(), "at least") {
				t.Errorf("err = %+v (%v), want a lower bound over the cap", tooLarge, err)
			}
			if readWhole[name] {
				return
			}
			most := maxBytes/rowBytes + 1
			if name == "paused_run_events" {
				most = runEventsPage // a run's events are read a page at a time
			}
			if c.rows == 0 || c.rows > most {
				t.Errorf("read %d of %d rows, want 1..%d", c.rows, rows, most)
			}
		})
	}
}

// TestCapture_ASnapshotThatFitsIsNotRefused: the running count never passes
// the real size, whatever the sections hold, so a cap of the snapshot's own
// size admits it and a smaller one does not.
func TestCapture_ASnapshotThatFitsIsNotRefused(t *testing.T) {
	ctx := context.Background()
	// created_at drops its trailing zeros, so two captures of one store differ
	// by a few bytes.
	const jitter = 10
	for _, n := range []int{0, 1, 2, 700} { // 700 events are more than a page
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s, cleanup := newTestStore(t)
			defer cleanup()
			for name, write := range growingTables(ctx, s, n, "a <b> & \"c\" é") {
				if err := write(); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}
			// Runs without an event: each entry's empty list is counted too.
			for range 50 {
				if _, err := pausedRun(ctx, s, store.PauseStatePaused); err != nil {
					t.Fatal(err)
				}
			}
			_, raw, err := Capture(ctx, s, CaptureOptions{})
			if err != nil {
				t.Fatal(err)
			}
			size := int64(len(raw))
			if _, _, err := Capture(ctx, s, CaptureOptions{MaxBytes: size + jitter}); err != nil {
				t.Errorf("a cap of the snapshot's size: %v", err)
			}
			var tooLarge *ErrSnapshotTooLarge
			if _, _, err := Capture(ctx, s, CaptureOptions{MaxBytes: size - jitter}); !errors.As(err, &tooLarge) {
				t.Errorf("a cap under the snapshot's size: err = %v, want *ErrSnapshotTooLarge", err)
			}

			var env Envelope
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatal(err)
			}
			events := 0
			for _, e := range env.Sections.PausedRuns.Entries {
				events += len(e.TranscriptEvents)
			}
			if events != n {
				t.Errorf("the paused runs carry %d events, want %d", events, n)
			}
		})
	}
}

// failingEvents fails a run's second page of events.
type failingEvents struct{ store.Store }

func (f failingEvents) GetRunEventsSince(ctx context.Context, runID string, after int64, limit int) ([]store.Event, error) {
	if after > 0 {
		return nil, errors.New("disk read failed")
	}
	return f.Store.GetRunEventsSince(ctx, runID, after, limit)
}

// TestCapture_AFailedTranscriptReadIsRecordedAndNotCounted: the run travels
// with its error and no events, and the events dropped do not count.
func TestCapture_AFailedTranscriptReadIsRecordedAndNotCounted(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	if err := growingTables(ctx, s, runEventsPage+1, strings.Repeat("x", 200))["paused_run_events"](); err != nil {
		t.Fatal(err)
	}
	if err := s.MemorySet(ctx, "", store.MemoryScopeUser, "u", "k", json.RawMessage(`"`+strings.Repeat("y", 100<<10)+`"`), 0); err != nil {
		t.Fatal(err)
	}
	// More than the events a page holds or the rest alone, less than both.
	_, raw, err := Capture(ctx, failingEvents{s}, CaptureOptions{MaxBytes: 250 << 10})
	if err != nil {
		t.Fatal(err)
	}
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	runs := env.Sections.PausedRuns.Entries
	if len(runs) != 1 || runs[0].TranscriptError != "disk read failed" || runs[0].TranscriptEvents == nil || len(runs[0].TranscriptEvents) != 0 {
		t.Errorf("paused runs = %+v, want one with its error and an empty event list", runs)
	}
}

// TestCapture_APausedRunWithAnUnreadableEventIsReported: an event that is not
// JSON costs the run its transcript, not the snapshot, and the capture and
// every restore name the run.
func TestCapture_APausedRunWithAnUnreadableEventIsReported(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	runs := map[string]string{}
	for name, payload := range map[string]string{"good": `{"type":"text","text":"hi"}`, "bad": `not json`} {
		id, err := pausedRun(ctx, s, store.PauseStatePaused)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.AppendEvent(ctx, id, "text", []byte(payload)); err != nil {
			t.Fatal(err)
		}
		runs[name] = id
	}
	check := func(when string, warnings []string) {
		t.Helper()
		var about []string
		for _, w := range warnings {
			if strings.Contains(w, "transcript") {
				about = append(about, w)
			}
		}
		if len(about) != 1 || !strings.Contains(about[0], runs["bad"]) {
			t.Errorf("%s warnings about a transcript = %q, want one, naming run %s", when, about, runs["bad"])
		}
	}
	got, err := CaptureReport(ctx, s, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check("capture", got.Warnings)

	dst, closeDst := newTestStore(t)
	defer closeDst()
	res, err := Restore(ctx, dst, got.JSON, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check("restore", res.Warnings)
	if res.PausedRunsRestored != 2 || res.TranscriptEventsRestored != 1 {
		t.Errorf("restored %d runs and %d events, want 2 and 1", res.PausedRunsRestored, res.TranscriptEventsRestored)
	}
}

// TestExport_IsTheMarshalledEnvelope: the document Export assembles is, byte
// for byte, the envelope json.Marshal writes.
func TestExport_IsTheMarshalledEnvelope(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newTestStore(t)
	defer cleanup()
	for name, write := range growingTables(ctx, s, 3, "a <b> & \"c\" \u2028 é") {
		if err := write(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	_, raw, err := Capture(ctx, s, CaptureOptions{})
	if err != nil {
		t.Fatal(err)
	}
	full := Envelope{}
	if err := json.Unmarshal(raw, &full); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]Envelope{"full": full, "zero": {}} {
		got, err := Export(&env)
		if err != nil {
			t.Fatal(err)
		}
		sections, err := json.Marshal(env.Sections)
		if err != nil {
			t.Fatal(err)
		}
		env.Checksum = sectionChecksum(sections)
		want, err := json.Marshal(&env)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: Export differs from json.Marshal:\n got %.300s\nwant %.300s", name, got, want)
		}
	}
}
