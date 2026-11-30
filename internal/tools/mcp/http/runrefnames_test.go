package http

import (
	"slices"
	"testing"
)

// RunRefNames names exactly the ${run.*} credentials the request builder
// substitutes, fallback forms included, and nothing else.
func TestRunRefNames_NamesTheRunCredentialsAHeaderSends(t *testing.T) {
	for in, want := range map[string][]string{
		"Bearer ${run.user_bearer}":                      {"user_bearer"},
		"${run.user_bearer:-x}":                          {"user_bearer"},
		"${run.credentials.jobs} ${run.credentials.a-b}": {"credentials.jobs", "credentials.a-b"},
		"${run.credentials.jobs:-fallback}":              {"credentials.jobs"},
		"${run.root_run_id} $cred:x plain":               nil,
	} {
		if got := RunRefNames(in); !slices.Equal(got, want) {
			t.Errorf("RunRefNames(%q) = %v, want %v", in, got, want)
		}
	}
}
