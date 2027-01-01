package http

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A continuation rebuilds its session's conversation, and a compaction or a
// recap replaces everything before it: the rebuild needs the summary, the last
// turns the marker kept, and the task it pinned. So a chat that has been
// compacted is read from a little before its last marker instead of from its
// first event. This file picks the rows; replayTranscriptEvictions, the one
// place that knows how rows become messages, is run on them unchanged, and
// gives what it gives on the whole transcript.

// transcriptPage is how many rows are read first, before the marker and at the
// session's start; each further read, when those do not do, doubles it.
const transcriptPage = 500

// continuedHistory reads a session and rebuilds its conversation. The rows
// returned are those the rebuild used: the whole transcript, or for a compacted
// chat the part of it that still matters.
func (s *Server) continuedHistory(ctx context.Context, sessionID string) ([]store.Event, []providers.Message, loop.EvictionCarry, error) {
	if rows := transcriptFromMarker(ctx, s.store, sessionID, transcriptPage); rows != nil {
		messages, evictions := replayTranscriptEvictions(rows)
		// What a run carries on of a pending eviction depends on the model
		// calls before it, which may be older than these rows.
		if len(evictions.Pending) == 0 {
			return rows, messages, evictions, nil
		}
	}
	rows, err := s.store.GetTranscript(ctx, sessionID)
	if err != nil {
		return nil, nil, loop.EvictionCarry{}, err
	}
	messages, evictions := replayTranscriptEvictions(rows)
	return rows, messages, evictions, nil
}

// transcriptReader is the part of the store transcriptFromMarker reads.
type transcriptReader interface {
	TranscriptRows(ctx context.Context, sessionID string, q store.TranscriptQuery) ([]store.Event, error)
}

// transcriptFromMarker returns rows that replay to the same conversation as
// the session's whole transcript, or nil when it cannot tell which would: the
// caller then reads all of it. A failed read is such a case too; the caller's
// own read reports it. page is the size of the first read before the marker.
func transcriptFromMarker(ctx context.Context, st transcriptReader, sessionID string, page int) []store.Event {
	read := func(q store.TranscriptQuery) ([]store.Event, bool) {
		rows, err := st.TranscriptRows(ctx, sessionID, q)
		return rows, err == nil
	}
	markerRows, ok := read(store.TranscriptQuery{Types: []string{string(providers.EventContextCompaction), string(providers.EventContextRecap)}})
	if !ok || len(markerRows) == 0 {
		return nil
	}
	markers := make([]historyMarker, len(markerRows))
	for i, row := range markerRows {
		if markers[i], ok = historyMarkerOf(row); !ok {
			return nil
		}
	}
	// A stateful run continues from its last context_state, not from messages.
	state, ok := read(store.TranscriptQuery{Types: []string{string(providers.EventContextState)}, Limit: 1})
	if !ok || len(state) > 0 {
		return nil
	}

	last := markers[len(markers)-1]
	floor := int64(0) // the marker before the last: turns are not read past it
	if len(markers) > 1 {
		floor = markers[len(markers)-2].seq
	}
	rows := keptTurns(read, page, floor, last)
	if rows == nil {
		return nil
	}
	if last.keepFirst {
		task := firstTurnText(read, page, markers)
		if task == "" {
			return nil
		}
		payload, err := json.Marshal([]loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: task}}}})
		if err != nil {
			return nil
		}
		// The marker takes only the text of the conversation's first message,
		// so a row holding that text stands for it.
		rows = append([]store.Event{{SessionID: sessionID, RunID: rows[0].RunID, Timestamp: rows[0].Timestamp, Type: "user_input", Payload: payload}}, rows...)
	}
	after, ok := read(store.TranscriptQuery{After: last.seq})
	if !ok {
		return nil
	}
	for _, row := range after {
		switch providers.EventType(row.Type) {
		case providers.EventContextCompaction, providers.EventContextRecap, providers.EventContextState:
			return nil // written since the markers were read
		}
	}
	return append(append(rows, last.row), after...)
}

