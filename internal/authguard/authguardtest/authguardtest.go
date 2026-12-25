// Package authguardtest is an in-memory failure count for tests of the
// surfaces that use authguard.
package authguardtest

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authguard"
)

// Store counts failures by throttle key and never ends a window.
type Store struct {
	mu       sync.Mutex
	failures map[string]int
	until    map[string]time.Time
}

// New is a guard over an empty Store, keyed by the plain address.
func New() (*authguard.Guard, *Store) {
	s := &Store{failures: map[string]int{}, until: map[string]time.Time{}}
	return authguard.New(s, func(count, source string) string { return count + source }), s
}

// AuthThrottleGet implements authguard.Store.
func (s *Store) AuthThrottleGet(_ context.Context, key string, _ time.Time) (int, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failures[key], s.until[key], nil
}

// AuthThrottleRecordFailure implements authguard.Store.
func (s *Store) AuthThrottleRecordFailure(_ context.Context, key string, now time.Time, _ time.Duration, blockFor func(int) time.Duration) (int, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[key]++
	n := s.failures[key]
	if d := blockFor(n); d > 0 {
		s.until[key] = now.Add(d)
		return n, now.Add(d), nil
	}
	return n, time.Time{}, nil
}

// Failures is how many failures source has, over every count.
func (s *Store) Failures(source string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for k, n := range s.failures {
		if _, src, ok := strings.Cut(k, ":"); ok && src == source {
			total += n
		}
	}
	return total
}
