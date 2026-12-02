package http

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// A single-operator server that did not open the store-backed audit stream
// at boot refuses the mint that would make it multi-principal, naming the
// fix, and writes nothing (review 2026-11-29 A-4/B-4, ruling R8). A server
// whose stream is open mints the same token.
func TestMintUserToken_RefusedWhenItWouldNeedTheAuditStream(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy") // the legacy token is the one principal
	s.SetAuditStreamRunning(false)
	seedUser(t, st, "acme", "alice", "tenant", "active")
	code, body, row := rawMint(t, s, st, `{}`)
	msg, _ := body["message"].(string)
	if msg == "" {
		msg, _ = body["error"].(string)
	}
	if code != http.StatusConflict || !strings.Contains(msg, "LOOMCYCLE_SECRET_KEY") {
		t.Fatalf("mint without the stream = %d %v, want 409 naming LOOMCYCLE_SECRET_KEY", code, body)
	}
	if row.DefID != "" {
		t.Fatalf("a refused mint stored a token: %+v", row)
	}
	names, err := st.OperatorTokenDefListNames(context.Background())
	if err != nil || len(names) != 0 {
		t.Fatalf("a refused mint left token names %v (%v)", names, err)
	}

	s.SetAuditStreamRunning(true)
	if code, body, _ := rawMint(t, s, st, `{}`); code != http.StatusCreated {
		t.Fatalf("mint with the stream open = %d %v, want 201", code, body)
	}
}
