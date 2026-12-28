package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/credential/credentialdef"
	"github.com/denn-gubsky/loomcycle/internal/keyrotation"
	"github.com/denn-gubsky/loomcycle/internal/keyrotation/keyrotationtest"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

const secretsStatusPath = "/v1/_secrets/status"

func secretsStatusServer(t *testing.T, current, previous string) (*Server, *httptest.Server, store.Store) {
	t.Helper()
	return aclMgmtServerWith(t, authz.ModeCompat, func(cfg *config.Config) {
		// The fixture's tokens are under the derived pepper; the harness's own
		// stay on the explicit one, which is kept beside it.
		cfg.Env.SecretKey, cfg.Env.SecretKeyPrevious = current, previous
	})
}

func TestSecretsStatusRoute_AnswersTheCommandsCountsAndNoNames(t *testing.T) {
	a, b := keyrotationtest.Key('a'), keyrotationtest.Key('b')
	srv, ts, st := secretsStatusServer(t, b, a)
	srv.replicaID = "replica-1"
	rows := keyrotationtest.Fill(t, st, a, "old")

	code, body := bearerCall(t, ts, "legacy-admin-secret", http.MethodGet, secretsStatusPath+"?list=1&names=true", "")
	if code != http.StatusOK {
		t.Fatalf("admin: %d %s", code, body)
	}
	for _, p := range append(rows.Private(a, b), operatorBearer, "def_op", "ops") {
		if strings.Contains(body, p) {
			t.Errorf("the answer carries %q: %s", p, body)
		}
	}
	var got keyrotation.Status
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	keys := keyrotationtest.Keys(t, b, a)
	if got.ReplicaID != "replica-1" || got.CurrentKey != keys.CurrentID() || got.PreviousKey != keys.PreviousID() {
		t.Errorf("replica %q keys %q %q, want this replica's own", got.ReplicaID, got.CurrentKey, got.PreviousKey)
	}
	h, err := srv.hasher()
	if err != nil {
		t.Fatal(err)
	}
	full, err := keyrotation.NewKeys(b, a, h)
	if err != nil {
		t.Fatal(err)
	}
	want, err := keyrotation.Survey(context.Background(), st, full, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range want.Stores {
		g := got.Store(s.Store)
		if s.Store == keyrotation.StoreAuditChain {
			if !g.Partial || g.Rows(keyrotation.ClassPrevious) == 0 {
				t.Errorf("audit chain: %+v, want a partial check that finds the old signatures", g)
			}
			continue
		}
		x, _ := json.Marshal(s)
		y, _ := json.Marshal(g)
		if string(x) != string(y) {
			t.Errorf("the route says %s, the command %s", y, x)
		}
	}
	if len(got.Needs) != 3 {
		t.Errorf("needs = %v, want all three", got.Needs)
	}
}

func TestSecretsStatusRoute_IsForAdminsAndReadOnly(t *testing.T) {
	srv, ts, st := secretsStatusServer(t, keyrotationtest.Key('b'), "")
	h, err := srv.hasher()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.OperatorTokenDefCreate(context.Background(), store.OperatorTokenDefRow{
		DefID: "def_admin", Name: "u-admin", TenantID: "acme", Subject: "root", TokenHash: h.Hash("lct_minted-admin"), AllowedScopes: []string{auth.ScopeAdmin},
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		who, bearer, method string
		want                int
	}{
		{"a minted admin", "lct_minted-admin", http.MethodGet, http.StatusOK},
		{"a tenant operator", operatorBearer, http.MethodGet, http.StatusForbidden},
		{"a member", aliceBearer, http.MethodGet, http.StatusForbidden},
		{"an unknown bearer", "nobody", http.MethodGet, http.StatusUnauthorized},
		{"an admin's POST", "lct_minted-admin", http.MethodPost, http.StatusMethodNotAllowed},
		{"an admin's DELETE", "lct_minted-admin", http.MethodDelete, http.StatusMethodNotAllowed},
	} {
		code, body := bearerCall(t, ts, tc.bearer, tc.method, secretsStatusPath, "")
		if code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.who, code, body, tc.want)
		}
		// The refusal is the one every admin route gives.
		if ref, refBody := bearerCall(t, ts, tc.bearer, http.MethodGet, "/v1/_resolver", ""); tc.want == http.StatusForbidden && (ref != code || refBody != body) {
			t.Errorf("%s: refused with %s, GET /v1/_resolver with %d %s", tc.who, body, ref, refBody)
		}
	}
	resp, err := http.Get(ts.URL + secretsStatusPath)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, _ = io.Copy(io.Discard, resp.Body); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no bearer: %d, want 401", resp.StatusCode)
	}
}

