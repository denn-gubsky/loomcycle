package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/alertmail"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auditchain"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// watchedFixture is a gate fixture whose sign-ins the detector sees; a test
// calls Flush itself.
func watchedFixture(t *testing.T) *gateFixture {
	t.Helper()
	f := newGateFixture(t)
	f.srv.AuthGuard().SetWatcher(f.srv.authWatch())
	return f
}

// from sends one request with a chosen client address.
func (f *gateFixture) from(addr, bearer, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = addr + ":40000"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set(uiRequestHeader, "1")
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	f.ts.Config.Handler.ServeHTTP(rec, r)
	return rec
}

func (f *gateFixture) guardView(t *testing.T) (view struct {
	Mode     string            `json:"mode"`
	Blocking bool              `json:"blocking"`
	Attacks  []authGuardAttack `json:"attacks"`
	Caught   []authGuardSource `json:"caught"`
	Alarms   []authGuardAlarm  `json:"alarms"`
}) {
	t.Helper()
	code, raw := bearerCall(t, f.ts, bAdmin, "GET", "/v1/_authguard", "")
	if code != http.StatusOK {
		t.Fatalf("GET /v1/_authguard: %d %s", code, raw)
	}
	if err := json.Unmarshal([]byte(raw), &view); err != nil {
		t.Fatal(err)
	}
	return view
}

// guessBearers sends each wrong bearers from each of n addresses at once.
func (f *gateFixture) guessBearers(n, each int) {
	var wg sync.WaitGroup
	for a := range n {
		for g := range each {
			wg.Add(1)
			go func() {
				defer wg.Done()
				f.from(fmt.Sprintf("203.0.113.%d", a+1), fmt.Sprintf("guess-%d-%d", a, g), "GET", "/v1/_routing", "")
			}()
		}
	}
	wg.Wait()
}

func TestAuthGuard_AttackIsShownAndNothingMoreIsRefused(t *testing.T) {
	f, ctx := watchedFixture(t), context.Background()
	if v := f.guardView(t); v.Mode != config.AuthGuardObserve || v.Blocking || v.Attacks == nil || v.Caught == nil || v.Alarms == nil {
		t.Fatalf("before = %+v", v)
	}
	f.guessBearers(12, 12)
	f.srv.authWatch().Flush(ctx)
	v := f.guardView(t)
	if len(v.Attacks) != 1 || !v.Attacks[0].Running || v.Attacks[0].Target != authguard.TargetBearer || v.Attacks[0].Sources != 12 ||
		v.Attacks[0].Credentials != 144 || !slices.Equal(v.Attacks[0].Surfaces, []string{"http"}) {
		t.Fatalf("attacks = %+v", v.Attacks)
	}
	if len(v.Alarms) != 1 || v.Alarms[0].AttackID != v.Attacks[0].ID || v.Alarms[0].SeenAt != nil {
		t.Fatalf("alarms = %+v", v.Alarms)
	}
	if len(v.Caught) != 12 || v.Caught[0].Address == "" || strings.Contains(v.Caught[0].ID, v.Caught[0].Address) {
		t.Fatalf("caught = %+v", v.Caught)
	}
	// Observed, not blocked: a caught address below its own limit gets in,
	// and that raises the alarm about the secret.
	if rec := f.from("203.0.113.3", bAdmin, "GET", "/v1/_me", ""); rec.Code != http.StatusOK {
		t.Fatalf("the right secret from a caught address: %d", rec.Code)
	}
	f.srv.authWatch().Flush(ctx)
	v = f.guardView(t)
	if len(v.Alarms) != 2 || !slices.ContainsFunc(v.Alarms, func(a authGuardAlarm) bool {
		return a.Kind == "caught_source_real_credential" && a.Address == "203.0.113.3"
	}) {
		t.Fatalf("alarms = %+v", v.Alarms)
	}
	// Nothing in the answer, the audit trail or the metrics holds a guess.
	_, raw := bearerCall(t, f.ts, bAdmin, "GET", "/v1/_authguard", "")
	_, metrics := bearerCall(t, f.ts, bAdmin, "GET", "/metrics", "")
	all := raw + metrics + jsonBody(t, f.audit.evs)
	if strings.Contains(all, "guess-") || strings.Contains(all, bAdmin) || strings.Contains(metrics, "203.0.113") {
		t.Fatal("a credential, or an address in the metrics, was given out")
	}
	for _, want := range []string{`loomcycle_auth_attempts_total{outcome="wrong",surface="http"} 144`,
		`loomcycle_auth_guard_events_total{event="attack_started"} 1`, `loomcycle_auth_guard_events_total{event="source_caught"} 12`} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
}

