package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/codejs"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// memberMayAuthor asks as a member of acme would by saving a definition.
func memberMayAuthor(s *Server) bool {
	return s.callerMayAuthorCode(auth.WithPrincipal(context.Background(),
		auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}))
}

// With one principal the default is open; the second one closes it without a
// restart, here and on another replica. It stays closed when that principal
// goes, also after a restart, until the setting names a value (RFC JF 4.4).
func TestCodeAuthors_TheSecondPrincipalClosesTheDefaultOnEveryReplica(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, st := tokenAuthServer(t, "")
	b, _ := tokenAuthServer(t, "")
	b.store = st
	bus := &memBackplane{subs: map[string][]chan coord.Event{}}
	for _, s := range []*Server{a, b} {
		s.codeAuthors = s.newCodeAuthors()
	}
	a.backplane = bus
	if err := b.SubscribeTokenInvalidations(ctx, bus); err != nil {
		t.Fatal(err)
	}
	eventually := func(s *Server, want bool) bool {
		for range 200 {
			if memberMayAuthor(s) == want {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}
	seedToken(t, st, "lct_admin", "acme", "admin", []string{auth.ScopeAdmin}, time.Time{})
	if !memberMayAuthor(a) || !memberMayAuthor(b) {
		t.Fatal("one principal: the default should be open")
	}
	seedToken(t, st, "lct_bob", "acme", "bob", []string{auth.ScopeRunsCreate}, time.Time{})
	a.invalidateTokenCache(ctx) // as the token tool does after a mint
	if memberMayAuthor(a) {
		t.Error("the second token did not close code authoring on the replica that minted it")
	}
	if !eventually(b, false) {
		t.Error("the second token did not close code authoring on the other replica")
	}
	if err := st.OperatorTokenDefSetRetiredAt(ctx, "def_bob", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	a.invalidateTokenCache(ctx)
	b.codeAuthors.Flush()
	restarted, _ := tokenAuthServer(t, "")
	restarted.store = st
	restarted.codeAuthors = restarted.newCodeAuthors()
	for name, s := range map[string]*Server{"the minting replica": a, "the other replica": b, "a restarted one": restarted} {
		if memberMayAuthor(s) {
			t.Errorf("%s opened the default again when the second token went", name)
		}
	}
	restarted.cfg().Env.CodeJSAuthoring = string(codeauthor.Member)
	if !memberMayAuthor(restarted) {
		t.Error("an explicit member does not open it")
	}
}

// A token that runs out opens the default no more than a revoked one.
func TestCodeAuthors_AnExpiredTokenDoesNotReopenTheDefault(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		ctx := context.Background()
		s, st := tokenAuthServer(t, "legacy")
		s.codeAuthors = s.newCodeAuthors()
		ends := time.Now().Add(1500 * time.Millisecond)
		if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{DefID: "def_bob", Name: "bob", TenantID: "acme", Subject: "bob",
			TokenHash: "hash-bob", AllowedScopes: []string{auth.ScopeRunsCreate}, ExpiresAt: ends}); err != nil {
			t.Fatal(err)
		}
		s.invalidateTokenCache(ctx)
		time.Sleep(time.Until(ends) + 50*time.Millisecond)
		if n, err := st.OperatorTokenDefCountPrincipals(ctx); err != nil || n != 0 {
			t.Fatalf("live stored tokens = %d (%v), want the token expired", n, err)
		}
		s.codeAuthors.Flush()
		if memberMayAuthor(s) {
			t.Error("the default opened again when the token expired")
		}
	})
}

// revokeBob ends the second principal from inside a run, as a member's own
// POST /v1/_auth/token/revoke does while its run waits.
type revokeBob struct {
	srv *Server
	st  store.Store
}

func (*revokeBob) Name() string                 { return "RevokeBob" }
func (*revokeBob) Description() string          { return "ends the second token" }
func (*revokeBob) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (r *revokeBob) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	if err := r.st.OperatorTokenDefSetRetiredAt(ctx, "def_bob", time.Now().Add(-time.Minute)); err != nil {
		return tools.Result{}, err
	}
	r.srv.invalidateTokenCache(ctx)
	return tools.Result{Text: "revoked"}, nil
}

