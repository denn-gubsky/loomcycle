package deltabuf

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type event struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

func enc(typ, text string) []byte {
	b, err := json.Marshal(event{Type: typ, Text: text})
	if err != nil {
		panic(err)
	}
	return b
}

type recorder struct {
	mu   sync.Mutex
	rows []event
	err  error
}

func (r *recorder) append(ctx context.Context, _, typ string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var ev event
	if err := json.Unmarshal(payload, &ev); err != nil {
		return err
	}
	if ev.Type != typ {
		return fmt.Errorf("row type %q, payload type %q", typ, ev.Type)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.rows = append(r.rows, ev)
	return nil
}

func (r *recorder) got() []event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]event(nil), r.rows...)
}

func (b *Buffer) open() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.runs)
}

func want(t *testing.T, r *recorder, rows ...event) {
	t.Helper()
	if got := r.got(); fmt.Sprintf("%q", got) != fmt.Sprintf("%q", rows) {
		t.Fatalf("stored rows = %q\nwant %q", got, rows)
	}
}

func TestBuffer_StoresTheFirstDeltaAtOnceAndJoinsTheRestOfTheWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		b := New(r.append)
		for _, s := range []string{"a", "b", "c"} {
			if err := b.Append(t.Context(), "r", "text", enc("text", s)); err != nil {
				t.Fatal(err)
			}
		}
		want(t, r, event{"text", "a"})
		time.Sleep(Window)
		synctest.Wait()
		want(t, r, event{"text", "a"}, event{"text", "bc"})
	})
}

func TestBuffer_KeepsOrderAcrossKindsAndEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		b := New(r.append)
		ctx := t.Context()
		for _, d := range []event{{"thinking", "1"}, {"thinking", "2"}, {"text", "3"}, {"text", "4"}, {"text", "5"}} {
			_ = b.Append(ctx, "r", d.Type, enc(d.Type, d.Text))
		}
		b.End(ctx, "r")
		want(t, r, event{"thinking", "1"}, event{"thinking", "2"}, event{"text", "3"}, event{"text", "45"})
		// A new block after the event End made way for starts at once again.
		_ = b.Append(ctx, "r", "text", enc("text", "6"))
		if got := r.got(); got[len(got)-1] != (event{"text", "6"}) {
			t.Fatalf("last row = %q, want the new block's first delta", got[len(got)-1])
		}
	})
}

func TestBuffer_AnIdleRunHoldsNothing(t *testing.T) {
	// synctest fails the test if a goroutine is left when the bubble ends.
	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		b := New(r.append)
		_ = b.Append(t.Context(), "r", "text", enc("text", "a"))
		_ = b.Append(t.Context(), "r", "text", enc("text", "b"))
		time.Sleep(2 * Window)
		synctest.Wait()
		if n := b.open(); n != 0 {
			t.Fatalf("%d runs still held after an idle window", n)
		}
		want(t, r, event{"text", "a"}, event{"text", "b"})
	})
}

func TestBuffer_ACancelledRunKeepsItsWaitingText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		b := New(r.append)
		ctx, cancel := context.WithCancel(t.Context())
		_ = b.Append(ctx, "r", "text", enc("text", "a"))
		_ = b.Append(ctx, "r", "text", enc("text", "b"))
		cancel()
		b.End(ctx, "r")
		want(t, r, event{"text", "a"}, event{"text", "b"})
	})
}

func TestBuffer_WritesWithoutWaitingOnceFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		b := New(r.append)
		_ = b.Append(t.Context(), "r", "text", enc("text", "a"))
		big := strings.Repeat("x", MaxBytes)
		_ = b.Append(t.Context(), "r", "text", enc("text", big))
		want(t, r, event{"text", "a"}, event{"text", big})
		b.EndAll(t.Context())
		if n := b.open(); n != 0 {
			t.Fatalf("%d runs still held after EndAll", n)
		}
	})
}

func TestBuffer_FlushKeepsTheBlockOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		b := New(r.append)
		for _, s := range []string{"a", "b"} {
			_ = b.Append(t.Context(), "r", "text", enc("text", s))
		}
		b.Flush(t.Context(), "r")
		_ = b.Append(t.Context(), "r", "text", enc("text", "c"))
		want(t, r, event{"text", "a"}, event{"text", "b"})
		b.End(t.Context(), "r")
		want(t, r, event{"text", "a"}, event{"text", "b"}, event{"text", "c"})
	})
}

func TestBuffer_ReturnsTheFirstDeltasError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		boom := errors.New("boom")
		b := New((&recorder{err: boom}).append)
		if err := b.Append(t.Context(), "r", "text", enc("text", "a")); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want the store's", err)
		}
		b.End(t.Context(), "r")
	})
}

// The stored text is each delta as it was encoded, whatever it holds.
func TestBuffer_ContentIsExactlyTheDeltasJoined(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		b := New(r.append)
		deltas := []string{"start ", `say "hi"`, `\`, `"}`, "<a&b>", "\n\t\u2028", "日本", "\xe6\x97", "{\"text\":\"x\"}", `end\\`}
		var whole strings.Builder
		for i, d := range deltas {
			var alone event
			_ = json.Unmarshal(enc("text", d), &alone) // as one row would have read back
			whole.WriteString(alone.Text)
			_ = b.Append(t.Context(), "r", "text", enc("text", d))
			if i%4 == 3 {
				time.Sleep(Window)
				synctest.Wait()
			}
		}
		b.End(t.Context(), "r")
		var got strings.Builder
		for _, ev := range r.got() {
			got.WriteString(ev.Text)
		}
		if got.String() != whole.String() {
			t.Fatalf("stored %q\nwant %q", got.String(), whole.String())
		}
	})
}

func TestDeltaText_RefusesAnythingButATypeAndAText(t *testing.T) {
	for _, p := range []string{
		`{"type":"text"}`,
		`{"type":"text","text":"a","trace_id":"t"}`,
		`{"type":"thinking","text":"a"}`,
		`{"type":"text","text":"a\"}`,
		`{"retained":false}`,
	} {
		if got, ok := deltaText("text", []byte(p)); ok {
			t.Errorf("%s: taken as the delta %q", p, got)
		}
	}
}

// A 10-second answer at 50 deltas a second.
func TestBuffer_AStreamedAnswerCostsAboutOneWriteAWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		b := New(r.append)
		const deltas = 500
		for range deltas {
			_ = b.Append(t.Context(), "r", "text", enc("text", "word "))
			time.Sleep(20 * time.Millisecond)
		}
		b.End(t.Context(), "r")
		rows := r.got()
		t.Logf("%d deltas stored in %d rows", deltas, len(rows))
		if limit := deltas*20/int(Window/time.Millisecond) + 2; len(rows) > limit {
			t.Errorf("%d deltas took %d writes, want at most %d", deltas, len(rows), limit)
		}
	})
}

func TestBuffer_ConcurrentRunsAndFlushesLoseNothing(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{}
	b := New(func(_ context.Context, runID, _ string, payload []byte) error {
		var ev event
		if err := json.Unmarshal(payload, &ev); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		got[runID] += ev.Text
		return nil
	})
	const n = 500
	var wg sync.WaitGroup
	for r := range 8 {
		id := fmt.Sprint("r", r)
		wg.Go(func() {
			for i := range n {
				_ = b.Append(context.Background(), id, "text", enc("text", fmt.Sprintf("%d,", i)))
				if i%50 == 49 {
					b.End(context.Background(), id)
				}
			}
		})
		wg.Go(func() {
			for range n {
				b.Flush(context.Background(), id)
			}
		})
	}
	wg.Wait()
	b.EndAll(context.Background())
	var all strings.Builder
	for i := range n {
		fmt.Fprintf(&all, "%d,", i)
	}
	mu.Lock()
	defer mu.Unlock()
	for r := range 8 {
		if id := fmt.Sprint("r", r); got[id] != all.String() {
			t.Errorf("%s: stored text differs from what was streamed (%d of %d bytes)", id, len(got[id]), all.Len())
		}
	}
}

