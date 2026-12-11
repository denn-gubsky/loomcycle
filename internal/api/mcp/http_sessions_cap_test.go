package mcp

import (
	"fmt"
	"testing"
	"time"
)

// TestHTTPSessionStore_CapsSessionsPerOwnerEvictingTheOldestIdle pins A-9:
// one owner (a principal, or a source address in open mode) holds at most
// maxHTTPSessionsPerOwner sessions; the next initialize evicts that owner's
// least recently used one and leaves other owners' sessions alone.
func TestHTTPSessionStore_CapsSessionsPerOwnerEvictingTheOldestIdle(t *testing.T) {
	store := NewHTTPSessionStore(time.Hour)
	bob := store.Create("bob", NewSession())
	var alice []string
	for i := 0; i < maxHTTPSessionsPerOwner; i++ {
		alice = append(alice, store.Create("alice", NewSession()))
	}
	// Touch the first so the second is the least recently used.
	if _, ok := store.Get(alice[0]); !ok {
		t.Fatal("alice's first session is missing before the cap")
	}
	store.Create("alice", NewSession())
	if _, ok := store.Get(alice[1]); ok {
		t.Error("the least recently used session of the owner was kept past the cap")
	}
	if _, ok := store.Get(alice[0]); !ok {
		t.Error("a recently used session was evicted instead of the idle one")
	}
	if _, ok := store.Get(bob); !ok {
		t.Error("another owner's session was evicted")
	}
	if got, want := store.Len(), maxHTTPSessionsPerOwner+1; got != want {
		t.Errorf("Len = %d, want %d", got, want)
	}
}

// TestHTTPSessionStore_CapsSessionsInAll: past maxHTTPSessions in all, the
// least recently used session of any owner goes.
func TestHTTPSessionStore_CapsSessionsInAll(t *testing.T) {
	store := NewHTTPSessionStore(time.Hour)
	first := store.Create("owner-0", NewSession())
	for i := 1; i < maxHTTPSessions; i++ {
		store.Create(fmt.Sprintf("owner-%d", i), NewSession())
	}
	store.Create("one-more", NewSession())
	if got := store.Len(); got != maxHTTPSessions {
		t.Errorf("Len = %d, want %d", got, maxHTTPSessions)
	}
	if _, ok := store.Get(first); ok {
		t.Error("the least recently used session survived the total cap")
	}
}