func TestAuthGuard_ReleaseAndSeen(t *testing.T) {
	f, ctx := watchedFixture(t), context.Background()
	f.guessBearers(12, 12)
	f.srv.authWatch().Flush(ctx)
	v := f.guardView(t)
	other := slices.IndexFunc(v.Caught, func(c authGuardSource) bool { return c.Address == "203.0.113.2" })
	if other < 0 {
		t.Fatalf("caught = %+v", v.Caught)
	}
	post := func(bearer, path, body string) int {
		code, _ := f.call(t, bearer, "POST", path, body)
		return code
	}
	for _, c := range []struct {
		bearer, path, body string
		want               int
	}{
		{bAcmeOp, "/v1/_authguard/release", `{"id":"x"}`, http.StatusForbidden},
		{bAcmeOp, "/v1/_authguard/alarms/" + v.Alarms[0].ID + "/seen", "", http.StatusForbidden},
		{bAdmin, "/v1/_authguard/release", `{}`, http.StatusBadRequest},
		{bAdmin, "/v1/_authguard/release", `{"id":"x","address":"203.0.113.1"}`, http.StatusBadRequest},
		{bAdmin, "/v1/_authguard/release", `{"address":"not-one"}`, http.StatusBadRequest},
		{bAdmin, "/v1/_authguard/release", `{"address":"198.51.100.1"}`, http.StatusNotFound},
		{bAdmin, "/v1/_authguard/release", `{"address":"203.0.113.1"}`, http.StatusNoContent},
		{bAdmin, "/v1/_authguard/release", `{"address":"203.0.113.1"}`, http.StatusNotFound},
		{bAdmin, "/v1/_authguard/release", `{"id":"` + v.Caught[other].ID + `"}`, http.StatusNoContent},
		{bAdmin, "/v1/_authguard/alarms/" + v.Alarms[0].ID + "/seen", "", http.StatusNoContent},
		{bAdmin, "/v1/_authguard/alarms/" + v.Alarms[0].ID + "/seen", "", http.StatusNoContent},
	} {
		if got := post(c.bearer, c.path, c.body); got != c.want {
			t.Errorf("%s %s as %s: %d, want %d", c.path, c.body, c.bearer, got, c.want)
		}
	}
	if code, _ := f.call(t, bAcmeOp, "GET", "/v1/_authguard", ""); code != http.StatusForbidden {
		t.Errorf("a tenant operator read the attacks: %d", code)
	}
	v = f.guardView(t)
	if v.Alarms[0].SeenAt == nil {
		t.Errorf("alarm = %+v, want it seen", v.Alarms[0])
	}
	i := slices.IndexFunc(f.audit.evs, func(ev audit.Event) bool { return ev.Action == "auth_source_released" })
	if i < 0 || auditchain.ChainTenant(f.audit.evs[i]) != "" {
		t.Error("a release was not audited in the operator's chain")
	}
}

