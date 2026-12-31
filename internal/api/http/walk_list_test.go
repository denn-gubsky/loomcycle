package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

type walksPage struct {
	Walks      []agentResponse `json:"walks"`
	NextCursor string          `json:"next_cursor"`
}

// listWalksAs issues GET /v1/walks through the mux as the principal on ctx.
func listWalksAs(t *testing.T, mux http.Handler, ctx context.Context, q url.Values) (int, walksPage, string) {
	t.Helper()
	req := newLocalRequest(http.MethodGet, "/v1/walks?"+q.Encode(), nil)
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var page walksPage
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode: %v: %s", err, rec.Body)
		}
	}
	return rec.Code, page, rec.Body.String()
}

func walkIDs(p walksPage) []string {
	ids := []string{}
	for _, w := range p.Walks {
		ids = append(ids, w.RunID)
	}
	slices.Sort(ids)
	return ids
}

func sorted(ids ...string) []string { slices.Sort(ids); return ids }

// A label given to op=run is on the walk's run, on its member and on the run
// that member starts, and finds the walk; the row says how the walk ended and
// leaves its text out.
func TestListWalks_ALabelReachesEveryRunOfTheWalkAndFindsIt(t *testing.T) {
	h := newStampHarness(t)
	seedTenantTeam(t, h.st, "acme", "deep", `{"entry":"d","states":[`+
		`{"state":"d","handler":{"kind":"agent","agent":"delegator"}},{"state":"done","handler":{"kind":"terminal"}}],`+
		`"transitions":[{"from":"d","to":"done","on":"success"}]}`)
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"deep","input":"go","labels":{"project":"p-17","plan.item":"7"}}`)
	h.postTeamDef(alicePrincipal, `{"op":"run","name":"deep","input":"go"}`) // no labels

	runs, _, err := h.st.ListRunsByWalk(context.Background(), "acme", walkID, 100, "")
	if err != nil || len(runs) != 3 {
		t.Fatalf("the walk has %d runs (%v), want its own, the member and the member's sub-agent", len(runs), err)
	}
	for _, r := range runs {
		if r.ParentContext == nil || r.ParentContext.Labels["project"] != "p-17" || r.ParentContext.Labels["plan.item"] != "7" {
			t.Errorf("run %s (%s) carries %+v, want the walk's labels", r.ID, r.AgentID, r.ParentContext)
		}
	}

	mux := h.srv.Mux()
	op := principalCtx("acme", "op", auth.ScopeTenant)
	code, page, body := listWalksAs(t, mux, op, url.Values{"label": {"project:p-17", "plan.item:7"}, "team": {"deep"}, "status": {"completed"}})
	if code != http.StatusOK || !slices.Equal(walkIDs(page), []string{walkID}) || page.NextCursor != "" {
		t.Fatalf("GET /v1/walks = %d %s, want the labelled walk alone", code, body)
	}
	if w := page.Walks[0]; w.Team != "deep" || w.Terminal != "done" || w.ParentContext.Labels["project"] != "p-17" {
		t.Errorf("row = %+v, want team deep, terminal done and the labels", w)
	}
	if strings.Contains(body, "final_text") {
		t.Errorf("the listing carries the walk's text: %s", body)
	}
	if _, page, _ := listWalksAs(t, mux, op, nil); len(page.Walks) != 2 {
		t.Errorf("without a filter %d walks are listed, want both", len(page.Walks))
	}
	res, err := h.srv.ListWalks(op, connector.WalkFilter{Labels: map[string]string{"project": "p-17"}})
	if err != nil || len(res.Runs) != 1 || res.Runs[0].RunID != walkID || res.Runs[0].Team != "deep" || res.Runs[0].Terminal != "done" {
		t.Errorf("connector ListWalks = %+v, %v; want the same walk", res, err)
	}
}

// Who sees a walk is the single-run read's rule, whatever its labels say.
func TestListWalks_ShowsOnlyWalksTheCallerMayRead(t *testing.T) {
	srv, mux := runReadServer(t)
	open := func(tenant, user string) string {
		t.Helper()
		ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{UserID: user, TenantID: tenant, AgentID: "caller"})
		_, id, finish, err := srv.openTeamWalkRun(ctx, builtin.WalkRunSpec{Name: "dev", Detach: true, Labels: map[string]string{"project": "p"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { finish(builtin.WalkEnd{Terminal: "done"}) })
		return id
	}
	alice, bob, evil, shared := open("acme", "alice"), open("acme", "bob"), open("evil", "alice"), open("", "alice")

	restricted := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "acme", Subject: "alice",
		Scopes: []string{auth.ScopeRunsRead}, Restrictions: auth.Restrictions{Agents: []string{"writer"}}})
	for _, tc := range []struct {
		name   string
		ctx    context.Context
		tenant string
		want   []string
	}{
		{"tenant_operator", principalCtx("acme", "op", auth.ScopeTenant), "", sorted(alice, bob)},
		{"tenant_operator_cannot_name_another", principalCtx("acme", "op", auth.ScopeTenant), "evil", sorted(alice, bob)},
		{"member", principalCtx("acme", "alice", auth.ScopeUser), "", sorted(alice)},
		{"member_with_no_walks", principalCtx("acme", "carol", auth.ScopeUser), "", []string{}},
		{"member_with_no_subject", principalCtx("acme", "", auth.ScopeUser), "", []string{}},
		{"member_of_the_shared_tenant", principalCtx("", "alice", auth.ScopeUser), "", sorted(shared)},
		{"operator_of_the_shared_tenant", principalCtx("", "op", auth.ScopeTenant), "", sorted(shared)},
		{"token_limited_to_an_agent", restricted, "", []string{}},
		{"admin", principalCtx("", "root", auth.ScopeAdmin), "", sorted(alice, bob, evil, shared)},
		{"admin_one_tenant", principalCtx("", "root", auth.ScopeAdmin), "evil", sorted(evil)},
		{"open_mode", nil, "", sorted(alice, bob, evil, shared)},
	} {
		code, page, body := listWalksAs(t, mux, tc.ctx, url.Values{"label": {"project:p"}, "tenant": {tc.tenant}})
		if code != http.StatusOK || !slices.Equal(walkIDs(page), tc.want) {
			t.Errorf("%s: %d, walks %v, want %v (%s)", tc.name, code, walkIDs(page), tc.want, body)
		}
	}
}

// The walks of one board chunk are found by what the server recorded when they
// started, under the listing's own visibility rule.
func TestListWalks_FindsEveryWalkOfABoardChunk(t *testing.T) {
	srv, mux := runReadServer(t)
	open := func(tenant, user string, board *builtin.WalkBoard, labels map[string]string) string {
		t.Helper()
		ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{UserID: user, TenantID: tenant, AgentID: "caller"})
		_, id, finish, err := srv.openTeamWalkRun(ctx, builtin.WalkRunSpec{Name: "dev", Detach: true, Board: board, Labels: labels})
		if err != nil {
			t.Fatal(err)
		}
		finish(builtin.WalkEnd{Terminal: "done"})
		return id
	}
	c1 := func(resumed string) *builtin.WalkBoard {
		return &builtin.WalkBoard{Scope: "tenant", ChunkID: "c1", ResumedFrom: resumed}
	}
	first, again := open("acme", "alice", c1(""), nil), open("acme", "bob", c1("qa"), nil)
	open("acme", "alice", &builtin.WalkBoard{Scope: "tenant", ChunkID: "c2"}, nil)
	open("acme", "alice", nil, map[string]string{"board_chunk_id": "c1"}) // a label claims nothing
	open("evil", "alice", c1(""), nil)

	op := principalCtx("acme", "op", auth.ScopeTenant)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		q    url.Values
		want []string
	}{
		{"operator", op, url.Values{"board_chunk_id": {"c1"}}, sorted(first, again)},
		{"operator_with_scope", op, url.Values{"board_chunk_id": {"c1"}, "board_scope": {"tenant"}}, sorted(first, again)},
		{"another_scope", op, url.Values{"board_chunk_id": {"c1"}, "board_scope": {"user"}}, []string{}},
		{"member", principalCtx("acme", "alice", auth.ScopeUser), url.Values{"board_chunk_id": {"c1"}}, sorted(first)},
	} {
		code, page, body := listWalksAs(t, mux, tc.ctx, tc.q)
		if code != http.StatusOK || !slices.Equal(walkIDs(page), tc.want) {
			t.Errorf("%s: %d, walks %v, want %v (%s)", tc.name, code, walkIDs(page), tc.want, body)
		}
	}
	res, err := srv.ListWalks(op, connector.WalkFilter{BoardChunkID: "c1", BoardScope: "tenant"})
	if err != nil || len(res.Runs) != 2 {
		t.Errorf("connector ListWalks = %+v, %v; want the same two walks", res, err)
	}
}

func TestListWalks_RefusesAFilterNoWalkCouldMatch(t *testing.T) {
	_, mux := runReadServer(t)
	for q, want := range map[string]string{
		"label=project": "invalid_filter", "label=Project:p": "invalid_filter", "label=project:": "invalid_filter",
		"label=project:a&label=project:b": "invalid_filter", "status=done": "invalid_filter",
		"board_scope=tenant": "invalid_filter", "board_chunk_id=c&board_scope=global": "invalid_filter", "board_chunk_id=a%00": "invalid_filter",
		"limit=0": "invalid_filter", "limit=101": "invalid_filter", "limit=x": "invalid_filter", "cursor=x": "invalid_cursor",
	} {
		v, _ := url.ParseQuery(q)
		if code, _, body := listWalksAs(t, mux, nil, v); code != http.StatusBadRequest || !strings.Contains(body, want) {
			t.Errorf("%s = %d %s, want 400 %s", q, code, body, want)
		}
	}
	if code, page, body := listWalksAs(t, mux, nil, nil); code != http.StatusOK || page.Walks == nil {
		t.Errorf("an empty listing = %d %s, want walks: []", code, body)
	}
}

// A walk started inside another keeps the outer walk's labels: it may add one,
// and a start that would change one is refused before a run exists.
func TestTeamDefRun_ANestedWalkMayAddALabelButNotChangeOne(t *testing.T) {
	h := newStampHarness(t)
	seedTenantTeam(t, h.st, "acme", "one", `{"entry":"a","states":[`+
		`{"state":"a","handler":{"kind":"agent","agent":"writer"}},{"state":"done","handler":{"kind":"terminal"}}],`+
		`"transitions":[{"from":"a","to":"done","on":"success"}]}`)
	ctx := tools.WithRunIdentity(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunIdentityValue{
		TenantID: "acme", UserID: "alice", AgentID: "member", ParentContext: &store.ParentContext{Labels: map[string]string{"project": "p"}}})

	res, err := h.srv.TeamDef(ctx, json.RawMessage(`{"op":"run","name":"one","input":"x","labels":{"project":"other"}}`))
	if err != nil || !res.IsError || !strings.Contains(res.Text, "project") {
		t.Fatalf("changing the outer walk's label = %v %s, want it refused by name", err, res.Text)
	}
	if rows, _, _ := h.st.ListWalks(ctx, store.WalkFilter{}, 10, ""); len(rows) != 0 {
		t.Errorf("a refused start left %d walks", len(rows))
	}
	if res, err = h.srv.TeamDef(ctx, json.RawMessage(`{"op":"run","name":"one","input":"x","labels":{"part":"2"}}`)); err != nil || res.IsError {
		t.Fatalf("adding a label = %v %s", err, res.Text)
	}
	rows, _, err := h.st.ListWalks(ctx, store.WalkFilter{Labels: map[string]string{"project": "p", "part": "2"}}, 10, "")
	if err != nil || len(rows) != 1 {
		t.Errorf("%d walks carry the outer label and the added one (%v), want 1", len(rows), err)
	}
}

// A label is shown to everyone who reads the walk, so one holding a secret the
// server knows is refused, and the refusal does not repeat it.
func TestOpenTeamWalkRun_RefusesALabelHoldingASecret(t *testing.T) {
	srv, _ := runReadServer(t)
	const secret = "s3cr3t-value-0123456789"
	srv.redactor = newAtRestRedactor(nil)
	srv.redactor.RegisterCredential(redact.Holder{Tenant: "acme"}, secret)
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{UserID: "alice", TenantID: "acme", AgentID: "caller"})
	_, _, _, err := srv.openTeamWalkRun(ctx, builtin.WalkRunSpec{Name: "dev", Labels: map[string]string{"project": "x-" + secret}})
	if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "project") {
		t.Fatalf("err = %v, want a refusal naming the label and not its value", err)
	}
	if rows, _, _ := srv.store.ListWalks(ctx, store.WalkFilter{}, 10, ""); len(rows) != 0 {
		t.Errorf("a refused start left %d walks", len(rows))
	}
}
