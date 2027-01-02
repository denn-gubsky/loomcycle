package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// replica is a server that answers turns the way loomcycle does, in two deltas.
type replica struct {
	*httptest.Server
	dead atomic.Bool
	tool string // the tool result to send first
	// oneUser makes the tool of every user but the first fail.
	oneUser bool

	mu       sync.Mutex
	sessions []string // the chat of each message, "" for a new one
	minted   map[string]string
}

const refusedTool = `{"text":"{\"isError\":true}","is_error":true}`

func newReplica(t *testing.T) *replica {
	t.Helper()
	r := &replica{minted: map[string]string{}}
	n := 0
	first := ""
	answer := func(w http.ResponseWriter, session, user string) {
		if r.dead.Load() {
			panic(http.ErrAbortHandler)
		}
		r.mu.Lock()
		r.sessions = append(r.sessions, session)
		n++
		if session == "" {
			session = fmt.Sprintf("s%d", n)
		}
		if first == "" {
			first = user
		}
		tool := r.tool
		if r.oneUser && user != "" && user != first {
			tool = refusedTool
		}
		r.mu.Unlock()
		fmt.Fprintf(w, "event: agent\ndata: {\"type\":\"agent\",\"session_id\":%q,\"agent_id\":\"a\"}\n\n", session)
		if tool != "" {
			fmt.Fprintf(w, "event: tool_result\ndata: %s\n\n", tool)
		}
		fmt.Fprint(w, "event: text\ndata: {\"text\":\"0:0;1:0;\"}\n\nevent: done\ndata: {}\n\n")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/runs", func(w http.ResponseWriter, q *http.Request) {
		var in struct {
			User string `json:"user_id"`
		}
		_ = json.NewDecoder(q.Body).Decode(&in)
		answer(w, "", in.User)
	})
	mux.HandleFunc("POST /v1/sessions/{id}/messages", func(w http.ResponseWriter, q *http.Request) { answer(w, q.PathValue("id"), "") })
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {
		if r.dead.Load() {
			panic(http.ErrAbortHandler)
		}
	})
	mux.HandleFunc("POST /v1/_operatortokendef", func(w http.ResponseWriter, q *http.Request) {
		var in struct {
			Tenant  string `json:"tenant_id"`
			Subject string `json:"subject"`
		}
		_ = json.NewDecoder(q.Body).Decode(&in)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.minted[in.Subject] = in.Tenant
		fmt.Fprintf(w, `{"token":"t-%s"}`, in.Subject)
	})
	r.Server = httptest.NewServer(mux)
	t.Cleanup(r.Close)
	return r
}

func newLoad(o options, replicas ...*replica) *load {
	o.tokens, o.turnMax = 2, 10*time.Second
	o.tenants = max(o.tenants, 1)
	for _, r := range replicas {
		o.bases = append(o.bases, r.URL)
	}
	l := &load{o: o, client: newClient("admin"), targets: newTargets(o.bases), whole: newMeasure(), waits: make([]hist, o.tenants)}
	l.targets.wait = time.Millisecond
	return l
}

// A chat that only grew would make each turn slower than the last.
func TestUser_StartsANewChatAfterSoManyTurns(t *testing.T) {
	r := newReplica(t)
	l := newLoad(options{runs: 1, chatLen: 3}, r)
	stop := make(chan struct{})
	go func() {
		for l.whole.report().Turns < 7 {
			time.Sleep(time.Millisecond)
		}
		close(stop)
	}()
	l.user(t.Context(), stop, 0)
	got := strings.Join(r.sessions[:7], ",")
	if got != ",s1,s1,,s4,s4," {
		t.Errorf("the chats of 7 turns = %q, want a new one at the 1st, 4th and 7th", got)
	}
}

