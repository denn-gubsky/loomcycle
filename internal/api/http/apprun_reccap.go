package http

import (
	"sort"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/providers"
)

const (
	// appRecordsPerMinute caps a binding's app_call records in its run's
	// transcript. The grant's rate already bounds calls, but at up to
	// MaxAppRatePerS (100/s) a busy program would add 6000 rows a minute to
	// a transcript a person reads. 120 keeps every call of a program that
	// averages 2 calls a second, and a burst of 120 whole. Past it a call is
	// not recorded alone but counted (appRecordCap), and the counts go into
	// one summary record, so a program cannot hide what it did by calling
	// fast. A write is also always in the audit stream.
	appRecordsPerMinute = 120
	// appUnrecordedKeys bounds the distinct (tool, op, outcome, code) a
	// window counts; the rest are counted under tool "other".
	appUnrecordedKeys = 32
)

// appRecordCap is a binding's record cap: the window's start and the
// records made in it, and the calls counted, not recorded, since the last
// summary.
type appRecordCap struct {
	mu         sync.Mutex
	start      time.Time
	n          int
	ended      bool
	unrecorded map[providers.AppCallCount]uint64
}

// admit reports whether a call may be recorded alone now. A call that may
// not is counted under key. capped false (the refusal that ends a binding,
// at most one per binding) is never refused. flush is a summary to emit
// first: the counts of a window that has closed, or, once the binding has
// ended, the count just made, so nothing counted is left behind.
func (c *appRecordCap) admit(now time.Time, capped bool, key providers.AppCallCount) (ok bool, flush []providers.AppCallCount) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.start) >= time.Minute {
		flush = c.drainLocked()
		c.start, c.n = now, 0
	}
	if !capped {
		return true, flush
	}
	if c.n < appRecordsPerMinute {
		c.n++
		return true, flush
	}
	if c.unrecorded == nil {
		c.unrecorded = map[providers.AppCallCount]uint64{}
	}
	if _, seen := c.unrecorded[key]; !seen && len(c.unrecorded) >= appUnrecordedKeys {
		key = providers.AppCallCount{Tool: "other"}
	}
	c.unrecorded[key]++
	if c.ended {
		flush = append(flush, c.drainLocked()...)
	}
	return false, flush
}

// close marks the binding ended and returns what it counted and has not yet
// summarised. A call still running counts into a summary of its own.
func (c *appRecordCap) close() []providers.AppCallCount {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	return c.drainLocked()
}

func (c *appRecordCap) drainLocked() []providers.AppCallCount {
	if len(c.unrecorded) == 0 {
		return nil
	}
	out := make([]providers.AppCallCount, 0, len(c.unrecorded))
	for k, n := range c.unrecorded {
		k.Count = n
		out = append(out, k)
	}
	c.unrecorded = nil
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Tool != b.Tool {
			return a.Tool < b.Tool
		}
		if a.Op != b.Op {
			return a.Op < b.Op
		}
		if a.Outcome != b.Outcome {
			return a.Outcome < b.Outcome
		}
		return a.Code < b.Code
	})
	return out
}

// emitUnrecorded sends the summary record of a binding's counted calls.
func (e *appLiveRun) emitUnrecorded(b *appBinding, counts []providers.AppCallCount) {
	if len(counts) == 0 {
		return
	}
	e.emit(providers.Event{Type: providers.EventAppCall, AppCall: &providers.AppCallInfo{
		WorkspaceID: b.key.WorkspaceID, Workspace: b.workspace, Binding: b.key.Gen,
		Outcome: providers.AppCallUnrecorded, Unrecorded: counts,
	}})
}
