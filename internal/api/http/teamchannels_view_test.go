package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamspec"
)

// get calls one of the team-channel routes as `as`, through the mux so the
// path is matched as a client's would be.
func (h *channelHarness) get(as func(context.Context) context.Context, path string) (int, map[string]any) {
	h.t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r = r.WithContext(as(authz.WithMode(r.Context(), authz.ModeCompat)))
	rr := httptest.NewRecorder()
	switch {
	case strings.HasSuffix(strings.SplitN(path, "?", 2)[0], "/peek"):
		parts := strings.Split(strings.SplitN(path, "?", 2)[0], "/")
		r.SetPathValue("team", parts[3])
		r.SetPathValue("name", parts[5])
		h.srv.handleTeamChannelPeek(rr, r)
	default:
		r.SetPathValue("team", strings.Split(strings.SplitN(path, "?", 2)[0], "/")[3])
		h.srv.handleTeamChannels(rr, r)
	}
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if out == nil {
		out = map[string]any{"raw": rr.Body.String()}
	}
	return rr.Code, out
}

func acmeAdmin(ctx context.Context) context.Context {
	return auth.WithPrincipal(ctx, auth.Principal{TenantID: "acme", Subject: "root", Scopes: []string{auth.ScopeAdmin}})
}

func otherTenant(ctx context.Context) context.Context {
	return auth.WithPrincipal(ctx, auth.Principal{TenantID: "globex", Subject: "alice", Scopes: []string{auth.ScopeTenant}})
}

func channelNamed(t *testing.T, out map[string]any, name string) map[string]any {
	t.Helper()
	list, _ := out["channels"].([]any)
	for _, c := range list {
		if m, _ := c.(map[string]any); m["name"] == name {
			return m
		}
	}
	t.Fatalf("no channel %q in %v", name, out)
	return nil
}

// The gap's acceptance, end to end: after a walk publishes to the team's own
// channel, its operator can read the message — twice, since a peek moves no
// cursor — and the counts show it.
func TestTeamChannels_AnOperatorReadsWhatAWalkPublished(t *testing.T) {
	h := newChannelHarness(t, nil)
	h.seed("tdf_intake_1", "intake", intakeTeam(`{"scope":"user","max_messages":50}`))
	h.walk(acmeUser("alice"), "intake", "the first note")

	for i := 0; i < 2; i++ {
		code, out := h.get(acmeUser("alice"), "/v1/_teamdef/intake/channels/events/peek")
		msgs, _ := out["messages"].([]any)
		if code != http.StatusOK || len(msgs) != 1 {
			t.Fatalf("peek %d: HTTP %d %v, want the one message", i+1, code, out)
		}
		if raw, _ := json.Marshal(msgs[0]); !strings.Contains(string(raw), "the first note") {
			t.Errorf("peek %d: message = %s, want what the walk published", i+1, raw)
		}
		if out["scope"] != "user" || out["declared_in"] != "active" || out["name"] != "events" || out["team"] != "intake" {
			t.Errorf("peek %d: %v, want the channel named by team and local name, scope user, declared_in active", i+1, out)
		}
	}

	code, out := h.get(acmeUser("alice"), "/v1/_teamdef/intake/channels")
	if code != http.StatusOK {
		t.Fatalf("list: HTTP %d %v", code, out)
	}
	ch := channelNamed(t, out, "events")
	if ch["message_count"] != float64(1) || ch["scope"] != "user" || ch["max_messages"] != float64(50) ||
		ch["declared_in"] != "active" || ch["def_id"] != "tdf_intake_1" {
		t.Errorf("listed channel = %v, want its definition and one message", ch)
	}
	// The stored name is the runtime's own; a caller is never shown it.
	if raw, _ := json.Marshal(out); strings.Contains(string(raw), teamspec.ChannelPrefix) {
		t.Errorf("the list shows the stored name: %s", raw)
	}
}