// stalled is a store whose joined writes hang until their context ends.
func stalled(ctx context.Context, _, _ string, payload []byte) error {
	if string(payload) == string(enc("text", "first")) {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

// A caller with a deadline gets its time back from a write that hangs,
// whether it makes that write or waits behind it.
func TestBuffer_AStalledWriteDoesNotHoldACallerPastItsDeadline(t *testing.T) {
	const limit = 5 * time.Second
	for name, call := range map[string]func(*Buffer, context.Context){
		"End":    func(b *Buffer, ctx context.Context) { b.End(ctx, "r") },
		"EndAll": func(b *Buffer, ctx context.Context) { b.EndAll(ctx) },
	} {
		for _, behind := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/behind=%v", name, behind), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					b := New(stalled)
					_ = b.Append(t.Context(), "r", "text", enc("text", "first"))
					_ = b.Append(t.Context(), "r", "text", enc("text", "second"))
					if behind {
						time.Sleep(Window) // the timer's write now hangs
						synctest.Wait()
					}
					ctx, cancel := context.WithTimeout(t.Context(), limit)
					defer cancel()
					start := time.Now()
					call(b, ctx)
					if took := time.Since(start); took != limit {
						t.Errorf("returned after %v, want %v", took, limit)
					}
					time.Sleep(writeTimeout + 2*Window)
					synctest.Wait()
					if n := b.open(); n != 0 {
						t.Errorf("%d runs still held", n)
					}
				})
			})
		}
	}
}

func TestBuffer_ATimedOutRunKeepsItsWaitingText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		b := New(r.append)
		ctx, cancel := context.WithTimeout(t.Context(), Window/2)
		defer cancel()
		_ = b.Append(ctx, "r", "text", enc("text", "a"))
		_ = b.Append(ctx, "r", "text", enc("text", "b"))
		time.Sleep(Window / 2)
		b.End(ctx, "r")
		want(t, r, event{"text", "a"}, event{"text", "b"})
	})
}

// A read must not cost the run its transcript: a reader about to run out of
// time leaves a slow store's write to finish, and does not wait behind one.
func TestBuffer_AReaderOutOfTimeLosesNoText(t *testing.T) {
	const slowWrite = 3 * time.Second // more than minWrite
	for _, behind := range []bool{false, true} {
		t.Run(fmt.Sprintf("behind=%v", behind), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &recorder{}
				var slow atomic.Bool
				b := New(func(ctx context.Context, runID, typ string, payload []byte) error {
					if slow.Load() {
						select {
						case <-time.After(slowWrite):
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return r.append(ctx, runID, typ, payload)
				})
				_ = b.Append(t.Context(), "r", "text", enc("text", "a"))
				_ = b.Append(t.Context(), "r", "text", enc("text", "b"))
				slow.Store(true)
				if behind {
					time.Sleep(Window) // the timer's write is now in progress
					synctest.Wait()
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
				defer cancel()
				start := time.Now()
				b.Flush(ctx, "r")
				if took := time.Since(start); behind && took != time.Millisecond {
					t.Errorf("waited %v behind a write, want the reader's own 1ms", took)
				}
				b.End(t.Context(), "r")
				want(t, r, event{"text", "a"}, event{"text", "b"})
			})
		})
	}
}

// The store waits up to a minute for a database that is away. What a run
// streams meanwhile waits behind that write and is stored after it.
func TestBuffer_KeepsWhatIsStreamedWhileTheStoreWaitsForItsDatabase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &recorder{}
		n := 0
		b := New(func(ctx context.Context, runID, typ string, payload []byte) error {
			if n++; n == 2 {
				select {
				case <-time.After(time.Minute):
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return r.append(ctx, runID, typ, payload)
		})
		_ = b.Append(t.Context(), "r", "text", enc("text", "a"))
		_ = b.Append(t.Context(), "r", "text", enc("text", "b"))
		time.Sleep(Window) // the timer's write now waits
		synctest.Wait()
		if err := b.Append(t.Context(), "r", "text", enc("text", "c")); err != nil {
			t.Error(err)
		}
		b.End(t.Context(), "r")
		want(t, r, event{"text", "a"}, event{"text", "b"}, event{"text", "c"})
	})
}
