package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// answer checks one streamed answer of the mock's (internal/providers/mock/
// stream.go): deltas "<index>:<microseconds>;", numbered from 0. From them it
// tells what the server added to the model's own time.
type answer struct {
	sent     time.Time // the request left
	rest     string    // a delta cut by a frame's edge
	next     int
	modelAt  time.Duration // the model's clock at the last delta, from delta 0
	firstAt  time.Time
	lastAt   time.Time
	added    time.Duration // added to the time to first token, wait for a slot included
	disorder []string
}

// feed takes one frame's text, received at now, and calls gap with what was
// added between each two deltas.
func (a *answer) feed(text string, now time.Time, gap func(time.Duration)) {
	parts := strings.Split(a.rest+text, ";")
	a.rest = parts[len(parts)-1]
	for _, p := range parts[:len(parts)-1] {
		num, mark, ok := strings.Cut(p, ":")
		i, err1 := strconv.Atoi(num)
		us, err2 := strconv.ParseInt(mark, 10, 64)
		if !ok || err1 != nil || err2 != nil {
			a.disorder = append(a.disorder, fmt.Sprintf("unreadable delta %q", p))
			continue
		}
		if i != a.next {
			a.disorder = append(a.disorder, fmt.Sprintf("delta %d where %d was due", i, a.next))
		}
		at := time.Duration(us) * time.Microsecond
		if i == 0 {
			a.firstAt, a.added, a.modelAt = now, now.Sub(a.sent)-at, 0
		} else {
			if !a.lastAt.IsZero() && i == a.next {
				gap(now.Sub(a.lastAt) - (at - a.modelAt))
			}
			a.modelAt = at
		}
		a.next, a.lastAt = i+1, now
	}
}

// finish returns what is wrong with an answer that should hold want deltas.
func (a *answer) finish(want int) []string {
	out := a.disorder
	if a.next != want {
		out = append(out, fmt.Sprintf("ended after delta %d of %d", a.next, want))
	}
	if a.rest != "" {
		out = append(out, fmt.Sprintf("text left over: %q", a.rest))
	}
	return out
}