// A password gate is one target whatever account is tried, and a sign-in
// through it makes the address known.
func TestAuthGuard_PasswordGuessesCountForTheGate(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f, ctx := watchedFixture(t), context.Background()
		login := func(addr, user, pass string) int {
			return f.from(addr, "", "POST", "/v1/_auth/complete/local", jsonBody(t, map[string]string{"login": user, "password": pass})).Code
		}
		// In turn: a gate checks one password per login at a time.
		for a := range 11 {
			for g := range 2 {
				if code := login(fmt.Sprintf("203.0.113.%d", a+1), fmt.Sprintf("u%d", g), "wrong-password-123"); code != http.StatusUnauthorized {
					t.Errorf("guess: %d", code)
				}
			}
		}
		f.srv.authWatch().Flush(ctx)
		target := authguard.PasswordTarget("local")
		// One password over two accounts is two different guesses.
		creds, sources, err := f.st.AuthGuessTally(ctx, target, time.Time{}.AddDate(1999, 0, 0))
		if err != nil || creds != 2 || sources != 11 {
			t.Fatalf("tally = %d credentials, %d sources, %v; want 2, 11", creds, sources, err)
		}
		b := f.redeemed(t, "local", "ann", f.inviteCode(t, bAcmeOp, "local", `{}`))
		if code, _ := b.me(); code != http.StatusOK {
			t.Fatalf("signed in: %d", code)
		}
		f.srv.authWatch().Flush(ctx)
		if row, err := f.st.AuthSourceGet(ctx, f.srv.watchedSourceKey("127.0.0.1")); err != nil || row.KnownUntil.IsZero() {
			t.Fatalf("a sign-in did not make its address known: %+v, %v", row, err)
		}
	})
}

func TestAuthGuard_LimitsModeLooksForNothing(t *testing.T) {
	f := watchedFixture(t)
	f.srv.cfg().ResolvedAuth.GuardMode = config.AuthGuardLimits
	f.guessBearers(12, 12)
	f.srv.authWatch().Flush(context.Background())
	if v := f.guardView(t); v.Mode != config.AuthGuardLimits || len(v.Attacks)+len(v.Caught)+len(v.Alarms) != 0 {
		t.Fatalf("view = %+v", v)
	}
}

// Without a pepper the fingerprint key is the process's own, so the store
// alone does not let anyone test a password against it.
func TestGuessFingerprint_IsKeyedWithoutAPepper(t *testing.T) {
	s, _ := tokenAuthServer(t, throttleTestLegacy)
	s.cfg().Env.OperatorTokenPepper = ""
	a, b := s.guessFingerprint(), s.guessFingerprint()
	if a("t", "x") == b("t", "x") || a("t", "x") != a("t", "x") || a("t", "x") == a("u", "x") {
		t.Error("the fingerprint is not keyed, not stable, or not bound to its target")
	}
	s.cfg().Env.OperatorTokenPepper = testTokenPepper
	if a("t", "x") != b("t", "x") {
		t.Error("two replicas with one pepper disagree")
	}
}

func TestAuthGuard_EmailSettingsNeverShowThePassword(t *testing.T) {
	f := watchedFixture(t)
	f.srv.cfg().ResolvedAuth.GuardEmail = nil
	if code, _ := bearerCall(t, f.ts, bAdmin, "POST", "/v1/_authguard/email/test", ""); code != http.StatusConflict {
		t.Fatalf("a test with no mail server: %d", code)
	}
	// Port 1 on this machine: nothing listens there.
	f.srv.cfg().ResolvedAuth.GuardEmail = &config.AuthGuardEmail{PasswordEnv: "LOOMCYCLE_SMTP_PASSWORD", Server: alertmail.Server{Host: "127.0.0.1", Port: 1,
		TLS: alertmail.TLSNone, Username: "loom", Password: "hunter2", From: "a@b.c", To: []string{"ops@example.com"}}}
	code, raw := bearerCall(t, f.ts, bAdmin, "GET", "/v1/_authguard", "")
	if code != http.StatusOK || strings.Contains(raw, "hunter2") || !strings.Contains(raw, `"password_set":true`) || !strings.Contains(raw, "LOOMCYCLE_SMTP_PASSWORD") {
		t.Fatalf("GET: %d %s", code, raw)
	}
	if code, raw := bearerCall(t, f.ts, bAdmin, "POST", "/v1/_authguard/email/test", ""); code != http.StatusBadGateway || !strings.Contains(raw, "email_failed") || strings.Contains(raw, "hunter2") {
		t.Fatalf("a test with a dead mail server: %d %s", code, raw)
	}
	f.guessBearers(20, 6)
	f.srv.authWatch().Flush(context.Background())
	if v := f.guardView(t); len(v.Alarms) != 1 || v.Alarms[0].Email == nil || v.Alarms[0].Email.State != "pending" {
		t.Fatalf("alarms = %+v", v.Alarms)
	}
}