// A member's run that outlives the member's token stores no code, though one
// principal is left.
func TestCodeAuthors_ARunCannotWaitForTheDefaultToReopen(t *testing.T) {
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "wait_code.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	seedToken(t, st, "lct_admin", "acme", "admin", []string{auth.ScopeAdmin}, time.Time{})
	seedToken(t, st, "lct_bob", "acme", "bob", []string{auth.ScopeRunsCreate}, time.Time{})
	cfg := codeAuthorRunConfig("", "RevokeBob")
	revoke := &revokeBob{st: st}
	srv := New(cfg, &stubResolver{p: scriptedCalls(
		providers.ToolUse{ID: "tu_revoke", Name: "RevokeBob", Input: json.RawMessage(`{}`)},
		codeCreateCall,
	)}, []tools.Tool{revoke, codeAuthorAgentDef(cfg, st)}, concurrency.New(4, 4, 5*time.Second), st)
	revoke.srv = srv
	stopDetachedOnCleanup(t, srv)
	srv.invalidateTokenCache(context.Background()) // as the mint of bob's token did
	results, rows := runCodeAuthor(t, srv, st, auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}})
	if len(results) != 2 || results[0] != "revoked" {
		t.Fatalf("results = %q, want the revoke and then the create", results)
	}
	if n, err := st.OperatorTokenDefCountPrincipals(context.Background()); err != nil || n != 1 {
		t.Fatalf("principals = %d (%v), want 1", n, err)
	}
	if len(rows) != 0 || !strings.Contains(results[1], "code_authoring_restricted") {
		t.Errorf("the run stored %d versions after the revoke: %s", len(rows), results[1])
	}
}

// countFailStore cannot count its tokens.
type countFailStore struct{ store.Store }

func (countFailStore) OperatorTokenDefCountPrincipals(context.Context) (int, error) {
	return 0, errors.New("connection refused")
}

func TestCodeAuthors_AStoreThatCannotCountClosesIt(t *testing.T) {
	s, st := tokenAuthServer(t, "")
	s.codeAuthors = s.newCodeAuthors()
	s.store = countFailStore{st}
	if memberMayAuthor(s) {
		t.Error("a failed count read as one principal")
	}
}

