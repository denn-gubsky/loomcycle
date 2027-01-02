package webhook

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

const (
	failingAddr = "203.0.113.7"
	otherAddr   = "203.0.113.8"
)

// limitSecret is long enough to be checked for a paused address.
const limitSecret = "0123456789abcdef"

// limitReceiver serves channel webhooks gh and off (disabled) and bearer webhook
// tok, all in the yaml, and the shared team triage's own webhook github, each
// with secret.
func limitReceiver(t *testing.T, secret string) (*Receiver, *bytes.Buffer) {
	t.Helper()
	gh := config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "LOOMCYCLE_WH_SECRET", DeliveryIDHeader: "X-Delivery"}
	rec, _, _ := newLocalHookReceiver(t, map[string]runner.TeamWebhook{"/triage/github": ghHook()}, map[string]config.Webhook{
		"gh":  {Enabled: true, Delivery: "channel", Channel: "c", Auth: gh},
		"off": {Delivery: "channel", Channel: "c", Auth: gh},
		"tok": {Enabled: true, Delivery: "channel", Channel: "c", Auth: config.WebhookAuth{Kind: "bearer", BearerTokenEnv: "LOOMCYCLE_WH_SECRET"}},
	})
	rec.getenv = mapGetenv(map[string]string{"LOOMCYCLE_WH_SECRET": secret})
	log := &bytes.Buffer{}
	rec.logger = slog.New(slog.NewTextHandler(log, nil))
	return rec, log
}

// postFrom posts body to path as addr, on the receiver's own routes and the
// triage ones.
func postFrom(rec *Receiver, addr, path string, body []byte, hdr http.Header) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	rec.Mount(mux)
	rec.MountAdmin(mux, func(h http.Handler) http.Handler { return h })
	req := httptest.NewRequest(http.MethodPost, path, bytesReader(body))
	req.RemoteAddr = addr + ":4711"
	req.Header = hdr.Clone()
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

// with is the headers of a delivery that presents secret, for both auth kinds.
func with(secret string, body []byte) http.Header {
	return http.Header{"X-Hub-Signature-256": {githubSig(secret, body)}, "Authorization": {"Bearer " + secret}}
}

