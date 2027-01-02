package http

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authgate/password"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// watchedHasher counts the checks the gates ask for, and refuses them all
// while its queue is full.
type watchedHasher struct {
	*password.Hasher
	asked atomic.Int64
	full  atomic.Bool
}

func (h *watchedHasher) Verify(ctx context.Context, pass, phc, kid string) (bool, bool, error) {
	h.asked.Add(1)
	if h.full.Load() {
		return false, false, password.ErrBusy
	}
	return h.Hasher.Verify(ctx, pass, phc, kid)
}

func (h *watchedHasher) Dummy(ctx context.Context, pass string) error {
	h.asked.Add(1)
	if h.full.Load() {
		return password.ErrBusy
	}
	return h.Hasher.Dummy(ctx, pass)
}

// watchHasher puts a watchedHasher in the fixture's gates.
func (f *gateFixture) watchHasher() *watchedHasher {
	pg := f.srv.pwGates.p.Load()
	h := &watchedHasher{Hasher: pg.hasher.(*password.Hasher)}
	pg.hasher = h
	return h
}

// hold holds a throttle key back for an hour.
func (f *gateFixture) hold(t *testing.T, key string) {
	t.Helper()
	if _, _, err := f.st.AuthThrottleRecordFailure(context.Background(), key, time.Now(), password.SourceWindow,
		func(int) time.Duration { return time.Hour }); err != nil {
		t.Fatal(err)
	}
}

// A sign-in from a held address is refused without a hash, or a client past
// its limit would keep the hasher busy for everyone. The answer is the same,
// and costs the same, for a login somebody has and one nobody has.
func TestPasswordGate_AHeldSourceIsRefusedWithoutAHash(t *testing.T) {
	const known, unknown = "gwen@example.com", "nobody@example.com"
	for name, key := range map[string]func(pg *PasswordGates, login string) string{
		"the address":                   func(pg *PasswordGates, _ string) string { return pg.sourceKey("local", "127.0.0.1") },
		"the address against the login": func(pg *PasswordGates, login string) string { return pg.sourceLoginKey("local", "127.0.0.1", login) },
	} {
		t.Run(name, func(t *testing.T) {
			onFakeClock(t, func(t *testing.T) {
				f := newGateFixture(t)
				f.redeemed(t, "local", known, f.inviteCode(t, bAcmeOp, "local", `{}`))
				h := f.watchHasher()
				for _, login := range []string{known, unknown} {
					f.hold(t, key(f.srv.pwGates.p.Load(), login))
					for _, pass := range []string{goodPassword, wrongPassword} {
						if code, body := f.browser(t).login("local", login, pass, ""); code != http.StatusTooManyRequests || body["code"] != "too_many_attempts" {
							t.Fatalf("%s from a held address: %d %v, want 429 too_many_attempts", login, code, body)
						}
					}
				}
				if n := h.asked.Load(); n != 0 {
					t.Fatalf("4 sign-ins from a held address cost %d hashes, want none", n)
				}
			})
		})
	}
}

// checkedLogins is a fixture with one login of each kind a wrong password is
// checked for, by kind.
func checkedLogins(t *testing.T) (*gateFixture, map[string]string) {
	t.Helper()
	f := newGateFixture(t)
	for _, login := range []string{"hugo@example.com", "iris@example.com"} {
		f.redeemed(t, "local", login, f.inviteCode(t, bAcmeOp, "local", `{}`))
	}
	ctx := context.Background()
	id, err := f.st.UserIdentityGet(ctx, "local", "", "iris@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.st.UserCredentialRecordFailure(ctx, id.TenantID, id.Subject, store.CredentialKindPassword, time.Now(),
		func(int) time.Duration { return time.Hour }); err != nil {
		t.Fatal(err)
	}
	return f, map[string]string{"wrong password": "hugo@example.com", "locked account": "iris@example.com",
		"unknown login": "nobody@example.com", "malformed login": "not a login"}
}

// What a sign-in that is checked costs does not say whether the login exists:
// one hash for a login nobody has, a wrong password and a locked account.
func TestPasswordGate_EveryCheckedRefusalCostsOneHash(t *testing.T) {
	f, logins := checkedLogins(t)
	h := f.watchHasher()
	for name, login := range logins {
		before := h.asked.Load()
		if code, body := f.browser(t).login("local", login, wrongPassword, ""); code != http.StatusUnauthorized || body["code"] != "invalid_credentials" {
			t.Fatalf("%s: %d %v, want 401 invalid_credentials", name, code, body)
		}
		if n := h.asked.Load() - before; n != 1 {
			t.Errorf("%s cost %d hashes, want 1", name, n)
		}
	}
}

// With the hasher's queue full every sign-in is told to come back, the same
// for a login somebody has and one nobody has, and none is charged a failure:
// no password was checked.
func TestPasswordGate_AFullHasherQueueAnswersEveryLoginAlike(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		f, logins := checkedLogins(t)
		h := f.watchHasher()
		h.full.Store(true)
		for name, login := range logins {
			for _, pass := range []string{goodPassword, wrongPassword} {
				req, err := http.NewRequest(http.MethodPost, f.ts.URL+"/v1/_auth/complete/local",
					strings.NewReader(jsonBody(t, map[string]string{"login": login, "password": pass})))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Sec-Fetch-Site", "same-origin")
				req.Header.Set(uiRequestHeader, "1")
				resp, err := f.ts.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "1" || !strings.Contains(string(raw), `"too_many_attempts"`) {
					t.Errorf("%s: %d, Retry-After %q, %s; want 429 too_many_attempts and Retry-After 1", name, resp.StatusCode, resp.Header.Get("Retry-After"), raw)
				}
			}
		}
		if n := f.throttleFailures(t, f.srv.pwGates.p.Load().sourceKey("local", "127.0.0.1")); n != 0 {
			t.Errorf("the address was charged %d failures, want none", n)
		}
		h.full.Store(false)
		if code, body := f.browser(t).login("local", logins["wrong password"], goodPassword, ""); code != http.StatusNoContent {
			t.Fatalf("the right password once there is room: %d %v, want 204", code, body)
		}
	})
}
