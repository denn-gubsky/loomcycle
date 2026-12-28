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
