package auth

import (
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// Every name the runtime records as its own publisher or user starts with
// "_", so a caller-chosen subject with that prefix is refused; one with an
// underscore anywhere else is ordinary.
func TestIsReservedSubject_ReservesEveryLeadingUnderscore(t *testing.T) {
	for _, s := range []string{"_system", "_admin", "_operator", "_team", "_x",
		wsspec.PublisherApp, wsspec.PersonPublisher("alice"), wsspec.ComponentPublisher("alice")} {
		if !IsReservedSubject(s) {
			t.Errorf("IsReservedSubject(%q) = false, want reserved", s)
		}
	}
	for _, s := range []string{"alice", "a_b", "tok-ci", "metrics-x", ""} {
		if IsReservedSubject(s) {
			t.Errorf("IsReservedSubject(%q) = true, want ordinary", s)
		}
	}
}
