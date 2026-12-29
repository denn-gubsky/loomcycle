package http

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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

// hookCredURL is where the hooks here point. Nothing listens on it: a hook
// sends a credential over https only, and a tenant's hook trusts only the
// system's certificates, so no test server could take the call. What is
// observed is the resolver, the last step before the send.
const hookCredURL = "https://127.0.0.1:1"

// hookCredEnv is a server over a real credential engine, with every definition
// tool a webhook can be written through. It records, per hook url, each
// resolved header value handed to the hook dispatcher and each refusal.
type hookCredEnv struct {
	srv    *Server
	ts     *httptest.Server
	st     store.Store
	engine *credential.Engine

	mu      sync.Mutex
	handed  map[string][]string
	refused map[string][]error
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
	e := &hookCredEnv{st: st, engine: credential.NewEngine(st, sealer), handed: map[string][]string{}, refused: map[string][]error{}}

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

	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	cfg.Env.AuthToken = "legacy-admin-secret"
	cfg.Env.OperatorTokenPepper = testTokenPepper
	cfg.Hooks.PrivateHostAllowlist = []string{"127.0.0.1"}
	creds := builtin.NewPeerCredentials(e.engine, nil)
	agents := &builtin.AgentDef{Store: st, Cfg: cfg, Credentials: creds, MaxDefinitionBytes: 131072, MaxDescriptionBytes: 8192}
	e.srv = New(cfg, &stubResolver{p: &scriptedProvider{defaultS: endTurn()}}, []tools.Tool{agents}, concurrency.New(8, 8, 5*time.Second), st)
	stopDetachedOnCleanup(t, e.srv)
	e.srv.SetSteerRegistry(steer.NewRegistry(0))
	e.srv.SetACLResolver(aclres.New(st, authz.ModeCompat, 0))
	e.srv.SetHookDefTool(&builtin.HookDef{Store: st, Cfg: cfg, Credentials: creds})
	e.srv.SetHookCredentials(creds)
	e.srv.SetTeamDefTool(&builtin.TeamDef{Store: st, Agents: agents, Credentials: e.engine})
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
		out, unresolved, err := e.engine.Substitute(ctx, id.TenantID, tools.AgentName(ctx), user, s, targetURL, nil)
		e.mu.Lock()
		defer e.mu.Unlock()
		if err != nil {
			e.refused[targetURL] = append(e.refused[targetURL], err)
		} else {
			e.handed[targetURL] = append(e.handed[targetURL], out)
		}
		return out, unresolved, err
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

// put stores a credential of acme; restricted limits it to hookCredURL. An
// existing one is replaced, its list too.
func (e *hookCredEnv) put(t *testing.T, scope, scopeID, name, value string, restricted bool) {
	t.Helper()
	id := credential.Identity{TenantID: "acme", Scope: scope, ScopeID: scopeID, Name: name}
	// A rotation keeps the list, so an old one is deleted first.
	if _, _, err := e.engine.Delete(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	var list *[]string
	if restricted {
		list = &[]string{hookCredURL}
	}
	if _, err := e.engine.PutInline(context.Background(), id, value, nil, list, nil); err != nil {
		t.Fatal(err)
	}
}

// webhook is an inline webhook that sends $cred:<cred> to hookCredURL/<name>.
func (e *hookCredEnv) webhook(name, cred string) string {
	return `{"name":"` + name + `","url":"` + hookCredURL + `/` + name + `","headers":{"Authorization":"Bearer $cred:` + cred + `"}}`
}

// waitFor polls until ok holds: some hooks (run_end, a channel's) fire after
// the call that caused them returned.
func (e *hookCredEnv) waitFor(ok func() bool) bool {
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		e.mu.Lock()
		done := ok()
		e.mu.Unlock()
		if done || time.Now().After(deadline) {
			return done
		}
	}
}

// sent reports whether the hook <name> gets value to send.
func (e *hookCredEnv) sent(name, value string) bool {
	return e.waitFor(func() bool { return slices.Contains(e.handed[hookCredURL+"/"+name], "Bearer "+value) })
}

// withheld reports whether the hook <name> is refused its credential for
// having no allowed_urls, and never got value.
func (e *hookCredEnv) withheld(name, value string) bool {
	url := hookCredURL + "/" + name
	return e.waitFor(func() bool {
		return slices.ContainsFunc(e.refused[url], func(err error) bool { return errors.Is(err, credential.ErrUnrestricted) }) &&
			!slices.Contains(e.handed[url], "Bearer "+value)
	})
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

// A webhook's header credential is resolved for the run (or for the channel's
// tenant) and sent to the webhook's url, both named by whoever wrote the
// definition. In every definition a webhook can be written in, over its real
// route, and for an admin as for a member: one whose credential has no
// allowed_urls is refused when it is written, and one written while the
// credential had them stops sending it once it has none.
func TestHookHeaderCredential_IsHeldToItsURLsInEveryDefinition(t *testing.T) {
	team := func(name, walkHooks, handlerHooks, agent, local string) string {
		return `{"op":"create","name":"` + name + `","overlay":{"entry":"a"` + walkHooks + local + `,"states":[` +
			`{"state":"a","handler":{"kind":"agent","agent":"` + agent + `","input_template":"go"` + handlerHooks + `}},` +
			`{"state":"done","handler":{"kind":"terminal"}}],"transitions":[{"from":"a","to":"done","on":"success"}]}}`
	}
	runTeam := func(t *testing.T, e *hookCredEnv, bearer, name string) string {
		return e.call(t, bearer, "/v1/_teamdef", `{"op":"run","name":"`+name+`","input":"go"}`)
	}
	runAgent := func(t *testing.T, e *hookCredEnv, bearer, name string) string {
		return e.call(t, bearer, "/v1/runs", runBody(name))
	}
	families := []struct {
		name string
		// write stores a definition named name that carries hook; fire uses
		// it so that the hook is called.
		write func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string
		fire  func(t *testing.T, e *hookCredEnv, bearer, name string) string
	}{
		{"HookDef", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			body := `{"kind":"http",` + strings.TrimPrefix(hook, `{"name":"`+name+`",`)
			return e.call(t, bearer, "/v1/_hookdef", `{"op":"create","name":"`+name+`","overlay":{"event":"agent_start","body":`+body+`}}`)
		}, func(t *testing.T, e *hookCredEnv, bearer, name string) string { return e.runWithHook(t, bearer, name) }},
		{"agent", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			return e.call(t, bearer, "/v1/_agentdef", `{"op":"create","name":"`+name+`","overlay":{"model":"stub-model","system_prompt":"x","hooks":{"agent_start":[`+hook+`]}}}`)
		}, runAgent},
		{"team state", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			return e.call(t, bearer, "/v1/_teamdef", team(name, "", `,"hooks":{"agent_start":[`+hook+`]}`, "default", ""))
		}, runTeam},
		{"team walk", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			return e.call(t, bearer, "/v1/_teamdef", team(name, `,"hooks":{"run_end":[`+hook+`]}`, "", "default", ""))
		}, runTeam},
		{"team's own agent", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			local := `,"local":{"agents":{"own":{"model":"stub-model","system_prompt":"x","hooks":{"agent_start":[` + hook + `]}}}}`
			return e.call(t, bearer, "/v1/_teamdef", team(name, "", "", "./own", local))
		}, runTeam},
		{"channel", func(t *testing.T, e *hookCredEnv, bearer, name, hook string) string {
			return e.call(t, bearer, "/v1/_channels", `{"name":"`+name+`","scope":"tenant","hooks":{"channel_publish":[`+hook+`]}}`)
		}, func(t *testing.T, e *hookCredEnv, _, name string) string {
			if _, err := e.srv.PublishChannel(tenantCtx("acme"), connector.ChannelPublishRequest{Channel: name, Scope: "tenant", Payload: json.RawMessage(`{}`)}); err != nil {
				return "publish: " + err.Error()
			}
			return ""
		}},
	}
	for _, f := range families {
		t.Run(f.name, func(t *testing.T) {
			e := newHookCredEnv(t)
			for author, bearer := range map[string]string{"admins": hookCredAdmin, "members": workerBearer} {
				cred := author + "-cred"
				e.put(t, "tenant", "", cred, "first-value", true)
				out := f.write(t, e, bearer, author, e.webhook(author, cred))
				if out += "\n" + f.fire(t, e, bearer, author); !e.sent(author, "first-value") {
					t.Fatalf("%s: the hook did not get a credential restricted to its url: %s", author, out)
				}
				e.put(t, "tenant", "", cred, "second-value", false)
				if out := f.fire(t, e, bearer, author); !e.withheld(author, "second-value") {
					t.Errorf("%s: a stored hook was not held to a credential that has no allowed_urls now: %s", author, out)
				}
				late := author + "-late"
				if out := f.write(t, e, bearer, late, e.webhook(late, cred)); !strings.Contains(out, "has no allowed_urls") {
					t.Errorf("%s: a definition was stored whose hook can never be called: %s", author, out)
				}
			}
		})
	}
}

