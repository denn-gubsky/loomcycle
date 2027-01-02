package http

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/runstate"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// openWalkStream opens StreamWalks for the principal on ctx and waits for its
// open frame. The frames after it are delivered on the channel.
func openWalkStream(t *testing.T, srv *Server, ctx context.Context, req connector.WalkStreamRequest) <-chan connector.WalkStreamFrame {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	frames, done := make(chan connector.WalkStreamFrame, 4096), make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.StreamWalks(ctx, req, func(f connector.WalkStreamFrame) error { frames <- f; return nil })
	}()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case f := <-frames:
		if !f.Open {
			t.Fatalf("first frame = %+v, want open", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream never opened")
	}
	return frames
}

// nextWalkFrame returns the first frame that satisfies ok, within 5 seconds.
func nextWalkFrame(t *testing.T, frames <-chan connector.WalkStreamFrame, what string, ok func(connector.WalkStreamFrame) bool) connector.WalkStreamFrame {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f := <-frames:
			if ok(f) {
				return f
			}
		case <-deadline:
			t.Fatalf("the stream never sent %s", what)
		}
	}
}

func busServer(t *testing.T, h *walkHarness) *runstate.Bus {
	t.Helper()
	if h.srv.RunStateBus() == nil {
		h.srv.SetRunStateBus(runstate.NewBus())
	}
	return h.srv.RunStateBus()
}

// Who gets which events: the listing's rule, and the filters.
func TestStreamWalks_SendsTheWalksTheCallerMayRead(t *testing.T) {
	h := newWalkHarness(t)
	bus := busServer(t, h)
	mk := func(tenant, user, agent string, pc *store.ParentContext) store.Run {
		t.Helper()
		sess, err := h.st.CreateSession(context.Background(), tenant, agent, user)
		if err != nil {
			t.Fatal(err)
		}
		r, err := h.st.CreateRun(context.Background(), sess.ID, store.RunIdentity{AgentID: agent, UserID: user, TenantID: tenant, ParentContext: pc})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	p1 := map[string]string{"project": "p1"}
	alice := mk("acme", "alice", "team:dev", &store.ParentContext{Labels: p1})
	member := mk("acme", "alice", "writer", &store.ParentContext{WalkID: alice.ID, State: "a", Labels: p1})
	inner := mk("acme", "alice", "team:sub", &store.ParentContext{WalkID: alice.ID, State: "b", Labels: p1})
	bob := mk("acme", "bob", "team:docs", &store.ParentContext{Labels: map[string]string{"project": "p2"}})
	evil := mk("evil", "alice", "team:dev", &store.ParentContext{Labels: p1})
	plain := mk("acme", "alice", "writer", nil) // in no walk
	name := map[string]string{alice.ID: "alice", member.ID: "member", inner.ID: "inner", bob.ID: "bob", evil.ID: "evil", plain.ID: "plain"}
	restricted := auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat),
		auth.Principal{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}, Restrictions: auth.Restrictions{Agents: []string{"other"}}})
	op := principalCtx("acme", "op", auth.ScopeTenant)

	for _, tc := range []struct {
		name string
		ctx  context.Context
		req  connector.WalkStreamRequest
		want []string
	}{
		{"operator", op, connector.WalkStreamRequest{}, []string{"alice", "bob", "inner", "member"}},
		{"operator_cannot_name_another_tenant", op, connector.WalkStreamRequest{Tenant: "evil"}, []string{"alice", "bob", "inner", "member"}},
		{"label", op, connector.WalkStreamRequest{Labels: p1}, []string{"alice", "inner", "member"}},
		{"unknown_label", op, connector.WalkStreamRequest{Labels: map[string]string{"project": "p3"}}, nil},
		{"team", op, connector.WalkStreamRequest{Team: "dev"}, []string{"alice", "inner", "member"}},
		{"team_walks_only", op, connector.WalkStreamRequest{Team: "dev", WalksOnly: true}, []string{"alice"}},
		{"walks_only", op, connector.WalkStreamRequest{WalksOnly: true}, []string{"alice", "bob", "inner"}},
		{"member_sees_own_walks", principalCtx("acme", "bob", auth.ScopeUser), connector.WalkStreamRequest{}, []string{"bob"}},
		{"member_with_no_subject", principalCtx("acme", "", auth.ScopeUser), connector.WalkStreamRequest{}, nil},
		{"token_limited_to_an_agent", restricted, connector.WalkStreamRequest{}, nil},
		{"admin", principalCtx("", "root", auth.ScopeAdmin), connector.WalkStreamRequest{Labels: p1}, []string{"alice", "evil", "inner", "member"}},
		{"admin_focused", principalCtx("", "root", auth.ScopeAdmin), connector.WalkStreamRequest{Tenant: "evil"}, []string{"evil"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			onFakeClock(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(tc.ctx)
				defer cancel()
				var got []string
				opened, done := make(chan struct{}), make(chan struct{})
				go func() {
					defer close(done)
					_ = h.srv.StreamWalks(ctx, tc.req, func(f connector.WalkStreamFrame) error {
						if f.Open {
							close(opened)
						} else if f.Event != nil && f.Event.NeedsPerson == nil {
							got = append(got, name[f.Event.RunID])
						}
						return nil
					})
				}()
				<-opened
				for _, r := range []store.Run{alice, member, inner, bob, evil, plain} {
					bus.Publish(runstate.RunStateEvent{RunID: r.ID, AgentID: r.AgentID, UserID: r.UserID, TenantID: r.TenantID, Status: "running", ParentContext: r.ParentContext})
				}
				time.Sleep(150 * time.Millisecond) // absence is part of what is checked
				cancel()
				<-done
				slices.Sort(got)
				if !slices.Equal(got, tc.want) {
					t.Errorf("events of %v, want %v", got, tc.want)
				}
			})
		})
	}
}

