package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

// A live token minted before subjects starting with "_" were refused is
// named once at boot, by def id and subject, so the operator can replace it,
// and so is a live user whose id starts with "_". A retired token, a disabled
// user and ordinary names are not named, and the line carries
// neither the token nor its hash.
func TestWarnReservedSubjects_NamesEachLiveReservedTokenAndUser(t *testing.T) {
	ctx := context.Background()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "store.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	seed := func(defID, name, subject string, retired bool) string {
		t.Helper()
		hash := auth.HashToken("", "lct_"+name)
		row := store.OperatorTokenDefRow{DefID: defID, Name: name, TenantID: "acme", Subject: subject,
			TokenHash: hash, AllowedScopes: []string{"runs:create"}}
		if retired {
			row.RetiredAt = time.Now().Add(-time.Hour)
		}
		if _, err := st.OperatorTokenDefCreate(ctx, row); err != nil {
			t.Fatal(err)
		}
		return hash
	}
	liveHash := seed("def_00000000000000a1", "sys", "_system", false)
	for _, u := range []store.UserRow{
		{TenantID: "acme", Subject: "_old", AccessMode: "tenant", Status: "active"},
		{TenantID: "acme", Subject: "_gone", AccessMode: "tenant", Status: "disabled"},
		{TenantID: "acme", Subject: "carol", AccessMode: "tenant", Status: "active"},
	} {
		if err := st.UserCreate(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	seed("def_00000000000000a2", "old", "_admin", true)
	seed("def_00000000000000a3", "alice", "alice", false)

	var buf bytes.Buffer
	warnReservedSubjects(ctx, st, slog.New(slog.NewJSONHandler(&buf, nil)))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("log = %q, want one warning for the token and one for the user", buf.String())
	}
	var rec, user map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &user); err != nil {
		t.Fatal(err)
	}
	if rec["level"] != "WARN" || rec["def_id"] != "def_00000000000000a1" || rec["subject"] != "_system" {
		t.Errorf("token warning = %v, want WARN naming def_00000000000000a1 and subject _system", rec)
	}
	if user["level"] != "WARN" || user["tenant"] != "acme" || user["subject"] != "_old" {
		t.Errorf("user warning = %v, want WARN naming acme/_old", user)
	}
	if strings.Contains(lines[0], liveHash) || strings.Contains(lines[0], "lct_sys") {
		t.Errorf("warning carries the token or its hash: %s", lines[0])
	}
}