// A held message is counted and not listed, as on any channel.
func TestTeamChannels_AHeldMessageIsCountedNotListed(t *testing.T) {
	h := newChannelHarness(t, nil)
	h.seed("tdf_held_1", "held", intakeTeam(`{"scope":"tenant","hold":true}`))
	h.walk(acmeUser("alice"), "held", "x")

	_, out := h.get(acmeUser("alice"), "/v1/_teamdef/held/channels")
	ch := channelNamed(t, out, "events")
	if ch["hold"] != true || ch["held_count"] != float64(1) || ch["message_count"] != float64(1) {
		t.Errorf("listed channel = %v, want hold with one held message", ch)
	}
	code, peek := h.get(acmeUser("alice"), "/v1/_teamdef/held/channels/events/peek")
	if msgs, _ := peek["messages"].([]any); code != http.StatusOK || len(msgs) != 0 {
		t.Errorf("peek of a held channel: HTTP %d %v, want no messages", code, peek)
	}
}

// Who may read, and what each refusal says.
func TestTeamChannels_AreReadOnlyByTheTeamsOwnTenant(t *testing.T) {
	h := newChannelHarness(t, nil)
	h.seed("tdf_intake_1", "intake", intakeTeam(`{"scope":"user"}`))
	h.walk(acmeUser("alice"), "intake", "alice's note")

	for name, tc := range map[string]struct {
		as       func(context.Context) context.Context
		path     string
		code     int
		wantCode string
	}{
		"another tenant, the list":                    {otherTenant, "/v1/_teamdef/intake/channels", 404, "team_not_found"},
		"another tenant, a peek":                      {otherTenant, "/v1/_teamdef/intake/channels/events/peek", 404, "team_not_found"},
		"another tenant naming this one":              {otherTenant, "/v1/_teamdef/intake/channels?tenant=acme", 404, "team_not_found"},
		"a team that does not exist":                  {acmeUser("alice"), "/v1/_teamdef/nosuch/channels", 404, "team_not_found"},
		"a channel the team does not declare":         {acmeUser("alice"), "/v1/_teamdef/intake/channels/nosuch/peek", 404, "team_channel_not_declared"},
		"another user's keyspace, as a tenant member": {acmeUser("bob"), "/v1/_teamdef/intake/channels/events/peek?user_id=alice", 404, "team_channel_not_declared"},
		"a malformed cursor":                          {acmeUser("alice"), "/v1/_teamdef/intake/channels/events/peek?from_cursor=msg_1", 400, "channel_cursor_invalid"},
		"a malformed user id":                         {acmeAdmin, "/v1/_teamdef/intake/channels/events/peek?user_id=a%20b", 400, "user_id_required"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := h.get(tc.as, tc.path)
			if code != tc.code || out["code"] != tc.wantCode {
				t.Errorf("HTTP %d %v, want %d %s", code, out, tc.code, tc.wantCode)
			}
			if raw, _ := json.Marshal(out); strings.Contains(string(raw), "alice's note") {
				t.Errorf("a refused read returned the message: %s", raw)
			}
		})
	}

	// "not declared in operator yaml" is the wrong answer for a team's own
	// channel; the refusal names the team and the channel.
	_, out := h.get(acmeUser("alice"), "/v1/_teamdef/intake/channels/nosuch/peek")
	if msg, _ := out["error"].(string); msg != `team "intake" declares no channel of its own named "nosuch"` {
		t.Errorf("refusal = %q", msg)
	}
	// Another user's keyspace is refused in the very same words: the route
	// must not tell a caller which of the two it was.
	_, other := h.get(acmeUser("bob"), "/v1/_teamdef/intake/channels/events/peek?user_id=alice")
	if msg, _ := other["error"].(string); msg != `team "intake" declares no channel of its own named "events"` {
		t.Errorf("refusal for another user's keyspace = %q", msg)
	}

	// Bob reads his own keyspace, which is empty: the channel is one per user.
	code, bob := h.get(acmeUser("bob"), "/v1/_teamdef/intake/channels/events/peek")
	if msgs, _ := bob["messages"].([]any); code != http.StatusOK || len(msgs) != 0 {
		t.Errorf("bob's own peek: HTTP %d %v, want his own empty keyspace", code, bob)
	}
	// An admin may read a named user's.
	code, adm := h.get(acmeAdmin, "/v1/_teamdef/intake/channels/events/peek?user_id=alice")
	if msgs, _ := adm["messages"].([]any); code != http.StatusOK || len(msgs) != 1 {
		t.Errorf("an admin's peek of alice's keyspace: HTTP %d %v, want her message", code, adm)
	}
	// With no caller identity and no user named, a user-scoped channel cannot
	// be read: there is nobody's keyspace to read.
	code, open := h.get(func(c context.Context) context.Context { return c }, "/v1/_teamdef/intake/channels/events/peek?tenant=acme")
	if code != http.StatusBadRequest || open["code"] != "user_id_required" {
		t.Errorf("an open-mode peek with no user: HTTP %d %v, want 400 user_id_required", code, open)
	}
}