// The walk's own row says who is needed as it changes, to a client that asked
// for no member's events: paused, answered, ended.
func TestStreamWalks_AWalksRowSaysWhenAPersonIsNeeded(t *testing.T) {
	h := newWalkHarness(t)
	busServer(t, h)
	seedTenantTeam(t, h.st, "acme", "one", `{"entry":"a","states":[`+
		`{"state":"a","handler":{"kind":"agent","agent":"writer"}},{"state":"done","handler":{"kind":"terminal"}}],`+
		`"transitions":[{"from":"a","to":"done","on":"success"}]}`)
	op := principalCtx("acme", "op", auth.ScopeTenant)
	frames := openWalkStream(t, h.srv, op, connector.WalkStreamRequest{Labels: map[string]string{"project": "p1"}, WalksOnly: true})
	walkID := h.postTeamDef(alicePrincipal, `{"op":"run","name":"one","input":"go","mode":"detach","labels":{"project":"p1"},"breakpoints":["a:before_dispatch"],"review":["a"]}`)
	needs := func(what, kind string) *connector.RunStateEvent {
		t.Helper()
		return nextWalkFrame(t, frames, what, func(f connector.WalkStreamFrame) bool {
			if f.Event != nil && f.Event.RunID != walkID {
				t.Errorf("walks_only sent run %s", f.Event.RunID)
			}
			n := (*connector.RunStateEvent)(nil)
			if f.Event != nil && f.Event.NeedsPerson != nil {
				n = f.Event
			}
			return n != nil && (kind == "" && n.NeedsPerson.Count == 0 || kind != "" && n.NeedsPerson.Count == 1 && n.NeedsPerson.Waits[0].Kind == kind)
		}).Event
	}
	// A "running" row with no wait would say that the pause is over.
	if e := needs("the pause", "pause"); e.AwaitedState != "interrupted" || e.Status != "running" || e.ParentContext.Labels["project"] != "p1" {
		t.Errorf("the paused walk's row = %+v, want it running and interrupted, with its labels", e)
	}
	row := waitPendingInterrupt(t, h.st, walkID)
	if code, body := h.postResolve(walkID, row.InterruptID, `{"action":"continue"}`); code != http.StatusOK {
		t.Fatalf("resolve: %d %s", code, body)
	}
	held := needs("the held member", "review")
	if _, err := h.srv.ReviewRun(authz.WithMode(op, authz.ModeCompat), held.NeedsPerson.Waits[0].RunID, "approve", "", 0, "api"); err != nil {
		t.Fatal(err)
	}
	nextWalkFrame(t, frames, "the walk's end", func(f connector.WalkStreamFrame) bool { return f.Event != nil && f.Event.Status == "completed" })
}

// A question is announced before its row exists, and it ends without the walk
// ending: the second look finds the one, and a count of 0 says the other.
func TestStreamWalks_SaysThatNobodyIsNeededAnyMore(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		h := newWalkHarness(t)
		bus := busServer(t, h)
		ctx := context.Background()
		sess, err := h.st.CreateSession(ctx, "acme", "team:dev", "alice")
		if err != nil {
			t.Fatal(err)
		}
		walk, err := h.st.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "team:dev", UserID: "alice", TenantID: "acme"})
		if err != nil {
			t.Fatal(err)
		}
		frames := openWalkStream(t, h.srv, principalCtx("acme", "op", auth.ScopeTenant), connector.WalkStreamRequest{})
		count := func(n int) {
			t.Helper()
			nextWalkFrame(t, frames, fmt.Sprintf("a count of %d", n), func(f connector.WalkStreamFrame) bool {
				return f.Event != nil && f.Event.NeedsPerson != nil && f.Event.NeedsPerson.Count == n
			})
		}
		publish := func() {
			bus.Publish(runstate.RunStateEvent{RunID: walk.ID, AgentID: "team:dev", UserID: "alice", TenantID: "acme", Status: "running"})
		}
		publish()
		count(0)
		if _, err := h.st.InterruptCreate(ctx, store.InterruptRow{InterruptID: "intr_1", RunID: walk.ID, Kind: store.InterruptKindQuestion,
			Status: store.InterruptStatusPending, Priority: "normal", Question: "?", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		count(1) // no event after the row: the second look
		if err := h.st.InterruptResolve(ctx, "intr_1", "yes", "u", nil); err != nil {
			t.Fatal(err)
		}
		publish()
		count(0)
	})
}