// What a reference resolves to is settled only when the hook is called: the
// run's user may hold another credential of the name, and the hook may be
// older than the check made when one is written.
func TestHookHeaderCredential_IsHeldToItsURLsWhenTheHookIsCalled(t *testing.T) {
	stored := func(t *testing.T, e *hookCredEnv, name string) {
		t.Helper()
		putHookDef(t, e.st, "acme", name, hooks.Def{Event: hooks.PhaseAgentStart, Body: hooks.DefBody{
			Kind: hooks.BodyKindHTTP, URL: hookCredURL + "/" + name, Headers: map[string]string{"Authorization": "Bearer $cred:shared"}}})
	}
	t.Run("the run's user holds another of the name", func(t *testing.T) {
		e := newHookCredEnv(t)
		stored(t, e, "h")
		e.put(t, "tenant", "", "shared", "tenant-value", true)
		if out := e.runWithHook(t, hookCredBob, "h"); !e.sent("h", "tenant-value") {
			t.Fatalf("the hook did not get a credential restricted to its url: %s", out)
		}
		e.put(t, "user", "s-"+hookCredBob, "shared", "bobs-value", false)
		if out := e.runWithHook(t, hookCredBob, "h"); !e.withheld("h", "bobs-value") {
			t.Errorf("a hook got its caller's own credential, which has no allowed_urls: %s", out)
		}
	})
	t.Run("the hook was stored before the check", func(t *testing.T) {
		e := newHookCredEnv(t)
		stored(t, e, "old")
		e.put(t, "tenant", "", "shared", "tenant-value", false)
		if out := e.runWithHook(t, workerBearer, "old"); !e.withheld("old", "tenant-value") {
			t.Errorf("a hook stored before the check got a credential with no allowed_urls: %s", out)
		}
	})
}