// The reserved name stays unaddressable through the channel surfaces: the new
// routes are the only way in, and they never take it.
func TestTeamChannels_TheStoredNameStaysUnaddressable(t *testing.T) {
	h := newChannelHarness(t, nil)
	h.seed("tdf_intake_1", "intake", intakeTeam(`{"scope":"tenant"}`))
	h.walk(acmeUser("alice"), "intake", "x")
	ctx := acmeUser("alice")(authz.WithMode(context.Background(), authz.ModeCompat))
	for _, name := range []string{"_team/intake/events", "./events"} {
		_, err := h.srv.PeekChannel(ctx, connector.ChannelPeekRequest{Channel: name, Scope: "tenant"})
		if !errors.Is(err, connector.ErrChannelNotDeclared) {
			t.Errorf("PeekChannel(%q) = %v, want it still not declared", name, err)
		}
	}
	// And the local name is a map key, not a path: nothing but a declared
	// name is ever turned into a stored one.
	for _, local := range []string{"../intake/events", "_team/intake/events", "events/../events", ""} {
		_, err := h.srv.PeekTeamChannel(ctx, connector.TeamChannelPeekRequest{Team: "intake", Name: local})
		if !errors.Is(err, connector.ErrTeamChannelNotDeclared) {
			t.Errorf("PeekTeamChannel(name %q) = %v, want not declared", local, err)
		}
	}
}

// A channel's messages belong to the team, not to a version. One that only an
// older or a retired version declares is still listed and readable, and says
// which kind of version speaks for it.
func TestTeamChannels_DeclaredInSaysWhichVersionSpeaksForAChannel(t *testing.T) {
	h := newChannelHarness(t, nil)
	sc := h.seed("tdf_v1", "evolving", intakeTeam(`{"scope":"tenant","max_messages":5}`))
	h.walk(acmeUser("alice"), "evolving", "from v1")
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)

	// v2, active, declares a different channel and drops `events`.
	v2 := `{"entry":"form","local":{"channels":{"later":{"scope":"tenant"}}},
	  "states":[{"state":"form","handler":{"kind":"input","publish":{"channel":"./later"}}},{"state":"done","handler":{"kind":"terminal"}}],
	  "transitions":[{"from":"form","to":"done","on":"success"}]}`
	row, err := h.st.TeamDefCreate(ctx, store.TeamDefRow{DefID: "tdf_v2", Name: "evolving", Version: 2, TenantID: "acme", ParentDefID: sc.DefID, Definition: json.RawMessage(v2)})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.TeamDefSetActive(ctx, "acme", "evolving", row.DefID, "a_test", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}

	_, out := h.get(acmeUser("alice"), "/v1/_teamdef/evolving/channels")
	if ch := channelNamed(t, out, "later"); ch["declared_in"] != "active" || ch["def_id"] != "tdf_v2" {
		t.Errorf("later = %v, want declared by the active version", ch)
	}
	if ch := channelNamed(t, out, "events"); ch["declared_in"] != "inactive" || ch["def_id"] != "tdf_v1" || ch["message_count"] != float64(1) {
		t.Errorf("events = %v, want declared by the inactive v1, with its message", ch)
	}

	if err := h.st.TeamDefSetRetired(ctx, "tdf_v1", true); err != nil {
		t.Fatal(err)
	}
	_, out = h.get(acmeUser("alice"), "/v1/_teamdef/evolving/channels")
	if ch := channelNamed(t, out, "events"); ch["declared_in"] != "retired" {
		t.Errorf("events = %v, want declared_in retired", ch)
	}
	code, peek := h.get(acmeUser("alice"), "/v1/_teamdef/evolving/channels/events/peek")
	if msgs, _ := peek["messages"].([]any); code != http.StatusOK || len(msgs) != 1 || peek["declared_in"] != "retired" {
		t.Errorf("peek of a channel only a retired version declares: HTTP %d %v, want its message", code, peek)
	}
}