// A reader that fell behind is told that it did, after what was still
// buffered for it.
func TestStreamWalks_TellsAReaderThatItLostEvents(t *testing.T) {
	h := newWalkHarness(t)
	bus := busServer(t, h)
	const extra = 7
	var sent, lost int64
	err := h.srv.StreamWalks(principalCtx("acme", "op", auth.ScopeTenant), connector.WalkStreamRequest{}, func(f connector.WalkStreamFrame) error {
		switch {
		case f.Open: // the reader is stuck while these arrive
			for i := range walkStreamBuffer + extra {
				bus.Publish(runstate.RunStateEvent{RunID: fmt.Sprint(i), AgentID: "team:dev", UserID: "alice", TenantID: "acme", Status: "completed"})
			}
		case f.Lost > 0:
			lost = f.Lost
			return connector.ErrStopStreaming
		default:
			sent++
		}
		return nil
	})
	if err != nil || sent != walkStreamBuffer || lost != extra {
		t.Errorf("sent %d, lost %d, err %v; want %d sent and then %d lost", sent, lost, err, walkStreamBuffer, extra)
	}
}

func TestStreamWalks_HTTPFramesAndRefusals(t *testing.T) {
	h := newWalkHarness(t)
	bus := busServer(t, h)
	mux := h.srv.Mux()
	op := principalCtx("acme", "op", auth.ScopeTenant)
	for _, path := range []string{"/v1/walks/stream?label=nocolon", "/v1/walks/stream?walks_only=1", "/v1/users/alice/agents/stream?label=nocolon"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, newLocalRequest(http.MethodGet, path, nil).WithContext(op))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_filter") {
			t.Errorf("%s = %d %s, want 400 invalid_filter", path, rec.Code, rec.Body)
		}
	}
	if err := h.srv.StreamWalks(op, connector.WalkStreamRequest{Labels: map[string]string{"": "x"}}, nil); !errors.Is(err, connector.ErrInvalidWalkFilter) {
		t.Errorf("a label no walk can have = %v, want ErrInvalidWalkFilter", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(op)
		defer cancel()
		context.AfterFunc(r.Context(), cancel)
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/v1/walks/stream?label=project:p1&team=dev&walks_only=true")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	read := func(event string, into any) {
		t.Helper()
		for sc.Scan() {
			if sc.Text() != "event: "+event {
				continue
			}
			if !sc.Scan() {
				break
			}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(sc.Text(), "data: ")), into); err != nil {
				t.Fatalf("%s: %v in %q", event, err, sc.Text())
			}
			return
		}
		t.Fatalf("the stream ended before %s", event)
	}
	var open struct {
		Labels    map[string]string `json:"filter_labels"`
		Team      string            `json:"filter_team"`
		WalksOnly bool              `json:"walks_only"`
	}
	read("stream_open", &open)
	if open.Labels["project"] != "p1" || open.Team != "dev" || !open.WalksOnly {
		t.Errorf("stream_open = %+v, want the filter echoed", open)
	}
	bus.Publish(runstate.RunStateEvent{RunID: "r_w", AgentID: "team:dev", UserID: "alice", TenantID: "acme", Status: "completed", ParentContext: &store.ParentContext{Labels: map[string]string{"project": "p1"}}})
	var evt connector.RunStateEvent
	read("run_state", &evt)
	if evt.RunID != "r_w" || evt.Status != "completed" {
		t.Errorf("run_state = %+v", evt)
	}
}

// The per-user stream takes the labels too.
func TestStreamUserRunStates_LabelFilterPassesOnlyThoseWalksRuns(t *testing.T) {
	h := newWalkHarness(t)
	bus := busServer(t, h)
	events := streamRunStates(t, h.srv, connector.StreamUserRunStatesRequest{UserID: "alice", Labels: map[string]string{"project": "p1"}})
	waitForSubscribers(t, bus, 1)
	for id, pc := range map[string]*store.ParentContext{"none": nil, "other": {Labels: map[string]string{"project": "p2"}}} {
		bus.Publish(runstate.RunStateEvent{RunID: id, UserID: "alice", Status: "running", ParentContext: pc})
	}
	bus.Publish(runstate.RunStateEvent{RunID: "mine", UserID: "alice", Status: "running", ParentContext: &store.ParentContext{Labels: map[string]string{"project": "p1"}}})
	select {
	case e := <-events:
		if e.RunID != "mine" {
			t.Errorf("first event is run %q, want the labelled walk's", e.RunID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
}
