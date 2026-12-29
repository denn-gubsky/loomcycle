package http

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// memberMayAuthor asks as a member of acme would by saving a definition.
func memberMayAuthor(s *Server) bool {
	return s.callerMayAuthorCode(auth.WithPrincipal(context.Background(),
		auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}}))
}

// With one principal the default is open; the second one closes it without a
// restart, here and on another replica, and its retirement opens it again (RFC
// JF 4.4).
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
	if !memberMayAuthor(a) || !eventually(b, true) {
		t.Error("the default did not open again when the second token went")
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
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "stored_code.db"))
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
