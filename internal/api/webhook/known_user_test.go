package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

func TestReceiver_RequireKnownUser_StartsOnlyForAnActiveUser(t *testing.T) {
	const secret = "shhh"
	active := func(_ context.Context, tenant, subject string) (bool, error) {
		if subject == "broken" {
			return false, errors.New("store down")
		}
		return tenant == "acme" && subject == "alice", nil
	}
	for name, tc := range map[string]struct {
		require bool
		lookup  func(context.Context, string, string) (bool, error)
		body    string
		want    int
	}{
		"an active user":              {true, active, `{"user":"alice"}`, http.StatusAccepted},
		"no such user":                {true, active, `{"user":"mallory"}`, http.StatusBadRequest},
		"no user named":               {true, active, `{}`, http.StatusBadRequest},
		"the lookup fails":            {true, active, `{"user":"broken"}`, http.StatusServiceUnavailable},
		"no lookup wired":             {true, nil, `{"user":"alice"}`, http.StatusServiceUnavailable},
		"off, the name is not looked": {false, active, `{"user":"mallory"}`, http.StatusAccepted},
	} {
		t.Run(name, func(t *testing.T) {
			fr := &fakeRunner{runID: "run-1", agentID: "agent-1"}
			rec := newTestReceiver(t, map[string]config.Webhook{"w": {
				Enabled: true, Agent: "worker", TenantID: "acme", RequireKnownUser: tc.require,
				Auth:           config.WebhookAuth{Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"},
				PayloadMapping: map[string]string{"user_id": "$.user"},
			}}, fr, nil, map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, time.Unix(1_700_000_000, 0))
			rec.userActive = tc.lookup
			h := http.Header{}
			h.Set("X-Hub-Signature-256", githubSig(secret, []byte(tc.body)))
			w := doPost(rec, "w", []byte(tc.body), h)
			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", w.Code, tc.want, w.Body.String())
			}
			if started := tc.want == http.StatusAccepted; fr.called != started {
				t.Errorf("a run started: %v, want %v", fr.called, started)
			}
			dry := triageDo(triageServer(t, rec, triageTokens), http.MethodPost, "/v1/_webhooks/w/test", triageAdminBearer, []byte(tc.body), h)
			var res testResult
			if err := json.Unmarshal(dry.Body.Bytes(), &res); err != nil || dry.Code != http.StatusOK {
				t.Fatalf("dry-run: %d %s", dry.Code, dry.Body.String())
			}
			if res.WouldAccept != (tc.want == http.StatusAccepted) {
				t.Errorf("the dry-run says would_accept %v (%s) of a delivery answered %d", res.WouldAccept, res.Verdict, tc.want)
			}
		})
	}
}

// act_as_user checks the user whatever require_known_user says, takes only a
// listed one, and starts the run as that user: its own credentials within
// reach, the trigger named for the audit record.
func TestReceiver_ActAsUser_StartsTheRunAsItsUser(t *testing.T) {
	const secret = "shhh"
	for name, tc := range map[string]struct {
		only []string
		user string
		want int
	}{
		"an active user":          {nil, "alice", http.StatusAccepted},
		"no such user":            {nil, "mallory", http.StatusBadRequest},
		"a listed user":           {[]string{"alice"}, "alice", http.StatusAccepted},
		"an active user unlisted": {[]string{"bob"}, "alice", http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			fr := &fakeRunner{runID: "run-1", agentID: "agent-1"}
			rec := newTestReceiver(t, map[string]config.Webhook{"w": {
				Enabled: true, Agent: "worker", TenantID: "acme", ActAsUser: true, ActAsUsers: tc.only,
				Auth:           config.WebhookAuth{Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"},
				PayloadMapping: map[string]string{"user_id": "$.user"},
			}}, fr, nil, map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, time.Unix(1_700_000_000, 0))
			rec.userActive = func(_ context.Context, tenant, subject string) (bool, error) {
				return tenant == "acme" && subject != "mallory", nil
			}
			body := []byte(`{"user":"` + tc.user + `"}`)
			h := http.Header{}
			h.Set("X-Hub-Signature-256", githubSig(secret, body))
			if w := doPost(rec, "w", body, h); w.Code != tc.want {
				t.Fatalf("status = %d, want %d; body=%s", w.Code, tc.want, w.Body.String())
			}
			if tc.want != http.StatusAccepted {
				if fr.called {
					t.Error("a refused delivery started a run")
				}
				return
			}
			in := fr.lastIn
			if in.UserID != "alice" || in.CredentialsNoUserScope || in.LendEligible || in.ActsAsUser == nil || in.ActsAsUser.Trigger != "webhook:w" {
				t.Errorf("the run does not act as its user: %+v", in)
			}
		})
	}
}

// A stored act_as_user row whose secret is a credential did not pass the
// authoring check: whoever may write that credential could sign as any user,
// so nothing starts even for a listed one.
func TestReceiver_KnownUser_RefusesActAsUserWithAStoredSecret(t *testing.T) {
	rec := newTestReceiver(t, nil, &fakeRunner{}, nil, nil, nil, time.Unix(1_700_000_000, 0))
	rec.userActive = func(context.Context, string, string) (bool, error) { return true, nil }
	wd := config.Webhook{ActAsUser: true, PayloadMapping: map[string]string{"user_id": "$.user"}}
	if ok, err := rec.knownUser(context.Background(), wd, "alice"); !ok || err != nil {
		t.Fatalf("an environment secret: %v, %v", ok, err)
	}
	wd.Auth.Secret = "$cred:s"
	if ok, err := rec.knownUser(context.Background(), wd, "alice"); ok || err == nil {
		t.Errorf("a stored secret: %v, %v, want a refusal", ok, err)
	}
}
