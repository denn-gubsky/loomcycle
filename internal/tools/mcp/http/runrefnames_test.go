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
		// The default credential is the run's bearer under another name.
		"${run.credentials.default}": {"user_bearer"},
	} {
		if got := RunRefNames(in); !slices.Equal(got, want) {
			t.Errorf("RunRefNames(%q) = %v, want %v", in, got, want)
		}
	}
}

// ExpandRunFallbacks writes what the request builder sends for a run with no
// ${run.*} credential, so a reference whose name only a fallback supplies
// becomes visible.
func TestExpandRunFallbacks_WritesWhatTheBuilderSendsWithNoRunCredential(t *testing.T) {
	for in, want := range map[string]string{
		"Bearer $cred:${run.credentials.n:-github}": "Bearer $cred:github",
		"$oauth:${run.user_bearer:-slack}":          "$oauth:slack",
		"Bearer ${run.credentials.n}":               "Bearer ",
		"plain $cred:x":                             "plain $cred:x",
	} {
		if got := ExpandRunFallbacks(in); got != want {
			t.Errorf("ExpandRunFallbacks(%q) = %q, want %q", in, got, want)
		}
	}
}
