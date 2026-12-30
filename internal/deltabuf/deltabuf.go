// Package deltabuf joins the consecutive text (or thinking) deltas a run
// streams into fewer stored events.
//
// A model answer arrives as hundreds of deltas and each used to be a row, a
// commit and a database round trip. The buffer stores the first delta of a
// block at once and joins what follows, writing it every Window or MaxBytes.
// The rows of a run, concatenated, are what they were one delta at a time, in
// the same order, as long as its owner calls End before it stores any other
// event of the run and before the run's row changes state.
package deltabuf

import (
	"bytes"
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
)

const (
	// Window is the longest a delta waits before it is written. It is also
	// what a crash can lose of a run's text.
	Window = 100 * time.Millisecond
	// MaxBytes is the joined text, as encoded, that is written without
	// waiting for the window.
	MaxBytes = 2048
	// writeTimeout bounds one joined write, which does not end with the run's
	// context: a cancelled run keeps the text it had streamed.
	writeTimeout = 30 * time.Second
)

// AppendFunc stores one event.
type AppendFunc func(ctx context.Context, runID, eventType string, payload []byte) error

// Buffer holds the open delta block of every run streaming one. It is safe
// for concurrent use.
type Buffer struct {
	store AppendFunc

	mu   sync.Mutex
	runs map[string]*block
}

// block is a run's open block. Its mutex is held across the write, so nothing
// of the run is stored through the Buffer out of order.
type block struct {
	mu        sync.Mutex
	closed    bool // no longer in Buffer.runs
	eventType string
	text      []byte // joined and not yet stored: the inside of a JSON string
	timer     *time.Timer
}

// New returns a Buffer that writes through store.
func New(store AppendFunc) *Buffer {
	return &Buffer{store: store, runs: make(map[string]*block)}
}

// Append takes one delta event, as encoded by json.Marshal of an event with a
// type and a text. The first of a block is stored before Append returns and
// its error is returned; a later one is stored with its neighbours, and a
// failure of that write is logged. A payload with anything besides its type
// and text is stored as it is.
func (b *Buffer) Append(ctx context.Context, runID, eventType string, payload []byte) error {
	text, ok := deltaText(eventType, payload)
	if !ok {
		b.End(ctx, runID)
		return b.store(ctx, runID, eventType, payload)
	}
	bl := b.lockOrOpen(runID)
	defer bl.mu.Unlock()
	if bl.eventType != eventType {
		// Stored at once: a tailing viewer sees an answer start without
		// waiting, and a reader told that a wait ended finds the text that
		// ended it.
		b.write(context.WithoutCancel(ctx), runID, bl)
		bl.eventType = eventType
		return b.store(ctx, runID, eventType, payload)
	}
	bl.text = append(bl.text, text...)
	if len(bl.text) >= MaxBytes {
		b.write(context.WithoutCancel(ctx), runID, bl)
	}
	return nil
}

// Flush stores what the run has waiting and keeps its block open.
func (b *Buffer) Flush(ctx context.Context, runID string) {
	if bl := b.lock(runID); bl != nil {
		defer bl.mu.Unlock()
		b.write(context.WithoutCancel(ctx), runID, bl)
	}
}

// End stores what the run has waiting and closes its block.
func (b *Buffer) End(ctx context.Context, runID string) {
	b.end(context.WithoutCancel(ctx), runID)
}

func (b *Buffer) end(ctx context.Context, runID string) {
	if bl := b.lock(runID); bl != nil {
		defer bl.mu.Unlock()
		b.write(ctx, runID, bl)
		b.close(runID, bl)
	}
}

// EndAll is End for every run, for a process about to exit: unlike End, its
// writes end with ctx.
func (b *Buffer) EndAll(ctx context.Context) {
	b.mu.Lock()
	ids := make([]string, 0, len(b.runs))
	for id := range b.runs {
		ids = append(ids, id)
	}
	b.mu.Unlock()
	for _, id := range ids {
		b.end(ctx, id)
	}
}

// lock returns the run's open block, locked, or nil.
func (b *Buffer) lock(runID string) *block {
	for {
		b.mu.Lock()
		bl := b.runs[runID]
		b.mu.Unlock()
		if bl == nil {
			return nil
		}
		bl.mu.Lock()
		if !bl.closed {
			return bl
		}
		bl.mu.Unlock()
	}
}

// lockOrOpen returns the run's open block, locked, opening one if needed.
func (b *Buffer) lockOrOpen(runID string) *block {
	for {
		if bl := b.lock(runID); bl != nil {
			return bl
		}
		b.mu.Lock()
		if b.runs[runID] != nil {
			b.mu.Unlock()
			continue
		}
		bl := &block{}
		bl.mu.Lock()
		// A timer and no goroutine: nothing outlives a run that just stops.
		bl.timer = time.AfterFunc(Window, func() {
			safego.Run(context.Background(), "event_deltas.flush", func() { b.tick(runID, bl) })
		})
		b.runs[runID] = bl
		b.mu.Unlock()
		return bl
	}
}

// tick ends a window: what waited is stored and another window starts. One in
// which nothing came closes the block, so an idle run holds nothing here.
func (b *Buffer) tick(runID string, bl *block) {
	bl.mu.Lock()
	defer bl.mu.Unlock()
	if bl.closed {
		return
	}
	if len(bl.text) == 0 {
		b.close(runID, bl)
		return
	}
	b.write(context.Background(), runID, bl)
	bl.timer.Reset(Window)
}

// write stores the block's waiting text; the caller holds bl.mu. Text whose
// write failed is dropped, as a single delta's always was: the write may have
// been committed, and storing it again would repeat it.
func (b *Buffer) write(ctx context.Context, runID string, bl *block) {
	if len(bl.text) == 0 {
		return
	}
	payload := append([]byte(deltaPrefix(bl.eventType)), bl.text...)
	payload = append(payload, deltaSuffix...)
	bl.text = bl.text[:0]
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if err := b.store(ctx, runID, bl.eventType, payload); err != nil {
		slog.ErrorContext(ctx, "store: AppendEvent failed", "run_id", runID, "type", bl.eventType, "bytes", len(payload), "err", err)
	}
}

// close removes the block; the caller holds bl.mu. Taking b.mu under it is
// safe: nothing waits for a block's mutex while holding b.mu.
func (b *Buffer) close(runID string, bl *block) {
	bl.closed = true
	bl.timer.Stop()
	b.mu.Lock()
	delete(b.runs, runID)
	b.mu.Unlock()
}

const deltaSuffix = `"}`

func deltaPrefix(eventType string) string { return `{"type":"` + eventType + `","text":"` }

// deltaText is the encoded text of a payload that holds a type and a text and
// nothing else. Joining the encoded form keeps every row's content exactly as
// each delta was encoded, with nothing decoded on the way.
func deltaText(eventType string, payload []byte) ([]byte, bool) {
	text, ok := bytes.CutPrefix(payload, []byte(deltaPrefix(eventType)))
	if !ok {
		return nil, false
	}
	if text, ok = bytes.CutSuffix(text, []byte(deltaSuffix)); !ok {
		return nil, false
	}
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++ // the escaped byte, which may be a quote
			if i == len(text) {
				return nil, false // the closing quote was itself escaped
			}
		case '"':
			return nil, false // the string ended early: another field follows
		}
	}
	return text, true
}
