package http

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func TestAuthzEvaluation_SaysWhenTheSubjectIsNoUser(t *testing.T) {
	_, ts, st := aclMgmtServer(t, authz.ModeCompat)
	if err := st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: "bob", AccessMode: "tenant", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	const q = `"action":{"name":"invoke"},"resource":{"type":"tool","id":"Read"}`
	for _, tc := range []struct {
		name, path, body string
		unknown          bool
	}{
		{"a user", "evaluation", `{"subject":{"id":"bob"},` + q + `}`, false},
		{"no user", "evaluation", `{"subject":{"id":"nobody"},` + q + `}`, true},
		{"a batch about no user", "evaluations", `{"subject":{"id":"nobody"},"evaluations":[{` + q + `}]}`, true},
		{"explain about no user", "explain", `{"subject":{"id":"nobody"},` + q + `}`, true},
		{"the caller", "evaluation", `{` + q + `}`, false},
	} {
		code, body := bearerCall(t, ts, operatorBearer, "POST", "/v1/_authz/"+tc.path, tc.body)
		if code != 200 || strings.Contains(body, `"subject_known":false`) != tc.unknown {
			t.Errorf("%s: %d %s, want subject_known false: %v", tc.name, code, body, tc.unknown)
		}
	}
}
