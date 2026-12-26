package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A cursor no read handed out is the caller's mistake: 400 with its own code on
// every operation that takes one, never a 500 (RFC JC, L11).
func TestChannelCursor_MalformedIsABadRequest(t *testing.T) {
	srv, _, cleanup := channelCRUDFixture(t)
	defer cleanup()
	mux := srv.Mux()
	// A bare message id is what a caller most easily mistakes for a cursor.
	const bad = "msg_18c0a1b2c3d4e5f600112233"
	for _, base := range []string{"/v1/_channels/team-updates/", "/v1/users/alice/channels/inbox/"} {
		for _, c := range []struct{ method, path, body string }{
			{"GET", "peek?from_cursor=" + bad, ""},
			{"POST", "subscribe", `{"from_cursor":"` + bad + `"}`},
			{"POST", "ack", `{"cursor":"` + bad + `"}`},
		} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, authedRequest(c.method, base+c.path, strings.NewReader(c.body)))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "channel_cursor_invalid") {
				t.Errorf("%s %s = %d %s, want 400 channel_cursor_invalid", c.method, base+c.path, rec.Code, rec.Body)
			}
		}
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, authedRequest("POST", "/v1/_channels/_await", strings.NewReader(`{"channels":["team-updates"],"scope":"global","from_cursor":"`+bad+`"}`)))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "channel_cursor_invalid") {
		t.Errorf("await = %d %s, want 400 channel_cursor_invalid", rec.Code, rec.Body)
	}
}

// A publish to a user the tenant has no record of is stored and says so; one to
// a known user, to the caller itself or to no user says nothing (RFC JC, L12).
func TestChannelPublish_SaysWhenTheUserIsUnknown(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy-secret")
	bus := channels.NewBus()
	s.SetSystemPublisher(&channels.StorePublisher{Store: st, Bus: bus, Scheduler: channels.NewScheduler(bus, 100)})
	seedToken(t, st, "tok-ops", "acme", "ops", []string{auth.ScopeTenant}, time.Time{})
	seedToken(t, st, "tok-globex", "globex", "gops", []string{auth.ScopeTenant}, time.Time{})
	if err := st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: "bob", AccessMode: "tenant", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	mux := s.Mux()
	do := func(token, path, body string, into any) {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		if rec.Code/100 != 2 {
			t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
		}
		if err := json.Unmarshal(rec.Body.Bytes(), into); err != nil {
			t.Fatal(err)
		}
	}
	var ignored map[string]any
	for _, tok := range []string{"tok-ops", "tok-globex"} {
		do(tok, "/v1/_channels", `{"name":"journal","scope":"user","max_messages":50}`, &ignored)
	}
	do("tok-ops", "/v1/_channels", `{"name":"news","scope":"tenant","max_messages":50}`, &ignored)

	check := func(what string, known *bool, unknown bool) {
		t.Helper()
		if (known != nil) != unknown || (known != nil && *known) {
			t.Errorf("%s: subject_known = %v, want unknown reported = %v", what, known, unknown)
		}
	}
	for _, c := range []struct {
		what, token, path string
		unknown           bool
	}{
		{"nobody", "tok-ops", "/v1/users/nobody/channels/journal/publish", true},
		{"a user of the tenant", "tok-ops", "/v1/users/bob/channels/journal/publish", false},
		{"another tenant's user", "tok-globex", "/v1/users/bob/channels/journal/publish", true},
		{"the caller itself", "tok-ops", "/v1/users/ops/channels/journal/publish", false},
	} {
		var out connector.ChannelPublishResult
		do(c.token, c.path, `{"payload":{"n":1}}`, &out)
		if out.MsgID == "" {
			t.Errorf("%s: no msg_id, want the message stored", c.what)
		}
		check(c.what, out.SubjectKnown, c.unknown)
	}
	for user, unknown := range map[string]bool{"nobody": true, "bob": false} {
		var out connector.ChannelBroadcastResult
		do("tok-ops", "/v1/_channels/_broadcast", `{"channels":["journal"],"scope":"user","scope_id":"`+user+`","payload":{"n":1}}`, &out)
		if out.Published != 1 {
			t.Errorf("broadcast to %s published %d, want 1", user, out.Published)
		}
		check("broadcast to "+user, out.SubjectKnown, unknown)
	}
	var out connector.ChannelBroadcastResult
	do("tok-ops", "/v1/_channels/_broadcast", `{"channels":["news"],"scope":"tenant","payload":{"n":1}}`, &out)
	check("a tenant channel, addressed to no user", out.SubjectKnown, false)
}
