// Package deltabuf joins the consecutive text (or thinking) deltas a run
// streams into fewer stored events.
//
// A model answer arrives as hundreds of deltas and each used to be a row, a
// commit and a database round trip. The buffer stores the first delta of a
// block at once and joins what follows, writing it every Window or MaxBytes.
// The rows of a run, concatenated, are what they were one delta at a time, in
// the same order, as long as its owner calls End before it stores any other
// event of the run and before the run's row changes state.
//
// One exception: End gives up when its caller's deadline passes while an
// earlier write of the run still hangs. The caller's own row may then land
// ahead of the text that waited, which the block's timer stores once the
// hanging write ends. A reader following the run by seq gets that text late,
// under a later seq; it is not skipped, unless that row was the run's end and
// the reader stopped there.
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
	// writeTimeout bounds one joined write, the wait for one in progress
	// included. The store waits up to a minute for a database that is away, so
	// this is longer: a delta that gave up on the lock first would be lost.
	writeTimeout = 90 * time.Second
	// minWrite is what a write gets of a caller's deadline that is closer, or
	// past: a run that timed out keeps the text it had streamed.
	minWrite = time.Second
)

// bounded is ctx for a joined write: it does not end when ctx is cancelled (a
// cancelled run keeps the text it had streamed), and it keeps ctx's deadline,
// so a stalled write does not hold a caller past its own time.
func bounded(ctx context.Context) (context.Context, context.CancelFunc) {
	end := time.Now().Add(writeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(end) {
		end = d
		if least := time.Now().Add(minWrite); end.Before(least) {
			end = least
		}
	}
	return context.WithDeadline(context.WithoutCancel(ctx), end)
}

// AppendFunc stores one event.
type AppendFunc func(ctx context.Context, runID, eventType string, payload []byte) error

// Buffer holds the open delta block of every run streaming one. It is safe
// for concurrent use.
type Buffer struct {
	store AppendFunc

	mu   sync.Mutex
	runs map[string]*block
}

// block is a run's open block. Its lock is held across the write, so nothing
// of the run is stored through the Buffer out of order.
type block struct {
	held      chan struct{} // the lock: full while held, so a wait for it can end
	closed    bool          // no longer in Buffer.runs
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
	wctx, cancel := bounded(ctx)
	defer cancel()
	bl, err := b.lockOrOpen(wctx, runID)
	if err != nil {
		return err
	}
	defer bl.unlock()
	if bl.eventType != eventType {
		// Stored at once: a tailing viewer sees an answer start without
		// waiting, and a reader told that a wait ended finds the text that
		// ended it.
		b.write(wctx, runID, bl)
		bl.eventType = eventType
		return b.store(ctx, runID, eventType, payload)
	}
	bl.text = append(bl.text, text...)
	if len(bl.text) >= MaxBytes {
		b.write(wctx, runID, bl)
	}
	return nil
}

// Flush stores what the run has waiting and keeps its block open. It is for a
// reader, whose time bounds only the wait for a write in progress: the write
// itself has its own, because one cut short would cost the run its text.
func (b *Buffer) Flush(ctx context.Context, runID string) {
	bl, err := b.lock(ctx, runID)
	if bl == nil || err != nil {
		return // nothing waits, or the reader's time ended: the timer stores it
	}
	defer bl.unlock()
	wctx, cancel := bounded(context.WithoutCancel(ctx))
	defer cancel()
	b.write(wctx, runID, bl)
}

// End stores what the run has waiting and closes its block.
func (b *Buffer) End(ctx context.Context, runID string) {
	ctx, cancel := bounded(ctx)
	defer cancel()
	b.end(ctx, runID)
}

func (b *Buffer) end(ctx context.Context, runID string) {
	bl, err := b.lock(ctx, runID)
	if err != nil {
		// The write in progress goes on; what waits behind it stays with the
		// block's timer.
		slog.WarnContext(ctx, "event deltas: gave up waiting for a run's write in progress", "run_id", runID, "err", err)
		return
	}
	if bl == nil {
		return
	}
	defer bl.unlock()
	b.write(ctx, runID, bl)
	b.close(runID, bl)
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
		if ctx.Err() != nil {
			slog.WarnContext(ctx, "event deltas: no time left to store every run's last text", "err", ctx.Err())
			return
		}
		b.end(ctx, id)
	}
}

// lock returns the run's open block, locked, or nil if it has none. The error
// is ctx's, when it ended first.
func (b *Buffer) lock(ctx context.Context, runID string) (*block, error) {
	for {
		b.mu.Lock()
		bl := b.runs[runID]
		b.mu.Unlock()
		if bl == nil {
			return nil, nil
		}
		select {
		case bl.held <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if !bl.closed {
			return bl, nil
		}
		bl.unlock()
	}
}

func (bl *block) unlock() { <-bl.held }

// lockOrOpen returns the run's open block, locked, opening one if needed.
func (b *Buffer) lockOrOpen(ctx context.Context, runID string) (*block, error) {
	for {
		if bl, err := b.lock(ctx, runID); bl != nil || err != nil {
			return bl, err
		}
		b.mu.Lock()
		if b.runs[runID] != nil {
			b.mu.Unlock()
			continue
		}
		bl := &block{held: make(chan struct{}, 1)}
		bl.held <- struct{}{}
		// A timer and no goroutine: nothing outlives a run that just stops.
		bl.timer = time.AfterFunc(Window, func() {
			safego.Run(context.Background(), "event_deltas.flush", func() { b.tick(runID, bl) })
		})
		b.runs[runID] = bl
		b.mu.Unlock()
		return bl, nil
	}
}

// tick ends a window: what waited is stored and another window starts. One in
// which nothing came closes the block, so an idle run holds nothing here.
func (b *Buffer) tick(runID string, bl *block) {
	// Waits as long as the holder does: giving up would leave the block with
	// no timer. A holder's write is bounded as far as the store honours its
	// context.
	bl.held <- struct{}{}
	defer bl.unlock()
	if bl.closed {
		return
	}
	if len(bl.text) == 0 {
		b.close(runID, bl)
		return
	}
	ctx, cancel := bounded(context.Background())
	defer cancel()
	b.write(ctx, runID, bl)
	bl.timer.Reset(Window)
}

// write stores the block's waiting text; the caller holds the block and bounds
// ctx. Waiting out a database that is away is the store's part. Text whose write
// failed all the same is dropped, as a single delta's always was. Kept here for
// another try it could be stored twice, as a write that timed out may have
// been committed, or behind the event it came before; either changes the
// conversation a continuation is rebuilt from, where a gap is logged.
func (b *Buffer) write(ctx context.Context, runID string, bl *block) {
	if len(bl.text) == 0 {
		return
	}
	payload := append([]byte(deltaPrefix(bl.eventType)), bl.text...)
	payload = append(payload, deltaSuffix...)
	bl.text = bl.text[:0]
	if err := b.store(ctx, runID, bl.eventType, payload); err != nil {
		slog.ErrorContext(ctx, "store: AppendEvent failed", "run_id", runID, "type", bl.eventType, "bytes", len(payload), "err", err)
	}
}

// close removes the block; the caller holds it. Taking b.mu then is safe:
// nothing waits for a block while holding b.mu.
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
