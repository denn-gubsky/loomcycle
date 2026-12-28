package codejs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/dlclark/regexp2"
)

// goja looks at an interrupt between JavaScript instructions only. One long call
// into native code (a regular expression that backtracks, JSON.stringify of a
// very deep value) runs on after the budget ends or the run is cancelled, and
// Go cannot stop the goroutine it runs on. So the body runs on its own
// goroutine, and whoever waits for it stops waiting a moment after the
// interrupt.
const (
	// abandonGrace is how long an interrupted body may take to stop before
	// nobody waits for it any more.
	abandonGrace = 2 * time.Second

	// maxStretch bounds the JavaScript between two tool calls. It holds however
	// large the run's budget is, for the sake of matchTimeout. A turn replays the
	// stretches before the new one, and each has this long again.
	maxStretch = 5 * time.Minute

	// matchTimeout ends a match of goja's backtracking regular-expression
	// engine, so an abandoned one frees its core. goja reports a match that
	// timed out as "no match", which a body would act on, so it must end only
	// after the turn was interrupted and abandoned: later than maxStretch.
	matchTimeout = maxStretch + abandonGrace + 3*time.Second

	// maxAbandoned is how many abandoned bodies may run before the process
	// starts no more. Each holds a core, some for good, and only a restart ends
	// those. It is half of the 8 runs a server admits at once by default: a few
	// honest slow patterns do not stop code bodies, and hostile ones cannot take
	// core after core. Bodies already running when it is reached may add to it.
	maxAbandoned = 4
)

// The engine reads its default when goja compiles a pattern, and goja offers no
// way to set it for one runtime. Nothing else in the process uses the engine.
func init() { regexp2.DefaultMatchTimeout = matchTimeout }

// ErrAbandoned: the body was interrupted and did not stop.
var ErrAbandoned = errors.New("the body did not stop when it was interrupted")

// ErrTooManyAbandoned: the body was not started.
var ErrTooManyAbandoned = fmt.Errorf("%d code bodies did not stop when their time was up and still run; "+
	"the server runs no other until one ends or it restarts", maxAbandoned)

// processBodies counts the abandoned bodies of the whole process. It is global
// on purpose, like internal/safego's panic counter: the cores they hold are the
// process's, and the providers and the hook runner that abandon them share no
// other handle.
var processBodies Abandoner

// ProcessBodies is the Abandoner every body of the process runs under.
func ProcessBodies() *Abandoner { return &processBodies }

// Abandoner runs JavaScript that may not stop when interrupted. The zero value
// is ready to use.
type Abandoner struct {
	running atomic.Int64 // abandoned bodies that have not ended
}

// Run calls body, which uses one goja runtime, on its own goroutine and waits
// for it. interrupted must be closed once that runtime has been interrupted.
// When body does not end within abandonGrace after that, Run returns
// ErrAbandoned and body keeps its goroutine, a processor core and its memory
// until the native call it is in returns: the caller must not touch anything
// body writes. A panic in body is returned as an error. While maxAbandoned
// abandoned bodies run, Run does not call body and returns ErrTooManyAbandoned.
func (a *Abandoner) Run(ctx context.Context, what string, interrupted <-chan struct{}, body func()) error {
	if a.running.Load() >= maxAbandoned {
		return ErrTooManyAbandoned
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if p := recover(); p != nil {
				slog.ErrorContext(ctx, "code-js body panicked; recovered",
					"body", what, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
				err = fmt.Errorf("the JavaScript engine panicked: %v", p)
			}
			done <- err
		}()
		body()
	}()

	select {
	case err := <-done:
		return err
	case <-interrupted:
	}
	grace := time.NewTimer(abandonGrace)
	defer grace.Stop()
	select {
	case err := <-done:
		return err
	case <-grace.C:
	}
	slog.WarnContext(ctx, "code-js body did not stop when interrupted; it uses a processor core until its native call ends",
		"body", what, "abandoned_running", a.running.Add(1))
	go func() {
		<-done
		slog.InfoContext(ctx, "abandoned code-js body ended",
			"body", what, "after", time.Since(start).Round(time.Millisecond), "abandoned_running", a.running.Add(-1))
	}()
	return ErrAbandoned
}

// Abandoned is how many abandoned bodies are still running.
func (a *Abandoner) Abandoned() int64 { return a.running.Load() }