// A team with no channels of its own has an empty list, not an error.
func TestTeamChannels_ATeamWithNoneListsNone(t *testing.T) {
	h := newChannelHarness(t, nil)
	h.seed("tdf_plain_1", "plain", `{"entry":"a","states":[{"state":"a","handler":{"kind":"agent","agent":"reviewer"}},{"state":"done","handler":{"kind":"terminal"}}],"transitions":[{"from":"a","to":"done","on":"success"}]}`)
	code, out := h.get(acmeUser("alice"), "/v1/_teamdef/plain/channels")
	if list, isList := out["channels"].([]any); code != http.StatusOK || !isList || len(list) != 0 {
		t.Errorf("HTTP %d %v, want an empty channels list", code, out)
	}
}

// The routes are gated like the team itself, and are GETs: there is no write.
func TestTeamChannels_RoutesAreGatedLikeTheTeam(t *testing.T) {
	for _, path := range []string{"/v1/_teamdef/intake/channels", "/v1/_teamdef/intake/channels/events/peek"} {
		if got := requiredScopeFor(http.MethodGet, path); got != auth.ScopeTenant {
			t.Errorf("requiredScopeFor(GET %s) = %q, want %q", path, got, auth.ScopeTenant)
		}
	}
	// A path that only resembles one stays where it was.
	for _, path := range []string{"/v1/_teamdef/channels", "/v1/_teamdef/intake/channelsx", "/v1/_teamdef/intake/other"} {
		if isTeamChannelsPath(path) {
			t.Errorf("%s is treated as a team-channel route", path)
		}
	}
}

// A member's token reaches the team's routes whatever it was granted, and is
// held here to the scope a channel read needs: one granted only runs:read
// must not read a team's messages through the team when the channel routes
// refuse it.
func TestTeamChannels_AMemberNeedsTheChannelReadScope(t *testing.T) {
	h := newChannelHarness(t, nil)
	h.seed("tdf_intake_1", "intake", intakeTeam(`{"scope":"tenant"}`))
	h.walk(acmeUser("alice"), "intake", "note")
	memberWith := func(scopes ...string) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return auth.WithPrincipal(ctx, auth.Principal{TenantID: "acme", Subject: "bob", Scopes: scopes})
		}
	}
	for _, path := range []string{"/v1/_teamdef/intake/channels", "/v1/_teamdef/intake/channels/events/peek"} {
		for name, scopes := range map[string][]string{
			"runs:read only":       {auth.ScopeRunsRead},
			"channel:publish only": {auth.ScopeChannelPublish},
			"no scope at all":      nil,
		} {
			if code, out := h.get(memberWith(scopes...), path); code != http.StatusForbidden || out["code"] != "insufficient_scope" || out["required_scope"] != auth.ScopeChannelRead {
				t.Errorf("%s with %s: HTTP %d %v, want 403 insufficient_scope naming %s", path, name, code, out, auth.ScopeChannelRead)
			}
		}
		if code, out := h.get(memberWith(auth.ScopeChannelRead), path); code != http.StatusOK {
			t.Errorf("%s with channel:read: HTTP %d %v, want 200", path, code, out)
		}
		// No principal is no authentication configured: the operator.
		if code, out := h.get(func(ctx context.Context) context.Context { return ctx }, path+"?tenant=acme"); code != http.StatusOK {
			t.Errorf("%s with no authentication configured: HTTP %d %v, want 200", path, code, out)
		}
	}
}

