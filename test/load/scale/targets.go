package main

import (
	"context"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"
)

// targets are the replicas, and which of them answer. A load balancer would
// take a dead one out; here the harness does.
type targets struct {
	bases []string
	http  *http.Client
	wait  time.Duration // between two tries of a replica

	mu      sync.Mutex
	down    map[string]bool
	lastEnd map[string]time.Time // when it was last seen down
	outages []outage
}

type outage struct {
	Replica string    `json:"replica"`
	From    time.Time `json:"from"`
	To      time.Time `json:"to,omitzero"` // zero: it did not come back
}

func newTargets(bases []string) *targets {
	return &targets{bases: bases, http: &http.Client{Timeout: 2 * time.Second}, wait: 500 * time.Millisecond,
		down: map[string]bool{}, lastEnd: map[string]time.Time{}}
}

// pick returns a replica that answers, or any when none does.
func (t *targets) pick() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var up []string
	for _, b := range t.bases {
		if !t.down[b] {
			up = append(up, b)
		}
	}
	if len(up) == 0 {
		up = t.bases
	}
	return up[rand.IntN(len(up))]
}

// lost says whether a request that began at since failed because its replica
// went away. A replica that is stopping may answer a little longer, so it asks
// for two seconds.
func (t *targets) lost(ctx context.Context, base string, since time.Time) bool {
	for range 4 {
		t.mu.Lock()
		gone := t.down[base] || t.lastEnd[base].After(since)
		t.mu.Unlock()
		if gone {
			return true
		}
		if !t.answers(ctx, base) {
			if ctx.Err() != nil {
				return false
			}
			t.markDown(ctx, base)
			return true
		}
		select {
		case <-time.After(t.wait):
		case <-ctx.Done():
			return false
		}
	}
	return false
}

func (t *targets) answers(ctx context.Context, base string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
	if err != nil {
		return false
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// markDown takes a replica out until it answers again.
func (t *targets) markDown(ctx context.Context, base string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.down[base] {
		return
	}
	t.down[base] = true
	t.outages = append(t.outages, outage{Replica: base, From: time.Now().UTC()})
	n := len(t.outages) - 1
	go func() {
		for !t.answers(ctx, base) {
			select {
			case <-time.After(t.wait):
			case <-ctx.Done():
				return
			}
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		t.down[base] = false
		t.lastEnd[base] = time.Now()
		t.outages[n].To = time.Now().UTC()
	}()
}

func (t *targets) seen() []outage {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]outage(nil), t.outages...)
}
