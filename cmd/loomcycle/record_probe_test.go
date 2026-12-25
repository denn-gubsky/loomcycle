package main

import (
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/resolve"
)

// Only a refusal of the operator's key leaves the provider to runs with a key
// of their own. The texts are what the drivers' ListModels returns.
func TestRecordProbe_TellsARefusedKeyFromAnOutage(t *testing.T) {
	for _, tc := range []struct {
		err  string
		want bool
	}{
		{"openai /v1/models: status 401 ({\"error\":{\"code\":\"invalid_api_key\"}})", true},
		{"gemini /models 400: {\"error\":{\"status\":\"INVALID_ARGUMENT\",\"details\":[{\"reason\":\"API_KEY_INVALID\"}]}}", true},
		{"openai /v1/models: status 503 (overloaded)", false},
		{"openai /v1/models: dial tcp: connection refused", false},
	} {
		r := resolve.NewResolver([]string{"p"}, nil)
		recordProbe(r, "p", nil, errors.New(tc.err))
		if got := r.OwnKeyDecides("p"); got != tc.want {
			t.Errorf("%s: left to own keys = %v, want %v", tc.err, got, tc.want)
		}
		if r.Snapshot()["p"].Reachable {
			t.Errorf("%s: shown as reachable", tc.err)
		}
		recordProbe(r, "p", []string{"m"}, nil)
		if r.OwnKeyDecides("p") || !r.Snapshot()["p"].Reachable {
			t.Errorf("%s: a later successful probe did not clear it", tc.err)
		}
	}
}