// keptTurns returns rows before the marker, starting at a user's message, that
// hold at least the messages the marker kept. nil: the span back to floor does
// not, so the marker kept turns from before floor or there is no such start.
func keptTurns(read func(store.TranscriptQuery) ([]store.Event, bool), page int, floor int64, marker historyMarker) []store.Event {
	// One message even when none was kept: the rebuild asks whose turn the
	// replaced history ended on.
	want := max(marker.keepN, 1)
	var rows []store.Event
	before := marker.seq
	for ; ; page *= 2 {
		older, ok := read(store.TranscriptQuery{After: floor, Before: before, Limit: page, Newest: true})
		if !ok {
			return nil
		}
		rows = append(older[:len(older):len(older)], rows...)
		whole := len(older) < page
		for i := range rows {
			if !startsClean(rows, i, whole) {
				continue
			}
			if len(replayTranscript(rows[i:])) >= want {
				return rows[i:]
			}
			break // a later start holds fewer
		}
		if whole {
			return nil
		}
		before = rows[0].Seq
	}
}

// startsClean reports whether rows[i:] replays to the same messages with and
// without what came before it. A user's message closes the turn before it, so
// all that can reach past one is the reasoning of a model call that answered
// nothing, which the rebuild gives to the next answer. That is known from the
// last call's done row; whole says that nothing older could matter.
func startsClean(rows []store.Event, i int, whole bool) bool {
	if rows[i].Type != "user_input" || len(replayTranscript(rows[i:i+1])) != 1 {
		return false
	}
	isDone := func(row store.Event) bool { return row.Type == string(providers.EventDone) }
	if !whole && !slices.ContainsFunc(rows[:i], isDone) {
		return false
	}
	answer, err := json.Marshal(providers.Event{Type: providers.EventText, Text: "x"})
	if err != nil {
		return false
	}
	probe := replayTranscript(append(rows[:i+1:i+1], store.Event{RunID: rows[i].RunID, Type: string(providers.EventText), Payload: answer}))
	last := probe[len(probe)-1]
	return last.Reasoning == "" && last.ReasoningSignature == ""
}

// firstTurnText is the text of the first message of the conversation the last
// marker replaced: the session's first message, as the markers before the last
// one rewrote it. Empty when it has none or it cannot be told.
func firstTurnText(read func(store.TranscriptQuery) ([]store.Event, bool), page int, markers []historyMarker) string {
	// A hook's context can still join the first message until the model has
	// answered it, and an answer can be voided until a further turn follows:
	// the first message is settled once two more are there.
	var head []store.Event
	var opening []providers.Message
	for after := int64(0); len(opening) < 3; page *= 2 {
		next, ok := read(store.TranscriptQuery{After: after, Before: markers[0].seq, Limit: page})
		if !ok || len(next) == 0 {
			return ""
		}
		head = append(head, next...)
		after = head[len(head)-1].Seq
		opening = replayTranscript(head)
	}
	text := messageTexts(opening[0])
	for _, m := range markers[:len(markers)-1] {
		if !m.keepFirst {
			text = ""
		}
		rewritten := m.messages(text)
		if len(rewritten) < 2 {
			return "" // the first message may be one the marker kept
		}
		text = messageTexts(rewritten[0])
	}
	return text
}

// messageTexts joins a message's text blocks, as a marker's replay pins them.
func messageTexts(m providers.Message) string {
	var b strings.Builder
	for _, c := range m.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// historyMarker is a stored context_compaction or context_recap.
type historyMarker struct {
	row       store.Event
	seq       int64
	keepN     int
	keepFirst bool
	// messages is what the marker puts before the turns it kept.
	messages func(pinned string) []providers.Message
}

func historyMarkerOf(row store.Event) (historyMarker, bool) {
	var ev providers.Event
	if json.Unmarshal(row.Payload, &ev) != nil {
		return historyMarker{}, false
	}
	m := historyMarker{row: row, seq: row.Seq}
	switch cc, cr := ev.ContextCompaction, ev.ContextRecap; {
	case row.Type == string(providers.EventContextCompaction) && cc != nil:
		m.keepN, m.keepFirst = cc.KeepN, cc.KeepFirst
		m.messages = func(pinned string) []providers.Message { return loop.CompactionMessages(pinned, cc.Summary, nil) }
	case row.Type == string(providers.EventContextRecap) && cr != nil:
		m.keepN, m.keepFirst = cr.KeepN, cr.KeepFirst
		m.messages = func(pinned string) []providers.Message { return loop.RecapMessages(pinned, cr.Recap, nil) }
	default:
		return historyMarker{}, false
	}
	return m, true
}
