package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

const (
	hookCredAdmin = "acme-admin-bearer"
	hookCredBob   = "acme-bob-bearer" // a second member; workerBearer is the first
)

// hookCredEnv is a server over a real credential engine, with every definition
// tool a webhook can be written through, and a receiver that records the
// Authorization header each path was called with. The receiver stands for a
// public host.
type hookCredEnv struct {
	srv      *Server
	ts       *httptest.Server
	st       store.Store
	engine   *credential.Engine
	receiver *httptest.Server

	mu  sync.Mutex
	got map[string][]string
}

func newHookCredEnv(t *testing.T) *hookCredEnv {
	t.Helper()
	ctx := context.Background()
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "inlinecred.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sealer, err := credential.NewSealer(base64.StdEncoding.EncodeToString(make([]byte, 32)), "")
	if err != nil {
		t.Fatal(err)
	}
	e := &hookCredEnv{st: st, got: map[string][]string{}}
	// The receiver speaks http on loopback, so a credential restricted to it
	// needs the operator's private-host list.
	e.engine = credential.NewEngine(st, sealer, credential.WithCleartextPolicy(credential.CleartextPolicy{Allowlist: []string{"127.0.0.0/8"}}))

	member, err := auth.GrantableUserScopes("tenant")
	if err != nil {
		t.Fatal(err)
	}
	for bearer, scopes := range map[string][]string{workerBearer: member, hookCredBob: member, hookCredAdmin: {auth.ScopeAdmin}} {
		if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
			DefID: "def_" + bearer, Name: "u-" + bearer, TenantID: "acme", Subject: "s-" + bearer,
			TokenHash: auth.HashToken(testTokenPepper, bearer), AllowedScopes: scopes,
		}); err != nil {
			t.Fatal(err)
		}
	}

	e.receiver = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.got[r.URL.Path] = append(e.got[r.URL.Path], r.Header.Get("Authorization"))
		e.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(e.receiver.Close)

	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	cfg.Env.AuthToken = "legacy-admin-secret"
	cfg.Env.OperatorTokenPepper = testTokenPepper
	cfg.Hooks.PrivateHostAllowlist = []string{"127.0.0.1"}
	agents := &builtin.AgentDef{Store: st, Cfg: cfg, MaxDefinitionBytes: 131072, MaxDescriptionBytes: 8192}
	e.srv = New(cfg, &stubResolver{p: &scriptedProvider{defaultS: endTurn()}}, []tools.Tool{agents}, concurrency.New(8, 8, 5*time.Second), st)
	stopDetachedOnCleanup(t, e.srv)
	e.srv.SetSteerRegistry(steer.NewRegistry(0))
	e.srv.SetACLResolver(aclres.New(st, authz.ModeCompat, 0))
	e.srv.SetHookDefTool(&builtin.HookDef{Store: st, Cfg: cfg, Credentials: builtin.NewPeerCredentials(e.engine, nil)})
	e.srv.SetTeamDefTool(&builtin.TeamDef{Store: st, Agents: agents})
	bus := channels.NewBus()
	e.srv.SetSystemPublisher(&channels.StorePublisher{Store: st, Bus: bus, Scheduler: channels.NewScheduler(bus, 100), Defs: e.srv.ChannelWriteDef})
	e.srv.SetChannelBus(bus)
	// As main.go's resolver: the run's agent, then its user, then the tenant.
	e.srv.SetHookHeaderSubstitute(func(ctx context.Context, s, targetURL string) (string, []string, error) {
		id := tools.RunIdentity(ctx)
		user := id.UserID
		if id.NoUserScope() {
			user = ""
		}
		return e.engine.Substitute(ctx, id.TenantID, tools.AgentName(ctx), user, s, targetURL, nil)
	})
	worker := e.srv.NewChannelHookWorker("w1", nil, nil)
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { worker.Run(wctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	e.ts = httptest.NewServer(e.srv.Mux())
	t.Cleanup(e.ts.Close)
	return e
}

// put stores a credential of acme; restricted limits it to the receiver.
func (e *hookCredEnv) put(t *testing.T, scope, scopeID, name, value string, restricted bool) {
	t.Helper()
	var list *[]string
	if restricted {
		var err error
		if list, err = e.engine.NormalizeAllowedURLs(&[]string{e.receiver.URL}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.engine.PutInline(context.Background(), credential.Identity{TenantID: "acme", Scope: scope, ScopeID: scopeID, Name: name}, value, nil, list, nil); err != nil {
		t.Fatal(err)
	}
}

// webhook is an inline webhook that sends $cred:<cred> to the receiver's path
// /<name>.
func (e *hookCredEnv) webhook(name, cred string) string {
	return `{"name":"` + name + `","url":"` + e.receiver.URL + `/` + name + `","headers":{"Authorization":"Bearer $cred:` + cred + `"}}`
}

// received reports whether /<name> is called with value within wait. Some
// hooks (run_end, a channel's) fire after the call that caused them returned.
func (e *hookCredEnv) received(name, value string, wait time.Duration) bool {
	for deadline := time.Now().Add(wait); ; time.Sleep(10 * time.Millisecond) {
		e.mu.Lock()
		ok := slices.Contains(e.got["/"+name], "Bearer "+value)
		e.mu.Unlock()
		if ok || time.Now().After(deadline) {
			return ok
		}
	}
}

func (e *hookCredEnv) call(t *testing.T, bearer, path, body string) string {
	t.Helper()
	_, out := bearerCall(t, e.ts, bearer, "POST", path, body)
	return out
}

// runWithHook starts a run that carries the HookDef name.
func (e *hookCredEnv) runWithHook(t *testing.T, bearer, name string) string {
	t.Helper()
	return e.call(t, bearer, "/v1/runs", strings.TrimSuffix(runBody("default"), "}")+`,"hooks":{"agent_start":["`+name+`"]}}`)
}

// An inline webhook's header credential is resolved for the run (or for the
// channel's tenant) and sent to the webhook's url, both named by whoever wrote
// the definition. Each definition that takes an inline webhook is written over
// its real route, by an admin and by a member, and then used: the admin's
// sends a tenant credential that is not restricted to URLs, the member's must
// not.
func TestInlineWebhook_AMembersDefinitionIsNotSentAnUnrestrictedTenantCredential(t *testing.T) {
	team := func(name, walkHooks, handlerHooks, agent, local string) string {
		return `{"op":"create","name":"` + name + `","overlay":{"entry":"a"` + walkHooks + local + `,"states":[` +
			`{"state":"a","handler":{"kind":"agent","agent":"` + agent + `","input_template":"go"` + handlerHooks + `}},` +
			`{"state":"done","handler":{"kind":"terminal"}}],"transitions":[{"from":"a","to":"done","on":"success"}]}}`
	}
	runTeam := func(t *testing.T, e *hookCredEnv, bearer, name string) string {
		return e.call(t, bearer, "/v1/_teamdef", `{"op":"run","name":"`+name+`","input":"go"}`)
	}
	families := []struct {
		name string
		// use writes a definition named name carrying hook, makes the hook
		// fire, and returns the answers for a failure message.
		use func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string
	}{
		{"agent", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			return e.call(t, bearer, "/v1/_agentdef", `{"op":"create","name":"`+name+`","overlay":{"model":"stub-model","system_prompt":"x","hooks":{"agent_start":[`+hook+`]}}}`) +
				"\n" + e.call(t, bearer, "/v1/runs", runBody(name))
		}},
		{"team state", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			return e.call(t, bearer, "/v1/_teamdef", team(name, "", `,"hooks":{"agent_start":[`+hook+`]}`, "default", "")) + "\n" + runTeam(t, e, bearer, name)
		}},
		{"team walk", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			return e.call(t, bearer, "/v1/_teamdef", team(name, `,"hooks":{"run_end":[`+hook+`]}`, "", "default", "")) + "\n" + runTeam(t, e, bearer, name)
		}},
		{"team's own agent", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			local := `,"local":{"agents":{"own":{"model":"stub-model","system_prompt":"x","hooks":{"agent_start":[` + hook + `]}}}}`
			return e.call(t, bearer, "/v1/_teamdef", team(name, "", "", "./own", local)) + "\n" + runTeam(t, e, bearer, name)
		}},
		{"channel", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			out := e.call(t, bearer, "/v1/_channels", `{"name":"`+name+`","scope":"tenant","hooks":{"channel_publish":[`+hook+`]}}`)
			if _, err := e.srv.PublishChannel(tenantCtx("acme"), connector.ChannelPublishRequest{Channel: name, Scope: "tenant", Payload: json.RawMessage(`{}`)}); err != nil {
				out += "\npublish: " + err.Error()
			}
			return out
		}},
	}
	for _, f := range families {
		t.Run(f.name, func(t *testing.T) {
			e := newHookCredEnv(t)
			e.put(t, "tenant", "", "shared", "tenant-value", false)
			// First, so that the family's hook is known to fire and resolve.
			if out := f.use(t, e, hookCredAdmin, "admins", e.webhook("admins", "shared")); !e.received("admins", "tenant-value", 5*time.Second) {
				t.Fatalf("an admin's webhook was not sent the credential it names: %s", out)
			}
			if out := f.use(t, e, workerBearer, "members", e.webhook("members", "shared")); e.received("members", "tenant-value", time.Second) {
				t.Errorf("a member's webhook was sent a tenant credential that is not restricted to its url: %s", out)
			}
		})
	}
}