// release calls POST /v1/_teamdef/{team}/channels/{name}/release as `as`.
func (h *channelHarness) release(as func(context.Context) context.Context, team, name, body string) (int, map[string]any) {
	h.t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/v1/_teamdef/"+team+"/channels/"+name+"/release", strings.NewReader(body))
	r = r.WithContext(as(authz.WithMode(r.Context(), authz.ModeCompat)))
	r.SetPathValue("team", team)
	r.SetPathValue("name", name)
	rr := httptest.NewRecorder()
	h.srv.handleTeamChannelRelease(rr, r)
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	if out == nil {
		out = map[string]any{"raw": rr.Body.String()}
	}
	return rr.Code, out
}

// The other half of a hold: what a team wrote to its own held channel stays
// held until its operator releases it, one message at a time, oldest first.
// Without this a team whose only writers are its states, a schedule or a
// webhook held everything it wrote for good.
func TestTeamChannels_AnOperatorReleasesWhatATeamHeld(t *testing.T) {
	h := newChannelHarness(t, nil)
	h.seed("tdf_held_1", "held", intakeTeam(`{"scope":"tenant","hold":true}`))
	for _, note := range []string{"first", "second", "third"} {
		h.walk(acmeUser("alice"), "held", note)
	}
	if got := h.stored("_team/held/events", store.MemoryScopeTenant, ""); len(got) != 0 {
		t.Fatalf("held messages were delivered before any release: %+v", got)
	}

	// An empty body releases one: the oldest.
	code, out := h.release(acmeUser("alice"), "held", "events", "")
	if ids, _ := out["released"].([]any); code != http.StatusOK || len(ids) != 1 || out["released_count"] != float64(1) || out["still_held"] != float64(2) {
		t.Fatalf("release one: HTTP %d %v, want one released and two still held", code, out)
	}
	if out["team"] != "held" || out["name"] != "events" {
		t.Errorf("release answer = %v, want it to name the team and the local name", out)
	}
	_, peek := h.get(acmeUser("alice"), "/v1/_teamdef/held/channels/events/peek")
	msgs, _ := peek["messages"].([]any)
	if raw, _ := json.Marshal(msgs); len(msgs) != 1 || !strings.Contains(string(raw), "first") {
		t.Errorf("after one release the channel delivers %s, want the first message only", raw)
	}
	_, list := h.get(acmeUser("alice"), "/v1/_teamdef/held/channels")
	if ch := channelNamed(t, list, "events"); ch["held_count"] != float64(2) || ch["message_count"] != float64(3) {
		t.Errorf("counts after one release = %v, want 2 held of 3", ch)
	}

	// A count releases that many; asking for more than is held releases the rest.
	code, out = h.release(acmeUser("alice"), "held", "events", `{"count":5}`)
	if code != http.StatusOK || out["released_count"] != float64(2) || out["still_held"] != float64(0) {
		t.Fatalf("release the rest: HTTP %d %v", code, out)
	}
	if got := h.stored("_team/held/events", store.MemoryScopeTenant, ""); len(got) != 3 {
		t.Errorf("%d message(s) delivered, want all three", len(got))
	}

	// With nothing held, a release is a no-op that says so; `released` is a list.
	code, out = h.release(acmeUser("alice"), "held", "events", "")
	if ids, isList := out["released"].([]any); code != http.StatusOK || !isList || len(ids) != 0 || out["released_count"] != float64(0) {
		t.Errorf("release with nothing held: HTTP %d %v, want an empty list and zero", code, out)
	}
}

