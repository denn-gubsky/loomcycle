package http

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// A hook's header credential is resolved for the run and sent to the hook's
// url, both named by whoever wrote the HookDef. A member writes one over the
// real route and runs an agent with it: a tenant credential that is not
// restricted to URLs must not reach the receiver the member chose. An admin's
// hook still sends it.
func TestHookDef_AMembersHookIsNotSentAnUnrestrictedTenantCredential(t *testing.T) {
	const adminBearer = "legacy-admin-secret"
	ctx := context.Background()
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "hookcred.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	engine := credential.NewEngine(st, sealer)
	if _, err := engine.PutInline(ctx, credential.Identity{TenantID: "acme", Scope: "tenant", Name: "shared"}, "tenant-value", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for bearer, scopes := range map[string][]string{workerBearer: memberScopes, "acme-admin-bearer": {auth.ScopeAdmin}} {
		if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
			DefID: "def_" + bearer, Name: "u-" + bearer, TenantID: "acme", Subject: "s-" + bearer,
			TokenHash: auth.HashToken(testTokenPepper, bearer), AllowedScopes: scopes,
		}); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	var got []string
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(receiver.Close)

	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	cfg.Env.AuthToken = adminBearer
	cfg.Env.OperatorTokenPepper = testTokenPepper
	cfg.Hooks.PrivateHostAllowlist = []string{"127.0.0.1"} // the receiver stands for a public host
	srv := New(cfg, &stubResolver{p: &scriptedProvider{defaultS: endTurn()}}, nil, concurrency.New(8, 8, 5*time.Second), st)
	stopDetachedOnCleanup(t, srv)
	srv.SetACLResolver(aclres.New(st, authz.ModeCompat, 0))
	srv.SetHookDefTool(&builtin.HookDef{Store: st, Cfg: cfg, Credentials: builtin.NewPeerCredentials(engine, nil)})
	srv.SetHookHeaderSubstitute(func(ctx context.Context, s, targetURL string) (string, []string, error) {
		id := tools.RunIdentity(ctx)
		return engine.Substitute(ctx, id.TenantID, tools.AgentName(ctx), id.UserID, s, targetURL, nil)
	})
	ts := httptest.NewServer(srv.Mux())
	t.Cleanup(ts.Close)

	sent := func(bearer, hook string) (string, bool) {
		t.Helper()
		_, created := bearerCall(t, ts, bearer, "POST", "/v1/_hookdef", `{"op":"create","name":"`+hook+`","overlay":{"event":"agent_start","body":{"kind":"http","url":"`+
			receiver.URL+`","headers":{"Authorization":"Bearer $cred:shared"}}}}`)
		_, ran := bearerCall(t, ts, bearer, "POST", "/v1/runs", strings.TrimSuffix(runBody("default"), "}")+`,"hooks":{"agent_start":["`+hook+`"]}}`)
		mu.Lock()
		defer mu.Unlock()
		defer func() { got = nil }()
		return created + "\n" + ran, slices.Contains(got, "Bearer tenant-value")
	}
	// First, so that the receiver and the resolver are known to work.
	if out, ok := sent("acme-admin-bearer", "admins"); !ok {
		t.Fatalf("an admin's hook was not sent the credential it names: %s", out)
	}
	if out, ok := sent(workerBearer, "members"); ok {
		t.Errorf("a member's hook was sent a tenant credential that is not restricted to its url: %s", out)
	}
}