func wantPaused(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "900" || !strings.Contains(w.Body.String(), `"rate_limited"`) {
		t.Errorf("answer = %d, Retry-After %q, %s; want 429, 900, rate_limited", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
}

// A live, a disabled and an unknown name answer alike, failure by failure and
// with the same work, also when the failures are spread over tenant prefixes.
func TestReceiver_FailuresGet429AlikeWhateverTheNameReaches(t *testing.T) {
	body := []byte(`{"a":1}`)
	for _, name := range []string{"_webhooks/%sgh", "_webhooks/%stok", "_webhooks/%soff", "_webhooks/%snope", "_teams/%striage/webhooks/github", "_teams/%striage/webhooks/nope"} {
		for _, prefixes := range []bool{false, true} {
			for _, secret := range []string{limitSecret, "short"} {
				rec, _ := limitReceiver(t, secret)
				var passes []int
				rec.onRefusalMACs = func(n int) { passes = append(passes, n) }
				for i := range authguard.FailureLimit + 2 {
					prefix := ""
					if prefixes {
						prefix = fmt.Sprintf("t%d/", i)
					}
					w := postFrom(rec, failingAddr, "/v1/"+fmt.Sprintf(name, prefix), body, with("not-the-secret", body))
					if i >= authguard.FailureLimit {
						wantPaused(t, w)
					} else if w.Code != http.StatusNotFound {
						t.Fatalf("%s, prefixes %v: failure %d got %d, want 404", name, prefixes, i+1, w.Code)
					}
				}
				for i, n := range passes {
					if n != refusalMACPasses {
						t.Errorf("%s: refusal %d made %d MAC passes, want %d", name, i+1, n, refusalMACPasses)
					}
				}
				if len(passes) != authguard.FailureLimit+2 {
					t.Errorf("%s: %d refusals did the work, want all %d", name, len(passes), authguard.FailureLimit+2)
				}
			}
		}
	}
}

// Many senders can share an address, so a right delivery from a paused one is
// taken where the secret is long enough.
func TestReceiver_TheSecretsLengthDecidesWhatAPausedAddressIsCheckedAgainst(t *testing.T) {
	const long = "0123456789abcdef0123456789abcdef"
	body := []byte(`{"a":1}`)
	// The failures after which a right delivery is still taken.
	for length, taken := range map[int]map[int]bool{
		15: {authguard.FailureLimit - 1: true, authguard.FailureLimit: false},
		16: {authguard.FailureLimit: true, authguard.DeliveryCap - 1: true, authguard.DeliveryCap: false},
		31: {authguard.DeliveryCap - 1: true, authguard.DeliveryCap: false},
		32: {authguard.DeliveryCap: true, authguard.DeliveryCap + 1: true},
	} {
		for _, path := range []string{"/v1/_webhooks/gh", "/v1/_webhooks/tok", "/v1/_teams/triage/webhooks/github"} {
			for failures, want := range taken {
				if failures > authguard.FailureLimit && path != "/v1/_webhooks/gh" {
					continue // thousands of posts; the check is the same one
				}
				rec, _ := limitReceiver(t, long[:length])
				for range failures {
					postFrom(rec, failingAddr, path, body, with("not-the-secret", body))
				}
				w := postFrom(rec, failingAddr, path, body, with(long[:length], body))
				if want && w.Code != http.StatusAccepted {
					t.Errorf("%s, %d bytes, %d failures: a right delivery got %d, want 202", path, length, failures, w.Code)
				} else if !want {
					wantPaused(t, w)
				}
				if failures >= authguard.FailureLimit { // what fails is told so either way
					wantPaused(t, postFrom(rec, failingAddr, path, body, with("not-the-secret", body)))
				}
				other := []byte(`{"a":2}`)
				if w := postFrom(rec, otherAddr, path, other, with(long[:length], other)); w.Code != http.StatusAccepted {
					t.Errorf("%s, %d bytes, %d failures: another address got %d, want 202", path, length, failures, w.Code)
				}
			}
		}
	}
}

// During a rotation the longer secret goes on being checked.
func TestReceiver_APausedAddressIsCheckedAgainstTheLongerOfTwoSecrets(t *testing.T) {
	const long = "0123456789abcdef0123456789abcdef"
	body := []byte(`{"goal":"a"}`)
	for _, c := range []struct {
		current, previous, presented string
		want                         int
	}{
		{long, "short", long, http.StatusAccepted},
		{"short", long, long, http.StatusAccepted},
		{long, "short", "short", http.StatusTooManyRequests},
	} {
		st := openScopeStore(t)
		putWebhookDef(t, st, "acme", "gh", storedSecretDef(map[string]any{
			"kind": "hmac", "header": "X-Hub-Signature-256", "secret": "$cred:new", "previous_secret": "$cred:old"}))
		rec := newScopeReceiver(st, &storeRunner{st: st}, nil)
		rec.creds = &countingCreds{values: map[string]string{"acme/new": c.current, "acme/old": c.previous}}
		for range authguard.FailureLimit {
			postFrom(rec, failingAddr, "/v1/_webhooks/acme/gh", body, with("not-the-secret", body))
		}
		if w := postFrom(rec, failingAddr, "/v1/_webhooks/acme/gh", body, with(c.presented, body)); w.Code != c.want {
			t.Errorf("current %q, previous %q, presented %q: %d, want %d", c.current, c.previous, c.presented, w.Code, c.want)
		}
	}
}

// Failures at one tenant's webhook cost the same sender nothing at another
// tenant's webhook of the same name, whatever the secret.
func TestReceiver_FailuresAtOneTenantsWebhookRefuseNothingRightAtAnothers(t *testing.T) {
	st := openScopeStore(t)
	rec := newScopeReceiver(st, &storeRunner{st: st}, nil)
	rec.getenv = mapGetenv(map[string]string{"LOOMCYCLE_WH_SECRET": "short"})
	hooks := map[string]runner.TeamWebhook{"acme/triage/github": ghHook(), "beta/triage/github": ghHook()}
	rec.teamHooks = &fakeTeamHooks{hooks: hooks}
	body := []byte(`{"goal":"a"}`)
	for _, tenant := range []string{"acme", "beta"} {
		putWebhookDef(t, st, tenant, "gh", signedSpawnDef(tenant))
	}
	for _, path := range []string{"/v1/_webhooks/%s/gh", "/v1/_teams/%s/triage/webhooks/github"} {
		for range authguard.FailureLimit + 1 {
			postFrom(rec, failingAddr, fmt.Sprintf(path, "acme"), body, with("not-the-secret", body))
			postFrom(rec, failingAddr, fmt.Sprintf(path, "nobody"), body, with("not-the-secret", body))
		}
		wantPaused(t, postFrom(rec, failingAddr, fmt.Sprintf(path, "acme"), body, with("short", body)))
		if w := postFrom(rec, failingAddr, fmt.Sprintf(path, "beta"), body, with("short", body)); w.Code != http.StatusAccepted {
			t.Errorf("%s: beta's sender got %d %s, want 202", path, w.Code, w.Body)
		}
	}
}

// A shared webhook has one limit, whichever tenant prefixes reach it.
func TestReceiver_TenantPrefixesDoNotMultiplyAWebhooksLimit(t *testing.T) {
	rec, _ := limitReceiver(t, "short")
	body := []byte(`{"a":1}`)
	for i := range authguard.FailureLimit {
		postFrom(rec, failingAddr, fmt.Sprintf("/v1/_webhooks/t%d/gh", i), body, with("not-the-secret", body))
	}
	wantPaused(t, postFrom(rec, failingAddr, "/v1/_webhooks/gh", body, with("short", body)))
}

// The dry-run says whether a secret is right, so its failures count with the
// deliveries'.
func TestHandleTest_CountsAndHonoursTheLimitOnFailures(t *testing.T) {
	rec, _ := limitReceiver(t, "short")
	body := []byte(`{"a":1}`)
	for i := range authguard.FailureLimit {
		if w := postFrom(rec, failingAddr, "/v1/_webhooks/gh/test", body, with("not-the-secret", body)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), verdictRejectedSig) {
			t.Fatalf("dry-run %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	wantPaused(t, postFrom(rec, failingAddr, "/v1/_webhooks/gh/test", body, with("short", body)))
	wantPaused(t, postFrom(rec, failingAddr, "/v1/_webhooks/gh", body, with("short", body)))
}

func TestReceiver_TellsTheOperatorOnceOfAPausedAddress(t *testing.T) {
	rec, log := limitReceiver(t, limitSecret)
	body := []byte(`{"a":1}`)
	for range authguard.FailureLimit + 5 {
		postFrom(rec, failingAddr, "/v1/_webhooks/tok", body, with("presented-value", body))
		postFrom(rec, failingAddr, "/v1/_webhooks/nope", body, with("presented-value", body))
	}
	if n := strings.Count(log.String(), "many deliveries fail verification"); n != 1 {
		t.Errorf("%d warnings, want 1 (the real webhook's)", n)
	}
	if !strings.Contains(log.String(), "source="+failingAddr) || strings.Contains(log.String(), "presented-value") {
		t.Errorf("log = %s\nwant the address and never what was presented", log)
	}
}

// Only a wrong bearer goes to the search for guessing over many addresses.
func TestReceiver_ReportsWrongBearersToTheAuthGuard(t *testing.T) {
	rec, _ := limitReceiver(t, limitSecret)
	var saw []authguard.Sighting
	rec.saw = func(s authguard.Sighting) { saw = append(saw, s) }
	body := []byte(`{"a":1}`)
	postFrom(rec, failingAddr, "/v1/_webhooks/gh", body, with("guess", body))
	postFrom(rec, failingAddr, "/v1/_webhooks/tok", body, with(limitSecret, body))
	postFrom(rec, failingAddr, "/v1/_webhooks/tok", body, with("guess", body))
	want := authguard.Sighting{Surface: authguard.SurfaceWebhook, Target: "webhook:static::tok", Source: failingAddr, Credential: "guess", Result: authguard.Wrong}
	if len(saw) != 1 || saw[0] != want {
		t.Errorf("saw %+v, want only %+v", saw, want)
	}
	// The secret is long enough to go on checking a paused address, but what it
	// sends is not reported.
	for range 2 * authguard.FailureLimit {
		postFrom(rec, failingAddr, "/v1/_webhooks/tok", body, with("guess", body))
	}
	if len(saw) != authguard.FailureLimit {
		t.Errorf("saw %d, want the %d before the pause", len(saw), authguard.FailureLimit)
	}
}

// A dry-run of a webhook that takes its bearer from Authorization holds the
// admin's own token there.
func TestHandleTest_TheCallersOwnTokenIsNoFailure(t *testing.T) {
	rec, _ := limitReceiver(t, limitSecret)
	var saw []string
	rec.saw = func(s authguard.Sighting) { saw = append(saw, s.Credential) }
	body := []byte(`{"a":1}`)
	for range authguard.FailureLimit + 1 {
		if w := postFrom(rec, failingAddr, "/v1/_webhooks/tok/test", body, with("admin-token", body)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), verdictRejectedSig) {
			t.Fatalf("dry-run: %d %s", w.Code, w.Body)
		}
	}
	if w := postFrom(rec, failingAddr, "/v1/_webhooks/tok", body, with("guess", body)); w.Code != http.StatusNotFound {
		t.Errorf("a failed delivery after them: %d, want 404", w.Code)
	}
	if len(saw) != 1 || saw[0] != "guess" {
		t.Errorf("reported %q, want only the delivery's", saw)
	}
}

// A sender that leaves while it waits to be checked was not refused.
func TestVerify_ASenderThatLeavesIsNotRefusedAsPaused(t *testing.T) {
	rec, _ := limitReceiver(t, limitSecret)
	from := authguard.Delivery{Name: "webhook/tok", Webhook: "static::tok", Source: failingAddr}
	for range authguard.FailureLimit { // every place is taken
		defer rec.failures.Begin(context.Background(), from).Done()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := config.WebhookAuth{Kind: "bearer", BearerTokenEnv: "LOOMCYCLE_WH_SECRET"}
	if _, _, err := rec.verify(ctx, a, true, "", nil, http.Header{}.Get, from); !errors.Is(err, errSenderGone) {
		t.Errorf("err = %v, want %v", err, errSenderGone)
	}
}