// A reload that adds a principal closes the default on its next save, not when
// the cached answer runs out.
func TestCodeAuthors_AReloadIsSeenAtOnce(t *testing.T) {
	s, _ := tokenAuthServer(t, "legacy")
	s.codeAuthors = s.newCodeAuthors()
	if !memberMayAuthor(s) {
		t.Fatal("the legacy token alone is one principal")
	}
	candidate := &config.Config{Principals: map[string]config.PrincipalDef{"ann": {TokenEnv: "LOOMCYCLE_ANN_TOKEN"}}}
	candidate.Env = s.cfg().Env
	s.SetConfigReloader(func() (*config.Config, error) { return candidate, nil })
	if _, err := s.ReloadConfig(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if memberMayAuthor(s) {
		t.Error("the principal the reload added did not close code authoring")
	}
}

// A restore asks nobody who may author code, so its answer names what came in,
// without the code.
func TestRestore_ReportsTheCodeItBroughtIn(t *testing.T) {
	ctx := context.Background()
	s, st := tokenAuthServer(t, "legacy")
	s.codeAuthors = s.newCodeAuthors()
	if _, err := st.AgentDefCreate(ctx, store.AgentDefRow{DefID: "def_c", Name: "coded", TenantID: "acme", ContentSHA256: "x",
		Definition: json.RawMessage(`{"provider":"code-js","code_body":"SECRETBODY"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := st.AgentDefSetActive(ctx, "acme", "coded", "def_c", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	var result snapshot.RestoreResult
	s.reportRestoredCode(ctx, &result)
	if result.Counts()["code_defs"] != 1 || len(result.CodeDefsUnvouched) != 1 || result.CodeDefsUnvouched[0].Name != "coded" || result.CodeDefsUnvouched[0].Author != "unknown" {
		t.Errorf("result = %+v", result)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], `"acme" agent "coded" v1`) || strings.Contains(result.Warnings[0], "SECRETBODY") {
		t.Errorf("warnings = %q, want the definition named and no code", result.Warnings)
	}
}

// Closing who may store code stops no code already stored: a member still runs
// the agent a member stored before.
func TestCodeAuthors_StoredCodeKeepsRunning(t *testing.T) {
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "stored_code.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "code-js", Model: "code-js"},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	cfg.Env.CodeJSAuthoring = string(codeauthor.Admin)
	srv := New(cfg, &stubResolver{p: codejs.New(codejs.Config{RunTimeout: 10 * time.Second})}, []tools.Tool{}, concurrency.New(4, 4, 5*time.Second), st)
	stopDetachedOnCleanup(t, srv)
	ctx := authz.WithMode(auth.WithPrincipal(context.Background(),
		auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}), authz.ModeCompat)
	if srv.callerMayAuthorCode(ctx) {
		t.Fatal("a member may store code under admin; the test proves nothing")
	}
	if _, err := st.AgentDefCreate(ctx, store.AgentDefRow{DefID: "def_c", Name: "coded", TenantID: "acme", ContentSHA256: "x", CodeAuthorClass: store.CodeAuthorMember,
		Definition: json.RawMessage(`{"provider":"code-js","model":"code-js","code_body":"function run(input) { return { final_text: \"still here\" }; }"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := st.AgentDefSetActive(ctx, "acme", "coded", "def_c", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	var said strings.Builder
	err = srv.RunOnce(ctx, runner.RunInput{
		Agent: "coded", AgentID: "a_coded", TenantID: "acme", UserID: "bob", Segments: oneUserSeg("go"),
	}, runner.RunCallbacks{OnEvent: func(ev providers.Event) {
		if ev.Type == providers.EventText {
			said.WriteString(ev.Text)
		}
	}})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !strings.Contains(said.String(), "still here") {
		t.Errorf("the run answered %q, want the stored body's text", said.String())
	}
}

// codeCreateCall is a run storing a new code agent.
var codeCreateCall = providers.ToolUse{ID: "tu_code", Name: "AgentDef",
	Input: json.RawMessage(`{"op":"create","name":"coded","overlay":{"provider":"code-js","code_body":"function run(input) { return {}; }"}}`)}

// scriptedCalls is a model that makes one call a turn and then stops.
func scriptedCalls(calls ...providers.ToolUse) *scriptedProvider {
	p := &scriptedProvider{defaultS: []providers.Event{
		{Type: providers.EventText, Text: "done"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}},
	}}
	for i := range calls {
		p.scripts = append(p.scripts, []providers.Event{
			{Type: providers.EventToolCall, ToolUse: &calls[i]},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{}},
		})
	}
	return p
}

// codeAuthorRunConfig declares the agent "author", which may author agents.
func codeAuthorRunConfig(setting codeauthor.Value, extraTools ...string) *config.Config {
	cfg := &config.Config{
		Defaults:    config.Defaults{Provider: "scripted", Model: "stub-model"},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
		Providers:   map[string]config.ProviderConfig{config.CodeJSProvider: {}},
		Agents: map[string]config.AgentDef{"author": {Provider: "scripted", Model: "stub-model",
			Tools: append([]string{"AgentDef"}, extraTools...), AgentDefScopes: []string{"any"}}},
	}
	cfg.Env.CodeJSAuthoring = string(setting)
	return cfg
}

func codeAuthorAgentDef(cfg *config.Config, st store.Store) *builtin.AgentDef {
	return &builtin.AgentDef{Store: st, Cfg: cfg, MaxDefinitionBytes: 131072, MaxDescriptionBytes: 8192, MaxCodeBytes: 262144}
}

// runCodeAuthor runs the agent "author" for p and returns its tool results and
// the versions of "coded" there are afterwards.
func runCodeAuthor(t *testing.T, srv *Server, st store.Store, p auth.Principal) ([]string, []store.AgentDefRow) {
	t.Helper()
	ctx := authz.WithMode(auth.WithPrincipal(context.Background(), p), authz.ModeCompat)
	var results []string
	if err := srv.RunOnce(ctx, runner.RunInput{
		Agent: "author", AgentID: "a_author", TenantID: "acme", UserID: p.Subject, Segments: oneUserSeg("go"),
	}, runner.RunCallbacks{OnEvent: func(ev providers.Event) {
		if ev.Type == providers.EventToolResult {
			results = append(results, ev.Text)
		}
	}}); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	rows, err := st.AgentDefListByName(ctx, "coded")
	if err != nil {
		t.Fatal(err)
	}
	return results, rows
}

// A real run whose agent holds AgentDef stores new code only while the setting
// admits runs, whoever started it: the operator's own run is refused too.
func TestCodeAuthors_ARunIsRefusedByItsTools(t *testing.T) {
	starters := map[string]auth.Principal{
		"operator": {TenantID: "acme", Subject: "root", Scopes: []string{auth.ScopeAdmin}},
		"member":   {TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}},
	}
	for setting, admits := range map[codeauthor.Value]bool{codeauthor.Admin: false, codeauthor.Tenant: false, codeauthor.Member: true} {
		for who, p := range starters {
			t.Run(string(setting)+"/"+who, func(t *testing.T) {
				st, err := teststore.Open(t, filepath.Join(t.TempDir(), "run_code.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = st.Close() })
				cfg := codeAuthorRunConfig(setting)
				srv := New(cfg, &stubResolver{p: scriptedCalls(codeCreateCall)}, []tools.Tool{codeAuthorAgentDef(cfg, st)}, concurrency.New(4, 4, 5*time.Second), st)
				stopDetachedOnCleanup(t, srv)
				results, rows := runCodeAuthor(t, srv, st, p)
				if stored := len(rows) == 1; len(results) != 1 || stored != admits {
					t.Fatalf("stored = %v, want %v: %q", stored, admits, results)
				}
				if admits {
					if rows[0].CodeAuthorClass != store.CodeAuthorRun {
						t.Errorf("the author recorded is %q, want the run", rows[0].CodeAuthorClass)
					}
				} else if !strings.Contains(results[0], "code_authoring_restricted") {
					t.Errorf("the refusal does not say why: %s", results[0])
				}
			})
		}
	}
}

// closedStore answers what is remembered of the principals with err.
type closedStore struct {
	store.Store
	err error
}

func (c closedStore) CodeAuthoringClosed(context.Context) (bool, error) { return false, c.err }

// Whether there were ever several principals decides the default, so a store
// that cannot say refuses the write.
func TestCodeAuthors_AnUnreadableMarkIsClosed(t *testing.T) {
	s, st := tokenAuthServer(t, "legacy")
	s.codeAuthors = s.newCodeAuthors()
	s.store = closedStore{Store: st, err: errors.New("db down")}
	if _, err := s.codeAuthors.InEffect(context.Background()); err == nil {
		t.Error("a value was decided without what is remembered")
	}
	if memberMayAuthor(s) {
		t.Error("a member may store code though the store cannot say it is open")
	}
	s.store = st
	if !memberMayAuthor(s) {
		t.Error("the failure was kept after the store answered again")
	}
}

// The message that a second token was minted may never reach another replica.
// That replica refuses a member at once all the same.
func TestCodeAuthors_ALostInvalidationLeavesNoReplicaOpen(t *testing.T) {
	a, st := tokenAuthServer(t, "legacy")
	b, _ := tokenAuthServer(t, "legacy")
	b.store = st
	for _, s := range []*Server{a, b} { // no backplane: nothing a says reaches b
		s.codeAuthors = s.newCodeAuthors()
		if !memberMayAuthor(s) {
			t.Fatal("one principal: the default should be open")
		}
	}
	seedToken(t, st, "lct_bob", "acme", "bob", []string{auth.ScopeRunsCreate}, time.Time{})
	a.invalidateTokenCache(context.Background())
	if memberMayAuthor(b) {
		t.Error("the replica that missed the message still lets a member store code")
	}
}

// A gRPC or an MCP client mints with Connector.OperatorTokenDef, which this calls
// as they do. The token closes the default by being created: while the count is
// down nothing else can.
func TestCodeAuthors_AMintOverTheConnectorClosesTheDefault(t *testing.T) {
	ctx := tokenAdminCtx()
	s, raw := tokenAuthServer(t, "legacy")
	st := &uncountableStore{Store: raw}
	s.store = st
	s.codeAuthors = s.newCodeAuthors()
	hasher, err := s.cfg().Env.TokenHasher()
	if err != nil {
		t.Fatal(err)
	}
	s.SetOperatorTokenDefTool(&builtin.OperatorTokenDef{Store: st, Hasher: hasher, Audit: audit.NopSink{}})
	st.down.Store(true)
	out, err := s.OperatorTokenDef(ctx, json.RawMessage(`{"op":"create","name":"bob","tenant_id":"acme","subject":"bob","scopes":["runs:create"]}`))
	if err != nil || out.IsError {
		t.Fatalf("mint: %v (%+v)", err, out)
	}
	if closed, err := raw.CodeAuthoringClosed(ctx); err != nil || !closed {
		t.Errorf("closed = %v (%v) after a second token was minted", closed, err)
	}
}

// uncountableStore cannot count the principals while down.
type uncountableStore struct {
	store.Store
	down atomic.Bool
}

func (u *uncountableStore) OperatorTokenDefCountPrincipals(ctx context.Context) (int, error) {
	if u.down.Load() {
		return 0, errors.New("db down")
	}
	return u.Store.OperatorTokenDefCountPrincipals(ctx)
}

// The count that follows a mint may fail. The second principal is remembered all
// the same, since its token closed the default as it was created: here, on
// another replica, and after a restart.
func TestCodeAuthors_AFailedCountAtTheMintForgetsNobody(t *testing.T) {
	ctx := context.Background()
	s, raw := tokenAuthServer(t, "legacy")
	st := &uncountableStore{Store: raw}
	s.store = st
	s.codeAuthors = s.newCodeAuthors()
	if !memberMayAuthor(s) {
		t.Fatal("one principal: the default should be open")
	}
	st.down.Store(true)
	seedToken(t, st, "lct_bob", "acme", "bob", []string{auth.ScopeRunsCreate}, time.Time{})
	s.invalidateTokenCache(ctx)
	if memberMayAuthor(s) {
		t.Error("a member may store code while nobody can count")
	}
	if err := st.OperatorTokenDefSetRetiredAt(ctx, "def_bob", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	st.down.Store(false)
	s.invalidateTokenCache(ctx)
	other, _ := tokenAuthServer(t, "legacy") // another replica, or this one restarted
	other.store = raw
	other.codeAuthors = other.newCodeAuthors()
	for name, srv := range map[string]*Server{"this replica": s, "a new one": other} {
		if d, err := srv.codeAuthors.InEffect(ctx); err != nil || d.Value != codeauthor.Admin || d.Count.Principals != 1 {
			t.Errorf("%s: %+v (%v), want admin with one principal left", name, d, err)
		}
	}
}

// A reload that takes a principal away records that it was there, or does not
// happen.
func TestCodeAuthors_AReloadThatRemovesAPrincipalRemembersIt(t *testing.T) {
	ctx := context.Background()
	s, raw := tokenAuthServer(t, "legacy")
	st := &uncountableStore{Store: raw}
	s.store = st
	s.cfg().Principals = map[string]config.PrincipalDef{"ann": {TokenEnv: "LOOMCYCLE_ANN_TOKEN"}}
	s.codeAuthors = s.newCodeAuthors() // nobody asked it anything yet
	alone := &config.Config{Env: s.cfg().Env}
	s.SetConfigReloader(func() (*config.Config, error) { return alone, nil })
	st.down.Store(true)
	if _, err := s.ReloadConfig(ctx, false); !errors.Is(err, config.ErrReloadApply) || s.cfg() == alone {
		t.Fatalf("the reload took effect though the store could not record the principal: %v", err)
	}
	st.down.Store(false)
	if _, err := s.ReloadConfig(ctx, false); err != nil {
		t.Fatal(err)
	}
	if memberMayAuthor(s) {
		t.Error("the default is open after the second principal was removed")
	}
}

// A restore that brings the mark closes this server at once.
func TestCodeAuthors_ARestoredMarkClosesTheDefault(t *testing.T) {
	ctx := context.Background()
	s, st := tokenAuthServer(t, "legacy")
	s.codeAuthors = s.newCodeAuthors()
	if !memberMayAuthor(s) {
		t.Fatal("one principal: the default should be open")
	}
	if err := st.CodeAuthoringClose(ctx); err != nil { // as the restore did
		t.Fatal(err)
	}
	s.postRestoreRefresh(ctx, &snapshot.RestoreResult{Refresh: snapshot.RestoreRefresh{CodeAuthoringClosed: true}})
	if memberMayAuthor(s) {
		t.Error("the default is still open after the restore")
	}
}

// A second token makes a setting opened by hand worth the warning at once, not
// at the next start.
func TestCodeAuthors_ASecondTokenWarnsWhenOpenedByHand(t *testing.T) {
	ctx := context.Background()
	s, st := tokenAuthServer(t, "")
	s.cfg().Env.CodeJSAuthoring = string(codeauthor.Member)
	var log strings.Builder
	s.codeAuthors = codeauthor.NewPolicy(
		func() codeauthor.Value { return s.cfg().CodeAuthoring() },
		func(ctx context.Context) (codeauthor.Count, error) {
			n, err := st.OperatorTokenDefCountPrincipals(ctx)
			return codeauthor.Count{Principals: n}, err
		}, st.CodeAuthoringClose, slog.New(slog.NewTextHandler(&log, nil)))
	seedToken(t, st, "lct_admin", "acme", "admin", []string{auth.ScopeAdmin}, time.Time{})
	s.invalidateTokenCache(ctx)
	if strings.Contains(log.String(), "level=WARN") {
		t.Fatalf("warned with one principal:\n%s", log.String())
	}
	seedToken(t, st, "lct_bob", "acme", "bob", []string{auth.ScopeRunsCreate}, time.Time{})
	s.invalidateTokenCache(ctx)
	if !strings.Contains(log.String(), "level=WARN") {
		t.Errorf("no warning when the second token was minted:\n%s", log.String())
	}
}