// A release is bound by the same tenant and user rules as the reads, and by
// the cap every release has. A refused one delivers nothing.
func TestTeamChannels_AReleaseIsConfinedLikeTheReads(t *testing.T) {
	h := newChannelHarness(t, nil)
	h.seed("tdf_held_1", "held", intakeTeam(`{"scope":"user","hold":true}`))
	h.walk(acmeUser("alice"), "held", "alice's note")

	for name, tc := range map[string]struct {
		as       func(context.Context) context.Context
		team     string
		channel  string
		body     string
		code     int
		wantCode string
	}{
		"another tenant":                    {otherTenant, "held", "events", "", 404, "team_not_found"},
		"a team that does not exist":        {acmeUser("alice"), "nosuch", "events", "", 404, "team_not_found"},
		"a channel the team does not have":  {acmeUser("alice"), "held", "nosuch", "", 404, "team_channel_not_declared"},
		"another user's keyspace":           {acmeUser("bob"), "held", "events", `{"user_id":"alice"}`, 404, "team_channel_not_declared"},
		"a negative count":                  {acmeUser("alice"), "held", "events", `{"count":-1}`, 400, "invalid_request"},
		"a count over the cap":              {acmeUser("alice"), "held", "events", `{"count":1001}`, 400, "invalid_request"},
		"a key the body does not have":      {acmeUser("alice"), "held", "events", `{"cnt":2}`, 400, "invalid_body"},
		"a body that is not JSON":           {acmeUser("alice"), "held", "events", `{`, 400, "invalid_body"},
		"the stored name as the local name": {acmeUser("alice"), "held", "_team/held/events", "", 404, "team_channel_not_declared"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out := h.release(tc.as, tc.team, tc.channel, tc.body)
			if code != tc.code || out["code"] != tc.wantCode {
				t.Errorf("HTTP %d %v, want %d %s", code, out, tc.code, tc.wantCode)
			}
		})
	}
	if got := h.stored("_team/held/events", store.MemoryScopeUser, "alice"); len(got) != 0 {
		t.Fatalf("a refused release delivered %d message(s)", len(got))
	}

	// Bob's own keyspace has nothing held: his release is a no-op, and
	// alice's message stays held.
	code, out := h.release(acmeUser("bob"), "held", "events", "")
	if code != http.StatusOK || out["released_count"] != float64(0) {
		t.Errorf("bob releasing his own keyspace: HTTP %d %v", code, out)
	}
	// Alice releases her own; an admin could have named her.
	code, out = h.release(acmeUser("alice"), "held", "events", "")
	if code != http.StatusOK || out["released_count"] != float64(1) {
		t.Errorf("alice releasing her own: HTTP %d %v", code, out)
	}
	if got := h.stored("_team/held/events", store.MemoryScopeUser, "alice"); len(got) != 1 {
		t.Errorf("alice's message was not delivered: %d", len(got))
	}
}

