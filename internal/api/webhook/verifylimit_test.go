package webhook

import (
	"bytes"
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

// limitReceiver serves channel webhooks gh, gh2 and off (disabled), bearer
// webhook tok, all in the yaml, and the shared team triage's own webhook
// github. secretReads counts the times a secret was asked for.
func limitReceiver(t *testing.T) (rec *Receiver, secretReads *int, log *bytes.Buffer) {
	t.Helper()
	gh := config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "LOOMCYCLE_WH_SECRET", DeliveryIDHeader: "X-Delivery"}
	rec, _, _ = newLocalHookReceiver(t, map[string]runner.TeamWebhook{"/triage/github": ghHook()}, map[string]config.Webhook{
		"gh":  {Enabled: true, Delivery: "channel", Channel: "c", Auth: gh},
		"gh2": {Enabled: true, Delivery: "channel", Channel: "c", Auth: gh},
		"off": {Delivery: "channel", Channel: "c", Auth: gh},
		"tok": {Enabled: true, Delivery: "channel", Channel: "c", Auth: config.WebhookAuth{Kind: "bearer", BearerTokenEnv: "LOOMCYCLE_WH_SECRET"}},
	})
	secretReads = new(int)
	getenv := rec.getenv
	rec.getenv = func(k string) string { *secretReads++; return getenv(k) }
	log = &bytes.Buffer{}
	rec.logger = slog.New(slog.NewTextHandler(log, nil))
	return rec, secretReads, log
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

func wrongSig(body []byte) http.Header {
	return http.Header{"X-Hub-Signature-256": {githubSig("not-the-secret", body)}}
}

func wantPaused(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "900" || !strings.Contains(w.Body.String(), `"rate_limited"`) {
		t.Errorf("answer = %d, Retry-After %q, %s; want 429, 900, rate_limited", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
}

// Whether the name exists, is disabled or is a team's own, the answers are the
// same: 404 up to the limit, then 429 with no secret read, a right signature
// included.
func TestReceiver_AnAddressThatKeepsFailingGets429Unverified(t *testing.T) {
	for _, path := range []string{
		"/v1/_webhooks/gh", "/v1/_webhooks/off", "/v1/_webhooks/nope", "/v1/_webhooks/acme/nope",
		"/v1/_teams/triage/webhooks/github", "/v1/_teams/triage/webhooks/nope",
	} {
		t.Run(path, func(t *testing.T) {
			rec, secretReads, _ := limitReceiver(t)
			body := []byte(`{"a":1}`)
			for i := range authguard.FailureLimit {
				if w := postFrom(rec, failingAddr, path, body, wrongSig(body)); w.Code != http.StatusNotFound {
					t.Fatalf("failure %d: status %d, want 404", i+1, w.Code)
				}
			}
			before := *secretReads
			wantPaused(t, postFrom(rec, failingAddr, path, body, signed(body, "d-1")))
			if *secretReads != before {
				t.Error("a secret was read for a paused address")
			}
		})
	}
}

func TestReceiver_APausedAddressHoldsBackNoOtherDelivery(t *testing.T) {
	rec, _, _ := limitReceiver(t)
	body := []byte(`{"a":1}`)
	for _, path := range []string{"/v1/_webhooks/gh", "/v1/_teams/triage/webhooks/github"} {
		for range authguard.FailureLimit + 1 {
			postFrom(rec, failingAddr, path, body, wrongSig(body))
		}
		if w := postFrom(rec, otherAddr, path, body, signed(body, "d-1")); w.Code != http.StatusAccepted {
			t.Errorf("%s: another address got %d, want 202", path, w.Code)
		}
	}
	// A forge sends every webhook from the same addresses.
	if w := postFrom(rec, failingAddr, "/v1/_webhooks/gh2", body, signed(body, "d-2")); w.Code != http.StatusAccepted {
		t.Errorf("another webhook from the paused address got %d, want 202", w.Code)
	}
}

// A shared webhook answers under every tenant prefix, with one secret.
func TestReceiver_TenantPrefixesOfOneWebhookShareItsFailures(t *testing.T) {
	rec, _, _ := limitReceiver(t)
	body := []byte(`{"a":1}`)
	for i := range authguard.FailureLimit {
		postFrom(rec, failingAddr, fmt.Sprintf("/v1/_webhooks/t%d/gh", i), body, wrongSig(body))
	}
	wantPaused(t, postFrom(rec, failingAddr, "/v1/_webhooks/gh", body, signed(body, "d-1")))
}

// The dry-run says whether a secret is right, so its failures count with the
// deliveries'.
func TestHandleTest_CountsAndHonoursTheLimitOnFailures(t *testing.T) {
	rec, secretReads, _ := limitReceiver(t)
	body := []byte(`{"a":1}`)
	for i := range authguard.FailureLimit {
		if w := postFrom(rec, failingAddr, "/v1/_webhooks/gh/test", body, wrongSig(body)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), verdictRejectedSig) {
			t.Fatalf("dry-run %d: %d %s", i+1, w.Code, w.Body)
		}
	}
	before := *secretReads
	wantPaused(t, postFrom(rec, failingAddr, "/v1/_webhooks/gh/test", body, signed(body, "d-1")))
	wantPaused(t, postFrom(rec, failingAddr, "/v1/_webhooks/gh", body, signed(body, "d-1")))
	if *secretReads != before {
		t.Error("a secret was read for a paused address")
	}
}

func TestReceiver_TellsTheOperatorOnceOfAPausedAddress(t *testing.T) {
	rec, _, log := limitReceiver(t)
	body := []byte(`{"a":1}`)
	hdr := http.Header{"Authorization": {"Bearer presented-value"}}
	for range authguard.FailureLimit + 5 {
		postFrom(rec, failingAddr, "/v1/_webhooks/tok", body, hdr)
		postFrom(rec, failingAddr, "/v1/_webhooks/nope", body, hdr)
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
	rec, _, _ := limitReceiver(t)
	var saw []authguard.Sighting
	rec.saw = func(s authguard.Sighting) { saw = append(saw, s) }
	body := []byte(`{"a":1}`)
	postFrom(rec, failingAddr, "/v1/_webhooks/gh", body, wrongSig(body))
	postFrom(rec, failingAddr, "/v1/_webhooks/tok", body, http.Header{"Authorization": {"Bearer shhh"}})
	postFrom(rec, failingAddr, "/v1/_webhooks/tok", body, http.Header{"Authorization": {"Bearer guess"}})
	want := authguard.Sighting{Surface: authguard.SurfaceWebhook, Target: "webhook:static::tok", Source: failingAddr, Credential: "guess", Result: authguard.Wrong}
	if len(saw) != 1 || saw[0] != want {
		t.Errorf("saw %+v, want only %+v", saw, want)
	}
}