// The check made when a member's hook is written does not settle what its
// reference resolves to when the hook is called: the credential may have
// changed, the run's user may hold another of that name, or the hook may be
// older than the check. None of them may be sent.
func TestHookDef_AMembersHeaderCredentialIsHeldToItsURLWhenTheHookIsCalled(t *testing.T) {
	create := func(t *testing.T, e *hookCredEnv) {
		t.Helper()
		e.put(t, "tenant", "", "scoped", "scoped-value", true)
		out := e.call(t, workerBearer, "/v1/_hookdef", `{"op":"create","name":"h","overlay":{"event":"agent_start","body":{"kind":"http","url":"`+
			e.receiver.URL+`/h","headers":{"Authorization":"Bearer $cred:scoped"}}}}`)
		out += "\n" + e.runWithHook(t, workerBearer, "h")
		if !e.received("h", "scoped-value", 5*time.Second) {
			t.Fatalf("a member's hook was not sent a credential restricted to its url: %s", out)
		}
	}
	t.Run("the credential lost its restriction", func(t *testing.T) {
		e := newHookCredEnv(t)
		create(t, e)
		if _, err := e.engine.Delete(context.Background(), credential.Identity{TenantID: "acme", Scope: "tenant", Name: "scoped"}); err != nil {
			t.Fatal(err)
		}
		e.put(t, "tenant", "", "scoped", "reopened-value", false)
		if out := e.runWithHook(t, workerBearer, "h"); e.received("h", "reopened-value", time.Second) {
			t.Errorf("the hook was sent a credential that is no longer restricted: %s", out)
		}
	})
	t.Run("the run's user holds another of the name", func(t *testing.T) {
		e := newHookCredEnv(t)
		create(t, e)
		e.put(t, "user", "s-"+hookCredBob, "scoped", "bobs-value", false)
		if out := e.runWithHook(t, hookCredBob, "h"); e.received("h", "bobs-value", time.Second) {
			t.Errorf("one member's hook was sent another's own credential: %s", out)
		}
	})
	t.Run("the hook was stored before the check", func(t *testing.T) {
		e := newHookCredEnv(t)
		e.put(t, "tenant", "", "shared", "tenant-value", false)
		putHookDef(t, e.st, "acme", "old", hooks.Def{Event: hooks.PhaseAgentStart, Body: hooks.DefBody{
			Kind: hooks.BodyKindHTTP, URL: e.receiver.URL + "/old", Headers: map[string]string{"Authorization": "Bearer $cred:shared"}}})
		if out := e.runWithHook(t, workerBearer, "old"); e.received("old", "tenant-value", time.Second) {
			t.Errorf("a stored hook with no recorded operator was sent an unrestricted credential: %s", out)
		}
	})
}