// Every other kind of credential loomcycle issues. A run holds none: a
// workspace program's calls carry no bearer and reach only the run's tools,
// so the run-plane token is the nearest thing to one.
func TestSecretsStatusRoute_RefusesEveryLesserCredential(t *testing.T) {
	f := newAppFixture(t, "tenant")
	appToken, _ := f.signIn(t)
	seedToken(t, f.st, "lct_isolated", "acme", "ivy", []string{auth.ScopeUser}, time.Time{})
	seedToken(t, f.st, "lct_runs_only", "acme", "rex", []string{auth.ScopeRunsCreate}, time.Time{})
	seedToken(t, f.st, "lct_scraper", "acme", "prom", []string{auth.ScopeMetricsRead}, time.Time{})
	seedToken(t, f.st, "lct_admin", "acme", "root", []string{auth.ScopeAdmin}, time.Time{})
	if _, err := f.st.OperatorTokenDefCreate(context.Background(), store.OperatorTokenDefRow{DefID: "def_confined", Name: "confined",
		TenantID: "acme", Subject: "bot", TokenHash: auth.HashToken(testTokenPepper, "lct_confined_admin"),
		AllowedScopes: []string{auth.ScopeAdmin}, RestrictionsJSON: `{"agents":["chat"]}`}); err != nil {
		t.Fatal(err)
	}
	mux := f.s.Mux()
	do := func(path, bearer string) int {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if bearer == "" {
			r = sessionReq(http.MethodGet, path, f.cookie)
		} else {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		return rec.Code
	}
	// The app token and the session are good ones, so what follows is a
	// refusal of the route and not of a broken fixture.
	for who, bearer := range map[string]string{"app token": appToken, "gate session": ""} {
		if code := do("/v1/_me", bearer); code != http.StatusOK {
			t.Fatalf("precondition: the %s does not authenticate: %d", who, code)
		}
	}
	for _, tc := range []struct{ who, bearer string }{
		{"an isolated member", "lct_isolated"},
		{"an app token of a tenant operator", appToken},
		{"a tenant operator's gate session", ""},
		{"an admin token confined to an agent", "lct_confined_admin"},
		{"a runs-only token", "lct_runs_only"},
		{"a metrics token", "lct_scraper"},
	} {
		if code := do(secretsStatusPath, tc.bearer); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", tc.who, code)
		}
	}
	// This server has no LOOMCYCLE_SECRET_KEY, and an admin still gets in.
	if code := do(secretsStatusPath, "lct_admin"); code == http.StatusForbidden || code == http.StatusUnauthorized {
		t.Errorf("an unconfined admin: %d, want it let through", code)
	}
}

func TestSecretsStatusRoute_SpacesTheCountsAndTellsTheirAge(t *testing.T) {
	srv, _, st := secretsStatusServer(t, keyrotationtest.Key('b'), "")
	cs := &countingStore{Store: st}
	srv.store = cs
	for range 3 {
		rec := httptest.NewRecorder()
		srv.handleSecretsStatus(rec, httptest.NewRequest(http.MethodGet, secretsStatusPath, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Age") == "" {
			t.Fatalf("%d, Age %q, want 200 with an age", rec.Code, rec.Header().Get("Age"))
		}
	}
	if n := cs.calls.Load(); n != 1 {
		t.Fatalf("%d counts for 3 requests in a row, want 1", n)
	}
	later := func() time.Time { return time.Now().Add(secretsStatusInterval) }
	cs.err = errors.New("down")
	for range 2 {
		if _, _, err := srv.secretsStatusCached(later); err == nil {
			t.Fatal("a failed count was answered with the one before it")
		}
	}
	if n := cs.calls.Load(); n != 2 {
		t.Errorf("%d counts, want one more after the interval, and a failure spaced too", n)
	}
}

// countingStore counts the credential listings, which each count makes once,
// and can hold or fail them.
type countingStore struct {
	store.Store
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
	err     error
}

func (c *countingStore) CredentialDefListAll(ctx context.Context) ([]credentialdef.Row, error) {
	c.calls.Add(1)
	if c.err != nil {
		return nil, c.err
	}
	if c.entered != nil {
		c.entered <- struct{}{}
		<-c.release
	}
	return c.Store.CredentialDefListAll(ctx)
}

func TestSecretsStatusRoute_RequestsAtOnceShareOneCount(t *testing.T) {
	srv, _, st := secretsStatusServer(t, keyrotationtest.Key('b'), "")
	cs := &countingStore{Store: st, entered: make(chan struct{}, 8), release: make(chan struct{})}
	srv.store = cs
	const n = 4
	codes := make([]int, n)
	var wg sync.WaitGroup
	call := func(i int) {
		defer wg.Done()
		rec := httptest.NewRecorder()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if i == 0 {
			cancel() // the request that starts the count goes away
		}
		srv.handleSecretsStatus(rec, httptest.NewRequest(http.MethodGet, secretsStatusPath, nil).WithContext(ctx))
		codes[i] = rec.Code
	}
	wg.Add(n)
	go call(0)
	<-cs.entered
	for i := 1; i < n; i++ {
		go call(i)
	}
	// Nothing says when a request has joined the wait; a late one would start
	// a second count and fail the test, never pass it wrongly.
	time.Sleep(200 * time.Millisecond)
	close(cs.release)
	wg.Wait()
	if got := cs.calls.Load(); got != 1 {
		t.Errorf("%d counts for %d requests at once, want 1", got, n)
	}
	for i, c := range codes {
		if c != http.StatusOK {
			t.Errorf("request %d: %d, want 200", i, c)
		}
	}
}

func TestSecretsStatusRoute_AStoreErrorIs503WithoutItsText(t *testing.T) {
	srv, _, st := secretsStatusServer(t, keyrotationtest.Key('b'), "")
	srv.store = &countingStore{Store: st, err: errors.New("dial tcp db.internal: refused")}
	rec := httptest.NewRecorder()
	srv.handleSecretsStatus(rec, httptest.NewRequest(http.MethodGet, secretsStatusPath, nil))
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "db.internal") || !strings.Contains(rec.Body.String(), "secrets_status_unavailable") {
		t.Errorf("store error: %d %s, want a 503 that does not quote it", rec.Code, rec.Body.String())
	}
}
