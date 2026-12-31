package main

import (
	"math"
	"sync"
	"time"
)

// hist keeps durations in buckets 2% apart, from 10 µs up: a two-hour run
// measures tens of millions of gaps, too many to keep.
type hist struct {
	mu     sync.Mutex
	counts [1200]int64
	n      int64
	max    time.Duration
}

const histStep = 1.02

func (h *hist) add(d time.Duration) {
	d = max(d, 0)
	i := 0
	if us := float64(d.Microseconds()) / 10; us > 1 {
		i = min(int(math.Ceil(math.Log(us)/math.Log(histStep))), len(h.counts)-1)
	}
	h.mu.Lock()
	h.counts[i]++
	h.n++
	h.max = max(h.max, d)
	h.mu.Unlock()
}

// quantile returns the upper edge of the bucket holding quantile q, so it reads
// at most 2% high. 0 with nothing measured.
func (h *hist) quantile(q float64) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.n == 0 {
		return 0
	}
	want := max(int64(math.Ceil(q*float64(h.n))), 1)
	var seen int64
	for i, c := range h.counts {
		if seen += c; seen >= want {
			return min(time.Duration(10*math.Pow(histStep, float64(i))*float64(time.Microsecond)), h.max)
		}
	}
	return h.max
}

type summary struct {
	N   int64   `json:"n"`
	P50 float64 `json:"p50_ms"`
	P95 float64 `json:"p95_ms"`
	P99 float64 `json:"p99_ms"`
	Max float64 `json:"max_ms"`
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func (h *hist) summary() summary {
	s := summary{P50: ms(h.quantile(.5)), P95: ms(h.quantile(.95)), P99: ms(h.quantile(.99))}
	h.mu.Lock()
	defer h.mu.Unlock()
	s.N, s.Max = h.n, ms(h.max)
	return s
}