// Releasing does not depend on the channel still declaring hold: a team whose
// active version no longer holds can still have messages held from before,
// and refusing would strand them.
func TestTeamChannels_AReleaseWorksAfterTheTeamStoppedHolding(t *testing.T) {
	h := newChannelHarness(t, nil)
	sc := h.seed("tdf_v1", "relaxed", intakeTeam(`{"scope":"tenant","hold":true}`))
	h.walk(acmeUser("alice"), "relaxed", "held under v1")
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	row, err := h.st.TeamDefCreate(ctx, store.TeamDefRow{DefID: "tdf_v2", Name: "relaxed", Version: 2, TenantID: "acme", ParentDefID: sc.DefID,
		Definition: json.RawMessage(intakeTeam(`{"scope":"tenant"}`))})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.st.TeamDefSetActive(ctx, "acme", "relaxed", row.DefID, "a_test", store.TeamDefPromoter{}); err != nil {
		t.Fatal(err)
	}
	_, list := h.get(acmeUser("alice"), "/v1/_teamdef/relaxed/channels")
	if ch := channelNamed(t, list, "events"); ch["hold"] == true || ch["held_count"] != float64(1) {
		t.Fatalf("events = %v, want the active definition (no hold) with one message still held", ch)
	}
	code, out := h.release(acmeUser("alice"), "relaxed", "events", "")
	if code != http.StatusOK || out["released_count"] != float64(1) || out["still_held"] != float64(0) {
		t.Errorf("release: HTTP %d %v, want the old held message delivered", code, out)
	}
}

func TestTeamChannels_TheReleaseRouteIsGatedLikeTheTeam(t *testing.T) {
	if got := requiredScopeFor(http.MethodPost, "/v1/_teamdef/intake/channels/events/release"); got != auth.ScopeTenant {
		t.Errorf("requiredScopeFor(POST …/release) = %q, want %q", got, auth.ScopeTenant)
	}
}

// A reader blocked on the channel is woken by a release, as by a publish:
// without the wake it would sit out its whole wait beside a delivered message.
func TestTeamChannels_AReleaseWakesAWaitingReader(t *testing.T) {
	h := newChannelHarness(t, nil)
	h.seed("tdf_held_1", "held", intakeTeam(`{"scope":"tenant","hold":true}`))
	h.walk(acmeUser("alice"), "held", "note")
	bus := channels.NewBus()
	h.srv.SetChannelBus(bus)
	waker := bus.Register("_team/held/events")
	defer bus.Unregister("_team/held/events", waker)

	if code, out := h.release(acmeUser("alice"), "held", "events", ""); code != http.StatusOK || out["released_count"] != float64(1) {
		t.Fatalf("release: HTTP %d %v", code, out)
	}
	select {
	case <-waker:
	case <-time.After(2 * time.Second):
		t.Fatal("the release delivered a message and woke no reader")
	}
}

// Releasing is a channel write: a member needs the scope a publish needs, and
// the read scope does not stand in for it. A refused release delivers nothing.
func TestTeamChannels_AMemberNeedsTheChannelPublishScopeToRelease(t *testing.T) {
	h := newChannelHarness(t, nil)
	h.seed("tdf_held_1", "held", intakeTeam(`{"scope":"tenant","hold":true}`))
	h.walk(acmeUser("alice"), "held", "note")
	memberWith := func(scopes ...string) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return auth.WithPrincipal(ctx, auth.Principal{TenantID: "acme", Subject: "bob", Scopes: scopes})
		}
	}
	for name, scopes := range map[string][]string{
		"channel:read only": {auth.ScopeChannelRead},
		"runs:create only":  {auth.ScopeRunsCreate},
		"no scope at all":   nil,
	} {
		if code, out := h.release(memberWith(scopes...), "held", "events", ""); code != http.StatusForbidden || out["code"] != "insufficient_scope" || out["required_scope"] != auth.ScopeChannelPublish {
			t.Errorf("%s: HTTP %d %v, want 403 insufficient_scope naming %s", name, code, out, auth.ScopeChannelPublish)
		}
	}
	if got := h.stored("_team/held/events", store.MemoryScopeTenant, ""); len(got) != 0 {
		t.Fatalf("a refused release delivered %d message(s)", len(got))
	}
	if code, out := h.release(memberWith(auth.ScopeChannelPublish), "held", "events", ""); code != http.StatusOK || out["released_count"] != float64(1) {
		t.Errorf("channel:publish: HTTP %d %v, want the message released", code, out)
	}
}