func TestOneTurn_ALostReplicaIsNoFailureOfTheOthers(t *testing.T) {
	a, b := newReplica(t), newReplica(t)
	l := newLoad(options{chatLen: 20}, a, b)
	c := &chat{session: "s9"}
	a.dead.Store(true)
	for range 20 {
		l.oneTurn(t.Context(), identity{user: "u"}, "load-chat", c)
	}
	got := l.whole.report()
	if got.Lost > 1 || len(got.Errors) != 0 || got.Turns < 19 {
		t.Errorf("turns %d, lost %d, errors %v; want at most one lost, and the rest answered by the other replica", got.Turns, got.Lost, got.Errors)
	}
	// Each turn picks at random: with 20 of them the dead one was met.
	if n := len(l.targets.seen()); n != 1 {
		t.Fatalf("%d outages, want 1", n)
	}
	for _, s := range b.sessions {
		if s != "s9" {
			t.Errorf("the chat went on as %q on the other replica, want s9", s)
		}
	}
	if l.recovery.summary().N != 1 {
		t.Error("the time until the chat was back was not measured")
	}
	a.dead.Store(false)
	for l.targets.seen()[0].To.IsZero() {
		time.Sleep(time.Millisecond)
	}
}

func TestOneTurn_AFailureOfALivingReplicaCounts(t *testing.T) {
	r := newReplica(t)
	r.tool = refusedTool
	l := newLoad(options{chatLen: 20}, r)
	if l.oneTurn(t.Context(), identity{}, "load-docwrite", &chat{}) {
		t.Error("a turn whose tool was refused counts as answered")
	}
	if got := l.whole.report(); got.Lost != 0 || len(got.Errors) != 1 {
		t.Errorf("lost %d, errors %v; want the refused tool as the one error", got.Lost, got.Errors)
	}
}

func TestSignIn_UsersKeepTheTenantsShares(t *testing.T) {
	r := newReplica(t)
	l := newLoad(options{runs: 200, idle: 50, signedIn: true, fleet: fleet{users: 10000, tenants: 20}}, r)
	if err := l.signIn(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := l.tenantReports()
	if len(got) != 20 || got[0].Users != 100 || got[19].Users != 1 {
		t.Errorf("tenants at work = %+v, want all 20, with 100 users in the first and 1 in the last", got)
	}
	for i := range 200 {
		who := l.who(i, 200, "load-user")
		if r.minted[who.user] != tenantName(who.tenant) || who.token != "t-"+who.user {
			t.Fatalf("user %d is %+v; the token was minted in %q", i, who, r.minted[who.user])
		}
	}
}

func TestClimb_StopsAtTheFirstStepThatFails(t *testing.T) {
	r := newReplica(t)
	r.oneUser = true
	l := newLoad(options{runs: 3, steps: []int{1, 2, 3}, chatLen: 20, duration: 100 * time.Millisecond, maxTTFT: time.Hour, maxGap: time.Hour}, r)
	var users sync.WaitGroup
	stop := make(chan struct{})
	got := l.climb(t.Context(), &users, stop)
	close(stop)
	users.Wait()
	if len(got) != 2 || len(got[0].Failures) != 0 || len(got[1].Failures) != 1 {
		t.Errorf("steps = %+v, want the first to pass, the second to fail and no third", got)
	}
}

func TestJudgeTenants(t *testing.T) {
	tenants := func(small float64) []tenantReport {
		return []tenantReport{{Tenant: "a", Users: 90}, {Tenant: "b", Users: 2, Wait: summary{P50: small}}}
	}
	for _, c := range []struct {
		small, all float64
		unfair     bool
	}{{900, 400, true}, {800, 400, false}, {90, 0, false}, {110, 0, true}} {
		if got := judgeTenants(tenants(c.small), summary{P50: c.all}); (len(got) > 0) != c.unfair {
			t.Errorf("a wait of %.0f ms against %.0f ms: %v, want unfair = %v", c.small, c.all, got, c.unfair)
		}
	}
	if got := judgeTenants(tenants(900)[1:], summary{}); got != nil {
		t.Errorf("one tenant alone: %v", got)
	}
}
